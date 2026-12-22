package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func TestEmbedded(t *testing.T) {
	s, err := New(Options{Version: "v9.9.9-test"})
	if err != nil {
		t.Fatal(err)
	}

	res, body := get(t, s, "/healthz")
	if res.StatusCode != 200 || strings.TrimSpace(body) != "ok" {
		t.Errorf("/healthz: %d %q", res.StatusCode, body)
	}

	res, body = get(t, s, "/")
	if res.StatusCode != 200 {
		t.Fatalf("/: status %d", res.StatusCode)
	}
	if !strings.Contains(body, "v9.9.9-test") {
		t.Error("/: version missing from page")
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Errorf("/: content type %q", res.Header.Get("Content-Type"))
	}
	if got := res.Header.Get("Content-Security-Policy"); got != csp {
		t.Errorf("/: CSP %q", got)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("/: nosniff header missing")
	}

	res, _ = get(t, s, "/static/style.css")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") {
		t.Errorf("/static/style.css: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	etag := res.Header.Get("ETag")
	if etag == "" || res.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("/static/style.css: ETag %q, Cache-Control %q", etag, res.Header.Get("Cache-Control"))
	}
	req := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("/static/style.css with its ETag: status %d, want 304", rec.Code)
	}

	for _, p := range []string{"/static/", "/static", "/static/../go.mod", "/static/nope.css", "/nope", "/healthz/x"} {
		if res, _ := get(t, s, p); res.StatusCode != 404 && res.StatusCode/100 != 3 {
			t.Errorf("%s: status %d, want 404 or a redirect", p, res.StatusCode)
		}
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /: status %d, want 405", rec.Code)
	}
}

// writeWebDir creates a minimal web directory and returns its path.
func writeWebDir(t *testing.T, index string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"templates/base.html":     `{{define "base"}}<html>{{block "main" .}}{{end}}</html>{{end}}`,
		"templates/index.html":    index,
		"templates/group.html":    `{{define "main"}}group{{end}}`,
		"templates/target.html":   `{{define "main"}}target{{end}}`,
		"templates/notfound.html": `{{define "main"}}notfound{{end}}`,
		"templates/status.html":   `{{define "main"}}status{{end}}`,
		"static/style.css":        `body{}`,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDirReloadsTemplates(t *testing.T) {
	dir := writeWebDir(t, `{{define "main"}}first{{end}}`)
	s, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, s, "/"); !strings.Contains(body, "first") {
		t.Fatalf("body %q", body)
	}

	if err := os.WriteFile(filepath.Join(dir, "templates/index.html"), []byte(`{{define "main"}}second{{end}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, s, "/"); !strings.Contains(body, "second") {
		t.Errorf("template not reloaded: %q", body)
	}

	// A broken template answers 500 instead of crashing or serving stale content.
	if err := os.WriteFile(filepath.Join(dir, "templates/index.html"), []byte(`{{define "main"}}{{end`), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := get(t, s, "/"); res.StatusCode != 500 {
		t.Errorf("broken template: status %d, want 500", res.StatusCode)
	}
}

func TestBrokenTemplatesFailAtStartup(t *testing.T) {
	dir := writeWebDir(t, `{{define "main"}}{{end`)
	if _, err := New(Options{Dir: dir}); err == nil {
		t.Error("New with a broken template: want error")
	}
}
