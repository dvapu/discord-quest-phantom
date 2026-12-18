package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const DefaultRemoteAuthGateway = "wss://remote-auth-gateway.discord.gg/?v=2"

// RemoteAuthConfig configures a Discord Remote Auth v2 QR login flow.
type RemoteAuthConfig struct {
	GatewayURL     string
	UserAgent      string
	ExchangeTicket func(ctx context.Context, ticket string) (string, error)
	Output         io.Writer
}

// RemoteAuthResult holds the freshly minted token and scanned account metadata.
type RemoteAuthResult struct {
	Token    string
	UserID   string
	Username string
}

// String redacts the token so accidental %v/%+v logging never leaks credentials.
func (r RemoteAuthResult) String() string {
	return fmt.Sprintf("RemoteAuthResult{UserID:%q Username:%q Token:<redacted:%d>}", r.UserID, r.Username, len(r.Token))
}

type gatewayMsg struct {
	Op                   string `json:"op"`
	TimeoutMs            int    `json:"timeout_ms,omitempty"`
	HeartbeatInterval    int    `json:"heartbeat_interval,omitempty"`
	EncryptedNonce       string `json:"encrypted_nonce,omitempty"`
	Fingerprint          string `json:"fingerprint,omitempty"`
	EncryptedUserPayload string `json:"encrypted_user_payload,omitempty"`
	Ticket               string `json:"ticket,omitempty"`
	EncryptedToken       string `json:"encrypted_token,omitempty"`
}

// RunRemoteAuthQR performs Discord's Remote Auth v2 WebSocket handshake, prints
// the authorization URL (https://discord.com/ra/<fingerprint>), waits for mobile
// approval, exchanges the login ticket if needed, and returns the decrypted token.
func RunRemoteAuthQR(ctx context.Context, cfg RemoteAuthConfig) (*RemoteAuthResult, error) {
	gatewayURL := strings.TrimSpace(cfg.GatewayURL)
	if gatewayURL == "" {
		gatewayURL = DefaultRemoteAuthGateway
	}
	out := cfg.Output
	if out == nil {
		out = os.Stdout
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate RSA-2048 key: %w", err)
	}
	spkiDER, err := x509.MarshalPKIXPublicKey(&privKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal public key: %w", err)
	}
	encodedPubKey := base64.StdEncoding.EncodeToString(spkiDER)

	headers := http.Header{}
	headers.Set("Origin", "https://discord.com")
	if strings.TrimSpace(cfg.UserAgent) != "" {
		headers.Set("User-Agent", cfg.UserAgent)
	}

	conn, err := dialWS(ctx, gatewayURL, headers)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()

	result := &RemoteAuthResult{}
	var hbStarted bool
	var initSent bool

	for {
		raw, err := conn.ReadText(ctx)
		if err != nil {
			return nil, fmt.Errorf("remote auth read failed: %w", err)
		}

		var msg gatewayMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			return nil, fmt.Errorf("decode remote auth message: %w", err)
		}

		switch msg.Op {
		case "hello":
			if !hbStarted && msg.HeartbeatInterval > 0 {
				hbStarted = true
				interval := time.Duration(msg.HeartbeatInterval) * time.Millisecond
				go runHeartbeatLoop(hbCtx, conn, interval)
			}
			if !initSent {
				initSent = true
				initPayload, _ := json.Marshal(map[string]string{
					"op":                 "init",
					"encoded_public_key": encodedPubKey,
				})
				if err := conn.WriteText(initPayload); err != nil {
					return nil, fmt.Errorf("send init failed: %w", err)
				}
			}

		case "heartbeat_ack":
			continue

		case "nonce_proof":
			plainNonce, err := decryptOAEP(privKey, msg.EncryptedNonce)
			if err != nil {
				return nil, fmt.Errorf("decrypt nonce_proof: %w", err)
			}
			sum := sha256.Sum256(plainNonce)
			proof := base64.RawURLEncoding.EncodeToString(sum[:])
			proofPayload, _ := json.Marshal(map[string]string{
				"op":    "nonce_proof",
				"proof": proof,
			})
			if err := conn.WriteText(proofPayload); err != nil {
				return nil, fmt.Errorf("send nonce_proof failed: %w", err)
			}

		case "pending_remote_init":
			raURL := "https://discord.com/ra/" + strings.TrimSpace(msg.Fingerprint)
			fmt.Fprintln(out, "\n========================================================================")
			fmt.Fprintln(out, " [QR] Discord Remote Auth v2 — Đăng nhập trực tiếp cho thiết bị này")
			if qrArt, ok := RenderTerminalQR(raURL); ok {
				fmt.Fprintln(out, " [📱] Quét mã QR dưới đây bằng App Discord trên điện thoại:")
				fmt.Fprint(out, qrArt)
			}
			fmt.Fprintf(out, " [🔗] Hoặc URL Remote Auth:\n      %s\n", raURL)
			fmt.Fprintln(out, "========================================================================")

		case "pending_ticket":
			if msg.EncryptedUserPayload != "" {
				plainUser, decErr := decryptOAEP(privKey, msg.EncryptedUserPayload)
				if decErr != nil {
					fmt.Fprintf(out, "[!] Cảnh báo: không giải mã được thông tin tài khoản từ pending_ticket: %v\n", decErr)
				} else {
					userID, username := parseUserPayload(string(plainUser))
					result.UserID = userID
					result.Username = username
					if username != "" {
						fmt.Fprintf(out, "[+] Đã quét xác nhận cho tài khoản: %s (ID: %s). Đang chờ bấm Đồng ý đăng nhập trên điện thoại...\n", username, userID)
					}
				}
			}

		case "pending_login":
			// Remote Auth v2 issues a short-lived ticket over WS that must be exchanged
			// via POST /api/v9/users/@me/remote-auth/login using the client's CookieJar.
			if cfg.ExchangeTicket == nil {
				return nil, fmt.Errorf("received pending_login ticket without ExchangeTicket callback")
			}
			encryptedToken, err := cfg.ExchangeTicket(ctx, msg.Ticket)
			if err != nil {
				return nil, fmt.Errorf("exchange remote auth ticket: %w", err)
			}
			plainToken, err := decryptOAEP(privKey, encryptedToken)
			if err != nil {
				return nil, fmt.Errorf("decrypt remote auth token: %w", err)
			}
			result.Token = strings.TrimSpace(string(plainToken))
			if result.Token == "" {
				return nil, fmt.Errorf("decrypted remote auth token is empty")
			}
			return result, nil

		case "finish":
			if strings.TrimSpace(msg.EncryptedToken) == "" {
				return nil, fmt.Errorf("received finish op with empty encrypted_token")
			}
			plainToken, err := decryptOAEP(privKey, msg.EncryptedToken)
			if err != nil {
				return nil, fmt.Errorf("decrypt finish token: %w", err)
			}
			result.Token = strings.TrimSpace(string(plainToken))
			if result.Token == "" {
				return nil, fmt.Errorf("decrypted finish token is empty")
			}
			return result, nil

		case "cancel":
			return nil, fmt.Errorf("remote auth login canceled on mobile device")
		}
	}
}

func runHeartbeatLoop(ctx context.Context, conn *wsConn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	hbPayload := []byte(`{"op":"heartbeat"}`)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := conn.WriteText(hbPayload); err != nil {
				return
			}
		}
	}
}

func decryptOAEP(priv *rsa.PrivateKey, b64Ciphertext string) ([]byte, error) {
	cipherBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64Ciphertext))
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}
	return rsa.DecryptOAEP(sha256.New(), rand.Reader, priv, cipherBytes, nil)
}

func parseUserPayload(payload string) (userID, username string) {
	parts := strings.Split(strings.TrimSpace(payload), ":")
	if len(parts) >= 4 {
		return parts[0], parts[3]
	}
	if len(parts) >= 1 {
		return parts[0], ""
	}
	return "", ""
}
