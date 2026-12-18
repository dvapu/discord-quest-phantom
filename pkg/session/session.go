// Package session stores and restores a persistent Discord client session
// bundle (token, HTTP cookies, device fingerprint or imported browser headers,
// locale and timezone) so headless runs preserve one consistent session identity.
package session

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"discord-quest-completer/pkg/api"
)

const (
	// CurrentVersion is the schema version for persisted session bundles.
	CurrentVersion = 1

	// SourceRemoteAuthQR marks a session minted directly on this host via Discord Remote Auth v2 QR login.
	SourceRemoteAuthQR = "remote-auth-qr"
	// SourceBrowserImport marks a session imported from a desktop/browser session export.
	SourceBrowserImport = "browser-import"
	// SourceToken marks a legacy token-only session upgraded with warmed-up cookies.
	SourceToken = "token"

	defaultSessionFilename = ".session.json"
)

// CookieRecord serializes an HTTP cookie associated with discord.com.
type CookieRecord struct {
	Name     string     `json:"name"`
	Value    string     `json:"value"`
	Domain   string     `json:"domain,omitempty"`
	Path     string     `json:"path,omitempty"`
	Expires  *time.Time `json:"expires,omitempty"`
	Secure   bool       `json:"secure,omitempty"`
	HttpOnly bool       `json:"http_only,omitempty"`
	SameSite string     `json:"same_site,omitempty"`
}

// SessionBundle binds a Discord token together with its cookie jar and client
// fingerprint so subsequent runs on the same host present the same identity.
type SessionBundle struct {
	Version            int              `json:"version"`
	Source             string           `json:"source"`
	Token              string           `json:"token"`
	Cookies            []CookieRecord   `json:"cookies,omitempty"`
	UserAgent          string           `json:"user_agent,omitempty"`
	SuperPropertiesRaw string           `json:"super_properties_raw,omitempty"`
	Fingerprint        *api.Fingerprint `json:"fingerprint,omitempty"`
	BuildNumber        int              `json:"build_number,omitempty"`
	Locale             string           `json:"locale,omitempty"`
	Timezone           string           `json:"timezone,omitempty"`
	AccountID          string           `json:"account_id,omitempty"`
	Username           string           `json:"username,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// FindExistingSession locates an existing session bundle file. It returns ""
// when no candidate file exists on disk.
func FindExistingSession(explicitPath, cacheDir string) string {
	if trimmed := strings.TrimSpace(explicitPath); trimmed != "" {
		if info, err := os.Stat(trimmed); err == nil && !info.IsDir() {
			return trimmed
		}
		return ""
	}

	for _, candidate := range sessionCandidates(cacheDir) {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// TargetSessionPath chooses where a newly created or imported session bundle
// should be saved.
func TargetSessionPath(explicitPath, cacheDir string) string {
	if trimmed := strings.TrimSpace(explicitPath); trimmed != "" {
		return trimmed
	}
	if existing := FindExistingSession("", cacheDir); existing != "" {
		return existing
	}

	cwd, _ := os.Getwd()
	exeDir := executableDir()

	tokenDirs := []string{cwd}
	if exeDir != "" && exeDir != cwd {
		tokenDirs = append(tokenDirs, exeDir)
	}
	for _, dir := range tokenDirs {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, ".token")); err == nil && !info.IsDir() {
			return filepath.Join(dir, defaultSessionFilename)
		}
	}

	if strings.TrimSpace(cacheDir) != "" {
		return filepath.Join(cacheDir, defaultSessionFilename)
	}
	if exeDir != "" {
		return filepath.Join(exeDir, defaultSessionFilename)
	}
	return defaultSessionFilename
}

func sessionCandidates(cacheDir string) []string {
	var candidates []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			candidates = append(candidates, clean)
		}
	}

	cwd, _ := os.Getwd()
	if cwd != "" {
		add(filepath.Join(cwd, defaultSessionFilename))
		add(filepath.Join(cwd, "..", defaultSessionFilename))
	}
	if exeDir := executableDir(); exeDir != "" {
		add(filepath.Join(exeDir, defaultSessionFilename))
		add(filepath.Join(exeDir, "..", defaultSessionFilename))
	}
	if strings.TrimSpace(cacheDir) != "" {
		add(filepath.Join(cacheDir, defaultSessionFilename))
	}
	if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		add(filepath.Join(homeDir, ".config", "discord-quest-completer", defaultSessionFilename))
	}
	return candidates
}

func executableDir() string {
	exePath, err := os.Executable()
	if err != nil || exePath == "" {
		return ""
	}
	return filepath.Dir(exePath)
}

// LoadSession reads and validates a persisted SessionBundle JSON file.
func LoadSession(path string) (*SessionBundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read session file: %w", err)
	}
	var bundle SessionBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return nil, fmt.Errorf("parse session json: %w", err)
	}
	bundle.Token = CleanToken(bundle.Token)
	if bundle.Token == "" {
		return nil, fmt.Errorf("session file %s has empty token", path)
	}
	if bundle.Version <= 0 {
		bundle.Version = CurrentVersion
	}
	if strings.TrimSpace(bundle.Source) == "" {
		bundle.Source = SourceToken
	}
	return &bundle, nil
}

// SaveSession atomically writes a SessionBundle with 0600 permissions using a
// unique temp file + fsync + rename.
func SaveSession(path string, bundle *SessionBundle) error {
	if bundle == nil {
		return fmt.Errorf("session bundle is nil")
	}
	cleanedToken := CleanToken(bundle.Token)
	if cleanedToken == "" {
		return fmt.Errorf("cannot save session with empty token")
	}

	copyBundle := *bundle
	copyBundle.Token = cleanedToken
	copyBundle.Version = CurrentVersion
	now := time.Now().UTC()
	if copyBundle.CreatedAt.IsZero() {
		copyBundle.CreatedAt = now
	}
	copyBundle.UpdatedAt = now
	if strings.TrimSpace(copyBundle.Source) == "" {
		copyBundle.Source = SourceToken
	}

	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	if dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create session directory: %w", err)
		}
	}

	data, err := json.MarshalIndent(&copyBundle, "", "  ")
	if err != nil {
		return fmt.Errorf("encode session json: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp session file: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp session file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp session file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp session file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("commit session file: %w", err)
	}
	cleanupTmp = false
	return nil
}

// CleanToken strips whitespace, accidental quotes, and any leading Bearer prefix.
func CleanToken(token string) string {
	t := strings.Trim(strings.TrimSpace(token), "\"' \r\n\t")
	if len(t) > 7 && strings.EqualFold(t[:7], "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	return strings.Trim(t, "\"' \r\n\t")
}

func isSensitiveCookieName(name string) bool {
	return strings.HasPrefix(name, "__Secure-") ||
		strings.HasPrefix(name, "__Host-") ||
		name == "__dcfduid" ||
		name == "__sdcfduid"
}

func isDiscordCookieDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return true
	}
	d = strings.TrimPrefix(d, ".")
	return d == "discord.com" || strings.HasSuffix(d, ".discord.com")
}

func normalizeSameSite(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "lax":
		return "lax"
	case "strict":
		return "strict"
	case "none", "no_restriction":
		return "none"
	default:
		return ""
	}
}

// ToHTTPCookies converts stored CookieRecords into net/http cookies.
func (b *SessionBundle) ToHTTPCookies() []*http.Cookie {
	if b == nil || len(b.Cookies) == 0 {
		return nil
	}
	out := make([]*http.Cookie, 0, len(b.Cookies))
	for _, rec := range b.Cookies {
		name := strings.TrimSpace(rec.Name)
		if name == "" {
			continue
		}
		domain := strings.TrimSpace(rec.Domain)
		if domain == "" {
			domain = ".discord.com"
		}
		cookiePath := strings.TrimSpace(rec.Path)
		if cookiePath == "" {
			cookiePath = "/"
		}
		c := &http.Cookie{
			Name:     name,
			Value:    rec.Value,
			Domain:   domain,
			Path:     cookiePath,
			Secure:   rec.Secure || (isDiscordCookieDomain(domain) && isSensitiveCookieName(name)),
			HttpOnly: rec.HttpOnly,
		}
		if rec.Expires != nil {
			c.Expires = *rec.Expires
		}
		switch normalizeSameSite(rec.SameSite) {
		case "lax":
			c.SameSite = http.SameSiteLaxMode
		case "strict":
			c.SameSite = http.SameSiteStrictMode
		case "none":
			c.SameSite = http.SameSiteNoneMode
		}
		out = append(out, c)
	}
	return out
}

func cookieCompositeKey(name, domain, path string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		d = ".discord.com"
	}
	p := strings.TrimSpace(path)
	if p == "" {
		p = "/"
	}
	return strings.ToLower(strings.TrimSpace(name)) + "|" + d + "|" + p
}

// CookiesFromHTTP merges live CookieJar cookies with previously stored records
// without wiping existing entries when the jar is empty or omitting non-root paths.
func CookiesFromHTTP(cookies []*http.Cookie, existing []CookieRecord) []CookieRecord {
	if len(cookies) == 0 {
		if len(existing) == 0 {
			return nil
		}
		cloned := make([]CookieRecord, len(existing))
		copy(cloned, existing)
		return cloned
	}

	priorByKey := make(map[string]CookieRecord, len(existing))
	priorByName := make(map[string]CookieRecord, len(existing))
	for _, rec := range existing {
		if rec.Name == "" {
			continue
		}
		priorByKey[cookieCompositeKey(rec.Name, rec.Domain, rec.Path)] = rec
		if _, exists := priorByName[strings.ToLower(rec.Name)]; !exists {
			priorByName[strings.ToLower(rec.Name)] = rec
		}
	}

	mergedKeys := make(map[string]bool, len(cookies))
	out := make([]CookieRecord, 0, len(cookies)+len(existing))
	for _, c := range cookies {
		if c == nil || strings.TrimSpace(c.Name) == "" {
			continue
		}
		key := cookieCompositeKey(c.Name, c.Domain, c.Path)
		prior, ok := priorByKey[key]
		if !ok {
			prior = priorByName[strings.ToLower(c.Name)]
			if prior.Name != "" {
				key = cookieCompositeKey(c.Name, prior.Domain, prior.Path)
			}
		}
		mergedKeys[key] = true

		domain := strings.TrimSpace(c.Domain)
		if domain == "" {
			domain = prior.Domain
		}
		if domain == "" {
			domain = ".discord.com"
		}
		cookiePath := strings.TrimSpace(c.Path)
		if cookiePath == "" {
			cookiePath = prior.Path
		}
		if cookiePath == "" {
			cookiePath = "/"
		}
		secure := c.Secure || prior.Secure || isSensitiveCookieName(c.Name)
		httpOnly := c.HttpOnly || prior.HttpOnly
		var expires *time.Time
		if !c.Expires.IsZero() {
			t := c.Expires.UTC()
			expires = &t
		} else if prior.Expires != nil {
			t := *prior.Expires
			expires = &t
		}
		sameSite := normalizeSameSite(sameSiteString(c.SameSite))
		if sameSite == "" {
			sameSite = normalizeSameSite(prior.SameSite)
		}
		out = append(out, CookieRecord{
			Name:     c.Name,
			Value:    c.Value,
			Domain:   domain,
			Path:     cookiePath,
			Expires:  expires,
			Secure:   secure,
			HttpOnly: httpOnly,
			SameSite: sameSite,
		})
	}

	// Retain previously stored cookies that weren't surfaced for root "/" (e.g. scoped paths).
	for _, rec := range existing {
		if rec.Name == "" {
			continue
		}
		key := cookieCompositeKey(rec.Name, rec.Domain, rec.Path)
		if !mergedKeys[key] {
			out = append(out, rec)
		}
	}
	return out
}

func sameSiteString(mode http.SameSite) string {
	switch mode {
	case http.SameSiteLaxMode:
		return "lax"
	case http.SameSiteStrictMode:
		return "strict"
	case http.SameSiteNoneMode:
		return "none"
	default:
		return ""
	}
}

// ParseCookieHeader parses an HTTP Cookie request header ("k1=v1; k2=v2") into
// CookieRecords scoped to .discord.com.
func ParseCookieHeader(raw string) []CookieRecord {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "cookie:") {
		raw = strings.TrimSpace(raw[len("cookie:"):])
	}

	parts := strings.Split(raw, ";")
	out := make([]CookieRecord, 0, len(parts))
	seen := make(map[string]int)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		val := strings.TrimSpace(part[eq+1:])
		if name == "" {
			continue
		}
		rec := CookieRecord{
			Name:   name,
			Value:  val,
			Domain: ".discord.com",
			Path:   "/",
			Secure: true,
		}
		if idx, ok := seen[name]; ok {
			out[idx] = rec
		} else {
			seen[name] = len(out)
			out = append(out, rec)
		}
	}
	return out
}

type browserCookieInput struct {
	Name           string          `json:"name"`
	Value          string          `json:"value"`
	Domain         string          `json:"domain"`
	Path           string          `json:"path"`
	Secure         bool            `json:"secure"`
	HttpOnly       bool            `json:"httpOnly"`
	HttpOnlySnake  bool            `json:"http_only"`
	SameSite       string          `json:"sameSite"`
	SameSiteSnake  string          `json:"same_site"`
	ExpirationDate json.RawMessage `json:"expirationDate"`
	Expires        json.RawMessage `json:"expires"`
}

// ImportSessionFile parses either a native SessionBundle JSON or a flexible
// Chrome/browser export JSON file containing token, cookies/cookie_header,
// user_agent, x_super_properties, locale, and timezone.
func ImportSessionFile(path string) (*SessionBundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read import file: %w", err)
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(raw), "\xef\xbb\xbf"))
	if strings.HasPrefix(trimmed, "[") {
		return nil, fmt.Errorf("import file is a bare cookie array with no \"token\" field; wrap it in {\"token\":\"...\",\"cookies\":[...]}")
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawMap); err != nil {
		return nil, fmt.Errorf("parse import json: %w", err)
	}

	token := CleanToken(firstNonEmpty(
		rawString(rawMap, "token"),
		rawString(rawMap, "authorization"),
	))
	if token == "" {
		return nil, fmt.Errorf("import file missing non-empty \"token\" field")
	}

	cookies := parseImportCookies(rawMap)
	ua := strings.TrimSpace(firstNonEmpty(
		rawString(rawMap, "user_agent"),
		rawString(rawMap, "userAgent"),
		rawString(rawMap, "user-agent"),
	))
	superProps := strings.TrimSpace(firstNonEmpty(
		rawString(rawMap, "super_properties_raw"),
		rawString(rawMap, "x_super_properties"),
		rawString(rawMap, "x-super-properties"),
		rawString(rawMap, "super_properties"),
		rawString(rawMap, "superProperties"),
	))
	locale := strings.TrimSpace(firstNonEmpty(
		rawString(rawMap, "locale"),
		rawString(rawMap, "x-discord-locale"),
		rawString(rawMap, "xDiscordLocale"),
	))
	timezone := strings.TrimSpace(firstNonEmpty(
		rawString(rawMap, "timezone"),
		rawString(rawMap, "x-discord-timezone"),
		rawString(rawMap, "xDiscordTimezone"),
	))
	buildNumber := rawInt(rawMap, "build_number", "buildNumber")

	var fp *api.Fingerprint
	if fpRaw, ok := rawMap["fingerprint"]; ok && len(fpRaw) > 0 && string(fpRaw) != "null" {
		var parsedFP api.Fingerprint
		if json.Unmarshal(fpRaw, &parsedFP) == nil {
			fp = &parsedFP
		}
	}

	if superProps != "" {
		if decoded, err := decodeSuperPropertiesMeta(superProps); err == nil {
			if buildNumber <= 0 && decoded.ClientBuildNumber > 0 {
				buildNumber = decoded.ClientBuildNumber
			}
			if locale == "" {
				locale = firstNonEmpty(decoded.ClientLocale, decoded.SystemLocale)
			}
			if ua == "" {
				ua = strings.TrimSpace(decoded.BrowserUserAgent)
			}
		}
	}

	source := strings.TrimSpace(rawString(rawMap, "source"))
	if source == "" || source == SourceToken {
		source = SourceBrowserImport
	}

	now := time.Now().UTC()
	return &SessionBundle{
		Version:            CurrentVersion,
		Source:             source,
		Token:              token,
		Cookies:            cookies,
		UserAgent:          ua,
		SuperPropertiesRaw: superProps,
		Fingerprint:        fp,
		BuildNumber:        buildNumber,
		Locale:             locale,
		Timezone:           timezone,
		AccountID:          strings.TrimSpace(firstNonEmpty(rawString(rawMap, "account_id"), rawString(rawMap, "accountId"))),
		Username:           strings.TrimSpace(rawString(rawMap, "username")),
		CreatedAt:          now,
		UpdatedAt:          now,
	}, nil
}

func parseImportCookies(rawMap map[string]json.RawMessage) []CookieRecord {
	var cookies []CookieRecord
	if cookiesRaw, ok := rawMap["cookies"]; ok && len(cookiesRaw) > 0 && string(cookiesRaw) != "null" {
		var list []browserCookieInput
		if json.Unmarshal(cookiesRaw, &list) == nil && len(list) > 0 {
			for _, c := range list {
				name := strings.TrimSpace(c.Name)
				if name == "" {
					continue
				}
				domain := strings.TrimSpace(c.Domain)
				if domain != "" && !isDiscordCookieDomain(domain) {
					continue
				}
				if domain == "" {
					domain = ".discord.com"
				}
				cookiePath := strings.TrimSpace(c.Path)
				if cookiePath == "" {
					cookiePath = "/"
				}
				expires := parseCookieTime(c.Expires)
				if expires == nil {
					expires = parseCookieTime(c.ExpirationDate)
				}
				cookies = append(cookies, CookieRecord{
					Name:     name,
					Value:    c.Value,
					Domain:   domain,
					Path:     cookiePath,
					Expires:  expires,
					Secure:   c.Secure || isSensitiveCookieName(name),
					HttpOnly: c.HttpOnly || c.HttpOnlySnake,
					SameSite: normalizeSameSite(firstNonEmpty(c.SameSite, c.SameSiteSnake)),
				})
			}
		} else {
			var headerStr string
			if json.Unmarshal(cookiesRaw, &headerStr) == nil && strings.TrimSpace(headerStr) != "" {
				cookies = ParseCookieHeader(headerStr)
			}
		}
	}
	if len(cookies) == 0 {
		cookies = ParseCookieHeader(firstNonEmpty(
			rawString(rawMap, "cookie_header"),
			rawString(rawMap, "cookieHeader"),
			rawString(rawMap, "cookie"),
		))
	}
	return cookies
}

func parseCookieTime(raw json.RawMessage) *time.Time {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil
	}
	var asFloat float64
	if json.Unmarshal(raw, &asFloat) == nil && asFloat > 0 {
		sec := int64(asFloat)
		nsec := int64((asFloat - float64(sec)) * 1e9)
		t := time.Unix(sec, nsec).UTC()
		return &t
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		asStr = strings.TrimSpace(asStr)
		if asStr == "" {
			return nil
		}
		if t, err := time.Parse(time.RFC3339, asStr); err == nil {
			u := t.UTC()
			return &u
		}
		if secFloat, err := strconv.ParseFloat(asStr, 64); err == nil && secFloat > 0 {
			sec := int64(secFloat)
			nsec := int64((secFloat - float64(sec)) * 1e9)
			t := time.Unix(sec, nsec).UTC()
			return &t
		}
	}
	return nil
}

func rawString(m map[string]json.RawMessage, key string) string {
	raw, ok := m[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func rawInt(m map[string]json.RawMessage, keys ...string) int {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var n int
		if json.Unmarshal(raw, &n) == nil && n > 0 {
			return n
		}
		var f float64
		if json.Unmarshal(raw, &f) == nil && f > 0 {
			return int(f)
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
}

type superPropsMeta struct {
	SystemLocale      string `json:"system_locale"`
	ClientLocale      string `json:"client_locale"`
	BrowserUserAgent  string `json:"browser_user_agent"`
	ClientBuildNumber int    `json:"client_build_number"`
}

func decodeSuperPropertiesMeta(encoded string) (superPropsMeta, error) {
	var meta superPropsMeta
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil {
			return meta, err
		}
	}
	err = json.Unmarshal(raw, &meta)
	return meta, err
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
