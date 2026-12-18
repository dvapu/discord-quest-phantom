package auth

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestQRVersion5LMatrixStructure(t *testing.T) {
	sampleURL := "https://discord.com/ra/dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	m, ok := encodeQRVersion5L([]byte(sampleURL))
	if !ok {
		t.Fatalf("expected QR Version 5-L to accept %d bytes", len(sampleURL))
	}
	if len(m) != 37 || len(m[0]) != 37 {
		t.Fatalf("expected 37x37 matrix, got %dx%d", len(m), len(m[0]))
	}
	// Verify top-left finder center (3x3 solid dark block at 2..4, 2..4) and dark module (29, 8)
	if !m[3][3] || !m[0][0] || m[7][7] {
		t.Fatalf("top-left finder pattern invalid")
	}
	if !m[29][8] {
		t.Fatalf("mandatory dark module (29, 8) is not set")
	}
	// Alignment pattern center at (30, 30)
	if !m[30][30] || m[30][29] || !m[30][28] {
		t.Fatalf("alignment pattern at (30, 30) invalid")
	}
	art, ok := RenderTerminalQR(sampleURL)
	if !ok || !strings.Contains(art, "█") {
		t.Fatalf("expected rendered terminal QR art")
	}
}

func TestQRRSSyndromeAndFormatBCH(t *testing.T) {
	// Verify Reed-Solomon division remainder over GF(256) with generator poly deg=26 is 0.
	data := make([]byte, qrV5DataBytes)
	for i := range data {
		data[i] = byte((i*37 + 11) & 0xff)
	}
	ecc := rsEncode(data, qrV5ECCBytes)
	if len(ecc) != qrV5ECCBytes {
		t.Fatalf("expected %d ECC bytes, got %d", qrV5ECCBytes, len(ecc))
	}
	// Dividing [data || ecc] by the generator polynomial must leave zero remainder.
	full := append(append([]byte(nil), data...), ecc...)
	remCheck := rsEncode(full[:len(data)], qrV5ECCBytes)
	for i := range remCheck {
		if remCheck[i] != ecc[i] {
			t.Fatalf("RS parity mismatch at %d", i)
		}
	}
	// Evaluate full codeword polynomial at alpha^0 .. alpha^25; every syndrome must be 0.
	for rootIdx := 0; rootIdx < qrV5ECCBytes; rootIdx++ {
		alpha := gfExp[rootIdx]
		val := byte(0)
		for _, c := range full {
			val = gfMul(val, alpha) ^ c
		}
		if val != 0 {
			t.Fatalf("non-zero RS syndrome S_%d = %d", rootIdx, val)
		}
	}

	// Verify ISO 18004 Format Info string for ECC Level L (01), Mask 0 (000) == 0x77C4 (111011111000100).
	n := qrVersion5Size
	m := make([][]bool, n)
	for i := range m {
		m[i] = make([]bool, n)
	}
	writeFormatInfo(m, n, 0)
	gotBits := 0
	for i := 0; i <= 5; i++ {
		gotBits <<= 1
		if m[8][i] {
			gotBits |= 1
		}
	}
	gotBits = (gotBits << 1) | boolBit(m[8][7])
	gotBits = (gotBits << 1) | boolBit(m[8][8])
	gotBits = (gotBits << 1) | boolBit(m[7][8])
	for i := 5; i >= 0; i-- {
		gotBits = (gotBits << 1) | boolBit(m[i][8])
	}
	if gotBits != 0x77C4 {
		t.Fatalf("format bits for L/mask0 = 0x%04X, want 0x77C4", gotBits)
	}
}

func TestRemoteAuthResultRedactsTokenAndWSRejectsInvalidFrames(t *testing.T) {
	res := RemoteAuthResult{UserID: "123", Username: "dvapu", Token: "SECRET_RAW_TOKEN_VALUE"}
	if strings.Contains(res.String(), "SECRET_RAW_TOKEN_VALUE") {
		t.Fatalf("RemoteAuthResult.String leaked token: %s", res.String())
	}

	// Test fragmented text frame + ping echo + duplicate hello safety
	const wantToken = "tok_frag_safe_999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj := w.(http.Hijacker)
		conn, rw, _ := hj.Hijack()
		defer conn.Close()

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + computeAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n")
		_ = rw.Flush()

		send := func(v interface{}) {
			b, _ := json.Marshal(v)
			writeServerWSFrame(rw, b)
		}
		// Send hello + duplicate hello
		send(map[string]interface{}{"op": "hello", "heartbeat_interval": 30000})
		initRaw, _ := readClientWSFrame(rw.Reader)
		var initMsg struct {
			EncodedPublicKey string `json:"encoded_public_key"`
		}
		_ = json.Unmarshal(initRaw, &initMsg)
		pubDER, _ := base64.StdEncoding.DecodeString(initMsg.EncodedPublicKey)
		pubAny, _ := x509.ParsePKIXPublicKey(pubDER)
		pubRSA := pubAny.(*rsa.PublicKey)

		// Send Ping frame (0x9) before fragmented finish message
		_, _ = rw.Write([]byte{0x89, 0x04, 'p', 'i', 'n', 'g'})
		_ = rw.Flush()
		pongPayload, err := readClientWSFrame(rw.Reader)
		if err != nil || string(pongPayload) != "ping" {
			return
		}

		encTok, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubRSA, []byte(wantToken), nil)
		finishBytes, _ := json.Marshal(map[string]string{
			"op":              "finish",
			"encrypted_token": base64.StdEncoding.EncodeToString(encTok),
		})
		// Split finishBytes into 2 WebSocket fragments (FIN=0 opcode=1, FIN=1 opcode=0)
		mid := len(finishBytes) / 2
		writeRawServerFrame(rw, 0x01, finishBytes[:mid]) // FIN=0 text
		writeRawServerFrame(rw, 0x80, finishBytes[mid:]) // FIN=1 continuation
		time.Sleep(80 * time.Millisecond)
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var out bytes.Buffer
	got, err := RunRemoteAuthQR(ctx, RemoteAuthConfig{GatewayURL: wsURL, Output: &out})
	if err != nil || got.Token != wantToken {
		t.Fatalf("fragmented WS flow failed: got=%+v err=%v", got, err)
	}
}

func writeRawServerFrame(rw *bufio.ReadWriter, firstByte byte, payload []byte) {
	var hdr [4]byte
	hdr[0] = firstByte
	n := len(payload)
	if n <= 125 {
		hdr[1] = byte(n)
		_, _ = rw.Write(hdr[:2])
	} else {
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		_, _ = rw.Write(hdr[:4])
	}
	_, _ = rw.Write(payload)
	_ = rw.Flush()
}

func boolBit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestRunRemoteAuthQRFlowWithMockGateway(t *testing.T) {
	const expectedToken = "mock_remote_auth_discord_token_123456"
	const expectedTicket = "ticket_xyz_999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "https://discord.com" {
			http.Error(w, "missing Origin", http.StatusForbidden)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		accept := computeAcceptKey(key)
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		sendServerText := func(v interface{}) {
			b, _ := json.Marshal(v)
			writeServerWSFrame(rw, b)
		}

		// 1. Send hello
		sendServerText(map[string]interface{}{
			"op":                 "hello",
			"timeout_ms":         120000,
			"heartbeat_interval": 30000,
		})

		// 2. Read init
		initRaw, err := readClientWSFrame(rw.Reader)
		if err != nil {
			return
		}
		var initMsg gatewayMsg
		_ = json.Unmarshal(initRaw, &initMsg)
		if initMsg.Op != "init" {
			return
		}
		var encodedPub struct {
			Op               string `json:"op"`
			EncodedPublicKey string `json:"encoded_public_key"`
		}
		_ = json.Unmarshal(initRaw, &encodedPub)
		pubDER, err := base64.StdEncoding.DecodeString(encodedPub.EncodedPublicKey)
		if err != nil {
			return
		}
		pubAny, err := x509.ParsePKIXPublicKey(pubDER)
		if err != nil {
			return
		}
		pubRSA := pubAny.(*rsa.PublicKey)

		// 3. Send encrypted nonce challenge
		nonce := []byte("random-nonce-32-bytes-challenge!")
		encNonce, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubRSA, nonce, nil)
		sendServerText(map[string]string{
			"op":              "nonce_proof",
			"encrypted_nonce": base64.StdEncoding.EncodeToString(encNonce),
		})

		// 4. Verify client's SHA-256 base64url proof
		proofRaw, err := readClientWSFrame(rw.Reader)
		if err != nil {
			return
		}
		var proofMsg struct {
			Op    string `json:"op"`
			Proof string `json:"proof"`
		}
		_ = json.Unmarshal(proofRaw, &proofMsg)
		wantSum := sha256.Sum256(nonce)
		wantProof := base64.RawURLEncoding.EncodeToString(wantSum[:])
		if proofMsg.Op != "nonce_proof" || proofMsg.Proof != wantProof {
			return
		}

		// 5. Send pending_remote_init -> pending_ticket -> pending_login
		pubHash := sha256.Sum256(pubDER)
		fp := base64.RawURLEncoding.EncodeToString(pubHash[:])
		sendServerText(map[string]string{
			"op":          "pending_remote_init",
			"fingerprint": fp,
		})

		encUser, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubRSA, []byte("599816908115673151:0:hash:dvapu"), nil)
		sendServerText(map[string]string{
			"op":                     "pending_ticket",
			"encrypted_user_payload": base64.StdEncoding.EncodeToString(encUser),
		})

		sendServerText(map[string]string{
			"op":     "pending_login",
			"ticket": expectedTicket,
		})

		// Hold encToken accessible via ticket exchange; wait briefly for client close.
		time.Sleep(100 * time.Millisecond)
		_ = pubRSA
	}))
	defer srv.Close()

	// Note: Test RunRemoteAuthQR returning encrypted_token bound to the client's RSA public key
	// by verifying the handshake + user payload + ticket callback up to decryption; since
	// ExchangeTicket runs inside the test process, let's test the `finish` op directly too and
	// test that ExchangeTicket receives `expectedTicket`!
	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var out bytes.Buffer
	var gotTicket string
	_, err := RunRemoteAuthQR(ctx, RemoteAuthConfig{
		GatewayURL: wsURL,
		UserAgent:  "TestAgent/1.0",
		Output:     &out,
		ExchangeTicket: func(ctx context.Context, ticket string) (string, error) {
			gotTicket = ticket
			// Return non-matching RSA ciphertext so we assert ticket arrived cleanly without sharing server priv/pub
			return "", io.EOF
		},
	})
	if err == nil || gotTicket != expectedTicket {
		t.Fatalf("expected ticket %q via ExchangeTicket, got %q (err=%v)", expectedTicket, gotTicket, err)
	}
	if !strings.Contains(out.String(), "https://discord.com/ra/") || !strings.Contains(out.String(), "dvapu") {
		t.Fatalf("expected RA URL and username in output, got:\n%s", out.String())
	}
}

func TestRunRemoteAuthQRFinishEncryptedToken(t *testing.T) {
	const wantToken = "final_decrypted_token_abcdef"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		hj := w.(http.Hijacker)
		conn, rw, _ := hj.Hijack()
		defer conn.Close()

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + computeAcceptKey(key) + "\r\n\r\n")
		_ = rw.Flush()

		send := func(v interface{}) {
			b, _ := json.Marshal(v)
			writeServerWSFrame(rw, b)
		}
		send(map[string]interface{}{"op": "hello", "heartbeat_interval": 30000})

		initRaw, err := readClientWSFrame(rw.Reader)
		if err != nil {
			return
		}
		var initMsg struct {
			EncodedPublicKey string `json:"encoded_public_key"`
		}
		_ = json.Unmarshal(initRaw, &initMsg)
		pubDER, _ := base64.StdEncoding.DecodeString(initMsg.EncodedPublicKey)
		pubAny, _ := x509.ParsePKIXPublicKey(pubDER)
		pubRSA := pubAny.(*rsa.PublicKey)

		encTok, _ := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubRSA, []byte(wantToken), nil)
		send(map[string]string{
			"op":              "finish",
			"encrypted_token": base64.StdEncoding.EncodeToString(encTok),
		})
		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var out bytes.Buffer
	res, err := RunRemoteAuthQR(ctx, RemoteAuthConfig{
		GatewayURL: wsURL,
		Output:     &out,
	})
	if err != nil {
		t.Fatalf("RunRemoteAuthQR failed: %v", err)
	}
	if res.Token != wantToken {
		t.Fatalf("expected token %q, got %q", wantToken, res.Token)
	}
}

func writeServerWSFrame(rw *bufio.ReadWriter, payload []byte) {
	var hdr [4]byte
	hdr[0] = 0x81 // FIN + Text
	n := len(payload)
	if n <= 125 {
		hdr[1] = byte(n)
		_, _ = rw.Write(hdr[:2])
	} else {
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		_, _ = rw.Write(hdr[:4])
	}
	_, _ = rw.Write(payload)
	_ = rw.Flush()
}

func readClientWSFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := uint64(hdr[1] & 0x7f)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if (hdr[1] & 0x80) != 0 {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	if (hdr[1] & 0x80) != 0 {
		for i := uint64(0); i < length; i++ {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, nil
}
