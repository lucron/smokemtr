package demo

import (
	"context"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

func demoConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := Config()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfig(t *testing.T) {
	cfg := demoConfig(t)
	if len(cfg.Warnings) > 0 {
		t.Errorf("warnings: %v", cfg.Warnings)
	}
	var paths []string
	for tg := range cfg.Measured() {
		paths = append(paths, tg.Path)
		if _, ok := bases[tg.Path]; !ok {
			t.Errorf("%s: no base RTT", tg.Path)
		}
		pings := 20
		if tg.HTTP() {
			pings = 5
		}
		if tg.Pings != pings || tg.Step != 300 || tg.Unsupported && tg.Probe.Type != "DNS" {
			t.Errorf("%s: pings %d, step %d", tg.Path, tg.Pings, tg.Step)
		}
	}
	if len(paths) != len(bases) {
		t.Errorf("%d measured targets, %d base RTTs", len(paths), len(bases))
	}
	for p := range profiles {
		if !slices.Contains(paths, p) {
			t.Errorf("profile for unknown target %s", p)
		}
	}
	if tg := cfg.Target("DNSProbes/Quad9"); tg == nil || tg.Probe.Type != "DNS" || tg.Trace != "none" {
		t.Errorf("DNSProbes/Quad9 = %+v", tg)
	}
	if tg := cfg.Target("HTTPS/Video6"); tg == nil || !tg.HTTP() || !tg.IPv6 || tg.URL != "https://video.example/" || tg.Trace != "none" {
		t.Errorf("HTTPS/Video6 = %+v", tg)
	}
	if tg := cfg.Target("HTTPS/Video4"); tg == nil || !tg.HTTP() || tg.IPv6 {
		t.Errorf("HTTPS/Video4 = %+v", tg)
	}
	for _, path := range []string{"HTTPS/AllHTTPS", "HTTPS/VideoCompare", "InternetSites/Compare"} {
		if tg := cfg.Target(path); tg == nil || len(tg.HostRefs) < 2 {
			t.Errorf("%s = %+v", path, tg)
		}
	}
	if tg := cfg.Target("Europe/Germany/Heise"); tg == nil || tg.Trace != "MTR" {
		t.Errorf("Europe/Germany/Heise = %+v", tg)
	}
}

func openDemo(t *testing.T, mode store.Mode) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "demo.db"), mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestFillRefusesLive(t *testing.T) {
	st := openDemo(t, store.Live)
	n, err := Fill(context.Background(), st, demoConfig(t), time.Unix(0, 0), time.Unix(3600, 0))
	if err == nil || n != 0 {
		t.Fatalf("Fill into a live store: %d runs, err %v", n, err)
	}
	if ts, err := st.Targets(context.Background()); err != nil || len(ts) != 0 {
		t.Errorf("live store touched: targets %v, err %v", ts, err)
	}
}

func TestFill(t *testing.T) {
	ctx := context.Background()
	cfg, st := demoConfig(t), openDemo(t, store.Demo)
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	targets := len(bases)

	n, err := Fill(ctx, st, cfg, day, day.Add(24*time.Hour-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if n != targets*288 {
		t.Errorf("first fill: %d runs, want %d", n, targets*288)
	}
	// Idempotent; a later end adds only the new steps; an unaligned start is
	// rounded up to the next step.
	if n, err := Fill(ctx, st, cfg, day, day.Add(24*time.Hour-time.Second)); err != nil || n != 0 {
		t.Errorf("second fill: %d runs, err %v", n, err)
	}
	if n, err := Fill(ctx, st, cfg, day.Add(time.Second), day.Add(25*time.Hour)); err != nil || n != targets*13 {
		t.Errorf("extending fill: %d runs, err %v; want %d", n, err, targets*13)
	}

	ids := map[string]int64{}
	all, err := st.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range all {
		ids[tg.Key] = tg.ID
	}
	runs := func(key string) []store.Ping {
		t.Helper()
		ps, err := st.Pings(ctx, ids[key], day, day.Add(24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != 288 {
			t.Fatalf("%s: %d runs, want 288", key, len(ps))
		}
		return ps
	}

	// A normal target: medians around its base, little loss.
	var medians []uint32
	loss := 0
	for _, p := range runs("DNS/Quad9") {
		if m, ok := p.Median(); ok {
			medians = append(medians, m)
		}
		loss += p.Loss
	}
	slices.Sort(medians)
	if m := medians[len(medians)/2]; m < 9_000 || m > 11_000 {
		t.Errorf("DNS/Quad9: median of medians %d µs, want about 9 ms", m)
	}
	if loss > 288*20/20 {
		t.Errorf("DNS/Quad9: %d of %d pings lost", loss, 288*20)
	}

	for _, p := range runs("EdgeCases/dead") {
		if p.Loss != 20 || len(p.Samples) != 0 {
			t.Fatalf("dead at %v: loss %d, %d samples", p.TS, p.Loss, len(p.Samples))
		}
	}
	for _, p := range runs("EdgeCases/outage") {
		if p.TS.UTC().Hour() == 3 && p.Loss != 20 {
			t.Errorf("outage at %v: loss %d", p.TS, p.Loss)
		}
	}
	lossy := 0
	for _, p := range runs("EdgeCases/lossy") {
		lossy += p.Loss
		if p.Loss+len(p.Samples) != 20 {
			t.Fatalf("lossy at %v: %d + %d pings", p.TS, p.Loss, len(p.Samples))
		}
	}
	if lossy < 288*2 {
		t.Errorf("lossy: only %d pings lost", lossy)
	}
}

func TestGeneratorDeterministic(t *testing.T) {
	cfg := demoConfig(t)
	g := newGenerator(cfg.Target("EdgeCases/flap"))
	a, b := g.ping(1_760_000_100), g.ping(1_760_000_100)
	if !a.TS.Equal(b.TS) || a.Loss != b.Loss || !slices.Equal(a.Samples, b.Samples) {
		t.Errorf("two runs for the same step differ: %v, %v", a, b)
	}
	if g.path(0) == g.path(600) {
		t.Error("flap: same path 10 minutes apart")
	}
}

func targetIDs(t *testing.T, st *store.Store) map[string]int64 {
	t.Helper()
	all, err := st.Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, tg := range all {
		ids[tg.Key] = tg.ID
	}
	return ids
}

func TestFillTraces(t *testing.T) {
	ctx := context.Background()
	cfg, st := demoConfig(t), openDemo(t, store.Demo)
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := day.Add(24 * time.Hour)
	if _, err := Fill(ctx, st, cfg, day, end.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	ids := targetIDs(t, st)
	traces := func(key string) []store.Trace {
		t.Helper()
		ts, err := st.Traces(ctx, ids[key], day, end)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}

	// Every traced target has a trace per step, at the step of its ping run;
	// targets with trace = none have none.
	for tg := range cfg.Measured() {
		ts := traces(tg.Path)
		if tg.Trace == "none" {
			if len(ts) != 0 {
				t.Errorf("%s: %d traces, want none", tg.Path, len(ts))
			}
			continue
		}
		if len(ts) != 288 {
			t.Errorf("%s: %d traces, want 288", tg.Path, len(ts))
			continue
		}
		pings, err := st.Pings(ctx, ids[tg.Path], day, end)
		if err != nil {
			t.Fatal(err)
		}
		for i, tr := range ts {
			p := pings[i]
			if !tr.TS.Equal(p.TS) {
				t.Fatalf("%s: trace at %v, ping at %v", tg.Path, tr.TS, p.TS)
			}
			dest := tr.Hops[len(tr.Hops)-1]
			if len(tr.Hops) < 3 || len(dest.Addrs) != 1 && len(p.Samples) > 0 || dest.Sent != 10 {
				t.Fatalf("%s at %v: bad destination hop %+v of %d hops", tg.Path, tr.TS, dest, len(tr.Hops))
			}
			// The destination follows the ping run: lost entirely or not.
			if tr.Reached != (dest.Recv > 0) || len(p.Samples) == 0 && tr.Reached {
				t.Fatalf("%s at %v: reached %v, ping loss %d, dest recv %d", tg.Path, tr.TS, tr.Reached, p.Loss, dest.Recv)
			}
			if m, ok := p.Median(); ok && dest.Recv == 10 && (dest.Avg < m/2 || dest.Avg > m*2) {
				t.Fatalf("%s at %v: destination avg %d µs, ping median %d µs", tg.Path, tr.TS, dest.Avg, m)
			}
		}
	}

	// A normal route: names and AS numbers in addrs, a silent hop, the
	// destination named after the host.
	ts := traces("Europe/Germany/Heise")
	hops := ts[100].Hops
	if len(hops) < 6 {
		t.Fatalf("Heise: %d hops", len(hops))
	}
	star := 0
	for _, h := range hops {
		if len(h.Addrs) == 0 {
			star++
			if h.Recv != 0 || h.Sent != 10 {
				t.Errorf("silent hop = %+v", h)
			}
		}
	}
	infos, err := st.AddrInfos(ctx, []netip.Addr{netip.MustParseAddr("192.168.0.1"), hops[len(hops)-1].Addrs[0], hops[1].Addrs[0]})
	if err != nil {
		t.Fatal(err)
	}
	if i := infos[netip.MustParseAddr("192.168.0.1")]; i.Name != "gateway.lan" || i.ASN != 0 {
		t.Errorf("first hop info = %+v", i)
	}
	if i := infos[hops[1].Addrs[0]]; i.Name != "bras1.isp.example" || i.ASN != 64500 {
		t.Errorf("second hop info = %+v", i)
	}
	if i := infos[hops[len(hops)-1].Addrs[0]]; i.Name != "heise.de" || i.ASN < 64510 || i.ASN > 64539 {
		t.Errorf("destination info = %+v", i)
	}
	if star == 0 && newGenerator(cfg.Target("Europe/Germany/Heise")).path(ts[100].TS.Unix()) == 0 {
		t.Error("route 0 has no silent hop")
	}

	// Short routes (ISP) are three hops; an IPv4 host is the destination.
	rk := traces("ISP/gateway")
	if n := len(rk[0].Hops); n < 3 || n > 4 {
		t.Errorf("ISP/gateway: %d hops", n)
	}
	if a := rk[0].Hops[len(rk[0].Hops)-1].Addrs[0]; a != netip.MustParseAddr("198.51.100.10") {
		t.Errorf("ISP/gateway destination = %v", a)
	}

	// A dead target: nothing answers beyond the third hop.
	for _, tr := range traces("EdgeCases/dead") {
		if tr.Reached {
			t.Fatalf("dead reached at %v", tr.TS)
		}
		for k, h := range tr.Hops {
			if k > 2 && (h.Recv != 0 || len(h.Addrs) != 0) || k == 0 && h.Recv == 0 {
				t.Fatalf("dead at %v: hop %d recv %d", tr.TS, k+1, h.Recv)
			}
		}
	}
	// Full-loss steps of a normal target are traces that did not reach.
	unreached := 0
	for _, tr := range traces("EdgeCases/outage") {
		if !tr.Reached {
			unreached++
		}
	}
	if unreached < 12 {
		t.Errorf("outage: %d traces did not reach the destination, want at least the hour of the outage", unreached)
	}
}

func TestTraceDeterministic(t *testing.T) {
	cfg := demoConfig(t)
	for _, key := range []string{"AWS/ap-southeast-2", "EdgeCases/flap", "ISP/decix", "EdgeCases/dead"} {
		g := newGenerator(cfg.Target(key))
		ts := int64(1_760_000_100)
		a, b := g.traceAt(ts, g.ping(ts)), g.traceAt(ts, g.ping(ts))
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s: two traces for the same step differ", key)
		}
	}
}

// TestFillBackfillsTraces: a database with ten days of pings but no traces
// (made before traces existed) gets the traces, and nothing else changes.
func TestFillBackfillsTraces(t *testing.T) {
	ctx := context.Background()
	cfg, st := demoConfig(t), openDemo(t, store.Demo)
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(History)
	tg := cfg.Target("Europe/Germany/Heise")
	id, err := st.PutTarget(ctx, tg.Path, tg.Host)
	if err != nil {
		t.Fatal(err)
	}
	g := newGenerator(tg)
	var ps []store.Ping
	for ts := from.Unix(); ts <= to.Unix(); ts += 300 {
		ps = append(ps, g.ping(ts))
	}
	if err := st.AddPings(ctx, id, ps); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.LastTrace(ctx, id); ok {
		t.Fatal("traces before Fill")
	}

	if _, err := Fill(ctx, st, cfg, from, to); err != nil {
		t.Fatal(err)
	}
	trs, err := st.Traces(ctx, id, from, to.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(trs) != len(ps) || !trs[0].TS.Equal(ps[0].TS) || !trs[len(trs)-1].TS.Equal(ps[len(ps)-1].TS) {
		t.Fatalf("%d traces for %d pings", len(trs), len(ps))
	}
	got, err := st.Pings(ctx, id, from, to.Add(time.Second))
	if err != nil || len(got) != len(ps) {
		t.Errorf("pings after backfill: %d, %v", len(got), err)
	}

	// A second fill adds nothing; a longer one extends traces from the last.
	if _, err := Fill(ctx, st, cfg, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := Fill(ctx, st, cfg, from, to.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, ok, err := st.LastTrace(ctx, id)
	if err != nil || !ok || !last.Equal(to.Add(time.Hour)) {
		t.Errorf("last trace %v, %v, %v; want %v", last, ok, err, to.Add(time.Hour))
	}
}

// TestFillHistory fills the whole demo tree over History as a fresh start
// does. It logs how long that takes and the size of the database, and checks
// that a target's traces that reached the destination have at most 3
// distinct paths: the usual route, another transit and the same AS through
// another router (a full loss adds one with silent hops), and that no two
// targets share a destination or edge address.
func TestFillHistory(t *testing.T) {
	ctx := context.Background()
	cfg, st := demoConfig(t), openDemo(t, store.Demo)
	to := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	from := to.Add(-History)
	begin := time.Now()
	runs, err := Fill(ctx, st, cfg, from, to)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Fill of %d targets over %v: %d runs in %v", len(bases), History, runs, time.Since(begin).Round(time.Millisecond))

	ids := targetIDs(t, st)
	allPaths := map[int64]bool{}
	byName := map[netip.Addr]map[string]bool{}
	for tg := range cfg.Measured() {
		trs, err := st.Traces(ctx, ids[tg.Path], from, to.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if tg.Trace == "none" {
			if len(trs) != 0 {
				t.Errorf("%s: %d traces", tg.Path, len(trs))
			}
			continue
		}
		if len(trs) != 10*288+1 {
			t.Errorf("%s: %d traces, want %d", tg.Path, len(trs), 10*288+1)
		}
		distinct := map[int64]bool{}
		for _, tr := range trs {
			if tr.Reached {
				distinct[tr.PathID] = true
			}
			allPaths[tr.PathID] = true
		}
		if len(distinct) > 3 {
			t.Errorf("%s: %d distinct paths, want at most 3", tg.Path, len(distinct))
		}
		d := newGenerator(tg).route(0)
		for _, a := range d[len(d)-2:] {
			if byName[a.addr] == nil {
				byName[a.addr] = map[string]bool{}
			}
			byName[a.addr][a.name] = true
		}
	}
	for a, names := range byName {
		if len(names) > 1 {
			t.Errorf("address %v shared by %v", a, names)
		}
	}
	t.Logf("%d distinct paths in all", len(allPaths))
	for _, key := range []string{"EdgeCases/flap", "AWS/ap-southeast-2", "ISP/gateway"} {
		spans, err := st.PathSpans(ctx, ids[key], from, to.Add(time.Second))
		if err != nil || len(spans) == 0 {
			t.Errorf("%s: spans %v, %v", key, spans, err)
		}
	}
}

func TestConfigText(t *testing.T) {
	// The demo config must stay a plain SmokePing config.
	text := configText()
	for _, s := range []string{"*** Targets ***", "\n+ ISP\n", "\n++ Germany\n", "\n+++ Heise\n", "host = 8.8.8.8\n"} {
		if !strings.Contains(text, s) {
			t.Errorf("config lacks %q", s)
		}
	}
}

// HTTP runs are deterministic, their totals are the sums of their phases, and
// Video6 is slower than Video4 in TLS and wait in the evening.
func TestHTTPRuns(t *testing.T) {
	cfg := demoConfig(t)
	v4, v6 := newGenerator(cfg.Target("HTTPS/Video4")), newGenerator(cfg.Target("HTTPS/Video6"))
	ts := int64(1_760_000_100)
	a := v6.ping(ts)
	if !reflect.DeepEqual(a, v6.ping(ts)) {
		t.Error("two runs for the same step differ")
	}
	if a.HTTP == nil || a.Loss+len(a.Samples) != 5 || a.HTTP.Status != 200 || a.HTTP.TLS != 0x0304 {
		t.Fatalf("run %+v, %+v", a, a.HTTP)
	}
	var sumTotals, sumPhases uint64
	for i, v := range a.Samples {
		sumTotals += uint64(v)
		for _, p := range a.HTTP.Phases {
			sumPhases += uint64(p[i])
		}
	}
	if sumTotals != sumPhases {
		t.Errorf("totals %d µs, phases %d µs", sumTotals, sumPhases)
	}
	// 18:00 UTC is evening in the generator's local time, 04:00 is not.
	medians := func(g generator, hour int) [store.NumPhases]uint32 {
		var ps []store.Ping
		for d := range 10 {
			at := time.Date(2026, 10, 1+d, hour, 0, 0, 0, time.UTC)
			ps = append(ps, g.ping(at.Unix()))
		}
		r := store.Summarize(ps[0].TS, ps, nil)
		if r.Phases == nil {
			t.Fatal("no phases")
		}
		return *r.Phases
	}
	for _, i := range []int{1, 2} {
		if four, six := medians(v4, 18), medians(v6, 18); six[i] < four[i]*3/2 {
			t.Errorf("evening phase %d: IPv6 %d µs, IPv4 %d µs", i, six[i], four[i])
		}
		if four, six := medians(v4, 4), medians(v6, 4); six[i] > four[i]*3/2 {
			t.Errorf("night phase %d: IPv6 %d µs, IPv4 %d µs", i, six[i], four[i])
		}
	}
}
