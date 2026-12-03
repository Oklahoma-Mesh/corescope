package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestStaticCacheControl(t *testing.T) {
	const bust = "1700000000"
	cases := []struct {
		name, ext, v, want string
	}{
		{"script with this start's stamp", ".js", bust, immutableCacheControl},
		{"stylesheet with this start's stamp", ".css", bust, immutableCacheControl},
		{"script without a stamp", ".js", "", noStoreCacheControl},
		{"script with an earlier start's stamp", ".js", "1699999999", noStoreCacheControl},
		{"stylesheet with an unreplaced placeholder", ".css", "__BUST__", noStoreCacheControl},
		{"html is never cached, stamp or not", ".html", bust, noStoreCacheControl},
		{"other files keep the file server's default", ".png", bust, ""},
	}
	for _, c := range cases {
		if got := staticCacheControl(c.ext, c.v, bust); got != c.want {
			t.Errorf("%s: staticCacheControl(%q, %q) = %q, want %q", c.name, c.ext, c.v, got, c.want)
		}
	}
}

// A script fetched with the stamp the served page carries may be kept by the
// browser; the same script under any other URL may not.
func TestSpaHandlerCachesStampedAssets(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<script src="app.js?v=__BUST__"></script>`), 0644)
	os.WriteFile(filepath.Join(dir, "app.js"), []byte("console.log('app')"), 0644)
	os.WriteFile(filepath.Join(dir, "style.css"), []byte("body{}"), 0644)
	handler := spaHandler(dir, http.FileServer(http.Dir(dir)), "")
	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		return w
	}

	index := get("/")
	m := regexp.MustCompile(`v=(\d+)`).FindStringSubmatch(index.Body.String())
	if m == nil {
		t.Fatalf("index.html has no stamp: %s", index.Body.String())
	}
	if got := index.Header().Get("Cache-Control"); got != noStoreCacheControl {
		t.Errorf("index.html Cache-Control = %q, want %q", got, noStoreCacheControl)
	}
	for _, p := range []string{"/app.js", "/style.css"} {
		if got := get(p + "?v=" + m[1]).Header().Get("Cache-Control"); got != immutableCacheControl {
			t.Errorf("%s with the page's stamp: Cache-Control = %q, want %q", p, got, immutableCacheControl)
		}
		if got := get(p + "?v=1").Header().Get("Cache-Control"); got != noStoreCacheControl {
			t.Errorf("%s with a stale stamp: Cache-Control = %q, want %q", p, got, noStoreCacheControl)
		}
		if got := get(p).Header().Get("Cache-Control"); got != noStoreCacheControl {
			t.Errorf("%s without a stamp: Cache-Control = %q, want %q", p, got, noStoreCacheControl)
		}
	}
}
