// Package web serves the HTML pages, static files and API.
package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
	files "github.com/lucron/smokemtr/web"
)

// Options configure a Server.
type Options struct {
	Version string
	// Dir, if set, is a directory with the same layout as the web/ directory of
	// the repository (templates/, static/). Its files are read on every request,
	// so UI changes need only a browser reload. Empty means the embedded copy.
	Dir    string
	Logger *slog.Logger

	// Config and Store are the data behind the API. Without them the API
	// answers 503.
	Config *config.Config
	Store  *store.Store
	Now    func() time.Time // the clock of the API; time.Now if nil
	Demo   bool             // label pages as demo data
}

// Server is the HTTP handler of SmokeMTR.
type Server struct {
	opts    Options
	files   fs.FS
	reload  bool
	pages   map[string]*template.Template
	routes  map[string]*routeCache // one entry per configured measured target
	handler http.Handler
}

// csp allows only resources from the server itself: no inline scripts or
// styles, no external requests.
const csp = "default-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// New returns a Server. Templates are parsed immediately, so broken templates
// fail at startup rather than on the first request.
func New(o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{opts: o, files: files.Files}
	if o.Dir != "" {
		s.files = os.DirFS(o.Dir)
		s.reload = true
	}
	pages, err := s.parsePages()
	if err != nil {
		return nil, err
	}
	s.pages = pages
	s.routes = map[string]*routeCache{}
	if o.Config != nil {
		for t := range o.Config.Measured() {
			s.routes[t.Path] = &routeCache{}
		}
	}

	static, err := fs.Sub(s.files, "static")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.Handle("GET /static/", http.StripPrefix("/static/", serveStatic(static)))
	mux.HandleFunc("GET /api/tree", s.apiTree)
	mux.HandleFunc("GET /api/series", s.apiSeries)
	mux.HandleFunc("GET /api/multi", s.apiMulti)
	mux.HandleFunc("GET /api/trace", s.apiTrace)
	mux.HandleFunc("GET /api/routes", s.apiRoutes)
	mux.HandleFunc("GET /{$}", s.root)
	mux.HandleFunc("GET /target/{path...}", s.target)
	s.handler = securityHeaders(mux)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) parsePages() (map[string]*template.Template, error) {
	pages := make(map[string]*template.Template, len(pageNames))
	for _, name := range pageNames {
		t, err := template.ParseFS(s.files, "templates/base.html", "templates/"+name)
		if err != nil {
			return nil, fmt.Errorf("templates: %w", err)
		}
		pages[name] = t
	}
	return pages, nil
}

func (s *Server) render(w http.ResponseWriter, code int, name string, d pageData) {
	pages := s.pages
	if s.reload {
		var err error
		if pages, err = s.parsePages(); err != nil {
			s.fail(w, err)
			return
		}
	}
	var buf bytes.Buffer
	if err := pages[name].ExecuteTemplate(&buf, "base", d); err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	buf.WriteTo(w)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.opts.Logger.Error("render", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintln(w, "ok")
}

// serveStatic serves the static files with an ETag from their content and
// Cache-Control: no-cache, so browsers revalidate on every page load (a 304
// while unchanged) and never keep using an old style.css or script after a
// change. Without it, Chrome cached files served from disk for hours by their
// Last-Modified. Directories and missing files are 404.
func serveStatic(static fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(static, r.URL.Path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(b)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(b))
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", csp)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}
