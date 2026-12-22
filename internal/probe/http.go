package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// DefaultAgent is the User-Agent of HTTP requests: who is asking, and where to
// read more.
const DefaultAgent = "SmokeMTR (+https://github.com/lucron/smokemtr)"

// Bounds on what is read of an answer: the probe measures the server's answer,
// it does not download pages.
const (
	maxHeader = 64 << 10
	maxBody   = 64 << 10
)

// HTTPOptions configure an HTTP run.
type HTTPOptions struct {
	URL      string
	Count    int            // requests; default 20
	Interval time.Duration  // between request starts; default 1 s
	Timeout  time.Duration  // per request, all phases together; default 10 s
	Agent    string         // User-Agent; default DefaultAgent
	RootCAs  *x509.CertPool // system roots if nil; set by tests
}

// Resolved returns the options with the defaults filled in, or an error if
// they are out of range.
func (o HTTPOptions) Resolved() (HTTPOptions, error) {
	if o.Count == 0 {
		o.Count = 20
	}
	if o.Interval == 0 {
		o.Interval = time.Second
	}
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Second
	}
	if o.Agent == "" {
		o.Agent = DefaultAgent
	}
	u, err := url.Parse(o.URL)
	switch {
	case err != nil:
		return o, fmt.Errorf("url: %w", err)
	case u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "":
		return o, fmt.Errorf("url %q: want http or https and a host", o.URL)
	case o.Count < 1 || o.Count > MaxCount:
		return o, fmt.Errorf("count %d: want 1 to %d", o.Count, MaxCount)
	case o.Interval < MinInterval:
		return o, fmt.Errorf("interval %v: want at least %v", o.Interval, MinInterval)
	case o.Timeout <= 0:
		return o, fmt.Errorf("timeout %v: want more than 0", o.Timeout)
	}
	return o, nil
}

// Duration is the longest a run of resolved options takes once the host is
// resolved: requests are sequential, so each may hold up the next for its
// whole timeout.
func (o HTTPOptions) Duration() time.Duration {
	return time.Duration(o.Count-1)*max(o.Interval, o.Timeout) + o.Timeout
}

// HTTPTiming is the time a successful request spent in each phase: the TCP
// connect, the TLS handshake (0 for http), from writing the request to the
// first byte of the answer, and from there to the end of what is read.
type HTTPTiming struct{ Connect, TLS, Wait, Body time.Duration }

// HTTPResult is the outcome of an HTTP run.
type HTTPResult struct {
	Sent    int
	Timings []HTTPTiming // successful requests, in order
	Status  int          // status of the last answer, 0 if none
	TLS     uint16       // TLS version of the last handshake (crypto/tls constant), 0 for none
	Err     error        // the first failure, if any
}

// HTTP sends Count GET requests for the URL to ip, one after the other and
// each on a new connection without TLS session resumption, so that every one
// includes connect and handshake. The URL's host is only the name asked for
// (SNI, certificate, Host header); the port is the URL's.
//
// A request fails, and counts as lost, on any error (including a body the
// server cuts short) and on a status of 500 or above. Redirects are not
// followed. Errors are returned only for bad options and when ctx is done.
func HTTP(ctx context.Context, ip net.IP, o HTTPOptions) (HTTPResult, error) {
	var r HTTPResult
	o, err := o.Resolved()
	if err != nil {
		return r, err
	}
	u, err := url.Parse(o.URL)
	if err != nil {
		return r, err
	}
	next := time.Now()
	for range o.Count {
		if wait := time.Until(next); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return r, ctx.Err()
			case <-t.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return r, err
		}
		next = time.Now().Add(o.Interval)
		r.Sent++
		t, err := r.request(ctx, ip, u, o)
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if err != nil {
			if r.Err == nil {
				r.Err = err
			}
			continue
		}
		r.Timings = append(r.Timings, t)
	}
	return r, nil
}

// request does one request by hand, not with http.Transport, so that the
// phases are exactly what HTTPTiming says. It sets r.TLS once the handshake
// is done and r.Status once there is an answer.
func (r *HTTPResult) request(ctx context.Context, ip net.IP, u *url.URL, o HTTPOptions) (HTTPTiming, error) {
	var t HTTPTiming
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	deadline := time.Now().Add(o.Timeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	start := time.Now()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return t, err
	}
	defer conn.Close()
	t.Connect = time.Since(start)
	conn.SetDeadline(deadline)
	// A cancelled ctx ends a blocked read or write at once.
	raw := conn // conn is replaced by the TLS connection below
	defer context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })()

	if u.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), RootCAs: o.RootCAs, NextProtos: []string{"http/1.1"}})
		start = time.Now()
		if err := tc.HandshakeContext(ctx); err != nil {
			return t, err
		}
		t.TLS = time.Since(start)
		r.TLS = tc.ConnectionState().Version
		conn = tc
	}

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return t, err
	}
	req.Header.Set("User-Agent", o.Agent)
	req.Header.Set("Accept", "*/*")
	req.Close = true

	in := &io.LimitedReader{R: conn, N: maxHeader}
	br := bufio.NewReader(in)
	start = time.Now()
	if err := req.Write(conn); err != nil {
		return t, err
	}
	if _, err := br.Peek(1); err != nil {
		return t, fmt.Errorf("no answer: %w", err)
	}
	first := time.Now()
	t.Wait = first.Sub(start)

	var resp *http.Response
	for {
		if resp, err = http.ReadResponse(br, req); err != nil {
			if in.N <= 0 {
				err = errors.New("answer headers too large")
			}
			return t, err
		}
		// Interim answers (100 Continue, 103 Early Hints) precede the real one.
		if resp.StatusCode >= 200 || resp.StatusCode == http.StatusSwitchingProtocols {
			break
		}
	}
	r.Status = resp.StatusCode
	// The body is not closed: that would read the rest of it. Reaching the
	// raw limit (chunk framing) is reaching the cap, not a failure.
	in.N = maxBody
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody)); err != nil && in.N > 0 {
		return t, fmt.Errorf("body: %w", err)
	}
	t.Body = time.Since(first)
	if resp.StatusCode >= 500 {
		return t, fmt.Errorf("status %s", resp.Status)
	}
	return t, nil
}
