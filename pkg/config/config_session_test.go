package config

import (
	"os"
	"path/filepath"
	"testing"

	"discord-quest-completer/pkg/session"
)

func TestResolveTokenOrSessionPrefersExplicitOverSessionFile(t *testing.T) {
	dir := t.TempDir()
	sessPath := filepath.Join(dir, ".session.json")
	if err := session.SaveSession(sessPath, &session.SessionBundle{
		Source: session.SourceRemoteAuthQR,
		Token:  "SESSION_TOKEN_1234567890",
	}); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	// Without env/cli token, resolveTokenOrSession should read .session.json cleanly.
	os.Unsetenv("DISCORD_TOKEN")
	tok, err := resolveTokenOrSession("", sessPath, dir)
	if err != nil {
		t.Fatalf("resolveTokenOrSession from session failed: %v", err)
	}
	if tok != "SESSION_TOKEN_1234567890" {
		t.Fatalf("expected session token, got %q", tok)
	}

	// With DISCORD_TOKEN set, env takes precedence over stored .session.json.
	t.Setenv("DISCORD_TOKEN", "ENV_OVERRIDE_TOKEN")
	tok, err = resolveTokenOrSession("", sessPath, dir)
	if err != nil {
		t.Fatalf("resolveTokenOrSession with env failed: %v", err)
	}
	if tok != "ENV_OVERRIDE_TOKEN" {
		t.Fatalf("expected env token override, got %q", tok)
	}
}
