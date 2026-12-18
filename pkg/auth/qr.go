package auth

import (
	"fmt"
	"strings"
)

const (
	qrVersion5Size = 37
	qrV5DataBytes  = 108
	qrV5ECCBytes   = 26
)

// RenderTerminalQR renders a scannable UTF-8 half-block QR code (Version 5-L,
// up to 106 UTF-8 bytes) with a 2-module quiet zone so SSH users can scan it
// directly with the Discord mobile app. Returns ("", false) if data exceeds capacity.
func RenderTerminalQR(data string) (string, bool) {
	matrix, ok := encodeQRVersion5L([]byte(data))
	if !ok {
		return "", false
	}

	const quiet = 2
	n := len(matrix)
	total := n + quiet*2
	isDark := func(r, c int) bool {
		mr, mc := r-quiet, c-quiet
		if mr < 0 || mc < 0 || mr >= n || mc >= n {
			return false
		}
		return matrix[mr][mc]
	}

	// Render with black-on-white contrast (invert=false inside Unicode half blocks:
	// dark module -> space if using inverted terminal? Wait: most SSH terminals
	// have a dark background, so bright "white" blocks are foreground-colored
	// and spaces are background-colored! Rendering light modules as filled blocks
	// and dark modules as spaces gives bright foreground QR contrast on dark
	// terminals — and works identically on light terminals if ANSI inverse or
	// standard dark/light contrast holds. Even better: use ANSI 47/30 or white=█,
	// black=' ' because Discord's camera scans both dark-on-white and white-on-dark?
	// Standard QR readers prefer dark modules on light background, so filling
	// the quiet zone with light ('█') and dark modules with ' ' guarantees a real
	// white border around black modules on dark SSH terminals!)
	var sb strings.Builder
	for r := 0; r < total; r += 2 {
		sb.WriteString("  ")
		for c := 0; c < total; c++ {
			topLight := !isDark(r, c)
			botLight := true
			if r+1 < total {
				botLight = !isDark(r+1, c)
			}
			switch {
			case topLight && botLight:
				sb.WriteRune('█')
			case topLight && !botLight:
				sb.WriteRune('▀')
			case !topLight && botLight:
				sb.WriteRune('▄')
			default:
				sb.WriteRune(' ')
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String(), true
}

func encodeQRVersion5L(payload []byte) ([][]bool, bool) {
	if len(payload) > qrV5DataBytes-2 { // 4-bit mode + 8-bit length leaves 106 byte max
		return nil, false
	}

	// 1. Encode bit stream: Mode (0100) + Length (8 bits) + Payload + Terminator
	bits := make([]byte, 0, qrV5DataBytes*8)
	appendBits := func(val, count int) {
		for i := count - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>i)&1))
		}
	}

	appendBits(0b0100, 4)
	appendBits(len(payload), 8)
	for _, b := range payload {
		appendBits(int(b), 8)
	}
	// Up to 4 terminator zero bits
	for i := 0; i < 4 && len(bits) < qrV5DataBytes*8; i++ {
		bits = append(bits, 0)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}

	dataCW := make([]byte, 0, qrV5DataBytes)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			b = (b << 1) | bits[i+j]
		}
		dataCW = append(dataCW, b)
	}
	padToggle := false
	for len(dataCW) < qrV5DataBytes {
		if padToggle {
			dataCW = append(dataCW, 0x11)
		} else {
			dataCW = append(dataCW, 0xEC)
		}
		padToggle = !padToggle
	}

	// 2. Reed-Solomon ECC (26 codewords for Version 5-L, single block)
	eccCW := rsEncode(dataCW, qrV5ECCBytes)
	codewords := append(dataCW, eccCW...)

	// 3. Build module + reserved matrices
	n := qrVersion5Size
	modules := make([][]bool, n)
	reserved := make([][]bool, n)
	for i := 0; i < n; i++ {
		modules[i] = make([]bool, n)
		reserved[i] = make([]bool, n)
	}

	placeFinder := func(r0, c0 int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				r, c := r0+dr, c0+dc
				if r < 0 || c < 0 || r >= n || c >= n {
					continue
				}
				reserved[r][c] = true
				if dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 {
					dark := dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
					modules[r][c] = dark
				}
			}
		}
	}
	placeFinder(0, 0)
	placeFinder(0, n-7)
	placeFinder(n-7, 0)

	// Alignment pattern at (30, 30) for Version 5
	for dr := -2; dr <= 2; dr++ {
		for dc := -2; dc <= 2; dc++ {
			r, c := 30+dr, 30+dc
			reserved[r][c] = true
			dark := dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0)
			modules[r][c] = dark
		}
	}

	// Timing patterns
	for i := 8; i < n-8; i++ {
		dark := i%2 == 0
		reserved[6][i] = true
		modules[6][i] = dark
		reserved[i][6] = true
		modules[i][6] = dark
	}

	// Dark module + reserve format info strips
	reserved[4*5+9][8] = true
	modules[4*5+9][8] = true
	reserveFormatStrips(reserved, n)

	// 4. Zig-zag data placement
	bitIdx := 0
	totalBits := len(codewords) * 8
	upward := true
	for col := n - 1; col >= 1; col -= 2 {
		if col == 6 {
			col = 5
		}
		for step := 0; step < n; step++ {
			row := step
			if upward {
				row = n - 1 - step
			}
			for dx := 0; dx < 2; dx++ {
				c := col - dx
				if reserved[row][c] {
					continue
				}
				var bit bool
				if bitIdx < totalBits {
					byteVal := codewords[bitIdx/8]
					bit = ((byteVal >> (7 - (bitIdx % 8))) & 1) == 1
					bitIdx++
				}
				modules[row][c] = bit
			}
		}
		upward = !upward
	}

	// 5. Evaluate 8 masks and pick lowest penalty
	bestMask := 0
	bestScore := int(^uint(0) >> 1)
	var bestMatrix [][]bool
	for mask := 0; mask < 8; mask++ {
		cand := applyMask(modules, reserved, mask)
		writeFormatInfo(cand, n, mask)
		score := qrPenaltyScore(cand)
		if score < bestScore {
			bestScore = score
			bestMask = mask
			bestMatrix = cand
		}
	}
	_ = bestMask
	return bestMatrix, true
}

func reserveFormatStrips(reserved [][]bool, n int) {
	for i := 0; i <= 8; i++ {
		if i != 6 {
			reserved[8][i] = true
			reserved[i][8] = true
		}
	}
	for i := n - 8; i < n; i++ {
		reserved[8][i] = true
	}
	for i := n - 7; i < n; i++ {
		reserved[i][8] = true
	}
}

func writeFormatInfo(m [][]bool, n, mask int) {
	// ECC level L = 01
	data := (0b01 << 3) | (mask & 0x7)
	bch := data << 10
	for i := 14; i >= 10; i-- {
		if (bch & (1 << i)) != 0 {
			bch ^= 0x537 << (i - 10)
		}
	}
	format := ((data << 10) | bch) ^ 0x5412

	bit := func(idx int) bool {
		return ((format >> idx) & 1) == 1
	}

	// Copy 1: top-left
	for i := 0; i <= 5; i++ {
		m[8][i] = bit(14 - i)
	}
	m[8][7] = bit(8)
	m[8][8] = bit(7)
	m[7][8] = bit(6)
	for i := 0; i <= 5; i++ {
		m[5-i][8] = bit(5 - i)
	}

	// Copy 2: bottom-left and top-right
	for i := 0; i <= 6; i++ {
		m[n-1-i][8] = bit(14 - i)
	}
	for i := 0; i <= 7; i++ {
		m[8][n-8+i] = bit(7 - i)
	}
}

func applyMask(modules, reserved [][]bool, mask int) [][]bool {
	n := len(modules)
	out := make([][]bool, n)
	for r := 0; r < n; r++ {
		out[r] = make([]bool, n)
		for c := 0; c < n; c++ {
			v := modules[r][c]
			if !reserved[r][c] && maskCondition(mask, r, c) {
				v = !v
			}
			out[r][c] = v
		}
	}
	return out
}

func maskCondition(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	case 7:
		return ((r+c)%2+(r*c)%3)%2 == 0
	default:
		return false
	}
}

func qrPenaltyScore(m [][]bool) int {
	n := len(m)
	score := 0

	// Rule 1: adjacent modules in row/col in same color
	for r := 0; r < n; r++ {
		runColor := m[r][0]
		runLen := 1
		for c := 1; c < n; c++ {
			if m[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = m[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for c := 0; c < n; c++ {
		runColor := m[0][c]
		runLen := 1
		for r := 1; r < n; r++ {
			if m[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = m[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}

	// Rule 2: 2x2 blocks of same color
	for r := 0; r < n-1; r++ {
		for c := 0; c < n-1; c++ {
			v := m[r][c]
			if m[r][c+1] == v && m[r+1][c] == v && m[r+1][c+1] == v {
				score += 3
			}
		}
	}

	// Rule 3: finder-like patterns 1:1:3:1:1 with 4 light modules on either side
	checkPattern := func(seq []bool) int {
		hits := 0
		for i := 0; i+10 < len(seq); i++ {
			// 10111010000 or 00001011101
			if seq[i] && !seq[i+1] && seq[i+2] && seq[i+3] && seq[i+4] && !seq[i+5] && seq[i+6] && !seq[i+7] && !seq[i+8] && !seq[i+9] && !seq[i+10] {
				hits++
			}
			if !seq[i] && !seq[i+1] && !seq[i+2] && !seq[i+3] && seq[i+4] && !seq[i+5] && seq[i+6] && seq[i+7] && seq[i+8] && !seq[i+9] && seq[i+10] {
				hits++
			}
		}
		return hits * 40
	}
	colBuf := make([]bool, n)
	for r := 0; r < n; r++ {
		score += checkPattern(m[r])
	}
	for c := 0; c < n; c++ {
		for r := 0; r < n; r++ {
			colBuf[r] = m[r][c]
		}
		score += checkPattern(colBuf)
	}

	// Rule 4: dark ratio
	dark := 0
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if m[r][c] {
				dark++
			}
		}
	}
	pct := (dark * 100) / (n * n)
	prev5 := (pct / 5) * 5
	next5 := prev5 + 5
	d1 := prev5 - 50
	if d1 < 0 {
		d1 = -d1
	}
	d2 := next5 - 50
	if d2 < 0 {
		d2 = -d2
	}
	if d1 < d2 {
		score += (d1 / 5) * 10
	} else {
		score += (d2 / 5) * 10
	}

	return score
}

// GF(256) with primitive polynomial 0x11D for QR Reed-Solomon ECC.
var gfExp [512]byte
var gfLog [256]byte

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x >= 256 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

func rsGeneratorPoly(deg int) []byte {
	poly := []byte{1}
	for i := 0; i < deg; i++ {
		next := make([]byte, len(poly)+1)
		factor := gfExp[i]
		for j, coef := range poly {
			next[j] ^= coef
			next[j+1] ^= gfMul(coef, factor)
		}
		poly = next
	}
	return poly
}

func rsEncode(data []byte, eccLen int) []byte {
	gen := rsGeneratorPoly(eccLen)
	rem := make([]byte, len(data)+eccLen)
	copy(rem, data)
	for i := 0; i < len(data); i++ {
		factor := rem[i]
		if factor == 0 {
			continue
		}
		for j := 0; j < len(gen); j++ {
			rem[i+j] ^= gfMul(gen[j], factor)
		}
	}
	return rem[len(data):]
}

// FormatQRHint formats both an optional terminal QR matrix and the fallback URL.
func FormatQRHint(url string) string {
	if rendered, ok := RenderTerminalQR(url); ok {
		return fmt.Sprintf("%s\n      %s", rendered, url)
	}
	return "      " + url
}
