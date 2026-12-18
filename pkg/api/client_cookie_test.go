package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientCookieJarAndBrowserOverride(t *testing.T) {
	var sawCookie string
	var sawUA string
	var sawProps string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app":
			http.SetCookie(w, &http.Cookie{Name: "__dcfduid", Value: "from_app_warmup", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "__sdcfduid", Value: "from_app_sdcf", Path: "/"})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html></html>"))
		case "/api/v9/users/@me":
			sawCookie = r.Header.Get("Cookie")
			sawUA = r.Header.Get("User-Agent")
			sawProps = r.Header.Get("X-Super-Properties")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"1","username":"dvapu"}`))
		case "/api/v9/users/@me/remote-auth/login":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "unexpected auth header", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"encrypted_token":"enc_tok_123"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("tok_test", 697750)
	client.SetAPIBaseForTesting(srv.URL + "/api/v9")
	client.SetBrowserOverride("CustomChrome/159", "RAW_SUPER_PROPS_B64")

	if !client.HasBrowserOverride() {
		t.Fatalf("expected HasBrowserOverride to be true")
	}

	ctx := context.Background()
	if err := client.WarmupCookies(ctx); err != nil {
		t.Fatalf("WarmupCookies failed: %v", err)
	}

	cookies := client.ExportCookies()
	if len(cookies) < 2 {
		t.Fatalf("expected warmed cookies in jar, got %d", len(cookies))
	}

	if _, err := client.ValidateToken(ctx); err != nil {
		t.Fatalf("ValidateToken failed: %v", err)
	}
	if sawUA != "CustomChrome/159" || sawProps != "RAW_SUPER_PROPS_B64" {
		t.Fatalf("expected browser override headers, got UA=%q Props=%q", sawUA, sawProps)
	}
	if sawCookie == "" {
		t.Fatalf("expected Cookie header on /users/@me")
	}

	enc, err := client.ExchangeRemoteAuthTicket(ctx, "ticket_abc")
	if err != nil || enc != "enc_tok_123" {
		t.Fatalf("ExchangeRemoteAuthTicket failed: enc=%q err=%v", enc, err)
	}
}

func TestFetchLatestBuildNumberFromVersionJSONAndJS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/assets/version.stable.json":
			_, _ = w.Write([]byte(`{"client_build_number": 701234}`))
		case "/app":
			_, _ = w.Write([]byte(`<script src="/assets/web.main.123abc.js"></script>`))
		case "/assets/web.main.123abc.js":
			_, _ = w.Write([]byte(`const e={"build_number":702345};`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hc := srv.Client()
	if bn := fetchLatestBuildNumberFromURLs(hc, srv.URL+"/assets/version.stable.json", srv.URL+"/app", srv.URL+"/assets/"); bn != 701234 {
		t.Fatalf("expected build number 701234 from version json, got %d", bn)
	}
	if bn := fetchLatestBuildNumberFromURLs(hc, srv.URL+"/missing.json", srv.URL+"/app", srv.URL+"/assets/"); bn != 702345 {
		t.Fatalf("expected build number 702345 from JS fallback, got %d", bn)
	}
}
