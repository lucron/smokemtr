package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/demo"
	"github.com/lucron/smokemtr/internal/store"
)

// apiNow is the API's clock in the tests, in the middle of a step.
var apiNow = time.Date(2026, 10, 1, 12, 2, 30, 0, time.UTC)

// demoServer serves the demo config with 31 hours of demo data up to apiNow.
func demoServer(t *testing.T) (*Server, *config.Config, *store.Store) {
	t.Helper()
	ctx := context.Background()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "demo.db"), store.Demo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := demo.Fill(ctx, st, cfg, apiNow.Add(-31*time.Hour), apiNow); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Demo: true, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg, st
}

func seriesURL(target, rng string) string {
	return "/api/series?" + url.Values{"target": {target}, "range": {rng}}.Encode()
}

func TestAPITree(t *testing.T) {
	s, _, _ := demoServer(t)
	res, body := get(t, s, "/api/tree")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	var root treeNode
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		t.Fatal(err)
	}
	if root.Key != "" || root.Menu != "Top" || len(root.Children) == 0 {
		t.Errorf("root = %+v", root)
	}
	find := func(key string) *treeNode {
		var walk func(n *treeNode) *treeNode
		walk = func(n *treeNode) *treeNode {
			if n.Key == key {
				return n
			}
			for _, c := range n.Children {
				if f := walk(c); f != nil {
					return f
				}
			}
			return nil
		}
		return walk(&root)
	}
	if n := find("Europe/Germany/Heise"); n == nil || n.Host != "heise.de" || n.Probe != "FPing" ||
		n.Pings != 20 || n.Step != 300 || !n.Trace || n.Children != nil {
		t.Errorf("Heise = %+v", n)
	}
	if n := find("DNSProbes/Quad9"); n == nil || n.Probe != "DNS" || n.Trace {
		t.Errorf("DNSProbes/Quad9 = %+v", n)
	}
	if n := find("Europe"); n == nil || n.Title != "European Connectivity" || n.Host != "" || n.Step != 0 {
		t.Errorf("Europe = %+v", n)
	}
	if len(body) > 30_000 {
		t.Errorf("tree is %d bytes", len(body))
	}
}

func TestAPISeries(t *testing.T) {
	s, _, st := demoServer(t)
	ctx := context.Background()
	for rng, n := range map[string]int{"3h": 36, "30h": 360} {
		res, body := get(t, s, seriesURL("DNS/Quad9", rng))
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", rng, res.StatusCode, body)
		}
		var got series
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		end := apiNow.Unix() / 300 * 300 // 12:00, the current step
		if got.Target != "DNS/Quad9" || got.Range != rng || got.Step != 300 ||
			got.Start != end-int64(n-1)*300 || len(got.Points) != n {
			t.Fatalf("%s: header %+v, %d points", rng, got, len(got.Points))
		}

		// The points decode to exactly what the store holds.
		id, _, _ := st.TargetID(ctx, "DNS/Quad9")
		ps, err := st.Pings(ctx, id, time.Unix(got.Start, 0), time.Unix(end+1, 0))
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != n {
			t.Fatalf("%s: store has %d runs", rng, len(ps))
		}
		for i, p := range ps {
			pt := got.Points[i]
			if len(pt) == 0 || pt[0] != int64(p.Loss) {
				t.Fatalf("%s point %d = %v, want loss %d", rng, i, pt, p.Loss)
			}
			var samples []uint32
			sum := int64(0)
			for _, d := range pt[1:] {
				sum += d
				samples = append(samples, uint32(sum))
			}
			if !slices.Equal(samples, p.Samples) {
				t.Fatalf("%s point %d: samples %v, want %v", rng, i, samples, p.Samples)
			}
		}
	}

	// Full loss is [loss].
	_, body := get(t, s, seriesURL("EdgeCases/dead", "3h"))
	if !strings.Contains(body, `"points":[[20],[20],`) {
		t.Errorf("dead: %.200s", body)
	}
}

func TestAPISeriesGaps(t *testing.T) {
	s, cfg, _ := demoServer(t)
	// Two hours later: the last 24 steps have no data and are null.
	s.opts.Now = func() time.Time { return apiNow.Add(2 * time.Hour) }
	var got series
	_, body := get(t, s, seriesURL("DNS/Quad9", "3h"))
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	nulls := 0
	for _, p := range got.Points {
		if p == nil {
			nulls++
		}
	}
	if nulls != 24 || got.Points[11] == nil || got.Points[12] != nil {
		t.Errorf("%d null points, want the last 24", nulls)
	}

	// A configured target the store has never seen: all null.
	s2, err := New(Options{Config: cfg, Store: openEmptyDemo(t), Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	res, body := get(t, s2, seriesURL("DNS/Quad9", "3h"))
	if res.StatusCode != 200 || !strings.Contains(body, `"points":[null,null,`) {
		t.Errorf("unknown to the store: %d %.120s", res.StatusCode, body)
	}
}

func openEmptyDemo(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "demo.db"), store.Demo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestAPIErrors(t *testing.T) {
	s, _, _ := demoServer(t)
	for _, tc := range []struct {
		path string
		code int
	}{
		{seriesURL("DNS/Quad9", "1y"), 400},
		{seriesURL("DNS/Quad9", ""), 400},
		{"/api/series?target=DNS/Quad9", 400},
		{seriesURL("DNS", "3h"), 404}, // a group
		{seriesURL("nope", "3h"), 404},
		{seriesURL("", "3h"), 404}, // the root
		{"/api/nope", 404},
	} {
		res, body := get(t, s, tc.path)
		if res.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d", tc.path, res.StatusCode, tc.code)
		}
		if tc.code != 404 || strings.HasPrefix(tc.path, "/api/series") {
			if !strings.HasPrefix(body, `{"error":`) || res.Header.Get("Content-Type") != "application/json" {
				t.Errorf("%s: body %q", tc.path, body)
			}
		}
	}

	// Without a data source.
	bare, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/tree", seriesURL("DNS/Quad9", "3h")} {
		if res, _ := get(t, bare, p); res.StatusCode != 503 {
			t.Errorf("no data, %s: status %d, want 503", p, res.StatusCode)
		}
	}
}

// TestAPISeriesBudget checks the design's budget: series JSON for one graph
// at most 20 KB gzipped. It logs the largest series.
func TestAPISeriesBudget(t *testing.T) {
	s, cfg, _ := demoServer(t)
	maxSize, maxKey, raw := 0, "", 0
	for tg := range cfg.Measured() {
		_, body := get(t, s, seriesURL(tg.Path, "30h"))
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
		zw.Write([]byte(body))
		zw.Close()
		if buf.Len() > maxSize {
			maxSize, maxKey, raw = buf.Len(), tg.Path, len(body)
		}
	}
	t.Logf("largest 30h series: %s, %d bytes, %d gzipped", maxKey, raw, maxSize)
	if maxSize > 20_000 {
		t.Errorf("%s: 30h series is %d bytes gzipped, budget 20000", maxKey, maxSize)
	}
}

func traceURL(target string, ts int64) string {
	return "/api/trace?" + url.Values{"target": {target}, "ts": {strconv.FormatInt(ts, 10)}}.Encode()
}

func tHop(addr, name string, asn, sent, recv int, best, avg, worst uint32) store.TraceHop {
	h := store.TraceHop{Sent: sent, Recv: recv, Best: best, Avg: avg, Worst: worst, Name: name, ASN: asn}
	if addr != "" {
		h.Addrs = []netip.Addr{netip.MustParseAddr(addr)}
	}
	return h
}

// traceServer serves the demo config over a store with two hand-made traces
// of DNS/Quad9, at tsA and tsA+300.
func traceServer(t *testing.T) (*Server, *store.Store, int64) {
	t.Helper()
	ctx := context.Background()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st := openEmptyDemo(t)
	id, err := st.PutTarget(ctx, "DNS/Quad9", "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	const tsA = 1_760_000_100 // a multiple of 300
	first := store.Trace{TS: time.Unix(tsA, 0), Reached: true, Hops: []store.TraceHop{
		tHop("192.168.0.1", "gateway.lan", 0, 10, 10, 300, 400, 900),
		{Sent: 10},
		tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8000, 9000, 12000),
	}}
	second := store.Trace{TS: time.Unix(tsA+300, 0), Reached: true, Hops: []store.TraceHop{
		tHop("192.168.0.1", "gateway.lan", 0, 10, 9, 310, 410, 950),
		tHop("2001:db8::1", "v6.example", 64500, 10, 8, 1000, 1500, 2500),
		tHop("::ffff:198.51.100.7", "", 0, 10, 0, 0, 0, 0),
		tHop("9.9.9.9", "dns9.quad9.net", 19281, 10, 10, 8100, 9100, 12100),
	}}
	if err := st.AddTraces(ctx, id, []store.Trace{first, second}); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s, st, tsA
}

func TestAPITrace(t *testing.T) {
	s, _, tsA := traceServer(t)

	// The later trace: names and ASNs from addrs, IPv6 and a mapped IPv4
	// address as text, and the earlier trace as prev.
	res, body := get(t, s, traceURL("DNS/Quad9", tsA+300))
	want := `{"target":"DNS/Quad9","ts":1760000400,"reached":true,"path":2,"hops":[` +
		`{"addrs":[{"addr":"192.168.0.1","name":"gateway.lan","asn":0}],"sent":10,"recv":9,"best":310,"avg":410,"worst":950},` +
		`{"addrs":[{"addr":"2001:db8::1","name":"v6.example","asn":64500}],"sent":10,"recv":8,"best":1000,"avg":1500,"worst":2500},` +
		`{"addrs":[{"addr":"198.51.100.7","name":"","asn":0}],"sent":10,"recv":0,"best":0,"avg":0,"worst":0},` +
		`{"addrs":[{"addr":"9.9.9.9","name":"dns9.quad9.net","asn":19281}],"sent":10,"recv":10,"best":8100,"avg":9100,"worst":12100}],` +
		`"prev":{"ts":1760000100,"path":1,"hops":[["192.168.0.1"],[],["9.9.9.9"]]}}` + "\n"
	if res.StatusCode != 200 || body != want {
		t.Errorf("status %d, body\n%s\nwant\n%s", res.StatusCode, body, want)
	}
	if cc := res.Header.Get("Cache-Control"); cc != "max-age=300" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}

	// The first trace: a silent hop is an empty array, and prev is null.
	res, body = get(t, s, traceURL("DNS/Quad9", tsA))
	want = `{"target":"DNS/Quad9","ts":1760000100,"reached":true,"path":1,"hops":[` +
		`{"addrs":[{"addr":"192.168.0.1","name":"gateway.lan","asn":0}],"sent":10,"recv":10,"best":300,"avg":400,"worst":900},` +
		`{"addrs":[],"sent":10,"recv":0,"best":0,"avg":0,"worst":0},` +
		`{"addrs":[{"addr":"9.9.9.9","name":"dns9.quad9.net","asn":19281}],"sent":10,"recv":10,"best":8000,"avg":9000,"worst":12000}],` +
		`"prev":null}` + "\n"
	if res.StatusCode != 200 || body != want {
		t.Errorf("status %d, body\n%s\nwant\n%s", res.StatusCode, body, want)
	}
}

func TestAPITraceErrors(t *testing.T) {
	s, _, tsA := traceServer(t)
	for _, tc := range []struct {
		name, path string
		code       int
		msg        string
	}{
		{"no ts", "/api/trace?target=DNS/Quad9", 400, "ts"},
		{"empty ts", "/api/trace?target=DNS/Quad9&ts=", 400, "ts"},
		{"ts not a number", "/api/trace?target=DNS/Quad9&ts=soon", 400, "ts"},
		{"ts fractional", "/api/trace?target=DNS/Quad9&ts=1760000100.5", 400, "ts"},
		{"ts negative", "/api/trace?target=DNS/Quad9&ts=-300", 400, "ts"},
		{"ts off the step", traceURL("DNS/Quad9", tsA+1), 400, "step"},
		{"no target", "/api/trace?ts=1760000100", 404, "no such measured target"},
		{"unknown target", traceURL("nope", tsA), 404, "no such measured target"},
		{"group", traceURL("DNS", tsA), 404, "no such measured target"},
		{"no trace at this step", traceURL("DNS/Quad9", tsA+600), 404, "no trace at this step"},
		{"target without row in the store", traceURL("DNS/Quad9", tsA+300*1000), 404, "no trace at this step"},
		{"target never stored", traceURL("DNS/GoogleDNS1", tsA), 404, "no trace at this step"},
	} {
		res, body := get(t, s, tc.path)
		if res.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d", tc.name, res.StatusCode, tc.code)
		}
		if !strings.HasPrefix(body, `{"error":"`) || !strings.Contains(body, tc.msg) ||
			res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: body %q", tc.name, body)
		}
	}

	bare, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := get(t, bare, traceURL("DNS/Quad9", tsA)); res.StatusCode != 503 {
		t.Errorf("no data: status %d, want 503", res.StatusCode)
	}
}

// TestAPITraceDemo reads the traces the demo generator stores.
func TestAPITraceDemo(t *testing.T) {
	s, _, st := demoServer(t)
	ctx := context.Background()
	id, _, _ := st.TargetID(ctx, "Europe/Germany/Heise")
	end := apiNow.Unix() / 300 * 300
	res, body := get(t, s, traceURL("Europe/Germany/Heise", end))
	var got traceAnswer
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("status %d: %.200s", res.StatusCode, body)
	}
	tr, ok, err := st.TraceAt(ctx, id, time.Unix(end, 0))
	if err != nil || !ok || got.Path != tr.PathID || len(got.Hops) != len(tr.Hops) || got.Prev == nil {
		t.Errorf("answer %+v does not match the store (%v, %v)", got, ok, err)
	}
	if last := got.Hops[len(got.Hops)-1]; len(last.Addrs) != 1 || last.Addrs[0].Name != "heise.de" {
		t.Errorf("destination hop = %+v", last)
	}
	// A target without traces (trace = none) has no trace to show.
	if res, _ := get(t, s, traceURL("DNSProbes/Quad9", end)); res.StatusCode != 404 {
		t.Errorf("DNSProbes/Quad9: status %d, want 404", res.StatusCode)
	}
}

// TestAPITraceBudget: a trace of 30 hops with 60-character names, and the
// same for prev, stays under 4 KB gzipped.
func TestAPITraceBudget(t *testing.T) {
	ctx := context.Background()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st := openEmptyDemo(t)
	id, err := st.PutTarget(ctx, "DNS/Quad9", "9.9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	const tsA = 1_760_000_100
	build := func(ts int64, variant int) store.Trace {
		tr := store.Trace{TS: time.Unix(ts, 0), Reached: true}
		for i := range 30 {
			// Pseudo-random digits keep the names from compressing better
			// than real ones would.
			x := uint32(i*7919+variant*104729) * 2654435761
			name := fmt.Sprintf("ae%d-%d.cr%d.%08x.pop%02d.backbone.carrier-%d.example.net", i, i*3, i%5, x, i, variant)
			name = (name + strings.Repeat("x", 60))[:60]
			addr := netip.AddrFrom4([4]byte{203, 0, byte(113 + variant), byte(i + 1)}).String()
			if i%4 == 3 {
				addr = fmt.Sprintf("2001:db8:%x::%x", x>>16, i+1)
			}
			rtt := uint32(1000 + i*1700 + int(x%900))
			tr.Hops = append(tr.Hops, tHop(addr, name, 64500+i%7, 10, 10-i%3, rtt, rtt+300, rtt+2100+x%5000))
		}
		return tr
	}
	if err := st.AddTraces(ctx, id, []store.Trace{build(tsA, 0), build(tsA+300, 1)}); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	res, body := get(t, s, traceURL("DNS/Quad9", tsA+300))
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	zw.Write([]byte(body))
	zw.Close()
	t.Logf("30-hop trace with 60-character names and prev: %d bytes, %d gzipped", len(body), buf.Len())
	if buf.Len() > 4096 {
		t.Errorf("trace is %d bytes gzipped, budget 4096", buf.Len())
	}
}
