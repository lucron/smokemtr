package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var loopback = net.ParseIP("127.0.0.1")

func discardLog() *log.Logger { return log.New(io.Discard, "", 0) }

// server starts a test server and returns options for it, counting the
// connections it gets.
func server(t *testing.T, secure bool, h http.HandlerFunc) (HTTPOptions, *atomic.Int32) {
	t.Helper()
	conns := new(atomic.Int32)
	s := httptest.NewUnstartedServer(h)
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	s.Config.ErrorLog = discardLog()
	o := HTTPOptions{Count: 3, Interval: MinInterval, Timeout: 2 * time.Second}
	if secure {
		s.StartTLS()
		o.RootCAs = x509.NewCertPool()
		o.RootCAs.AddCert(s.Certificate())
	} else {
		s.Start()
	}
	t.Cleanup(s.Close)
	o.URL = s.URL + "/"
	return o, conns
}

func runHTTP(t *testing.T, o HTTPOptions) HTTPResult {
	t.Helper()
	r, err := HTTP(context.Background(), loopback, o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// lost reports a run in which every request failed.
func lost(t *testing.T, r HTTPResult, status int) {
	t.Helper()
	if r.Sent != 3 || len(r.Timings) != 0 || r.Err == nil || r.Status != status {
		t.Errorf("sent %d, %d answered, status %d, err %v; want all 3 lost, status %d", r.Sent, len(r.Timings), r.Status, r.Err, status)
	}
}

func TestHTTPPhases(t *testing.T) {
	for _, secure := range []bool{false, true} {
		var resumed atomic.Bool
		o, conns := server(t, secure, func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil && r.TLS.DidResume {
				resumed.Store(true)
			}
			if r.UserAgent() != DefaultAgent || r.Header.Get("Accept") != "*/*" || !r.Close {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			time.Sleep(30 * time.Millisecond)
			io.WriteString(w, "hello")
		})
		r := runHTTP(t, o)
		if r.Sent != 3 || len(r.Timings) != 3 || r.Err != nil || r.Status != 200 {
			t.Fatalf("tls=%v: %+v", secure, r)
		}
		if n := conns.Load(); n != 3 {
			t.Errorf("tls=%v: %d connections for 3 requests", secure, n)
		}
		if resumed.Load() {
			t.Error("a TLS session was resumed")
		}
		if want := uint16(0); !secure && r.TLS != want || secure && r.TLS != tls.VersionTLS13 {
			t.Errorf("tls=%v: version %#x", secure, r.TLS)
		}
		for _, p := range r.Timings {
			if p.Connect <= 0 || p.Body <= 0 || (p.TLS > 0) != secure || p.Wait < 30*time.Millisecond || p.Wait > time.Second || p.Body > p.Wait {
				t.Errorf("tls=%v: phases %+v", secure, p)
			}
		}
	}
}

func TestHTTPStatus(t *testing.T) {
	var followed atomic.Bool
	o, _ := server(t, false, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/moved":
			http.Redirect(w, r, "/target", http.StatusMovedPermanently)
		case "/target":
			followed.Store(true)
		case "/early":
			w.Header().Set("Link", "</a.css>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	base := strings.TrimSuffix(o.URL, "/")
	o.URL = base + "/busy"
	lost(t, runHTTP(t, o), 503)
	for path, status := range map[string]int{"/moved": 301, "/early": 404} {
		o.URL = base + path
		if r := runHTTP(t, o); len(r.Timings) != 3 || r.Status != status || r.Err != nil {
			t.Errorf("%s: %+v, want status %d as an answer", path, r, status)
		}
	}
	if followed.Load() {
		t.Error("the redirect was followed")
	}
}

func TestHTTPTimeout(t *testing.T) {
	release := make(chan struct{})
	o, _ := server(t, false, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	o.Timeout = 50 * time.Millisecond
	start := time.Now()
	lost(t, runHTTP(t, o), 0)
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
}

func TestHTTPCertificate(t *testing.T) {
	o, _ := server(t, true, func(http.ResponseWriter, *http.Request) {})
	roots := o.RootCAs
	o.RootCAs = x509.NewCertPool() // unknown issuer
	lost(t, runHTTP(t, o), 0)
	u, _ := url.Parse(o.URL)
	o.RootCAs, o.URL = roots, "https://wrong.test:"+u.Port()+"/" // wrong name
	r := runHTTP(t, o)
	lost(t, r, 0)
	if _, ok := errors.AsType[*tls.CertificateVerificationError](r.Err); !ok {
		t.Errorf("err = %v", r.Err)
	}
}

// The connection goes to the given address; the URL's host, which does not
// resolve here, is the SNI and Host header. example.com is a name of the test
// server's certificate.
func TestHTTPName(t *testing.T) {
	var sni, host atomic.Value
	o, _ := server(t, true, func(_ http.ResponseWriter, r *http.Request) {
		sni.Store(r.TLS.ServerName)
		host.Store(r.Host)
	})
	u, _ := url.Parse(o.URL)
	o.URL = "https://example.com:" + u.Port() + "/"
	if r := runHTTP(t, o); len(r.Timings) != 3 {
		t.Fatalf("%+v", r)
	}
	if sni.Load() != "example.com" || host.Load() != "example.com:"+u.Port() {
		t.Errorf("SNI %v, Host %v", sni.Load(), host.Load())
	}
}

// raw answers every connection with the given bytes and closes it, or, with
// hold, keeps it open.
func raw(t *testing.T, answer string, hold bool) HTTPOptions {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				io.WriteString(c, answer)
				if hold {
					<-done
				}
			}()
		}
	}()
	return HTTPOptions{URL: "http://" + l.Addr().String() + "/", Count: 3, Interval: MinInterval, Timeout: 2 * time.Second}
}

func TestHTTPBody(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\n"
	// Cut short by the server.
	lost(t, runHTTP(t, raw(t, ok+"Content-Length: 100\r\n\r\nshort", false)), 200)
	lost(t, runHTTP(t, raw(t, ok+"Transfer-Encoding: chunked\r\n\r\n10\r\nshort", false)), 200)
	lost(t, runHTTP(t, raw(t, ok+"X: "+strings.Repeat("x", maxHeader)+"\r\n\r\n", false)), 0)
	// Past the cap, the rest is not waited for: the server holds the
	// connection open and never sends it all.
	for name, answer := range map[string]string{
		"length":      ok + "Content-Length: 10000000\r\n\r\n" + strings.Repeat("x", maxBody+1),
		"tiny chunks": ok + "Transfer-Encoding: chunked\r\n\r\n" + strings.Repeat("1\r\nx\r\n", maxBody/3),
	} {
		start := time.Now()
		if r := runHTTP(t, raw(t, answer, true)); len(r.Timings) != 3 || r.Err != nil {
			t.Errorf("%s: %+v", name, r)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
}

func TestHTTPCancel(t *testing.T) {
	// Cancelled while reading the body, and between two requests.
	o := raw(t, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n", true)
	o.Timeout = 10 * time.Second
	wait := raw(t, "HTTP/1.1 204 No Content\r\n\r\n", false)
	wait.Interval = 10 * time.Second
	for _, o := range []HTTPOptions{o, wait} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		r, err := HTTP(ctx, loopback, o)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || r.Sent != 1 {
			t.Errorf("sent %d, err %v", r.Sent, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("took %v to stop", d)
		}
	}
}

func TestHTTPOptions(t *testing.T) {
	o, err := HTTPOptions{URL: "https://example.org/"}.Resolved()
	if err != nil || o.Count != 20 || o.Interval != time.Second || o.Timeout != 10*time.Second || o.Agent != DefaultAgent {
		t.Errorf("defaults: %+v, %v", o, err)
	}
	if d := o.Duration(); d != 200*time.Second {
		t.Errorf("duration %v", d)
	}
	for _, bad := range []HTTPOptions{
		{}, {URL: "ftp://example.org/"}, {URL: "http:///x"}, {URL: "http://example.org/", Count: -1},
		{URL: "http://example.org/", Interval: time.Microsecond}, {URL: "http://example.org/", Timeout: -1},
	} {
		if _, err := HTTP(context.Background(), loopback, bad); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}
