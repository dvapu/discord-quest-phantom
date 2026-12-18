package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client handles authenticated requests to Discord REST API endpoints.
type Client struct {
	httpClient            *http.Client
	transport             *RegionTransport
	apiBase               string
	token                 string
	timezone              string
	buildNumber           int
	locale                string
	fp                    Fingerprint
	browserUAOverride     string
	rawSuperPropsOverride string
	stateMu               sync.RWMutex
	fpMu                  sync.RWMutex
	propsMu               sync.Mutex
	propsCache            map[string]string
}

// BuildSuperPropertiesWithLocale produces a base64-encoded client fingerprint
// JSON string for a specific locale using the default device fingerprint.
func BuildSuperPropertiesWithLocale(buildNumber int, locale string) string {
	return DefaultFingerprint().SuperProperties(buildNumber, locale)
}

// BuildSuperProperties produces a base64-encoded client fingerprint JSON string.
func BuildSuperProperties(buildNumber int) string {
	return BuildSuperPropertiesWithLocale(buildNumber, "en-US")
}

// FetchLatestBuildNumber scrapes Discord CDN to discover the current client_build_number.
func FetchLatestBuildNumber() int {
	client := &http.Client{Timeout: 15 * time.Second}
	return fetchLatestBuildNumberFromURLs(
		client,
		"https://discord.com/assets/version.stable.json",
		"https://discord.com/app",
		"https://discord.com/assets/",
	)
}

var (
	reAssetPattern = regexp.MustCompile(`/assets/([a-zA-Z0-9._-]+\.js)`)
	reBuildPatterns = []*regexp.Regexp{
		regexp.MustCompile(`buildNumber["'\s:]+["'\s]*(\d{5,7})`),
		regexp.MustCompile(`"(?:client_build_number|build_number)"\s*:\s*(\d{5,7})`),
		regexp.MustCompile(`build_number["'\s:]+["'\s]*(\d{5,7})`),
	}
)

func fetchLatestBuildNumberFromURLs(client *http.Client, versionURL, appURL, assetBaseURL string) int {
	const fallback = 697750
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"

	// 1. Fast path: check version.stable.json if available.
	if versionURL != "" {
		if req, err := http.NewRequest("GET", versionURL, nil); err == nil {
			req.Header.Set("User-Agent", ua)
			if resp, err := client.Do(req); err == nil {
				body, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
				resp.Body.Close()
				if readErr == nil && resp.StatusCode == http.StatusOK {
					var parsed map[string]interface{}
					if json.Unmarshal(body, &parsed) == nil {
						for _, key := range []string{"client_build_number", "build_number", "buildNumber"} {
							if v, ok := parsed[key]; ok {
								switch num := v.(type) {
								case float64:
									if int(num) >= 100000 {
										return int(num)
									}
								case string:
									if bn, err := strconv.Atoi(strings.TrimSpace(num)); err == nil && bn >= 100000 {
										return bn
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// 2. Fallback: scrape /app HTML and inspect recent JS asset chunks.
	req, err := http.NewRequest("GET", appURL, nil)
	if err != nil {
		return fallback
	}
	req.Header.Set("User-Agent", ua)

	resp, err := client.Do(req)
	if err != nil {
		return fallback
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return fallback
	}
	bodyStr := string(bodyBytes)

	matches := reAssetPattern.FindAllStringSubmatch(bodyStr, -1)
	if len(matches) == 0 {
		return fallback
	}

	startIdx := len(matches) - 8
	if startIdx < 0 {
		startIdx = 0
	}

	for i := len(matches) - 1; i >= startIdx; i-- {
		assetFile := matches[i][1]
		assetReq, err := http.NewRequest("GET", strings.TrimRight(assetBaseURL, "/")+"/"+assetFile, nil)
		if err != nil {
			continue
		}
		assetReq.Header.Set("User-Agent", ua)

		assetResp, err := client.Do(assetReq)
		if err != nil {
			continue
		}
		assetBody, err := io.ReadAll(io.LimitReader(assetResp.Body, 8*1024*1024))
		assetResp.Body.Close()
		if err != nil || assetResp.StatusCode != http.StatusOK {
			continue
		}

		for _, reBuild := range reBuildPatterns {
			if buildMatch := reBuild.FindSubmatch(assetBody); len(buildMatch) > 1 {
				if bn, err := strconv.Atoi(string(buildMatch[1])); err == nil && bn >= 100000 {
					return bn
				}
			}
		}
	}

	return fallback
}

// NewClient initializes a new Discord API client with realistic headers,
// a persistent cookie jar, and the specified build number.
func NewClient(token string, buildNumber int) *Client {
	if buildNumber <= 0 {
		buildNumber = 697750
	}
	regionTransport := NewRegionTransport()
	jar, _ := cookiejar.New(nil)
	fp := DefaultFingerprint()
	return &Client{
		httpClient:  &http.Client{Timeout: 20 * time.Second, Transport: regionTransport, Jar: jar},
		transport:   regionTransport,
		apiBase:     "https://discord.com/api/v9",
		token:       token,
		timezone:    "America/New_York",
		locale:      "en-US",
		fp:          fp,
		buildNumber: buildNumber,
		propsCache:  make(map[string]string),
	}
}

// SetToken replaces the authorization token used by subsequent requests.
func (c *Client) SetToken(token string) {
	c.stateMu.Lock()
	c.token = token
	c.stateMu.Unlock()
}

// SetBuildNumber updates client_build_number and clears cached super-properties.
func (c *Client) SetBuildNumber(buildNumber int) {
	if buildNumber <= 0 {
		return
	}
	c.stateMu.Lock()
	c.buildNumber = buildNumber
	c.stateMu.Unlock()

	c.propsMu.Lock()
	c.propsCache = make(map[string]string)
	c.propsMu.Unlock()
}

// SetBrowserOverride installs an exact User-Agent and base64 X-Super-Properties
// captured from a browser session (Method 2), bypassing synthetic desktop headers.
func (c *Client) SetBrowserOverride(userAgent, rawSuperProperties string) {
	c.fpMu.Lock()
	c.browserUAOverride = strings.TrimSpace(userAgent)
	c.rawSuperPropsOverride = strings.TrimSpace(rawSuperProperties)
	c.fpMu.Unlock()
}

// HasBrowserOverride reports whether browser-imported User-Agent or
// X-Super-Properties overrides are currently active.
func (c *Client) HasBrowserOverride() bool {
	c.fpMu.RLock()
	defer c.fpMu.RUnlock()
	return c.browserUAOverride != "" || c.rawSuperPropsOverride != ""
}

func (c *Client) cookieRootURL() *url.URL {
	c.stateMu.RLock()
	base := c.apiBase
	c.stateMu.RUnlock()
	if parsed, err := url.Parse(base); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		return &url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: "/"}
	}
	return &url.URL{Scheme: "https", Host: "discord.com", Path: "/"}
}

// SetCookies installs cookies into the client's CookieJar for Discord endpoints.
func (c *Client) SetCookies(cookies []*http.Cookie) {
	if c.httpClient == nil || c.httpClient.Jar == nil || len(cookies) == 0 {
		return
	}
	u := c.cookieRootURL()
	normalized := make([]*http.Cookie, 0, len(cookies))
	isDiscordHost := strings.EqualFold(u.Hostname(), "discord.com") || strings.HasSuffix(strings.ToLower(u.Hostname()), ".discord.com")
	for _, ck := range cookies {
		if ck == nil || ck.Name == "" {
			continue
		}
		cloned := *ck
		if !isDiscordHost {
			// Allow httptest.Server unit tests on 127.0.0.1 over HTTP to receive cookies.
			cloned.Domain = ""
			cloned.Secure = false
		} else if strings.HasPrefix(cloned.Name, "__Secure-") || strings.HasPrefix(cloned.Name, "__Host-") || cloned.Name == "__dcfduid" || cloned.Name == "__sdcfduid" {
			cloned.Secure = true
		}
		normalized = append(normalized, &cloned)
	}
	if len(normalized) > 0 {
		c.httpClient.Jar.SetCookies(u, normalized)
	}
}

// ExportCookies returns the cookies currently held in the client's CookieJar.
func (c *Client) ExportCookies() []*http.Cookie {
	if c.httpClient == nil || c.httpClient.Jar == nil {
		return nil
	}
	return c.httpClient.Jar.Cookies(c.cookieRootURL())
}

// WarmupCookies requests Discord's web app entrypoint without Authorization so
// the CookieJar captures initial tracking/session cookies (__dcfduid, __sdcfduid).
func (c *Client) WarmupCookies(ctx context.Context) error {
	root := c.cookieRootURL()
	target := strings.TrimRight(root.String(), "/") + "/app"
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return fmt.Errorf("create warmup request: %w", err)
	}

	locale, timezone := c.requestSettings(ctx)
	c.fpMu.RLock()
	fp := c.fp
	uaOverride := c.browserUAOverride
	rawPropsOverride := c.rawSuperPropsOverride
	c.fpMu.RUnlock()

	ua := fp.UserAgent()
	if uaOverride != "" {
		ua = uaOverride
	}
	superProps := c.superPropsFor(locale)
	if rawPropsOverride != "" {
		superProps = rawPropsOverride
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", acceptLanguageFor(locale))
	req.Header.Set("X-Super-Properties", superProps)
	req.Header.Set("X-Discord-Locale", locale)
	req.Header.Set("X-Discord-Timezone", timezone)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("warmup request failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512*1024))
	resp.Body.Close()

	if resp.StatusCode >= 500 {
		return fmt.Errorf("warmup returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ExchangeRemoteAuthTicket exchanges a Discord Remote Auth v2 login ticket for
// an RSA-OAEP encrypted Discord user token over the client's shared CookieJar.
func (c *Client) ExchangeRemoteAuthTicket(ctx context.Context, ticket string) (string, error) {
	if strings.TrimSpace(ticket) == "" {
		return "", fmt.Errorf("empty remote auth ticket")
	}
	bodyBytes, err := json.Marshal(struct {
		Ticket string `json:"ticket"`
	}{Ticket: ticket})
	if err != nil {
		return "", fmt.Errorf("encode remote auth login payload: %w", err)
	}

	c.stateMu.RLock()
	apiBase := c.apiBase
	c.stateMu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, "POST", apiBase+"/users/@me/remote-auth/login", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("create remote auth login request: %w", err)
	}

	locale, timezone := c.requestSettings(ctx)
	c.fpMu.RLock()
	fp := c.fp
	uaOverride := c.browserUAOverride
	rawPropsOverride := c.rawSuperPropsOverride
	c.fpMu.RUnlock()

	ua := fp.UserAgent()
	if uaOverride != "" {
		ua = uaOverride
	}
	superProps := c.superPropsFor(locale)
	if rawPropsOverride != "" {
		superProps = rawPropsOverride
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Super-Properties", superProps)
	req.Header.Set("X-Discord-Locale", locale)
	req.Header.Set("X-Discord-Timezone", timezone)
	req.Header.Set("Accept-Language", acceptLanguageFor(locale))
	req.Header.Set("Origin", "https://discord.com")
	req.Header.Set("Referer", "https://discord.com/login")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("remote auth ticket exchange failed: %w", err)
	}
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return "", fmt.Errorf("read remote auth login response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("remote auth login returned HTTP %d: %s", resp.StatusCode, truncateBody(respBytes))
	}

	var parsed struct {
		EncryptedToken string `json:"encrypted_token"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", fmt.Errorf("parse remote auth login json: %w", err)
	}
	if strings.TrimSpace(parsed.EncryptedToken) == "" {
		return "", fmt.Errorf("remote auth login response missing encrypted_token")
	}
	return parsed.EncryptedToken, nil
}

// SetFingerprint replaces the device identity used by every authenticated
// request. The user agent, X-Super-Properties and all derived fields are
// re-derived together so they can never disagree.
func (c *Client) SetFingerprint(fp Fingerprint) {
	fp = fp.Normalize()
	c.fpMu.Lock()
	c.fp = fp
	c.fpMu.Unlock()

	c.propsMu.Lock()
	c.propsCache = make(map[string]string)
	c.propsMu.Unlock()
}

// Fingerprint returns the device identity currently in use.
func (c *Client) Fingerprint() Fingerprint {
	c.fpMu.RLock()
	defer c.fpMu.RUnlock()
	return c.fp
}

// SetRegionProxy registers a regional proxy for a sweep target code. Every
// request made with api.WithRegionInfo for that code is tunneled through it.
func (c *Client) SetRegionProxy(code, proxyURL string) error {
	if c.transport == nil {
		return fmt.Errorf("client transport is unavailable")
	}
	return c.transport.SetProxy(code, proxyURL)
}

// RemoveRegionProxy unregisters a regional proxy.
func (c *Client) RemoveRegionProxy(code string) {
	if c.transport != nil {
		c.transport.RemoveProxy(code)
	}
}

// HasRegionProxy reports whether a proxy is registered for a region code.
func (c *Client) HasRegionProxy(code string) bool {
	if c.transport == nil {
		return false
	}
	return c.transport.HasProxy(code)
}

// CloseIdleConnections releases pooled connections held by every route.
func (c *Client) CloseIdleConnections() {
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// SetLocale changes the default locale/timezone used when a request has no
// explicit region or locale override.
func (c *Client) SetLocale(locale, timezone string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if locale != "" {
		c.locale = locale
	}
	if timezone != "" {
		c.timezone = timezone
	}
}

// SetAPIBaseForTesting overrides apiBase for unit tests using httptest.Server.
func (c *Client) SetAPIBaseForTesting(url string) {
	c.stateMu.Lock()
	c.apiBase = url
	c.stateMu.Unlock()
}

// requestSettings resolves the effective locale/timezone for one request.
func (c *Client) requestSettings(ctx context.Context) (string, string) {
	c.stateMu.RLock()
	locale := c.locale
	timezone := c.timezone
	c.stateMu.RUnlock()
	if override, ok := localeOverrideFromContext(ctx); ok {
		if override.Locale != "" {
			locale = override.Locale
		}
		if override.Timezone != "" {
			timezone = override.Timezone
		}
	}
	if info, ok := RegionInfoFromContext(ctx); ok {
		if info.Locale != "" {
			locale = info.Locale
		}
		if info.Timezone != "" {
			timezone = info.Timezone
		}
	}
	if locale == "" {
		locale = "en-US"
	}
	if timezone == "" {
		timezone = "America/New_York"
	}
	return locale, timezone
}

// superPropsFor caches the base64 client fingerprint per locale.
func (c *Client) superPropsFor(locale string) string {
	c.stateMu.RLock()
	bn := c.buildNumber
	c.stateMu.RUnlock()

	c.propsMu.Lock()
	defer c.propsMu.Unlock()
	if c.propsCache == nil {
		c.propsCache = make(map[string]string)
	}
	if cached, ok := c.propsCache[locale]; ok {
		return cached
	}
	c.fpMu.RLock()
	fp := c.fp
	c.fpMu.RUnlock()
	props := fp.SuperProperties(bn, locale)
	c.propsCache[locale] = props
	return props
}

func (c *Client) setHeaders(req *http.Request) {
	locale, timezone := c.requestSettings(req.Context())
	c.stateMu.RLock()
	token := c.token
	c.stateMu.RUnlock()

	c.fpMu.RLock()
	fp := c.fp
	uaOverride := c.browserUAOverride
	rawPropsOverride := c.rawSuperPropsOverride
	c.fpMu.RUnlock()

	ua := fp.UserAgent()
	if uaOverride != "" {
		ua = uaOverride
	}
	superProps := c.superPropsFor(locale)
	if rawPropsOverride != "" {
		superProps = rawPropsOverride
	}

	req.Header.Set("Authorization", token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Super-Properties", superProps)
	req.Header.Set("X-Discord-Locale", locale)
	req.Header.Set("X-Discord-Timezone", timezone)
	req.Header.Set("Accept-Language", acceptLanguageFor(locale))
	req.Header.Set("Origin", "https://discord.com")
	req.Header.Set("Referer", "https://discord.com/channels/@me")
}

// acceptLanguageFor mirrors Chromium's language negotiation: the exact locale
// first, then the base language, then English. A bare "ja" with no fallback is
// not something the desktop client ever sends.
func acceptLanguageFor(locale string) string {
	if locale == "" {
		return "en-US,en;q=0.9"
	}
	base := locale
	if idx := strings.IndexAny(locale, "-_"); idx > 0 {
		base = locale[:idx]
	} else {
		// Chromium expands a language-only locale to a regional default.
		if locale != "en" {
			return locale + ",en-US;q=0.9,en;q=0.8"
		}
		return "en-US,en;q=0.9"
	}
	if base == "en" {
		return locale + ",en;q=0.9"
	}
	return locale + "," + base + ";q=0.9,en;q=0.8"
}

// parseRetryAfter parses the retry duration from a 429 response.
func parseRetryAfter(resp *http.Response, bodyBytes []byte) time.Duration {
	var rl RateLimitResponse
	if err := json.Unmarshal(bodyBytes, &rl); err == nil && rl.RetryAfter > 0 {
		return time.Duration(rl.RetryAfter*1000) * time.Millisecond
	}

	if headerVal := resp.Header.Get("Retry-After"); headerVal != "" {
		if sec, err := strconv.ParseFloat(headerVal, 64); err == nil && sec > 0 {
			return time.Duration(sec*1000) * time.Millisecond
		}
	}

	return 5 * time.Second
}

// terminalQuestStatuses are Discord statuses that can never succeed on retry
// because the quest campaign itself is done (ended, claimed, or removed).
var terminalQuestStatuses = map[int]bool{
	http.StatusNotFound:            true, // 404 - quest no longer exists
	http.StatusGone:                true, // 410 - campaign ended
	http.StatusForbidden:           true, // 403 - no longer eligible / unenrolled
	http.StatusUnprocessableEntity: true, // 422 - quest closed for submissions
}

// classifyQuestFailure converts a non-retryable quest response into a typed
// error so the runner can drop the quest quietly instead of hammering it.
func classifyQuestFailure(status int, bodyBytes []byte, questID string) error {
	if terminalQuestStatuses[status] {
		return &QuestExpiredError{QuestID: questID, Status: status, Detail: truncateBody(bodyBytes)}
	}
	return nil
}

// truncateBody keeps error messages readable in the console.
func truncateBody(bodyBytes []byte) string {
	const max = 180
	s := strings.TrimSpace(string(bodyBytes))
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// ValidateToken verifies authentication and retrieves current account identity.
func (c *Client) ValidateToken(ctx context.Context) (*UserMe, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.apiBase+"/users/@me", nil)
	if err != nil {
		return nil, fmt.Errorf("create user request failed: %w", err)
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request /users/@me failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading /users/@me response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryDuration := parseRetryAfter(resp, bodyBytes)
		return nil, fmt.Errorf("rate limited (HTTP 429), retry after %v", retryDuration)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("authentication failed: HTTP %d (response: %s)", resp.StatusCode, string(bodyBytes))
	}

	var user UserMe
	if err := json.Unmarshal(bodyBytes, &user); err != nil {
		return nil, fmt.Errorf("failed to parse /users/@me json: %w", err)
	}

	return &user, nil
}

// FetchQuests queries GET /api/v9/quests/@me with retry/backoff handling.
func (c *Client) FetchQuests(ctx context.Context) ([]Quest, error) {
	return c.fetchQuestsRetrying(ctx, 3)
}

// fetchQuestsRetrying fetches the quest payload, retrying transient failures.
func (c *Client) fetchQuestsRetrying(ctx context.Context, maxAttempts int) ([]Quest, error) {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			if !sleepContext(ctx, time.Duration(attempt-1)*800*time.Millisecond) {
				return nil, ctx.Err()
			}
		}
		payload, status, body, retryAfter, err := c.doQuestFetch(ctx)
		if err != nil {
			lastErr = err
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			continue
		}
		if status == http.StatusOK && payload != nil {
			return payload.Quests, nil
		}
		if status == http.StatusTooManyRequests {
			if retryAfter <= 0 {
				retryAfter = 3 * time.Second
			}
			lastErr = fmt.Errorf("rate limited (HTTP 429), retry after %v", retryAfter)
			if !sleepContext(ctx, retryAfter+time.Second) {
				return nil, ctx.Err()
			}
			continue
		}
		return nil, fmt.Errorf("fetching quests failed: HTTP %d: %s", status, truncateBody(body))
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("fetching quests failed")
	}
	return nil, lastErr
}

// FetchQuestsWithLocale queries GET /api/v9/quests/@me with explicit locale
// headers without mutating the shared client state.
func (c *Client) FetchQuestsWithLocale(ctx context.Context, locale, timezone string) ([]Quest, error) {
	return c.fetchQuestsRetrying(withLocaleOverride(ctx, locale, timezone), 3)
}

// FetchQuestsMultiRegion is the legacy multi-locale entry point kept for
// compatibility. New code should call SweepQuests with BuildTargets instead.
func (c *Client) FetchQuestsMultiRegion(ctx context.Context, regions []string) ([]Quest, error) {
	targets := make([]RegionTarget, 0, len(regions)+1)
	if len(regions) == 0 {
		targets = append(targets, DirectTarget())
	}
	for _, raw := range regions {
		token := strings.TrimSpace(raw)
		if token == "" || strings.EqualFold(token, "all") {
			targets = append(targets, DirectTarget())
			continue
		}
		if preset, ok := regionPresets[strings.ToUpper(token)]; ok {
			targets = append(targets, RegionTarget{
				Code:     "L:" + strings.ToUpper(token),
				Locale:   preset.Locale,
				Timezone: preset.Timezone,
				Kind:     TargetLocale,
			})
			continue
		}
		if locale, ok := NormalizeDiscordLocale(token); ok {
			targets = append(targets, RegionTarget{
				Code:     "L:" + locale,
				Locale:   locale,
				Timezone: timezoneForLocale(locale),
				Kind:     TargetLocale,
			})
		}
	}
	if len(targets) == 0 {
		targets = append(targets, DirectTarget())
	}
	opts := DefaultSweepOptions()
	opts.MinInterval = 500 * time.Millisecond
	opts.MaxInterval = 5 * time.Second
	result, err := c.SweepQuests(ctx, targets, opts)
	if err != nil && (result == nil || len(result.Quests) == 0) {
		return c.FetchQuests(ctx)
	}
	if result == nil {
		return c.FetchQuests(ctx)
	}
	return result.Quests, nil
}

// EnrollQuestWithCaptcha sends enrollment payload to POST /api/v9/quests/{qid}/enroll, optionally with captcha solution.
func (c *Client) EnrollQuestWithCaptcha(ctx context.Context, quest Quest, captchaKey, captchaRqtoken string) error {
	payload := EnrollPayload{
		Location:              11,
		IsTargeted:            false,
		TrafficMetadataRaw:    quest.TrafficMetadataRaw,
		TrafficMetadataSealed: quest.TrafficMetadataSealed,
	}
	if captchaKey != "" {
		payload.CaptchaKey = &captchaKey
	}
	if captchaRqtoken != "" {
		payload.CaptchaRqtoken = &captchaRqtoken
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to encode enroll payload: %w", err)
	}

	url := fmt.Sprintf("%s/quests/%s/enroll", c.apiBase, quest.ID)
	maxRetries := 3

	for attempt := 0; attempt < maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payloadBytes))
		if err != nil {
			return fmt.Errorf("failed to create enroll request: %w", err)
		}
		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("enroll request failed: %w", err)
		}

		bodyBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("failed reading enroll response: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryDuration := parseRetryAfter(resp, bodyBytes)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDuration + 1*time.Second):
				continue
			}
		}

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
			return nil
		}

		// Detect Discord Captcha challenge on HTTP 400
		if resp.StatusCode == http.StatusBadRequest {
			var captchaResp DiscordCaptchaResponse
			if err := json.Unmarshal(bodyBytes, &captchaResp); err == nil && (captchaResp.CaptchaSitekey != "" || len(captchaResp.CaptchaKey) > 0) {
				key := ""
				if len(captchaResp.CaptchaKey) > 0 {
					key = captchaResp.CaptchaKey[0]
				}
				return &CaptchaRequiredError{
					QuestID:        quest.ID,
					CaptchaKey:     key,
					CaptchaService: captchaResp.CaptchaService,
					CaptchaSitekey: captchaResp.CaptchaSitekey,
					CaptchaRqdata:  captchaResp.CaptchaRqdata,
					CaptchaRqtoken: captchaResp.CaptchaRqtoken,
				}
			}
		}

		if err := classifyQuestFailure(resp.StatusCode, bodyBytes, quest.ID); err != nil {
			return err
		}

		return fmt.Errorf("enroll failed: HTTP %d: %s", resp.StatusCode, truncateBody(bodyBytes))
	}

	return fmt.Errorf("exceeded max retries enrolling quest %s", quest.ID)
}

// EnrollQuest sends enrollment payload to POST /api/v9/quests/{qid}/enroll.
func (c *Client) EnrollQuest(ctx context.Context, quest Quest) error {
	return c.EnrollQuestWithCaptcha(ctx, quest, "", "")
}

// SendVideoProgress updates video watch timestamp on POST /api/v9/quests/{qid}/video-progress.
func (c *Client) SendVideoProgress(ctx context.Context, questID string, timestamp float64) (*ProgressUpdateResponse, error) {
	payload := VideoProgressPayload{Timestamp: timestamp}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to encode video progress payload: %w", err)
	}

	url := fmt.Sprintf("%s/quests/%s/video-progress", c.apiBase, questID)
	maxRetries := 3

	for attempt := 0; attempt < maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payloadBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to create video progress request: %w", err)
		}
		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("video progress request failed: %w", err)
		}

		bodyBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed reading video progress response: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryDuration := parseRetryAfter(resp, bodyBytes)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDuration + 1*time.Second):
				continue
			}
		}

		if resp.StatusCode == http.StatusOK {
			var update ProgressUpdateResponse
			_ = json.Unmarshal(bodyBytes, &update)
			return &update, nil
		}

		if err := classifyQuestFailure(resp.StatusCode, bodyBytes, questID); err != nil {
			return nil, err
		}

		return nil, fmt.Errorf("video progress failed: HTTP %d: %s", resp.StatusCode, truncateBody(bodyBytes))
	}

	return nil, fmt.Errorf("exceeded max retries for video progress on quest %s", questID)
}

// SendHeartbeat sends a game activity heartbeat to POST /api/v9/quests/{qid}/heartbeat.
func (c *Client) SendHeartbeat(ctx context.Context, questID string, streamKey string, terminal bool) (*ProgressUpdateResponse, error) {
	payload := HeartbeatPayload{
		StreamKey: streamKey,
		Terminal:  terminal,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to encode heartbeat payload: %w", err)
	}

	url := fmt.Sprintf("%s/quests/%s/heartbeat", c.apiBase, questID)
	maxRetries := 3

	for attempt := 0; attempt < maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payloadBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to create heartbeat request: %w", err)
		}
		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("heartbeat request failed: %w", err)
		}

		bodyBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed reading heartbeat response: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryDuration := parseRetryAfter(resp, bodyBytes)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDuration + 1*time.Second):
				continue
			}
		}

		if resp.StatusCode == http.StatusOK {
			var update ProgressUpdateResponse
			_ = json.Unmarshal(bodyBytes, &update)
			return &update, nil
		}

		if err := classifyQuestFailure(resp.StatusCode, bodyBytes, questID); err != nil {
			return nil, err
		}

		return nil, fmt.Errorf("heartbeat failed: HTTP %d: %s", resp.StatusCode, truncateBody(bodyBytes))
	}

	return nil, fmt.Errorf("exceeded max retries for heartbeat on quest %s", questID)
}

// HypeSquadPayload models the JSON payload sent to POST /api/v9/hypesquad/online.
type HypeSquadPayload struct {
	HouseID int `json:"house_id"`
}

// JoinHypeSquad joins or switches the authenticated user's HypeSquad house (1: Bravery, 2: Brilliance, 3: Balance).
func (c *Client) JoinHypeSquad(ctx context.Context, houseID int) error {
	if houseID < 1 || houseID > 3 {
		return fmt.Errorf("invalid house ID %d: must be 1 (Bravery), 2 (Brilliance), or 3 (Balance)", houseID)
	}

	payload := HypeSquadPayload{HouseID: houseID}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to encode hypesquad payload: %w", err)
	}

	url := c.apiBase + "/hypesquad/online"
	maxRetries := 3

	for attempt := 0; attempt < maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payloadBytes))
		if err != nil {
			return fmt.Errorf("failed to create hypesquad request: %w", err)
		}
		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("hypesquad request failed: %w", err)
		}

		bodyBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("failed reading hypesquad response: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryDuration := parseRetryAfter(resp, bodyBytes)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDuration + 1*time.Second):
				continue
			}
		}

		if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
			return nil
		}

		return fmt.Errorf("hypesquad join failed: HTTP %d: %s", resp.StatusCode, truncateBody(bodyBytes))
	}

	return fmt.Errorf("exceeded max retries joining hypesquad house %d", houseID)
}

// LeaveHypeSquad removes the authenticated user from their HypeSquad house.
func (c *Client) LeaveHypeSquad(ctx context.Context) error {
	url := c.apiBase + "/hypesquad/online"
	maxRetries := 3

	for attempt := 0; attempt < maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "DELETE", url, nil)
		if err != nil {
			return fmt.Errorf("failed to create hypesquad leave request: %w", err)
		}
		c.setHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("hypesquad leave request failed: %w", err)
		}

		bodyBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("failed reading hypesquad leave response: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryDuration := parseRetryAfter(resp, bodyBytes)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDuration + 1*time.Second):
				continue
			}
		}

		if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
			return nil
		}

		return fmt.Errorf("hypesquad leave failed: HTTP %d: %s", resp.StatusCode, truncateBody(bodyBytes))
	}

	return fmt.Errorf("exceeded max retries leaving hypesquad")
}
