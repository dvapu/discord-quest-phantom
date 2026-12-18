package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"discord-quest-completer/pkg/api"
	"discord-quest-completer/pkg/identity"
	"discord-quest-completer/pkg/session"
)

func TestApplySessionToClientAndSyncCookies(t *testing.T) {
	var seenCookie string
	var seenUA string
	var seenProps string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v9/users/@me":
			seenCookie = r.Header.Get("Cookie")
			seenUA = r.Header.Get("User-Agent")
			seenProps = r.Header.Get("X-Super-Properties")
			// Rotate cookie from server to verify syncSessionCookies writes it back to .session.json
			http.SetCookie(w, &http.Cookie{Name: "__sdcfduid", Value: "rotated_cookie_val", Path: "/"})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"111","username":"dvapu","locale":"vi"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	sessPath := filepath.Join(dir, ".session.json")
	bundle := &session.SessionBundle{
		Source:             session.SourceBrowserImport,
		Token:              "tok_browser_import_123456",
		UserAgent:          "Mozilla/5.0 Chrome/159.0.0.0",
		SuperPropertiesRaw: "BASE64_BROWSER_PROPS",
		Locale:             "vi",
		Timezone:           "Asia/Ho_Chi_Minh",
		Cookies: []session.CookieRecord{
			{Name: "__dcfduid", Value: "initial_dcf"},
		},
	}
	if err := session.SaveSession(sessPath, bundle); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	client := api.NewClient(bundle.Token, 697750)
	client.SetAPIBaseForTesting(srv.URL + "/api/v9")
	applySessionToClient(client, bundle, identity.Detect())

	user, err := client.ValidateToken(context.Background())
	if err != nil {
		t.Fatalf("ValidateToken failed: %v", err)
	}
	if user.Username != "dvapu" {
		t.Fatalf("unexpected username: %q", user.Username)
	}
	if seenUA != "Mozilla/5.0 Chrome/159.0.0.0" || seenProps != "BASE64_BROWSER_PROPS" {
		t.Fatalf("browser override not sent on /users/@me: ua=%q props=%q", seenUA, seenProps)
	}
	if seenCookie == "" {
		t.Fatalf("expected initial cookie sent on /users/@me")
	}

	syncSessionCookies(sessPath, bundle, client)
	reloaded, err := session.LoadSession(sessPath)
	if err != nil {
		t.Fatalf("LoadSession after sync failed: %v", err)
	}
	foundRotated := false
	for _, c := range reloaded.Cookies {
		if c.Name == "__sdcfduid" && c.Value == "rotated_cookie_val" {
			foundRotated = true
		}
	}
	if !foundRotated {
		t.Fatalf("expected rotated __sdcfduid cookie saved back to .session.json, got %+v", reloaded.Cookies)
	}
}
