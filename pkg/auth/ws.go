// Package auth implements pure-stdlib Discord Remote Auth v2 QR login.
package auth

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSFrameBytes = 4 * 1024 * 1024
	wsWriteTimeout  = 10 * time.Second
)

// wsConn is a minimal RFC 6455 WebSocket client over net.Conn / tls.Conn
// built strictly with the Go standard library.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	writeMu   sync.Mutex
	closeOnce sync.Once
}

func dialWS(ctx context.Context, rawURL string, headers http.Header) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse websocket URL: %w", err)
	}
	hostname := u.Hostname()
	if hostname == "" {
		return nil, fmt.Errorf("websocket URL missing host")
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "wss") {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(hostname, port)

	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	switch strings.ToLower(u.Scheme) {
	case "wss":
		tlsCfg := &tls.Config{ServerName: hostname}
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	case "ws":
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, fmt.Errorf("dial websocket %s: %w", addr, err)
	}

	handshakeDeadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(handshakeDeadline) {
		handshakeDeadline = d
	}
	_ = conn.SetDeadline(handshakeDeadline)

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", sanitizeHeaderToken(path))
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", sanitizeHeaderToken(u.Host))
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		cleanKey := sanitizeHeaderToken(k)
		if cleanKey == "" {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", cleanKey, sanitizeHeaderToken(v))
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read websocket handshake response: %w", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade failed: HTTP %d %s", resp.StatusCode, resp.Status)
	}

	expectedAccept := computeAcceptKey(wsKey)
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != expectedAccept {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket invalid Sec-WebSocket-Accept header")
	}

	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

func sanitizeHeaderToken(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key+wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (w *wsConn) Close() error {
	var closeErr error
	w.closeOnce.Do(func() {
		// Unblock any stalled writer before taking writeMu so Close never deadlocks.
		_ = w.conn.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		w.writeMu.Lock()
		_ = w.writeFrameLocked(0x8, []byte{0x03, 0xe8}) // 1000 Normal Closure
		w.writeMu.Unlock()
		closeErr = w.conn.Close()
	})
	return closeErr
}

func (w *wsConn) WriteText(payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.writeFrameLocked(0x1, payload)
}

func (w *wsConn) WritePong(payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.writeFrameLocked(0xA, payload)
}

func (w *wsConn) WriteCloseEcho(payload []byte) error {
	var code []byte
	if len(payload) >= 2 {
		code = payload[:2]
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.writeFrameLocked(0x8, code)
}

func (w *wsConn) writeFrameLocked(opcode byte, payload []byte) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	defer func() {
		_ = w.conn.SetWriteDeadline(time.Time{})
	}()

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0f) // FIN=1

	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		header[1] = 0x80 | byte(n)
	case n <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		idx = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		idx = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[idx:idx+4], mask[:])
	idx += 4

	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}

	if _, err := w.conn.Write(header[:idx]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

// ReadText reads the next complete text message, automatically replying to Pings
// and cancelling cleanly when ctx is done without mid-frame deadline polling.
func (w *wsConn) ReadText(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d, ok := ctx.Deadline(); ok {
		_ = w.conn.SetReadDeadline(d)
	} else {
		_ = w.conn.SetReadDeadline(time.Time{})
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = w.conn.SetReadDeadline(time.Now())
	})
	defer func() {
		stopCancel()
		_ = w.conn.SetReadDeadline(time.Time{})
	}()

	var messageBuf []byte
	inFragment := false

	for {
		fin, opcode, payload, err := w.readFrame()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}

		switch opcode {
		case 0x8: // Close
			_ = w.WriteCloseEcho(payload)
			return nil, io.EOF
		case 0x9: // Ping
			if err := w.WritePong(payload); err != nil {
				return nil, err
			}
			continue
		case 0xA: // Pong
			continue
		case 0x0: // Continuation
			if !inFragment {
				return nil, fmt.Errorf("unexpected websocket continuation frame")
			}
			if len(messageBuf)+len(payload) > maxWSFrameBytes {
				return nil, fmt.Errorf("websocket message exceeds %d bytes", maxWSFrameBytes)
			}
			messageBuf = append(messageBuf, payload...)
			if fin {
				if !utf8.Valid(messageBuf) {
					return nil, fmt.Errorf("websocket text frame contains invalid UTF-8")
				}
				return messageBuf, nil
			}
		case 0x1, 0x2:
			if inFragment {
				return nil, fmt.Errorf("unexpected data frame during fragmented websocket message")
			}
			if len(payload) > maxWSFrameBytes {
				return nil, fmt.Errorf("websocket message exceeds %d bytes", maxWSFrameBytes)
			}
			messageBuf = append(messageBuf, payload...)
			if fin {
				if opcode == 0x1 && !utf8.Valid(messageBuf) {
					return nil, fmt.Errorf("websocket text frame contains invalid UTF-8")
				}
				return messageBuf, nil
			}
			inFragment = true
		default:
			return nil, fmt.Errorf("unsupported websocket opcode 0x%x", opcode)
		}
	}
}

func (w *wsConn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if (hdr[0] & 0x70) != 0 {
		return false, 0, nil, fmt.Errorf("unsupported websocket RSV bits")
	}
	fin := (hdr[0] & 0x80) != 0
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	if masked {
		return false, 0, nil, fmt.Errorf("server sent unexpected masked frame")
	}
	length := uint64(hdr[1] & 0x7f)

	if opcode >= 0x8 {
		if !fin || length > 125 {
			return false, 0, nil, fmt.Errorf("invalid websocket control frame")
		}
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
		if (length & (uint64(1) << 63)) != 0 {
			return false, 0, nil, fmt.Errorf("invalid 64-bit websocket payload length")
		}
	}

	if length > maxWSFrameBytes {
		return false, 0, nil, fmt.Errorf("websocket frame too large: %d bytes", length)
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return false, 0, nil, err
		}
	}
	return fin, opcode, payload, nil
}
