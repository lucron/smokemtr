package route

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type fileTrace struct {
	TS      int64      `json:"ts"`
	Reached bool       `json:"reached"`
	Hops    [][]string `json:"hops"`
}

type testFile struct {
	Traces []fileTrace `json:"traces"`
	Addrs  map[string]struct {
		Name string `json:"name"`
		ASN  int    `json:"asn"`
	} `json:"addrs"`
}

type wantChange struct {
	TS     int64  `json:"ts"`
	Kind   string `json:"kind"`
	TTLs   []int  `json:"ttls"`
	ASPath []int  `json:"aspath"`
}

func TestRealData(t *testing.T) {
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test data: %v", err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, ".changes.json") {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		t.Run(name, func(t *testing.T) {
			var tf testFile
			readJSON(t, f, &tf)
			var want []wantChange
			readJSON(t, strings.TrimSuffix(f, ".json")+".changes.json", &want)

			var traces []Trace
			for _, ft := range tf.Traces {
				tr := Trace{TS: time.Unix(ft.TS, 0), Reached: ft.Reached}
				for _, h := range ft.Hops {
					var as []netip.Addr
					for _, a := range h {
						as = append(as, netip.MustParseAddr(a))
					}
					tr.Hops = append(tr.Hops, as)
				}
				traces = append(traces, tr)
			}
			info := func(a netip.Addr) (string, int) {
				i := tf.Addrs[a.String()]
				return i.Name, i.ASN
			}
			res := Analyze(traces, info, traces[0].TS)
			if len(res.Steps) != len(traces) {
				t.Errorf("%d steps for %d traces", len(res.Steps), len(traces))
			}
			type got struct {
				TS     int64
				Kind   string
				TTLs   []int
				ASPath []int
			}
			var gs, ws []got
			for _, c := range res.Changes {
				g := got{TS: c.TS.Unix(), Kind: c.Kind}
				if c.Kind == KindIP {
					for _, h := range c.Hops {
						g.TTLs = append(g.TTLs, h.TTL)
					}
					slices.Sort(g.TTLs)
					g.TTLs = slices.Compact(g.TTLs)
				} else {
					g.ASPath = res.ASPaths[c.To]
				}
				gs = append(gs, g)
			}
			for _, w := range want {
				ws = append(ws, got{w.TS, w.Kind, w.TTLs, w.ASPath})
			}
			if !reflect.DeepEqual(gs, ws) {
				t.Errorf("changes\n got %+v\nwant %+v", gs, ws)
			}
		})
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// Synthetic cases. Addresses are named by their AS: "1.a" is router a in
// AS 1; the destination is "9.d" in AS 9.

var t0 = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

func info(a netip.Addr) (string, int) {
	return a.String(), int(a.As4()[0])
}

// tr makes a trace at t0+h hours (fractional) from hops written as
// "asn.id" (the address is asn.0.0.id), "-" for a silent hop and "x.id" for
// an address without an AS.
func tr(h float64, reached bool, hops ...string) Trace {
	t := Trace{TS: t0.Add(time.Duration(h * float64(time.Hour))), Reached: reached}
	for _, s := range hops {
		if s == "-" {
			t.Hops = append(t.Hops, nil)
			continue
		}
		asn, id, _ := strings.Cut(s, ".")
		if asn == "x" {
			asn = "0"
		}
		t.Hops = append(t.Hops, []netip.Addr{netip.MustParseAddr(asn + ".0.0." + id)})
	}
	return t
}

// series makes a trace every 5 minutes for the given hours, with the hops
// chosen by f.
func series(from, to float64, f func(i int) []string) []Trace {
	var ts []Trace
	for i, h := 0, from; h < to; i, h = i+1, h+5.0/60 {
		ts = append(ts, tr(h, true, f(i)...))
	}
	return ts
}

func kinds(r Result) string {
	var s []string
	for _, c := range r.Changes {
		s = append(s, c.Kind+"@"+c.TS.Sub(t0).String())
	}
	return strings.Join(s, " ")
}

func TestASPathChange(t *testing.T) {
	base := []string{"1.1", "2.1", "9.1"}
	var ts []Trace
	ts = append(ts, series(0, 8, func(int) []string { return base })...)
	ts = append(ts, tr(8, true, "1.1", "3.1", "9.1"))         // new AS path: change
	ts = append(ts, tr(8+5.0/60, true, "1.1", "3.1", "9.1"))  // same again: known now
	ts = append(ts, tr(8+10.0/60, true, "1.1", "2.1", "9.1")) // back to a known one
	r := Analyze(ts, info, t0)
	if got := kinds(r); got != "as@8h0m0s" {
		t.Fatalf("changes %q", got)
	}
	c := r.Changes[0]
	if len(c.Hops) != 1 || c.Hops[0].TTL != 2 || c.Hops[0].Addr.String() != "3.0.0.1" || c.Hops[0].ASN != 3 {
		t.Errorf("hops %+v", c.Hops)
	}
	if !reflect.DeepEqual(r.ASPaths, [][]int{{1, 2, 9}, {1, 3, 9}}) {
		t.Errorf("aspaths %v", r.ASPaths)
	}
	if c.From != 0 || c.To != 1 {
		t.Errorf("from %d to %d", c.From, c.To)
	}
	last := r.Steps[len(r.Steps)-1]
	if last.Path != 0 {
		t.Errorf("last step shows path %d", last.Path)
	}
}

func TestASPathChangeListsEveryNewAddress(t *testing.T) {
	ts := series(0, 8, func(int) []string { return []string{"1.1", "2.1", "9.1"} })
	// The new AS path also has a new router in the known AS 1 and one
	// without an AS; both count for an AS path change.
	ts = append(ts, tr(8, true, "1.2", "x.5", "3.1", "9.1"))
	r := Analyze(ts, info, t0)
	if len(r.Changes) != 1 || r.Changes[0].Kind != KindAS || len(r.Changes[0].Hops) != 3 {
		t.Fatalf("%+v", r.Changes)
	}
	// The destination 9.1 is known: the new hops are 1.2, x.5 and 3.1.
}

func TestAlternationIsNoChange(t *testing.T) {
	a := []string{"1.1", "2.1", "9.1"}
	b := []string{"1.1", "3.1", "9.1"}
	// Both AS paths are known within the first hours; later alternation is
	// ECMP.
	ts := series(0, 30, func(i int) []string {
		if i%2 == 0 {
			return a
		}
		return b
	})
	r := Analyze(ts, info, t0)
	if len(r.Changes) != 0 {
		t.Errorf("changes %s", kinds(r))
	}
}

func TestIPOnlyChange(t *testing.T) {
	base := []string{"1.1", "2.1", "9.1"}
	ts := series(0, 8, func(int) []string { return base })
	ts = append(ts, tr(8, true, "1.1", "2.7", "9.1")) // new router in AS 2
	ts = append(ts, tr(8+5.0/60, true, "1.1", "2.7", "9.1"))
	r := Analyze(ts, info, t0)
	if got := kinds(r); got != "ip@8h0m0s" {
		t.Fatalf("changes %q", got)
	}
	c := r.Changes[0]
	if c.From != 0 || c.To != 0 || len(c.Hops) != 1 || c.Hops[0].TTL != 2 {
		t.Errorf("%+v", c)
	}
}

func TestIPOnlyExclusions(t *testing.T) {
	base := []string{"1.1", "2.1", "9.1"}
	ts := series(0, 8, func(int) []string { return base })
	ts = append(ts, tr(8, true, "1.1", "2.1", "x.1", "9.2"))  // no AS, destination AS: nothing
	ts = append(ts, tr(8.1, true, "1.1", "2.1", "-", "9.3"))  // silent hop, destination AS
	ts = append(ts, tr(8.2, false, "1.1", "2.1", "9.4", "-")) // not reached: still the destination AS
	r := Analyze(ts, info, t0)
	if len(r.Changes) != 0 {
		t.Errorf("changes %s", kinds(r))
	}
}

func TestSilentHopsNeverCount(t *testing.T) {
	ts := series(0, 8, func(int) []string { return []string{"1.1", "2.1", "9.1"} })
	ts = append(ts, tr(8, true, "1.1", "-", "2.1", "9.1"), tr(8.2, true, "1.1", "2.1", "9.1", "-"))
	if r := Analyze(ts, info, t0); len(r.Changes) != 0 {
		t.Errorf("changes %s", kinds(r))
	}
}

func TestWarmUp(t *testing.T) {
	// Everything is new in the first 6 h: no change, however new.
	i := 0
	ts := series(0, 5.9, func(int) []string { i++; return []string{"1.1", "2." + string(rune('0'+i%10)), "9.1"} })
	ts = append(ts, tr(5.95, true, "1.1", "5.5", "9.1"))
	if r := Analyze(ts, info, t0); len(r.Changes) != 0 {
		t.Errorf("changes in the warm-up: %s", kinds(r))
	}
	// The first trace at least 6 h after the first is checked.
	ts = []Trace{tr(0, true, "1.1", "2.1", "9.1"), tr(6, true, "1.1", "2.7", "9.1"), tr(6.1, true, "1.1", "2.8", "9.1")}
	if r := Analyze(ts, info, t0); kinds(r) != "ip@6h0m0s ip@6h6m0s" {
		t.Errorf("changes %q", kinds(r))
	}
	// Just under 6 h is not enough.
	ts = []Trace{tr(0, true, "1.1", "2.1", "9.1"), tr(5.99, true, "1.1", "5.5", "9.1")}
	if r := Analyze(ts, info, t0); len(r.Changes) != 0 {
		t.Errorf("changes %q", kinds(r))
	}
}

func TestGapOver24h(t *testing.T) {
	// After a gap longer than the lookback there is nothing to compare with:
	// warm-up again, and the old paths are forgotten.
	ts := series(0, 8, func(int) []string { return []string{"1.1", "2.1", "9.1"} })
	ts = append(ts, tr(40, true, "1.1", "3.1", "9.1"))   // alone: not checked
	ts = append(ts, tr(40.1, true, "1.1", "3.2", "9.1")) // 0.1 h of history: not checked
	ts = append(ts, tr(46.2, true, "1.1", "2.1", "9.1")) // 2.1 is forgotten, but the first trace after the gap is 6.2 h back: AS path 1,2,9 is unknown
	r := Analyze(ts, info, t0.Add(40*time.Hour))
	if got := kinds(r); got != "as@46h12m0s" {
		t.Errorf("changes %q", got)
	}
	if len(r.Steps) != 3 {
		t.Errorf("%d steps from the cut", len(r.Steps))
	}
}

func TestReachedWithSilentLastHop(t *testing.T) {
	ts := series(0, 8, func(int) []string { return []string{"1.1", "2.1", "9.1"} })
	// Reached, but the last hop did not answer: no own AS path, so the path
	// through AS 3 is neither a change nor shown.
	ts = append(ts, tr(8, true, "1.1", "3.1", "-"))
	r := Analyze(ts, info, t0)
	if len(r.Changes) != 1 || r.Changes[0].Kind != KindIP {
		t.Fatalf("changes %s", kinds(r))
	}
	if len(r.ASPaths) != 1 || r.Steps[len(r.Steps)-1].Path != 0 {
		t.Errorf("aspaths %v, last step %+v", r.ASPaths, r.Steps[len(r.Steps)-1])
	}
}

func TestCarriedPaths(t *testing.T) {
	// Before the first reached trace there is no AS path; unreached traces
	// carry the previous one.
	ts := []Trace{tr(0, false, "1.1", "-"), tr(0.1, true, "1.1", "2.1", "9.1"), tr(0.2, false, "1.1", "-"), tr(0.3, true, "1.1", "3.1", "9.1")}
	r := Analyze(ts, info, t0)
	var got []int
	for _, s := range r.Steps {
		got = append(got, s.Path)
	}
	if !reflect.DeepEqual(got, []int{-1, 0, 0, 1}) {
		t.Errorf("steps %v", got)
	}
}

func TestLetterOrder(t *testing.T) {
	// 3 is shown by most traces, 2 and 4 (own or carried) tie by first
	// appearance; 5 exists only in the lookback.
	p := func(m string) []string { return []string{"1.1", m + ".1", "9.1"} }
	var ts []Trace
	ts = append(ts, series(0, 4, func(int) []string { return p("5") })...) // lookback only: E=1,5,9
	ts = append(ts, tr(5, true, p("2")...), tr(5.1, true, p("3")...), tr(5.2, true, p("4")...))
	ts = append(ts, tr(5.3, false, "1.1", "-")) // carries 4
	ts = append(ts, tr(5.4, true, p("3")...), tr(5.5, true, p("3")...))
	ts = append(ts, tr(5.6, true, p("2")...))
	from := t0.Add(5 * time.Hour)
	r := Analyze(ts, info, from)
	want := [][]int{{1, 3, 9}, {1, 2, 9}, {1, 4, 9}}
	if !reflect.DeepEqual(r.ASPaths[:3], want) {
		t.Errorf("aspaths %v", r.ASPaths)
	}
	// A new path at 6.5 h comes last: one trace shows it.
	ts = append(ts, tr(6.5, true, p("6")...))
	r = Analyze(ts, info, from)
	if len(r.ASPaths) != 4 || !reflect.DeepEqual(r.ASPaths[3], []int{1, 6, 9}) {
		t.Errorf("aspaths %v", r.ASPaths)
	}
	// The window and its lookback give a path only the lookback shows: the path 5 is
	// listed last when a change refers to it.
	ts = []Trace{}
	ts = append(ts, series(0, 4, func(int) []string { return p("5") })...)
	ts = append(ts, tr(6.5, false, "1.1", "-"))
	ts = append(ts, tr(7, true, p("2")...))
	from = t0.Add(7 * time.Hour)
	r = Analyze(ts, info, from)
	if got := kinds(r); got != "as@7h0m0s" {
		t.Fatalf("changes %q", got)
	}
	if !reflect.DeepEqual(r.ASPaths, [][]int{{1, 2, 9}, {1, 5, 9}}) || r.Changes[0].From != 1 || r.Changes[0].To != 0 {
		t.Errorf("aspaths %v, change %+v", r.ASPaths, r.Changes[0])
	}
	if len(r.Steps) != 1 || r.Steps[0].Path != 0 {
		t.Errorf("steps %+v", r.Steps)
	}
}

func TestNoKnownASPathIsNoASChange(t *testing.T) {
	// Eight hours of traces that never reached: no AS path is known, so the
	// first reached one is no AS path change (its routers are known).
	var ts []Trace
	for h := 0.0; h < 8; h += 5.0 / 60 {
		ts = append(ts, tr(h, false, "1.1", "2.1", "-"))
	}
	ts = append(ts, tr(8, true, "1.1", "2.1", "9.1"))
	if got := kinds(Analyze(ts, info, t0)); got != "" {
		t.Fatalf("changes %q", got)
	}
}
