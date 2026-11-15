package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

const testShortLinkKey = "kutt-test-key-0123456789"

// fakeKutt records what the service sent and answers with a fixed status
// and body.
type fakeKutt struct {
	mu     sync.Mutex
	calls  int
	method string
	path   string
	header http.Header
	body   kuttLinkRequest
	raw    string

	status int
	answer string
	srv    *httptest.Server
}

func newFakeKutt(t *testing.T, status int, answer string) *fakeKutt {
	t.Helper()
	k := &fakeKutt{status: status, answer: answer}
	k.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		k.mu.Lock()
		k.calls++
		k.method, k.path, k.header, k.raw = r.Method, r.URL.Path, r.Header.Clone(), string(data)
		k.body = kuttLinkRequest{}
		_ = json.Unmarshal(data, &k.body)
		status, answer := k.status, k.answer
		k.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(k.srv.Close)
	return k
}

func (k *fakeKutt) callCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls
}

func testShortLinkService(apiURL string, trustedProxies ...string) *shortLinkService {
	return newShortLinkService(shortLinkSettings{
		enabled:  true,
		apiURL:   apiURL,
		apiKey:   testShortLinkKey,
		baseURL:  "https://corescope.example.org",
		expireIn: "30 days",
	}, trustedProxies)
}

// postShortLink sends body to the handler as a client at remoteAddr ("" is
// httptest's public default, 192.0.2.1).
func postShortLink(sl *shortLinkService, body, remoteAddr string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/shortlinks", strings.NewReader(body))
	if remoteAddr != "" {
		r.RemoteAddr = remoteAddr
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	sl.handleCreate(w, r)
	return w
}

func routeBody(route string) string {
	b, _ := json.Marshal(shortLinkRequest{Route: route})
	return string(b)
}

const kuttCreated = `{"id":"7b1d","address":"AbC123","link":"https://okme.example/AbC123","target":"x","expire_in":"2026-12-14T10:00:00.000Z","reuse":false,"visit_count":0}`

func TestShortLinkCreateSendsTargetAndKey(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)
	sl := testShortLinkService(kutt.srv.URL)
	route := "#/nodes/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?section=node-neighbors"

	w := postShortLink(sl, routeBody(route), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	var got ShortLinkResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, w.Body.String())
	}
	if got.URL != "https://okme.example/AbC123" {
		t.Errorf("url = %q", got.URL)
	}
	if got.ExpiresAt == nil || *got.ExpiresAt != "2026-12-14T10:00:00.000Z" {
		t.Errorf("expiresAt = %v", got.ExpiresAt)
	}

	if kutt.method != "POST" || kutt.path != "/api/v2/links" {
		t.Errorf("kutt got %s %s", kutt.method, kutt.path)
	}
	if h := kutt.header.Get("X-API-KEY"); h != testShortLinkKey {
		t.Errorf("X-API-KEY = %q", h)
	}
	if ct := kutt.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if want := "https://corescope.example.org/" + route; kutt.body.Target != want {
		t.Errorf("target = %q, want %q", kutt.body.Target, want)
	}
	if !kutt.body.Reuse {
		t.Errorf("reuse not set: %s", kutt.raw)
	}
	if kutt.body.ExpireIn != "30 days" {
		t.Errorf("expire_in = %q", kutt.body.ExpireIn)
	}
}

// With reuse Kutt answers 200 and the existing link; a link without expiry
// has expire_in null.
func TestShortLinkCreateReusedLink(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusOK, `{"link":"http://okme.example/old","expire_in":null}`)
	sl := testShortLinkService(kutt.srv.URL)
	w := postShortLink(sl, routeBody("#/map?lat=35.4&lon=-97.5&zoom=9"), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"url":"http://okme.example/old","expiresAt":null}` {
		t.Errorf("body = %s", got)
	}
}

func TestValidateShortLinkRoute(t *testing.T) {
	ok := []string{
		"#/nodes",
		"#/nodes/abcdef0123456789",
		"#/nodes/abcdef0123456789/analytics",
		"#/nodes/abcdef0123456789?section=node-neighbors",
		"#/packets/9f3a2b1c?obs=42",
		"#/packets?filter=type%3D%3DADVERT&timeRange=24h",
		"#/packet/123",
		"#/map?lat=35.4&lon=-97.5&zoom=9",
		"#/channels/%23oklahoma",
		"#/observers/ABCDEF",
		"#/analytics?tab=collisions",
		"#/live",
		"#/tools/trace/9f3a2b1c",
		"#/tools/path-inspector?prefixes=aa,bb",
		"#/traces/9f3a2b1c",
		"#/compare?a=AA&b=BB",
		"#/scope-audit",
		"#/home",
		"#/rx-coverage",
		"#/perf",
		"#/audio-lab",
		"#/roles",
		"#/nodes/" + strings.Repeat("a", shortLinkMaxRouteLen-len("#/nodes/")),
	}
	for _, route := range ok {
		if err := validateShortLinkRoute(route); err != nil {
			t.Errorf("%q refused: %v", route, err)
		}
	}
	bad := map[string]string{
		"empty":                    "",
		"only the prefix":          "#/",
		"no hash":                  "/nodes/abc",
		"no slash":                 "#nodes/abc",
		"full URL":                 "https://evil.example/#/nodes/abc",
		"protocol-relative":        "//evil.example/#/nodes",
		"URL after the prefix":     "#/https://evil.example/",
		"double slash":             "#//evil.example/nodes",
		"admin":                    "#/admin",
		"admin subpage":            "#/admin/users",
		"account":                  "#/account",
		"login":                    "#/account/login",
		"password reset":           "#/account/reset?token=abc",
		"unknown page":             "#/nope",
		"allowlisted prefix only":  "#/nodesx",
		"case differs":             "#/Nodes",
		"page hidden in query":     "#/?nodes",
		"dot-dot":                  "#/nodes/../..",
		"dot-dot to admin":         "#/nodes/../admin",
		"encoded dot-dot":          "#/nodes/%2e%2e/admin",
		"dot segment":              "#/nodes/./x",
		"bad percent escape":       "#/nodes/%zz",
		"backslash":                "#/nodes\\..\\admin",
		"space":                    "#/nodes/a b",
		"tab":                      "#/nodes/a\tb",
		"newline":                  "#/nodes/abc\nX-Injected: 1",
		"carriage return in query": "#/packets?filter=a\rb",
		"NUL":                      "#/nodes/a\x00b",
		"DEL":                      "#/nodes/a\x7fb",
		"no-break space":           "#/nodes/a b",
		"line separator":           "#/nodes/a b",
		"invalid UTF-8":            "#/nodes/\xff\xfe",
		"too long":                 "#/nodes/" + strings.Repeat("a", shortLinkMaxRouteLen-len("#/nodes/")+1),
	}
	for name, route := range bad {
		if err := validateShortLinkRoute(route); err == nil {
			t.Errorf("%s: %q accepted", name, route)
		}
	}
}

// A refused route answers 400 and never reaches Kutt.
func TestShortLinkCreateRejectsBadRequests(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)
	sl := testShortLinkService(kutt.srv.URL)
	cases := map[string]struct {
		body string
		want int
	}{
		"disallowed page": {routeBody("#/admin/users"), http.StatusBadRequest},
		"full URL":        {routeBody("https://evil.example/"), http.StatusBadRequest},
		"dot-dot":         {routeBody("#/nodes/../.."), http.StatusBadRequest},
		"whitespace":      {routeBody("#/nodes/a b"), http.StatusBadRequest},
		"too long":        {routeBody("#/nodes/" + strings.Repeat("a", 2000)), http.StatusBadRequest},
		"no route":        {`{}`, http.StatusBadRequest},
		"target field":    {`{"target":"https://evil.example/"}`, http.StatusBadRequest},
		"route not text":  {`{"route":["#/nodes"]}`, http.StatusBadRequest},
		"not JSON":        {`route=#/nodes`, http.StatusBadRequest},
		"empty body":      {``, http.StatusBadRequest},
		"over 4 KB":       {`{"route":"#/nodes/` + strings.Repeat("a", shortLinkBodyLimit) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for name, c := range cases {
		w := postShortLink(sl, c.body, "")
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", name, w.Code, c.want, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("%s: no error field: %s", name, w.Body.String())
		}
	}
	if n := kutt.callCount(); n != 0 {
		t.Errorf("kutt was called %d times for refused requests", n)
	}
	// Refused requests are free: the client's whole budget is still there.
	for i := 0; i < shortLinkPerIPPerMinute; i++ {
		if w := postShortLink(sl, routeBody("#/nodes"), ""); w.Code != http.StatusOK {
			t.Fatalf("request %d after the refused ones: status %d", i+1, w.Code)
		}
	}
}

func TestShortLinkRateLimitPerClient(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)
	sl := testShortLinkService(kutt.srv.URL)
	for i := 0; i < shortLinkPerIPPerMinute; i++ {
		if w := postShortLink(sl, routeBody("#/nodes"), "203.0.113.7:4000"); w.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i+1, w.Code)
		}
	}
	w := postShortLink(sl, routeBody("#/nodes"), "203.0.113.7:4001")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("request over the limit: status %d", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	if n := kutt.callCount(); n != shortLinkPerIPPerMinute {
		t.Errorf("kutt was called %d times, want %d", n, shortLinkPerIPPerMinute)
	}
	// Another client is not affected.
	if w := postShortLink(sl, routeBody("#/nodes"), "203.0.113.8:4000"); w.Code != http.StatusOK {
		t.Errorf("other client: status %d", w.Code)
	}
	// A minute later the first client may go on.
	now := time.Now().Add(time.Minute + time.Second)
	sl.perIP.now = func() time.Time { return now }
	if w := postShortLink(sl, routeBody("#/nodes"), "203.0.113.7:4002"); w.Code != http.StatusOK {
		t.Errorf("after the window: status %d", w.Code)
	}
}

// The instance-wide cap holds no matter how many addresses ask.
func TestShortLinkRateLimitGlobal(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)
	sl := testShortLinkService(kutt.srv.URL)
	sl.global = newRateLimiter(3, time.Hour)
	addrs := []string{"203.0.113.1:1", "203.0.113.2:1", "203.0.113.3:1"}
	for _, a := range addrs {
		if w := postShortLink(sl, routeBody("#/map"), a); w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", a, w.Code)
		}
	}
	w := postShortLink(sl, routeBody("#/map"), "203.0.113.4:1")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("over the global cap: status %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if n := kutt.callCount(); n != len(addrs) {
		t.Errorf("kutt was called %d times, want %d", n, len(addrs))
	}
}

// Behind a proxy that is not trusted every visitor has the proxy's address:
// the per-client limit is skipped (it would lock everyone out together) and
// X-Forwarded-For is not believed. From a trusted proxy it is.
func TestShortLinkRateLimitBehindProxy(t *testing.T) {
	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)

	untrusted := testShortLinkService(kutt.srv.URL)
	for i := 0; i < shortLinkPerIPPerMinute+5; i++ {
		if w := postShortLink(untrusted, routeBody("#/live"), "10.42.0.9:5000", "X-Forwarded-For", "198.51.100.1"); w.Code != http.StatusOK {
			t.Fatalf("untrusted proxy, request %d: status %d", i+1, w.Code)
		}
	}

	trusted := testShortLinkService(kutt.srv.URL, "10.42.0.0/16")
	for i := 0; i < shortLinkPerIPPerMinute; i++ {
		if w := postShortLink(trusted, routeBody("#/live"), "10.42.0.9:5000", "X-Forwarded-For", "198.51.100.1"); w.Code != http.StatusOK {
			t.Fatalf("trusted proxy, request %d: status %d", i+1, w.Code)
		}
	}
	if w := postShortLink(trusted, routeBody("#/live"), "10.42.0.9:5000", "X-Forwarded-For", "198.51.100.1"); w.Code != http.StatusTooManyRequests {
		t.Errorf("trusted proxy, client over the limit: status %d", w.Code)
	}
	if w := postShortLink(trusted, routeBody("#/live"), "10.42.0.9:5000", "X-Forwarded-For", "198.51.100.2"); w.Code != http.StatusOK {
		t.Errorf("trusted proxy, other client: status %d", w.Code)
	}
}

// Whatever goes wrong at Kutt, the client gets a generic 502 and the log
// gets the detail, without the API key.
func TestShortLinkKuttFailures(t *testing.T) {
	cases := map[string]struct {
		status int
		answer string
		logged string
	}{
		"400 with error":   {http.StatusBadRequest, `{"error":"Target is not a valid URL."}`, "Target is not a valid URL."},
		"401":              {http.StatusUnauthorized, `{"error":"Unauthorized."}`, "HTTP 401"},
		"429":              {http.StatusTooManyRequests, `{"error":"Too much request."}`, "HTTP 429"},
		"500":              {http.StatusInternalServerError, `{"error":"An error occurred."}`, "HTTP 500"},
		"502 html":         {http.StatusBadGateway, "<html>\r\nBad Gateway</html>", "HTTP 502"},
		"redirect":         {http.StatusFound, ``, "HTTP 302"},
		"204":              {http.StatusNoContent, ``, "HTTP 204"},
		"garbage":          {http.StatusOK, `<html>hello</html>`, "not JSON"},
		"truncated JSON":   {http.StatusCreated, `{"link":"https://okme.exa`, "not JSON"},
		"no link":          {http.StatusCreated, `{"address":"AbC123"}`, "without a usable link"},
		"link not text":    {http.StatusCreated, `{"link":42}`, "not JSON"},
		"relative link":    {http.StatusCreated, `{"link":"/AbC123"}`, "without a usable link"},
		"javascript link":  {http.StatusCreated, `{"link":"javascript:alert(1)"}`, "without a usable link"},
		"scheme-less link": {http.StatusCreated, `{"link":"okme.example/AbC123"}`, "without a usable link"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			kutt := newFakeKutt(t, c.status, c.answer)
			sl := testShortLinkService(kutt.srv.URL)
			w := postShortLink(sl, routeBody("#/nodes/abc"), "")
			if w.Code != http.StatusBadGateway {
				t.Fatalf("status %d, want 502 (%s)", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "Target is not") || strings.Contains(w.Body.String(), "okme") {
				t.Errorf("upstream detail in the client answer: %s", w.Body.String())
			}
			if !strings.Contains(buf.String(), c.logged) {
				t.Errorf("log lacks %q: %s", c.logged, buf.String())
			}
			if strings.Contains(buf.String(), testShortLinkKey) || strings.Contains(w.Body.String(), testShortLinkKey) {
				t.Error("the API key leaked")
			}
			if strings.Count(strings.TrimSpace(buf.String()), "\n") != 0 {
				t.Errorf("more than one log line: %q", buf.String())
			}
		})
	}
}

// A redirect is not followed, so the key header cannot reach another host.
func TestShortLinkDoesNotFollowRedirects(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	other := newFakeKutt(t, http.StatusCreated, kuttCreated)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.srv.URL+"/api/v2/links", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	sl := testShortLinkService(redirector.URL)
	if w := postShortLink(sl, routeBody("#/nodes"), ""); w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", w.Code)
	}
	if n := other.callCount(); n != 0 {
		t.Errorf("the redirect was followed %d times", n)
	}
}

func TestShortLinkKuttTimeoutAndDown(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	sl := testShortLinkService(slow.URL)
	sl.client.Timeout = 100 * time.Millisecond
	start := time.Now()
	if w := postShortLink(sl, routeBody("#/nodes"), ""); w.Code != http.StatusBadGateway {
		t.Fatalf("timeout: status %d, want 502", w.Code)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the timeout took %v", d)
	}

	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()
	if w := postShortLink(testShortLinkService(downURL), routeBody("#/nodes"), ""); w.Code != http.StatusBadGateway {
		t.Fatalf("connection refused: status %d, want 502", w.Code)
	}
	if strings.Contains(buf.String(), testShortLinkKey) {
		t.Error("the API key leaked into the log")
	}
}

// The production client has the 5 s budget and refuses redirects.
func TestShortLinkClientSettings(t *testing.T) {
	sl := testShortLinkService("http://kutt.invalid")
	if sl.client.Timeout != 5*time.Second {
		t.Errorf("timeout = %v", sl.client.Timeout)
	}
	if sl.client.CheckRedirect == nil || sl.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("the client follows redirects")
	}
}

// Off (the default): no route, and /api/config/client does not mention the
// feature. On: both are there.
func TestShortLinksOffByDefault(t *testing.T) {
	srv, router := setupTestServer(t)
	if srv.shortLinks != nil {
		t.Fatal("short links on without config")
	}
	clientConfig := func(r *mux.Router) string {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/client", nil))
		return w.Body.String()
	}
	post := func(r *mux.Router) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/api/shortlinks", strings.NewReader(routeBody("#/nodes"))))
		return w.Code
	}
	if body := clientConfig(router); strings.Contains(body, "shortLinks") {
		t.Errorf("client config mentions shortLinks when off: %s", body)
	}
	if code := post(router); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/shortlinks when off: status %d", code)
	}

	kutt := newFakeKutt(t, http.StatusCreated, kuttCreated)
	srv.cfg.ShortLinks = &ShortLinksConfig{Enabled: true, APIURL: kutt.srv.URL + "/", APIKey: testShortLinkKey, BaseURL: "https://corescope.example.org/"}
	if err := srv.initShortLinks(); err != nil || srv.shortLinks == nil {
		t.Fatalf("initShortLinks: %v (service %v)", err, srv.shortLinks)
	}
	on := mux.NewRouter()
	srv.RegisterRoutes(on)
	if body := clientConfig(on); !strings.Contains(body, `"shortLinks":{"enabled":true}`) {
		t.Errorf("client config lacks the flag when on: %s", body)
	}
	if code := post(on); code != http.StatusOK {
		t.Errorf("POST /api/shortlinks when on: status %d", code)
	}
	if kutt.body.Target != "https://corescope.example.org/#/nodes" {
		t.Errorf("target = %q", kutt.body.Target)
	}
	if code := func() int {
		w := httptest.NewRecorder()
		on.ServeHTTP(w, httptest.NewRequest("GET", "/api/shortlinks", nil))
		return w.Code
	}(); code == http.StatusOK {
		t.Error("GET /api/shortlinks answered 200")
	}
}

func TestInitShortLinks(t *testing.T) {
	t.Setenv(shortLinksAPIKeyEnv, "")
	t.Setenv(shortLinksBaseURLEnv, "")

	for name, cfg := range map[string]*Config{
		"no block":       {},
		"enabled: false": {ShortLinks: &ShortLinksConfig{APIURL: "not a url", BaseURL: "nope"}},
	} {
		srv := &Server{cfg: cfg}
		if err := srv.initShortLinks(); err != nil || srv.shortLinks != nil {
			t.Errorf("%s: service %v, err %v", name, srv.shortLinks, err)
		}
	}

	// A broken block stops startup.
	srv := &Server{cfg: &Config{ShortLinks: &ShortLinksConfig{Enabled: true, APIURL: "http://kutt:3000"}}}
	if err := srv.initShortLinks(); err == nil || srv.shortLinks != nil {
		t.Errorf("enabled without a key: service %v, err %v", srv.shortLinks, err)
	}

	// baseUrl falls back to userManagement.publicBaseUrl, and the trusted
	// proxies of both blocks count.
	srv = &Server{cfg: &Config{
		ShortLinks:     &ShortLinksConfig{Enabled: true, APIURL: "http://kutt:3000", APIKey: "k"},
		UserManagement: &UserManagementConfig{PublicBaseURL: "https://scope.example.org/", TrustedProxies: []string{"10.1.0.0/16"}},
		WebSocket:      &WebSocketConfig{TrustedProxies: []string{"10.2.0.1"}},
	}}
	if err := srv.initShortLinks(); err != nil || srv.shortLinks == nil {
		t.Fatalf("fallback base URL: %v", err)
	}
	if got := srv.shortLinks.set.baseURL; got != "https://scope.example.org" {
		t.Errorf("baseURL = %q", got)
	}
	if n := len(srv.shortLinks.ipr.trustedProxies); n != 2 {
		t.Errorf("%d trusted proxies, want 2", n)
	}
}

func TestResolveShortLinks(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	full := func() *ShortLinksConfig {
		return &ShortLinksConfig{Enabled: true, APIURL: "http://kutt.kutt:3000", APIKey: "cfg-key", BaseURL: "https://corescope.example.org"}
	}

	t.Run("off", func(t *testing.T) {
		for name, c := range map[string]*ShortLinksConfig{"nil": nil, "disabled": {APIURL: "::bad::"}} {
			set, err := resolveShortLinks(c, "", env(shortLinksAPIKeyEnv, "k"))
			if err != nil || set != (shortLinkSettings{}) {
				t.Errorf("%s: %+v, %v", name, set, err)
			}
		}
	})

	t.Run("defaults and normalising", func(t *testing.T) {
		c := full()
		c.APIURL, c.BaseURL, c.APIKey = " http://kutt.kutt:3000/ ", "https://corescope.example.org/", " cfg-key "
		set, err := resolveShortLinks(c, "", env())
		if err != nil {
			t.Fatal(err)
		}
		want := shortLinkSettings{enabled: true, apiURL: "http://kutt.kutt:3000", apiKey: "cfg-key", baseURL: "https://corescope.example.org", expireIn: "30 days"}
		if set != want {
			t.Errorf("got %+v, want %+v", set, want)
		}
	})

	t.Run("environment wins", func(t *testing.T) {
		set, err := resolveShortLinks(full(), "https://fallback.example.org",
			env(shortLinksAPIKeyEnv, "env-key", shortLinksBaseURLEnv, "https://dev.example.org/"))
		if err != nil {
			t.Fatal(err)
		}
		if set.apiKey != "env-key" || set.baseURL != "https://dev.example.org" {
			t.Errorf("got key %q, base %q", set.apiKey, set.baseURL)
		}
	})

	t.Run("key from the environment only", func(t *testing.T) {
		c := full()
		c.APIKey = ""
		set, err := resolveShortLinks(c, "", env(shortLinksAPIKeyEnv, "env-key"))
		if err != nil || set.apiKey != "env-key" {
			t.Errorf("key %q, err %v", set.apiKey, err)
		}
	})

	t.Run("base URL order: env, config, publicBaseUrl", func(t *testing.T) {
		c := full()
		if set, _ := resolveShortLinks(c, "https://fallback.example.org", env()); set.baseURL != "https://corescope.example.org" {
			t.Errorf("config value lost to the fallback: %q", set.baseURL)
		}
		c.BaseURL = ""
		set, err := resolveShortLinks(c, "https://fallback.example.org/", env())
		if err != nil || set.baseURL != "https://fallback.example.org" {
			t.Errorf("fallback: %q, %v", set.baseURL, err)
		}
		_, err = resolveShortLinks(c, "", env())
		if err == nil || !strings.Contains(err.Error(), "shortLinks.baseUrl") || !strings.Contains(err.Error(), "userManagement.publicBaseUrl") {
			t.Errorf("no base URL anywhere: %v", err)
		}
	})

	t.Run("a base URL may have a path", func(t *testing.T) {
		c := full()
		c.BaseURL = "https://example.org/scope/"
		if set, err := resolveShortLinks(c, "", env()); err != nil || set.baseURL != "https://example.org/scope" {
			t.Errorf("%q, %v", set.baseURL, err)
		}
	})

	t.Run("expireIn", func(t *testing.T) {
		for _, v := range []string{"30 days", "8h", "1 day", "2 weeks", "90m", "1.5h", "1 year"} {
			c := full()
			c.ExpireIn = v
			if set, err := resolveShortLinks(c, "", env()); err != nil || set.expireIn != v {
				t.Errorf("%q: %q, %v", v, set.expireIn, err)
			}
		}
		for _, v := range []string{"soon", "30", "days", "-1 day", "30 days; drop", "30 fortnights"} {
			c := full()
			c.ExpireIn = v
			if _, err := resolveShortLinks(c, "", env()); err == nil || !strings.Contains(err.Error(), "shortLinks.expireIn") {
				t.Errorf("%q accepted (%v)", v, err)
			}
		}
	})

	t.Run("invalid", func(t *testing.T) {
		cases := map[string]struct {
			edit func(*ShortLinksConfig)
			want string
		}{
			"no apiUrl":              {func(c *ShortLinksConfig) { c.APIURL = "" }, "shortLinks.apiUrl is required"},
			"apiUrl without scheme":  {func(c *ShortLinksConfig) { c.APIURL = "kutt.kutt:3000" }, "shortLinks.apiUrl"},
			"apiUrl ftp":             {func(c *ShortLinksConfig) { c.APIURL = "ftp://kutt.kutt" }, "shortLinks.apiUrl"},
			"apiUrl without host":    {func(c *ShortLinksConfig) { c.APIURL = "http://" }, "shortLinks.apiUrl"},
			"apiUrl credentials":     {func(c *ShortLinksConfig) { c.APIURL = "http://u:p@kutt.kutt:3000" }, "shortLinks.apiUrl"},
			"apiUrl query":           {func(c *ShortLinksConfig) { c.APIURL = "http://kutt.kutt:3000/?a=1" }, "shortLinks.apiUrl"},
			"no apiKey":              {func(c *ShortLinksConfig) { c.APIKey = "  " }, shortLinksAPIKeyEnv},
			"baseUrl without scheme": {func(c *ShortLinksConfig) { c.BaseURL = "corescope.example.org" }, "shortLinks.baseUrl"},
			"baseUrl javascript":     {func(c *ShortLinksConfig) { c.BaseURL = "javascript:alert(1)" }, "shortLinks.baseUrl"},
			"baseUrl fragment":       {func(c *ShortLinksConfig) { c.BaseURL = "https://corescope.example.org/#/nodes" }, "shortLinks.baseUrl"},
			"baseUrl query":          {func(c *ShortLinksConfig) { c.BaseURL = "https://corescope.example.org/?x=1" }, "shortLinks.baseUrl"},
			"baseUrl credentials":    {func(c *ShortLinksConfig) { c.BaseURL = "https://u@corescope.example.org" }, "shortLinks.baseUrl"},
		}
		for name, tc := range cases {
			c := full()
			tc.edit(c)
			set, err := resolveShortLinks(c, "", env())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: err %v, want it to mention %q", name, err, tc.want)
			}
			if set != (shortLinkSettings{}) {
				t.Errorf("%s: settings returned with an error: %+v", name, set)
			}
		}
		// A bad value from the environment is refused too, not silently
		// replaced by the config one.
		if _, err := resolveShortLinks(full(), "", env(shortLinksBaseURLEnv, "dev.example.org")); err == nil {
			t.Error("a scheme-less base URL from the environment was accepted")
		}
	})
}

// The route is documented in the OpenAPI spec when it is registered.
func TestShortLinksOpenAPI(t *testing.T) {
	if _, ok := routeDescriptions()["POST /api/shortlinks"]; !ok {
		t.Error("POST /api/shortlinks is missing from routeDescriptions")
	}
}
