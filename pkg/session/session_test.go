package session

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"discord-quest-completer/pkg/api"
)

func TestSaveAndLoadSessionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".session.json")

	exp := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	fp := api.DefaultFingerprint()
	in := &SessionBundle{
		Source: SourceRemoteAuthQR,
		Token:  ` "tok_abc.123.xyz" `,
		Cookies: []CookieRecord{
			{Name: "__dcfduid", Value: "dcf123", Domain: ".discord.com", Path: "/", Secure: true, HttpOnly: true, Expires: &exp},
			{Name: "__sdcfduid", Value: "sdcf456", Domain: ".discord.com", Path: "/", Secure: true, HttpOnly: true},
		},
		Fingerprint: &fp,
		BuildNumber: 697750,
		Locale:      "vi",
		Timezone:    "Asia/Ho_Chi_Minh",
		AccountID:   "12345",
		Username:    "dvapu",
	}

	if err := SaveSession(path, in); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat failed: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 mode, got %o", info.Mode().Perm())
		}
	}

	loaded, err := LoadSession(path)
	if err != nil {
		t.Fatalf("LoadSession failed: %v", err)
	}
	if loaded.Token != "tok_abc.123.xyz" {
		t.Fatalf("unexpected cleaned token: %q", loaded.Token)
	}
	if loaded.Source != SourceRemoteAuthQR {
		t.Fatalf("unexpected source: %q", loaded.Source)
	}
	if len(loaded.Cookies) != 2 || loaded.Cookies[0].Value != "dcf123" {
		t.Fatalf("unexpected cookies: %+v", loaded.Cookies)
	}
	if loaded.Fingerprint == nil || loaded.Fingerprint.ClientVersion != fp.ClientVersion {
		t.Fatalf("fingerprint lost on round trip: %+v", loaded.Fingerprint)
	}
	if loaded.Timezone != "Asia/Ho_Chi_Minh" || loaded.Locale != "vi" {
		t.Fatalf("locale/timezone mismatch: %s / %s", loaded.Locale, loaded.Timezone)
	}
}

func TestImportSessionFileChromeExport(t *testing.T) {
	dir := t.TempDir()
	importPath := filepath.Join(dir, "chrome_export.json")

	superPropsJSON := `{"os":"Windows","browser":"Chrome","system_locale":"vi","browser_user_agent":"Mozilla/5.0 Chrome/159.0.0.0","client_build_number":697750}`
	superPropsB64 := base64.StdEncoding.EncodeToString([]byte(superPropsJSON))

	content := `{
  "token": "\"chrome_tok_999\"",
  "cookie_header": "cookie: __dcfduid=aaa; __sdcfduid=bbb; cf_clearance=ccc",
  "x-super-properties": "` + superPropsB64 + `",
  "x-discord-timezone": "Asia/Bangkok"
}`
	if err := os.WriteFile(importPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write import fixture: %v", err)
	}

	bundle, err := ImportSessionFile(importPath)
	if err != nil {
		t.Fatalf("ImportSessionFile failed: %v", err)
	}
	if bundle.Source != SourceBrowserImport {
		t.Fatalf("expected source %q, got %q", SourceBrowserImport, bundle.Source)
	}
	if bundle.Token != "chrome_tok_999" {
		t.Fatalf("expected stripped token, got %q", bundle.Token)
	}
	if bundle.BuildNumber != 697750 {
		t.Fatalf("expected build_number 697750 from super_properties, got %d", bundle.BuildNumber)
	}
	if bundle.Locale != "vi" || bundle.Timezone != "Asia/Bangkok" {
		t.Fatalf("unexpected locale/timezone: %q / %q", bundle.Locale, bundle.Timezone)
	}
	if bundle.UserAgent != "Mozilla/5.0 Chrome/159.0.0.0" {
		t.Fatalf("expected fallback UA from super_properties, got %q", bundle.UserAgent)
	}
	if len(bundle.Cookies) != 3 {
		t.Fatalf("expected 3 parsed cookies, got %d", len(bundle.Cookies))
	}
	httpCookies := bundle.ToHTTPCookies()
	if len(httpCookies) != 3 || httpCookies[0].Name != "__dcfduid" || httpCookies[0].Value != "aaa" {
		t.Fatalf("unexpected ToHTTPCookies output: %+v", httpCookies)
	}
}

func TestCookiesFromHTTPPreservesExistingMetadata(t *testing.T) {
	exp := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
	existing := []CookieRecord{
		{Name: "__dcfduid", Value: "old", Domain: ".discord.com", Path: "/", HttpOnly: true, Secure: true, Expires: &exp},
	}
	jarCookies := []*http.Cookie{
		{Name: "__dcfduid", Value: "new_val"},
		{Name: "__sdcfduid", Value: "sdcf_val"},
	}

	merged := CookiesFromHTTP(jarCookies, existing)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged cookies, got %d", len(merged))
	}
	if merged[0].Value != "new_val" || !merged[0].HttpOnly || merged[0].Expires == nil {
		t.Fatalf("expected existing cookie metadata preserved on update: %+v", merged[0])
	}
	if !merged[1].Secure {
		t.Fatalf("expected __sdcfduid to default Secure=true: %+v", merged[1])
	}
}

func TestCookiesFromHTTPDoesNotWipeExistingWhenJarEmptyAndKeepsScopedPaths(t *testing.T) {
	existing := []CookieRecord{
		{Name: "__dcfduid", Value: "root_dcf", Domain: ".discord.com", Path: "/", Secure: true, HttpOnly: true},
		{Name: "api_scoped", Value: "keep_me", Domain: ".discord.com", Path: "/api/v9", Secure: true},
	}

	// Empty jar response must not wipe existing cookies
	preserved := CookiesFromHTTP(nil, existing)
	if len(preserved) != 2 || preserved[1].Value != "keep_me" {
		t.Fatalf("expected existing cookies preserved when jar is empty, got %+v", preserved)
	}

	// Jar returning only root cookie must retain /api/v9 scoped cookie
	merged := CookiesFromHTTP([]*http.Cookie{{Name: "__dcfduid", Value: "updated_dcf"}}, existing)
	if len(merged) != 2 {
		t.Fatalf("expected 2 cookies (root updated + /api/v9 kept), got %+v", merged)
	}
	if merged[0].Value != "updated_dcf" || merged[1].Name != "api_scoped" || merged[1].Value != "keep_me" {
		t.Fatalf("unexpected merged cookies: %+v", merged)
	}
}

func TestImportSessionFileNormalizesChromeSameSiteBearerAndFiltersDomains(t *testing.T) {
	dir := t.TempDir()
	importPath := filepath.Join(dir, "chrome_full.json")
	content := `{
  "authorization": "Bearer tok_bearer_777",
  "userAgent": "Mozilla/5.0 Chrome/159",
  "buildNumber": "701111",
  "xDiscordLocale": "vi",
  "xDiscordTimezone": "Asia/Bangkok",
  "cookies": [
    {"name": "__dcfduid", "value": "d1", "domain": ".discord.com", "sameSite": "no_restriction", "expirationDate": 1893456000},
    {"name": "native_exp", "value": "e1", "domain": ".discord.com", "expires": "2028-01-01T00:00:00Z"},
    {"name": "other_site", "value": "ignore", "domain": ".google.com"}
  ]
}`
	if err := os.WriteFile(importPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write import file: %v", err)
	}
	bundle, err := ImportSessionFile(importPath)
	if err != nil {
		t.Fatalf("ImportSessionFile failed: %v", err)
	}
	if bundle.Token != "tok_bearer_777" {
		t.Fatalf("expected Bearer stripped, got %q", bundle.Token)
	}
	if bundle.BuildNumber != 701111 || bundle.UserAgent != "Mozilla/5.0 Chrome/159" || bundle.Locale != "vi" || bundle.Timezone != "Asia/Bangkok" {
		t.Fatalf("unexpected camelCase metadata: %+v", bundle)
	}
	if len(bundle.Cookies) != 2 {
		t.Fatalf("expected non-discord cookie filtered out leaving 2 cookies, got %+v", bundle.Cookies)
	}
	if bundle.Cookies[0].SameSite != "none" || !bundle.Cookies[0].Secure || bundle.Cookies[0].Expires == nil {
		t.Fatalf("expected SameSite=none, Secure=true, Expires!=nil, got %+v", bundle.Cookies[0])
	}
	if bundle.Cookies[1].Expires == nil {
		t.Fatalf("expected RFC3339 expires preserved on native_exp cookie")
	}
	httpCookies := bundle.ToHTTPCookies()
	if httpCookies[0].SameSite != http.SameSiteNoneMode {
		t.Fatalf("expected http.SameSiteNoneMode, got %v", httpCookies[0].SameSite)
	}
}
