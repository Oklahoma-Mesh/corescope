package main

// Short links (optional, off by default): POST /api/shortlinks asks a
// self-hosted Kutt instance for a short URL to one of this site's own views.
//
// The client sends only a hash route ("#/nodes/<pubkey>"); the target is
// always shortLinks.baseUrl + "/" + route. A caller can therefore never make
// the configured Kutt account shorten a foreign URL: everything it controls
// sits in the fragment of this site's own address. validateShortLinkRoute
// additionally limits the route to pages meant to be shared.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// ShortLinksConfig is the "shortLinks" block of config.json.
type ShortLinksConfig struct {
	Enabled  bool   `json:"enabled"`
	APIURL   string `json:"apiUrl,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	BaseURL  string `json:"baseUrl,omitempty"`
	ExpireIn string `json:"expireIn,omitempty"`
}

// shortLinkSettings is the resolved form; the zero value means off.
type shortLinkSettings struct {
	enabled  bool
	apiURL   string // Kutt origin, no trailing slash
	apiKey   string
	baseURL  string // this site's public origin, no trailing slash
	expireIn string
}

const (
	shortLinksAPIKeyEnv  = "CORESCOPE_SHORTLINKS_API_KEY"
	shortLinksBaseURLEnv = "CORESCOPE_SHORTLINKS_BASE_URL"

	defaultShortLinkExpireIn = "30 days"

	shortLinkMaxRouteLen  = 1024
	shortLinkBodyLimit    = 4 << 10
	shortLinkKuttTimeout  = 5 * time.Second
	shortLinkKuttMaxBytes = 64 << 10

	shortLinkPerIPPerMinute = 10
	shortLinkGlobalPerHour  = 300
	// One bucket per client address; far below the limiter's default cap.
	shortLinkMaxIPBuckets = 10000
)

// shortLinkPages are the first path segments of the hash routes that may be
// shortened: the public views registered in public/app.js. The account, admin
// and login pages are deliberately absent. public/short-link.js mirrors this
// list to decide where to show its controls; this one decides.
var shortLinkPages = map[string]bool{
	"home":        true,
	"packets":     true,
	"packet":      true,
	"map":         true,
	"live":        true,
	"channels":    true,
	"nodes":       true,
	"tools":       true,
	"traces":      true,
	"observers":   true,
	"analytics":   true,
	"roles":       true,
	"compare":     true,
	"scope-audit": true,
	"rx-coverage": true,
	"perf":        true,
	"audio-lab":   true,
}

// shortLinkExpireRe is the duration syntax Kutt accepts for expire_in (the
// "ms" package), with the unit required.
var shortLinkExpireRe = regexp.MustCompile(`(?i)^[0-9]*\.?[0-9]+ *(milliseconds?|msecs?|ms|seconds?|secs?|s|minutes?|mins?|m|hours?|hrs?|h|days?|d|weeks?|w|years?|yrs?|y)$`)

// resolveShortLinkURL validates an absolute http(s) URL without credentials,
// query or fragment and returns it without a trailing slash.
func resolveShortLinkURL(raw, what string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s must be an absolute http(s) URL", what)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s must not contain credentials, a query or a fragment", what)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// resolveShortLinks validates the block only when it is enabled and fills the
// defaults. fallbackBaseURL is userManagement.publicBaseUrl. The API key and
// the base URL may come from the environment, which wins.
func resolveShortLinks(c *ShortLinksConfig, fallbackBaseURL string, getenv func(string) string) (shortLinkSettings, error) {
	if c == nil || !c.Enabled {
		return shortLinkSettings{}, nil
	}
	set := shortLinkSettings{enabled: true}
	var err error
	if strings.TrimSpace(c.APIURL) == "" {
		return shortLinkSettings{}, errors.New("shortLinks.apiUrl is required, e.g. http://kutt.kutt:3000")
	}
	if set.apiURL, err = resolveShortLinkURL(c.APIURL, "shortLinks.apiUrl"); err != nil {
		return shortLinkSettings{}, err
	}
	if set.apiKey = envOrValue(getenv, shortLinksAPIKeyEnv, c.APIKey); set.apiKey == "" {
		return shortLinkSettings{}, errors.New("shortLinks.apiKey is required (or " + shortLinksAPIKeyEnv + ")")
	}
	base := envOrValue(getenv, shortLinksBaseURLEnv, c.BaseURL)
	if base == "" {
		base = strings.TrimSpace(fallbackBaseURL)
	}
	if base == "" {
		return shortLinkSettings{}, errors.New("shortLinks.baseUrl is required (or " + shortLinksBaseURLEnv + ", or userManagement.publicBaseUrl): the public address of this site, e.g. https://corescope.example.org")
	}
	if set.baseURL, err = resolveShortLinkURL(base, "shortLinks.baseUrl"); err != nil {
		return shortLinkSettings{}, err
	}
	set.expireIn = strings.TrimSpace(c.ExpireIn)
	if set.expireIn == "" {
		set.expireIn = defaultShortLinkExpireIn
	}
	if !shortLinkExpireRe.MatchString(set.expireIn) {
		return shortLinkSettings{}, fmt.Errorf("shortLinks.expireIn %q is not a duration such as \"30 days\" or \"8h\"", set.expireIn)
	}
	return set, nil
}

// validateShortLinkRoute reports why route may not be shortened, or nil.
func validateShortLinkRoute(route string) error {
	if len(route) > shortLinkMaxRouteLen {
		return errors.New("route is too long")
	}
	if !strings.HasPrefix(route, "#/") {
		return errors.New("route must start with #/")
	}
	if !utf8.ValidString(route) {
		return errors.New("route is not valid UTF-8")
	}
	for _, c := range route {
		if unicode.IsSpace(c) || unicode.IsControl(c) || c == '\\' {
			return errors.New("route contains a character that is not allowed")
		}
	}
	path, _, _ := strings.Cut(route[2:], "?")
	segments := strings.Split(path, "/")
	if !shortLinkPages[segments[0]] {
		return errors.New("this page cannot be shortened")
	}
	for _, seg := range segments {
		// "." and ".." mean nothing in a fragment, but a link that looks like
		// it climbs out of the page has no business being shortened.
		dec, err := url.PathUnescape(seg)
		if err != nil || dec == "." || dec == ".." {
			return errors.New("route contains a path segment that is not allowed")
		}
	}
	return nil
}

// shortLinkService is the running feature. Nil on *Server when it is off.
type shortLinkService struct {
	set    shortLinkSettings
	client *http.Client
	perIP  *rateLimiter
	global *rateLimiter
	ipr    *wsLimiter // only its clientIP rule is used

	warnIndistinct sync.Once
}

func newShortLinkService(set shortLinkSettings, trustedProxies []string) *shortLinkService {
	perIP := newRateLimiter(shortLinkPerIPPerMinute, time.Minute)
	perIP.maxBuckets = shortLinkMaxIPBuckets
	return &shortLinkService{
		set: set,
		// No redirects: the API key header must not travel to another host.
		client: &http.Client{
			Timeout: shortLinkKuttTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		perIP:  perIP,
		global: newRateLimiter(shortLinkGlobalPerHour, time.Hour),
		ipr:    &wsLimiter{trustedProxies: parseCIDRList(trustedProxies, "trustedProxies")},
	}
}

// initShortLinks turns the feature on when shortLinks.enabled. A bad block
// fails startup instead of leaving a Share button that cannot work.
func (s *Server) initShortLinks() error {
	fallback := ""
	if s.cfg.UserManagement != nil {
		fallback = s.cfg.UserManagement.PublicBaseURL
	}
	set, err := resolveShortLinks(s.cfg.ShortLinks, fallback, os.Getenv)
	if err != nil || !set.enabled {
		return err
	}
	// Client addresses are told apart by the same rule as everywhere else:
	// X-Forwarded-For counts only from a proxy the operator listed.
	proxies := append([]string{}, s.cfg.WSTrustedProxies()...)
	if s.cfg.UserManagement != nil {
		proxies = append(proxies, s.cfg.UserManagement.TrustedProxies...)
	}
	s.shortLinks = newShortLinkService(set, proxies)
	log.Printf("[shortlinks] enabled: %s links to %s, expiring after %s", set.apiURL, set.baseURL, set.expireIn)
	return nil
}

// ClientShortLinks is the shortLinks entry of /api/config/client.
type ClientShortLinks struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) clientShortLinks() *ClientShortLinks {
	if s.shortLinks == nil {
		return nil
	}
	return &ClientShortLinks{Enabled: true}
}

type shortLinkRequest struct {
	Route string `json:"route"`
}

// ShortLinkResponse is the answer of POST /api/shortlinks.
type ShortLinkResponse struct {
	URL string `json:"url"`
	// ExpiresAt is Kutt's expire_in timestamp; null for a link that does
	// not expire.
	ExpiresAt *string `json:"expiresAt"`
}

// allow applies the per-client limit (when clients can be told apart) and
// then the instance-wide one, so a refused client does not use up the
// shared budget. It writes 429 + Retry-After and returns false when either
// is exhausted.
func (sl *shortLinkService) allow(w http.ResponseWriter, r *http.Request) bool {
	if ip, distinct := sl.ipr.clientIP(r); distinct && ip != nil {
		if ok, wait := sl.perIP.take("ip:" + ip.String()); !ok {
			writeTooManyRequests(w, wait)
			return false
		}
	} else {
		sl.warnIndistinct.Do(func() {
			log.Printf("[shortlinks] the per-client rate limit is off: requests arrive from a proxy that is in neither webSocket.trustedProxies nor userManagement.trustedProxies; only the limit of %d links per hour applies", shortLinkGlobalPerHour)
		})
	}
	if ok, wait := sl.global.take("all"); !ok {
		writeTooManyRequests(w, wait)
		return false
	}
	return true
}

func (sl *shortLinkService) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req shortLinkRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, shortLinkBodyLimit)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := validateShortLinkRoute(req.Route); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Limits count only requests that would reach Kutt, so malformed ones
	// cannot use up the shared budget.
	if !sl.allow(w, r) {
		return
	}
	link, expiresAt, err := sl.shorten(r.Context(), sl.set.baseURL+"/"+req.Route)
	if err != nil {
		log.Printf("[shortlinks] %v", err)
		writeError(w, http.StatusBadGateway, "the link shortener is unavailable, try again later")
		return
	}
	writeJSON(w, ShortLinkResponse{URL: link, ExpiresAt: expiresAt})
}

type kuttLinkRequest struct {
	Target   string `json:"target"`
	Reuse    bool   `json:"reuse"`
	ExpireIn string `json:"expire_in"`
}

type kuttLinkResponse struct {
	Link     string          `json:"link"`
	ExpireIn json.RawMessage `json:"expire_in"`
}

// shorten asks Kutt for a link to target. With reuse Kutt returns the
// account's existing link for the same target (200, original expiry kept)
// instead of creating another (201). The error never contains the API key.
func (sl *shortLinkService) shorten(ctx context.Context, target string) (string, *string, error) {
	body, err := json.Marshal(kuttLinkRequest{Target: target, Reuse: true, ExpireIn: sl.set.expireIn})
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, shortLinkKuttTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sl.set.apiURL+"/api/v2/links", bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", sl.set.apiKey)
	resp, err := sl.client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("kutt request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, shortLinkKuttMaxBytes))
	if err != nil {
		return "", nil, fmt.Errorf("reading the kutt response: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", nil, fmt.Errorf("kutt answered HTTP %d: %s", resp.StatusCode, logSnippet(data))
	}
	var out kuttLinkResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return "", nil, fmt.Errorf("kutt answered HTTP %d with a body that is not JSON: %s", resp.StatusCode, logSnippet(data))
	}
	u, err := url.Parse(out.Link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(out.Link) > 2048 {
		return "", nil, fmt.Errorf("kutt answered HTTP %d without a usable link: %s", resp.StatusCode, logSnippet(data))
	}
	var expiresAt *string
	var ts string
	if json.Unmarshal(out.ExpireIn, &ts) == nil && ts != "" {
		expiresAt = &ts
	}
	return out.Link, expiresAt, nil
}

// logSnippet is the start of an upstream body, safe for one log line.
func logSnippet(b []byte) string {
	const max = 200
	if len(b) > max {
		b = b[:max]
	}
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || c == utf8.RuneError {
			return ' '
		}
		return c
	}, string(b))
}
