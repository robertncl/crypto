package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticAssetsAreGzipped(t *testing.T) {
	dist := t.TempDir()
	js := strings.Repeat("console.log('nebula');\n", 500)
	for name, body := range map[string]string{
		"index.html": "<html>SPA</html>", "assets/app-1.js": js, "assets/tiny-1.js": "1", "assets/f-1.woff2": js,
	} {
		p := filepath.Join(dist, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := newTestServer(t)
	srv.cfg.WebDir = dist
	srv.Router = srv.routes()
	get := func(method, target, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, r)
		return w
	}

	w := get(http.MethodGet, "/assets/app-1.js", "br, gzip")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || !variesOnBoth(w) ||
		!strings.Contains(w.Header().Get("Content-Type"), "javascript") || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("gzip response: %d %v", w.Code, w.Header())
	}
	if w.Body.Len() >= len(js) {
		t.Errorf("compressed size %d is not below %d", w.Body.Len(), len(js))
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); string(got) != js {
		t.Error("decompressed body differs from the file")
	}
	if w := get(http.MethodHead, "/assets/app-1.js", "gzip"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD: %d with %d body bytes", w.Code, w.Body.Len())
	}

	// Clients that cannot take gzip get the plain file, but still a Vary header.
	for _, accept := range []string{"", "br", "gzip;q=0", "gzip; q=0.0"} {
		w := get(http.MethodGet, "/assets/app-1.js", accept)
		if w.Header().Get("Content-Encoding") != "" || w.Body.String() != js || !variesOnBoth(w) {
			t.Errorf("Accept-Encoding %q: headers %v", accept, w.Header())
		}
	}
	// Tiny and already-compressed files, the HTML shell, and the API stay plain.
	for _, p := range []string{"/assets/tiny-1.js", "/assets/f-1.woff2", "/", "/api/markets"} {
		if w := get(http.MethodGet, p, "gzip"); w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s was compressed", p)
		}
	}
}

// variesOnBoth checks that the encoding is added to the CORS Vary header rather
// than replacing it.
func variesOnBoth(w *httptest.ResponseRecorder) bool {
	vary := strings.Join(w.Header().Values("Vary"), ",")
	return strings.Contains(vary, "Origin") && strings.Contains(vary, "Accept-Encoding")
}
