package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/demo"
	"github.com/lucron/smokemtr/internal/store"
)

func routesURL(target string) string {
	return "/api/routes?" + url.Values{"target": {target}}.Encode()
}

// routeServer serves the demo config over an empty store with DNS/Quad9
// stored as a target.
func routeServer(t *testing.T) (*Server, *store.Store, int64, *config.Target) {
	t.Helper()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st := openEmptyDemo(t)
	id, err := st.PutTarget(context.Background(), "DNS/Quad9", "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s, st, id, cfg.Target("DNS/Quad9")
}

func gz(s string) int {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	zw.Write([]byte(s))
	zw.Close()
	return buf.Len()
}

func TestRouteHistoryCache(t *testing.T) {
	s, st, id, tg := routeServer(t)
	ctx := context.Background()
	step := time.Duration(tg.Step) * time.Second
	now := time.Unix(apiNow.Unix()/int64(tg.Step)*int64(tg.Step), 0)
	hops := []store.TraceHop{tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8000, 9000, 12000)}
	load := func(at time.Time) routeHistory {
		t.Helper()
		h, err := s.routeHistory(ctx, tg, at)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	// Empty histories are cached too, then refreshed by the first trace.
	empty := load(now)
	if h := load(now); &h.Steps[0] != &empty.Steps[0] {
		t.Fatal("empty history was recomputed")
	}
	if err := st.AddTrace(ctx, id, store.Trace{TS: now.Add(-step), Reached: true, Hops: hops}); err != nil {
		t.Fatal(err)
	}
	first := load(now)
	if len(first.ASPaths) != 1 || first.Steps[len(first.Steps)-2] != 0 {
		t.Fatal("first trace did not refresh the empty history")
	}
	if h := load(now); &h.Steps[0] != &first.Steps[0] {
		t.Fatal("unchanged history was recomputed")
	}
	if err := st.AddTrace(ctx, id, store.Trace{TS: now, Reached: true, Hops: hops}); err != nil {
		t.Fatal(err)
	}
	// Requests arriving together share the refresh instead of repeating it.
	var wg sync.WaitGroup
	got := make([]routeHistory, 8)
	for i := range got {
		wg.Go(func() {
			h, err := s.routeHistory(ctx, tg, now)
			if err != nil {
				t.Error(err)
			}
			got[i] = h
		})
	}
	wg.Wait()
	for _, h := range got {
		if len(h.Steps) == 0 || h.Steps[len(h.Steps)-1] != 0 || &h.Steps[0] != &got[0].Steps[0] {
			t.Fatal("concurrent requests did not share the new trace's history")
		}
	}
	if first.Steps[len(first.Steps)-1] != -1 {
		t.Fatal("refresh mutated a previously returned history")
	}
	next := load(now.Add(step))
	if next.Start != first.Start+int64(tg.Step) || next.Steps[len(next.Steps)-1] != -1 || next.Steps[len(next.Steps)-2] != 0 {
		t.Fatal("new step did not shift the cached history")
	}
}

func TestAPIRoutes(t *testing.T) {
	s, st, id, tg := routeServer(t)
	step := int64(tg.Step)
	end := apiNow.Unix() / step * step
	start := end - (10*24*3600/step-1)*step
	at := func(d time.Duration) time.Time { return time.Unix(end, 0).Add(-d) }
	idx := func(ts time.Time) int64 { return (ts.Unix() - start) / step }

	gw := tHop("192.0.2.1", "gw.example", 64500, 10, 10, 300, 400, 900)
	dst := tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8000, 9000, 12000)
	r1 := tHop("198.51.100.1", "r1.example", 64500, 10, 10, 1000, 1100, 1200)
	r2 := tHop("203.0.113.9", "r2.example", 64502, 10, 10, 2000, 2100, 2200)
	tr := func(ts time.Time, hops ...store.TraceHop) store.Trace {
		return store.Trace{TS: ts, Reached: true, Hops: hops}
	}
	t1, t2, t3, t4 := at(7*time.Hour), at(time.Hour), at(30*time.Minute), at(0)
	err := st.AddTraces(context.Background(), id, []store.Trace{
		tr(t1, gw, dst),     // path A
		tr(t2, gw, r1, dst), // a new router in the same AS: IP-only change
		tr(t3, gw, r2, dst), // a new AS path B
		tr(t4, gw, dst),     // back to A, known
	})
	if err != nil {
		t.Fatal(err)
	}

	res, body := get(t, s, routesURL("DNS/Quad9"))
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	if cc := res.Header.Get("Cache-Control"); cc != "max-age=60" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	steps := make([]string, 10*24*3600/step)
	for i := range steps {
		steps[i] = "null"
	}
	steps[idx(t1)], steps[idx(t2)], steps[idx(t3)], steps[idx(t4)] = "0", "0", "1", "0"
	want := fmt.Sprintf(`{"target":"DNS/Quad9","step":%d,"start":%d,`+
		`"aspaths":[[64500,19281],[64500,64502,19281]],"steps":[%s],"changes":[`+
		`{"ts":%d,"kind":"ip","from":0,"to":0,"hops":[{"ttl":2,"addr":"198.51.100.1","name":"r1.example","asn":64500}]},`+
		`{"ts":%d,"kind":"as","from":0,"to":1,"hops":[{"ttl":2,"addr":"203.0.113.9","name":"r2.example","asn":64502}]}]}`+"\n",
		step, start, strings.Join(steps, ","), t2.Unix(), t3.Unix())
	if body != want {
		t.Errorf("body\n%s\nwant\n%s", body, want)
	}
}

func TestChangeTable(t *testing.T) {
	s, st, id, tg := routeServer(t)
	step := int64(tg.Step)
	end := apiNow.Unix() / step * step
	at := func(d time.Duration) time.Time { return time.Unix(end, 0).Add(-d) }
	gw := tHop("192.0.2.1", "gw.example", 64500, 10, 10, 300, 400, 900)
	dst := tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8000, 9000, 12000)
	r1 := tHop("198.51.100.1", "", 64500, 10, 10, 1000, 1100, 1200)
	r2 := tHop("203.0.113.9", "r2.example", 64502, 10, 10, 2000, 2100, 2200)
	tr := func(ts time.Time, hops ...store.TraceHop) store.Trace {
		return store.Trace{TS: ts, Reached: true, Hops: hops}
	}
	err := st.AddTraces(context.Background(), id, []store.Trace{
		tr(at(7*time.Hour), gw, dst), tr(at(time.Hour), gw, r1, dst), tr(at(30*time.Minute), gw, r2, dst),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, body := get(t, s, "/target/DNS/Quad9")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	asRow := `<span class="sw r0"></span><b>A</b> → <span class="sw r1"></span><b>B</b></td><td class="t"><b>AS path</b></td><td>hop 2 r2.example (AS64502)</td>`
	ipRow := `<td class="t">IP only</td><td>hop 2 198.51.100.1 (AS64500)</td>`
	for _, want := range []string{`<h2>Route changes, last 10 days</h2>`, `<div class="key rkey" data-routes="DNS/Quad9">`, asRow, ipRow,
		`<time datetime="` + at(30*time.Minute).UTC().Format("2006-01-02T15:04:05Z") + `">`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Index(body, asRow) > strings.Index(body, ipRow) {
		t.Error("changes not newest first")
	}

	// A target without trace has no table.
	_, body = get(t, s, "/target/DNSProbes/Quad9")
	if strings.Contains(body, "Route changes") || strings.Contains(body, "rkey") {
		t.Error("untraced target has a route table")
	}
}

func TestAPIRoutesEmptyAndNulls(t *testing.T) {
	s, _, _, tg := routeServer(t)
	var other string
	cfg := s.opts.Config
	for m := range cfg.Measured() {
		if m.Path != "DNS/Quad9" {
			other = m.Path
			break
		}
	}
	for _, key := range []string{"DNS/Quad9", other} { // stored without traces, and not stored at all
		res, body := get(t, s, routesURL(key))
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", key, res.StatusCode, body)
		}
		var a struct {
			Target  string
			Step    int
			Start   int64
			ASPaths [][]int
			Steps   []*int
			Changes []any
		}
		if err := json.Unmarshal([]byte(body), &a); err != nil {
			t.Fatal(err)
		}
		if a.Target != key || a.Step != tg.Step || a.ASPaths == nil || len(a.ASPaths) != 0 || a.Changes == nil || len(a.Changes) != 0 {
			t.Errorf("%s: %s", key, body[:200])
		}
		if len(a.Steps) != 10*24*3600/tg.Step {
			t.Errorf("%d steps", len(a.Steps))
		}
		for _, v := range a.Steps {
			if v != nil {
				t.Fatalf("%s: a step is not null", key)
			}
		}
		if !strings.Contains(body, `"aspaths":[],"steps":[null,`) || !strings.Contains(body, `null],"changes":[]}`) {
			t.Errorf("%s: %s", key, body[:200])
		}
		end := apiNow.Unix() / int64(tg.Step) * int64(tg.Step)
		if a.Start != end-(int64(len(a.Steps))-1)*int64(tg.Step) {
			t.Errorf("start %d", a.Start)
		}
	}
}

func TestAPIRoutesErrors(t *testing.T) {
	s, _, _, _ := routeServer(t)
	for _, p := range []string{routesURL("DNS"), routesURL("nope"), routesURL(""), "/api/routes"} {
		res, body := get(t, s, p)
		if res.StatusCode != 404 || !strings.HasPrefix(body, `{"error":"no such measured target"`) {
			t.Errorf("%s: status %d, body %q", p, res.StatusCode, body)
		}
	}
	bare, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := get(t, bare, routesURL("DNS/Quad9")); res.StatusCode != 503 {
		t.Errorf("no data: status %d, want 503", res.StatusCode)
	}
}

// ecmpTraces makes traces of the 10 days (plus the lookback) up to end: every
// step alternates between two AS paths, and every changeEvery steps hop 1
// gets a new address with a name of the kind reverse DNS gives.
func ecmpTraces(step, end int64, days int, changeEvery int) []store.Trace {
	var trs []store.Trace
	n := int64(days) * 24 * 3600 / step
	for i := range n {
		ts := end - (n-1-i)*step
		block := uint32(i) / uint32(changeEvery)
		x := block * 2654435761
		h1 := tHop(netip.AddrFrom4([4]byte{198, 51, byte(block >> 8), byte(block)}).String(),
			fmt.Sprintf("ae%d-%d.cr%d.%08x.pop%02d.carrier.example.net", block%9, block%5, block%3, x, block%40),
			64500, 10, 10, 300, 400, 900)
		hops := []store.TraceHop{h1}
		if i%2 == 1 {
			hops = append(hops, tHop("203.0.113.9", "x.example", 64502, 10, 10, 2000, 2100, 2200))
		}
		hops = append(hops, tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8000, 9000, 12000))
		trs = append(trs, store.Trace{TS: time.Unix(ts, 0), Reached: true, Hops: hops})
	}
	return trs
}

// TestAPIRoutesBudget: a target alternating between two AS paths at every
// step for 10 days, with an IP-only change every 4 hours, stays under 4 KB
// gzipped.
func TestAPIRoutesBudget(t *testing.T) {
	s, st, id, tg := routeServer(t)
	step := int64(tg.Step)
	end := apiNow.Unix() / step * step
	if err := st.AddTraces(context.Background(), id, ecmpTraces(step, end, 11, int(4*3600/step))); err != nil {
		t.Fatal(err)
	}
	res, body := get(t, s, routesURL("DNS/Quad9"))
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	var a struct {
		ASPaths [][]int
		Changes []struct{ Kind string }
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatal(err)
	}
	if len(a.ASPaths) != 2 || len(a.Changes) < 50 {
		t.Errorf("%d AS paths, %d changes", len(a.ASPaths), len(a.Changes))
	}
	t.Logf("ECMP target, %d changes: %d bytes, %d gzipped", len(a.Changes), len(body), gz(body))
	if gz(body) > 4096 {
		t.Errorf("routes are %d bytes gzipped, budget 4096", gz(body))
	}
}

// TestRouteHistoryTiming logs what 11 days of traces cost through the real
// store: 30 hops each, ECMP over 4 routers per hop.
func TestRouteHistoryTiming(t *testing.T) {
	s, st, id, tg := routeServer(t)
	ctx := context.Background()
	step := int64(tg.Step)
	end := apiNow.Unix() / step * step
	n := 11 * 24 * 3600 / step
	var trs []store.Trace
	for i := range n {
		tr := store.Trace{TS: time.Unix(end-(n-1-i)*step, 0), Reached: true}
		for k := range 30 {
			a := netip.AddrFrom4([4]byte{10, byte(k), byte(uint64(i*7+int64(k)) % 4), byte(k)})
			name := fmt.Sprintf("r%d-%d.pop%02d.carrier.example.net", k, uint64(i*7+int64(k))%4, k)
			tr.Hops = append(tr.Hops, tHop(a.String(), name, 64500+k/6, 10, 10, uint32(1000+k*100), uint32(1200+k*100), uint32(3000+k*100)))
		}
		trs = append(trs, tr)
	}
	for len(trs) > 0 {
		k := min(len(trs), 500)
		if err := st.AddTraces(ctx, id, trs[:k]); err != nil {
			t.Fatal(err)
		}
		trs = trs[k:]
	}
	t0 := time.Now()
	from, to := time.Unix(end, 0).Add(-11*24*time.Hour), time.Unix(end+step, 0)
	loaded, err := st.Traces(ctx, id, from, to)
	if err != nil {
		t.Fatal(err)
	}
	tRead := time.Since(t0)
	t0 = time.Now()
	h, err := s.routeHistory(ctx, tg, apiNow)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d traces of 30 hops: store.Traces %v; routeHistory in all (read, lookup, analyse) %v; %d AS paths, %d changes",
		len(loaded), tRead.Round(time.Millisecond), time.Since(t0).Round(time.Millisecond), len(h.ASPaths), len(h.Changes))
	t0 = time.Now()
	res, body := get(t, s, routesURL("DNS/Quad9"))
	t.Logf("/api/routes: status %d, %v, %d bytes, %d gzipped", res.StatusCode, time.Since(t0).Round(time.Millisecond), len(body), gz(body))
}
