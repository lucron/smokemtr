package store

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

// day0 is a UTC midnight, the base of the bucket tests. It has the location
// of the times the store returns, so that tests can compare rollups whole.
var day0 = time.Unix(time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC).Unix(), 0)

func run(ts time.Time, loss int, samples ...uint32) Ping {
	return Ping{TS: ts, Loss: loss, Samples: samples}
}

func TestSummarize(t *testing.T) {
	ts := day0
	for _, tc := range []struct {
		name  string
		pings []Ping
		want  Rollup // without TS, Paths and Hops
	}{
		{"no loss, even n", []Ping{run(ts, 0, 1, 3, 5, 7), run(ts, 0, 2, 4, 6, 8)},
			// Pool 1..8, median at index 4. k = 4; index (2q+1)·8/8 = 1, 3, 5, 7.
			Rollup{Runs: 2, Sent: 8, Loss: 0, MedianUS: 5, Quantiles: []uint32{2, 4, 6, 8}}},
		{"partial loss", []Ping{run(ts, 1, 10, 30, 50), run(ts, 3, 20)},
			// Pool 10, 20, 30, 50; median at index 2. k = 2; index 1·4/4 = 1 and 3·4/4 = 3.
			Rollup{Runs: 2, Sent: 8, Loss: 4, MedianUS: 30, Quantiles: []uint32{20, 50}}},
		{"odd n", []Ping{run(ts, 0, 4, 8, 9)},
			// Median at index 1; k = 3; index (2q+1)·3/6 = 0, 1, 2.
			Rollup{Runs: 1, Sent: 3, MedianUS: 8, Quantiles: []uint32{4, 8, 9}}},
		{"single run, one reply", []Ping{run(ts, 19, 77)},
			Rollup{Runs: 1, Sent: 20, Loss: 19, MedianUS: 77, Quantiles: []uint32{77}}},
		{"full loss", []Ping{run(ts, 20), run(ts, 20)},
			Rollup{Runs: 2, Sent: 40, Loss: 40, MedianUS: 0, Quantiles: []uint32{}}},
		{"uneven runs, k rounds up", []Ping{run(ts, 0, 10, 20, 30), run(ts, 3), run(ts, 2, 40, 50)},
			// n = 5 over 3 runs: k = round(1.67) = 2. Median at index 2. Index 1·5/4 = 1 and 3·5/4 = 3.
			Rollup{Runs: 3, Sent: 10, Loss: 5, MedianUS: 30, Quantiles: []uint32{20, 40}}},
		{"uneven runs, k rounds down", []Ping{run(ts, 0, 5), run(ts, 2, 9), run(ts, 2)},
			// n = 2 over 3 runs: k = round(0.67) = 1, index 1·2/2 = 1. Median at index 1.
			Rollup{Runs: 3, Sent: 6, Loss: 4, MedianUS: 9, Quantiles: []uint32{9}}},
		{"k is zero with replies", []Ping{run(ts, 0, 5), run(ts, 3), run(ts, 3)},
			// n = 1 over 3 runs: k = round(0.33) = 0, but the median exists.
			Rollup{Runs: 3, Sent: 7, Loss: 6, MedianUS: 5, Quantiles: []uint32{}}},
		{"k rounds a half up", []Ping{run(ts, 0, 10, 20, 30), run(ts, 0, 40, 50)},
			// n = 5 over 2 runs: k = round(2.5) = 3. Median at index 2. Index 1·5/6 = 0, 3·5/6 = 2, 5·5/6 = 4.
			Rollup{Runs: 2, Sent: 5, Loss: 0, MedianUS: 30, Quantiles: []uint32{10, 30, 50}}},
		{"k rounds a half up, odd n", []Ping{run(ts, 0, 1, 2), run(ts, 0, 3)},
			// n = 3 over 2 runs: k = round(1.5) = 2. Median at index 1. Index 1·3/4 = 0, 3·3/4 = 2.
			Rollup{Runs: 2, Sent: 3, Loss: 0, MedianUS: 2, Quantiles: []uint32{1, 3}}},
		{"no runs", nil, Rollup{Quantiles: []uint32{}}},
	} {
		got := Summarize(ts, tc.pings, nil)
		tc.want.TS = ts
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestSummarizeDoesNotChangeInput(t *testing.T) {
	pings := []Ping{run(day0, 0, 9, 8, 7), run(day0, 0, 1)} // unsorted on purpose
	cp := []Ping{run(day0, 0, 9, 8, 7), run(day0, 0, 1)}
	Summarize(day0, pings, nil)
	if !reflect.DeepEqual(pings, cp) {
		t.Errorf("input changed: %v", pings)
	}
}

// onPath is a trace of the path with the given id and hop statistics.
func onPath(id int64, hops ...TraceHop) Trace {
	return Trace{TS: day0, PathID: id, Reached: true, Hops: hops}
}

func stats(addr string, sent, recv int, best, avg, worst uint32) TraceHop {
	h := TraceHop{Sent: sent, Recv: recv, Best: best, Avg: avg, Worst: worst}
	if addr != "" {
		h.Addrs = addrs(addr)
	}
	return h
}

func TestSummarizePathMix(t *testing.T) {
	var ts []Trace
	for _, id := range []int64{7, 3, 7, 3, 9, 12, 12, 12, 1} {
		ts = append(ts, onPath(id, stats("10.0.0.1", 10, 10, 1, 1, 1)))
	}
	got := Summarize(day0, nil, ts).Paths
	// 12 has three traces; 3 and 7 two each, the lower id first; 1 and 9 one each.
	want := []PathCount{{12, 3}, {3, 2}, {7, 2}, {1, 1}, {9, 1}}
	if !slices.Equal(got, want) {
		t.Errorf("Paths = %v, want %v", got, want)
	}
	if r := Summarize(day0, nil, nil); r.Paths != nil || r.Hops != nil {
		t.Errorf("without traces: paths %v, hops %v", r.Paths, r.Hops)
	}
}

func TestSummarizeHops(t *testing.T) {
	// Path 1: three hops, the last one silent. Path 2 is rarer and ignored.
	t1 := onPath(1,
		stats("10.0.0.1", 10, 10, 1000, 2000, 3000),
		stats("10.0.0.2", 10, 5, 5000, 6000, 9000),
		stats("", 10, 0, 0, 0, 0))
	t2 := onPath(1,
		stats("10.0.0.1", 10, 10, 800, 2500, 4000),
		stats("10.0.0.2", 10, 0, 0, 0, 0), // no replies: its zeros are not a best of 0
		stats("", 10, 0, 0, 0, 0))
	t3 := onPath(2, stats("10.9.9.9", 10, 10, 1, 1, 1))
	got := Summarize(day0, nil, []Trace{t1, t3, t2}).Hops
	want := []TraceHop{
		// Avg = (2000·10 + 2500·10) / 20.
		stats("10.0.0.1", 20, 20, 800, 2250, 4000),
		stats("10.0.0.2", 20, 5, 5000, 6000, 9000),
		stats("", 20, 0, 0, 0, 0),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Hops = %+v\nwant   %+v", got, want)
	}
	// The aggregate does not alias the trace's addresses.
	got[0].Addrs[0] = got[1].Addrs[0]
	if t1.Hops[0].Addrs[0].String() != "10.0.0.1" {
		t.Error("Hops share the trace's address slice")
	}

	// The mean is weighted by replies and rounded half up.
	for _, tc := range []struct {
		a, b       TraceHop
		wantAvg    uint32
		best, wrst uint32
	}{
		{stats("10.0.0.1", 1, 1, 1, 1, 1), stats("10.0.0.1", 1, 1, 2, 2, 2), 2, 1, 2},               // 1.5
		{stats("10.0.0.1", 10, 3, 5, 100, 100), stats("10.0.0.1", 10, 7, 4, 200, 300), 170, 4, 300}, // 1700/10
		{stats("10.0.0.1", 10, 3, 5, 100, 100), stats("10.0.0.1", 10, 2, 4, 101, 300), 100, 4, 300}, // 502/5 = 100.4
	} {
		h := Summarize(day0, nil, []Trace{onPath(5, tc.a), onPath(5, tc.b)}).Hops[0]
		if h.Avg != tc.wantAvg || h.Best != tc.best || h.Worst != tc.wrst {
			t.Errorf("%+v + %+v: avg %d best %d worst %d; want %d %d %d", tc.a, tc.b, h.Avg, h.Best, h.Worst, tc.wantAvg, tc.best, tc.wrst)
		}
	}
	// A dominant path without hops has none, but is not "no traces".
	if h := Summarize(day0, nil, []Trace{onPath(5)}).Hops; h == nil || len(h) != 0 {
		t.Errorf("zero-hop path: Hops = %#v", h)
	}
}

func TestPathMixCodec(t *testing.T) {
	for _, ps := range [][]PathCount{
		nil,
		{{1, 1}},
		{{300, 288}, {2, 287}, {1 << 40, 1}},
	} {
		b := encodePathMix(ps)
		got, err := decodePathMix(b)
		if err != nil || !slices.Equal(got, ps) {
			t.Errorf("round trip of %v via %x = %v, %v", ps, b, got, err)
		}
	}
	if b := encodePathMix(nil); b == nil || len(b) != 0 {
		t.Errorf("no entries encode as %#v, want an empty non-nil blob", b)
	}
	// Hand-encoded: 2 entries, (3, 5) and (200, 1); 200 takes two bytes.
	want := []byte{2, 3, 5, 0xc8, 0x01, 1}
	if b := encodePathMix([]PathCount{{3, 5}, {200, 1}}); !slices.Equal(b, want) {
		t.Errorf("encoded %x, want %x", b, want)
	}
	for name, b := range map[string][]byte{
		"zero entries":     {0},
		"truncated":        {2, 3, 5, 7},
		"missing count":    {1, 3},
		"trailing":         {1, 3, 5, 0},
		"too many":         {200, 1, 1},
		"huge count":       {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 1, 1},
		"zero path id":     {1, 0, 5},
		"zero trace count": {1, 3, 0},
		"bad varint":       {1, 0x80, 0x80},
		"overflowing id":   {1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 1},
	} {
		if got, err := decodePathMix(b); err == nil {
			t.Errorf("%s: decoded %x as %v", name, b, got)
		}
	}
}

// setup returns an open store and a target.
func setup(t *testing.T) (*Store, int64) {
	t.Helper()
	s := open(t, tempDB(t))
	return s, newTarget(t, s, "ISP/decix")
}

// addRuns stores n ping runs every 5 minutes from start; run i has i%3 lost
// pings and samples that depend on i, so that buckets differ.
func addRuns(t *testing.T, s *Store, id int64, start time.Time, n int) []Ping {
	t.Helper()
	var ps []Ping
	for i := range n {
		ts := start.Add(time.Duration(i) * 5 * time.Minute)
		v := uint32(1000 + (ts.Unix()/300*7919)%5000)
		ps = append(ps, run(ts, i%3, v, v+10, v+20, v+500))
	}
	if err := s.AddPings(context.Background(), id, ps); err != nil {
		t.Fatal(err)
	}
	return ps
}

// addTraces stores a trace for each of the runs, alternating between two paths.
func addTraces(t *testing.T, s *Store, id int64, ps []Ping) {
	t.Helper()
	var ts []Trace
	for i, p := range ps {
		tr := route(0, true, "10.0.0.1", "10.0.0.2")
		if i%3 == 2 {
			tr = route(0, true, "10.0.0.1", "10.0.0.3")
		}
		tr.TS = p.TS
		ts = append(ts, tr)
	}
	if err := s.AddTraces(context.Background(), id, ts); err != nil {
		t.Fatal(err)
	}
}

func rollups(t *testing.T, s *Store, id int64, res time.Duration) []Rollup {
	t.Helper()
	rs, err := s.Rollups(context.Background(), id, res, time.Unix(0, 0), time.Unix(1<<40, 0))
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func rollUp(t *testing.T, s *Store, now time.Time) int {
	t.Helper()
	n, err := s.RollUp(context.Background(), now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func starts(rs []Rollup) []time.Duration {
	var d []time.Duration
	for _, r := range rs {
		d = append(d, r.TS.Sub(day0))
	}
	return d
}

func TestRollUpBuckets(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	// Runs from 00:30 to 03:25.
	ps := addRuns(t, s, id, day0.Add(30*time.Minute), 36)
	addTraces(t, s, id, ps)

	// The margin is 5 minutes: hour 0 is complete from 01:05.
	if n := rollUp(t, s, day0.Add(time.Hour+4*time.Minute+59*time.Second)); n != 0 {
		t.Errorf("before the margin: %d buckets added", n)
	}
	if n := rollUp(t, s, day0.Add(time.Hour+5*time.Minute)); n != 1 {
		t.Errorf("at the margin: %d buckets added, want 1", n)
	}
	h := rollups(t, s, id, Hour)
	if len(h) != 1 || !h[0].TS.Equal(day0) || h[0].Runs != 6 {
		t.Fatalf("hour rollups after 01:05: %+v", h)
	}
	if n := rollUp(t, s, day0.Add(4*time.Hour+5*time.Minute)); n != 3 {
		t.Errorf("hours 1 to 3: %d buckets added, want 3", n)
	}
	h = rollups(t, s, id, Hour)
	if got, want := starts(h), []time.Duration{0, time.Hour, 2 * time.Hour, 3 * time.Hour}; !slices.Equal(got, want) {
		t.Fatalf("hour rollups at %v, want %v", got, want)
	}
	if h[0].Runs != 6 || h[1].Runs != 12 || h[3].Runs != 6 {
		t.Errorf("runs per hour: %d, %d, %d", h[0].Runs, h[1].Runs, h[3].Runs)
	}
	// Each bucket is Summarize of its raw data.
	for _, r := range h {
		to := r.TS.Add(time.Hour)
		pings, _ := s.Pings(ctx, id, r.TS, to)
		traces, _ := s.Traces(ctx, id, r.TS, to)
		if want := Summarize(r.TS, pings, traces); !reflect.DeepEqual(r, want) {
			t.Errorf("hour %v:\n got %+v\nwant %+v", r.TS, r, want)
		}
		if len(r.Paths) != 2 || r.Hops == nil || len(r.Hops) != 2 {
			t.Errorf("hour %v: paths %v, hops %v", r.TS, r.Paths, r.Hops)
		}
	}
	if d := rollups(t, s, id, Day); len(d) != 0 {
		t.Errorf("day rollup before the day is over: %+v", d)
	}

	// A second run adds nothing.
	if n := rollUp(t, s, day0.Add(4*time.Hour+5*time.Minute)); n != 0 {
		t.Errorf("second run added %d buckets", n)
	}

	// A gap: runs in hours 6 and 9 only. Hours 4, 5, 7 and 8 get no rows.
	more := addRuns(t, s, id, day0.Add(6*time.Hour), 3)
	more = append(more, addRuns(t, s, id, day0.Add(9*time.Hour+10*time.Minute), 2)...)
	addTraces(t, s, id, more[3:]) // traces only in hour 9
	if n := rollUp(t, s, day0.Add(11*time.Hour)); n != 2 {
		t.Errorf("gap: %d buckets added, want 2", n)
	}
	h = rollups(t, s, id, Hour)
	if got, want := starts(h), []time.Duration{0, time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 9 * time.Hour}; !slices.Equal(got, want) {
		t.Errorf("hour rollups at %v, want %v", got, want)
	}
	if last := h[4]; len(last.Paths) != 0 || last.Hops != nil {
		t.Errorf("hour 6 has no traces, got paths %v, hops %v", last.Paths, last.Hops)
	}
	if last := h[5]; len(last.Paths) == 0 {
		t.Errorf("hour 9 has traces, got none")
	}

	// A bucket with traces but no runs has no row.
	if err := s.AddTraces(ctx, id, []Trace{func() Trace {
		tr := route(0, true, "10.0.0.1")
		tr.TS = day0.Add(13*time.Hour + 5*time.Minute)
		return tr
	}()}); err != nil {
		t.Fatal(err)
	}
	if n := rollUp(t, s, day0.Add(15*time.Hour)); n != 0 {
		t.Errorf("traces without runs: %d buckets added", n)
	}

	// The day, from the raw data. It is complete at 24:05.
	if n := rollUp(t, s, day0.Add(24*time.Hour+4*time.Minute)); n != 0 {
		t.Errorf("day before the margin: %d buckets added", n)
	}
	if n := rollUp(t, s, day0.Add(24*time.Hour+5*time.Minute)); n != 1 {
		t.Errorf("day: %d buckets added, want 1", n)
	}
	d := rollups(t, s, id, Day)
	pings, _ := s.Pings(ctx, id, day0, day0.Add(Day))
	traces, _ := s.Traces(ctx, id, day0, day0.Add(Day))
	if want := Summarize(day0, pings, traces); len(d) != 1 || !reflect.DeepEqual(d[0], want) {
		t.Errorf("day rollup:\n got %+v\nwant %+v", d, want)
	}
	if d[0].Runs != 36+3+2 {
		t.Errorf("day has %d runs, want %d", d[0].Runs, 36+3+2)
	}
	// Every bucket starts on a UTC boundary.
	for _, r := range append(h, d...) {
		if r.TS.Unix()%3600 != 0 {
			t.Errorf("bucket at %v is not aligned", r.TS)
		}
	}

	// Resuming: new runs on the next day are rolled up after the existing ones.
	addRuns(t, s, id, day0.Add(Day+2*time.Hour), 4)
	if n := rollUp(t, s, day0.Add(2*Day+6*time.Hour)); n != 2 {
		t.Errorf("next day: %d buckets added, want 1 hour and 1 day", n)
	}
	if h := rollups(t, s, id, Hour); len(h) != 7 || !h[6].TS.Equal(day0.Add(Day+2*time.Hour)) {
		t.Errorf("hour rollups: %v", starts(h))
	}
	if d := rollups(t, s, id, Day); len(d) != 2 || !d[1].TS.Equal(day0.Add(Day)) {
		t.Errorf("day rollups: %v", starts(d))
	}
}

func TestRollUpTargets(t *testing.T) {
	ctx := context.Background()
	s, a := setup(t)
	b := newTarget(t, s, "other")
	empty := newTarget(t, s, "empty")
	addRuns(t, s, a, day0, 12)
	addRuns(t, s, b, day0.Add(Day), 12)
	if n := rollUp(t, s, day0.Add(3*Day)); n != 4 {
		t.Errorf("%d buckets added, want an hour and a day for each of two targets", n)
	}
	for id, want := range map[int64]time.Duration{a: 0, b: Day} {
		if h := rollups(t, s, id, Hour); len(h) != 1 || h[0].TS.Sub(day0) != want {
			t.Errorf("target %d: hours %v, want one at %v", id, starts(h), want)
		}
	}
	if h := rollups(t, s, empty, Hour); len(h) != 0 {
		t.Errorf("target without data: %v", h)
	}
	// Rows of the other target and resolution are not mixed up.
	if rs, err := s.Rollups(ctx, a, Day, day0.Add(Day), day0.Add(2*Day)); err != nil || len(rs) != 0 {
		t.Errorf("target a on day 1: %v, %v", rs, err)
	}
	if _, err := s.Rollups(ctx, a, 2*time.Hour, day0, day0); err == nil {
		t.Error("resolution of 2 h accepted")
	}
}

func TestRollUpFullLossBucket(t *testing.T) {
	s, id := setup(t)
	var ps []Ping
	for i := range 12 {
		ps = append(ps, run(day0.Add(time.Duration(i)*5*time.Minute), 20))
	}
	if err := s.AddPings(context.Background(), id, ps); err != nil {
		t.Fatal(err)
	}
	rollUp(t, s, day0.Add(2*time.Hour))
	h := rollups(t, s, id, Hour)
	if len(h) != 1 || h[0].Runs != 12 || h[0].Sent != 240 || h[0].Loss != 240 || h[0].MedianUS != 0 || len(h[0].Quantiles) != 0 {
		t.Errorf("full loss bucket: %+v", h)
	}
	var null bool
	if err := s.db.QueryRow("SELECT median_us IS NULL FROM rollups").Scan(&null); err != nil || !null {
		t.Errorf("median_us is NULL: %v, %v", null, err)
	}
}

func TestRollUpMigratedV3(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	// A database as schema version 3 left it, with runs and a trace.
	ts := day0.Unix()
	for _, q := range append(append([]string{}, migrations[:3]...),
		"INSERT INTO meta VALUES ('mode', 'live')",
		"INSERT INTO targets (id, key, host) VALUES (7, 'ISP/decix', '192.0.2.1')",
		"INSERT INTO pings VALUES (7, "+strconv.FormatInt(ts, 10)+", 1, 1000, x'e8030000')",
		"INSERT INTO pings VALUES (7, "+strconv.FormatInt(ts+300, 10)+", 0, 3000, x'b80b0000')",
		"PRAGMA user_version = 3") {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s := open(t, path)
	if n, err := s.RollUp(ctx, day0.Add(2*time.Hour), time.Minute); err != nil || n != 1 {
		t.Fatalf("RollUp = %d, %v", n, err)
	}
	h, err := s.Rollups(ctx, 7, Hour, day0, day0.Add(Day))
	want := []Rollup{{TS: day0, Runs: 2, Sent: 3, Loss: 1, MedianUS: 3000, Quantiles: []uint32{3000}}}
	// n = 2 over 2 runs: k = 1; the quantile is the sample at index 1·2/2 = 1.
	if err != nil || !reflect.DeepEqual(h, want) {
		t.Errorf("rollups = %+v, %v; want %+v", h, err, want)
	}
	if ps, err := s.Pings(ctx, 7, time.Unix(0, 0), time.Unix(1<<40, 0)); err != nil || len(ps) != 2 {
		t.Errorf("pings after migration: %v, %v", ps, err)
	}
}

func TestAddRollups(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	ps := addRuns(t, s, id, day0, 24)
	addTraces(t, s, id, ps)
	traces, err := s.Traces(ctx, id, day0, day0.Add(Day))
	if err != nil {
		t.Fatal(err)
	}
	good := Summarize(day0.Add(-Day), ps, traces)
	hops := slices.Clone(good.Hops)

	// Reject without storing anything.
	bad := func(f func(r *Rollup)) Rollup {
		r := good
		r.Quantiles, r.Paths, r.Hops = slices.Clone(good.Quantiles), slices.Clone(good.Paths), slices.Clone(hops)
		f(&r)
		return r
	}
	for name, r := range map[string]Rollup{
		"misaligned":           bad(func(r *Rollup) { r.TS = r.TS.Add(time.Hour) }),
		"fractional":           bad(func(r *Rollup) { r.TS = r.TS.Add(time.Second) }),
		"no runs":              bad(func(r *Rollup) { r.Runs = 0 }),
		"loss over sent":       bad(func(r *Rollup) { r.Loss = r.Sent + 1 }),
		"too many quantiles":   bad(func(r *Rollup) { r.Loss = r.Sent - 1 }),
		"unsorted quantiles":   bad(func(r *Rollup) { r.Quantiles[0], r.Quantiles[1] = r.Quantiles[1], r.Quantiles[0] }),
		"unknown path":         bad(func(r *Rollup) { r.Paths[0].PathID = 9999 }),
		"zero traces":          bad(func(r *Rollup) { r.Paths[0].Traces = 0 }),
		"path listed twice":    bad(func(r *Rollup) { r.Paths[1] = r.Paths[0] }),
		"paths out of order":   bad(func(r *Rollup) { r.Paths[0], r.Paths[1] = r.Paths[1], r.Paths[0] }),
		"wrong number of hops": bad(func(r *Rollup) { r.Hops = r.Hops[:1] }),
		"hops without paths":   bad(func(r *Rollup) { r.Paths = nil }),
		"more replies":         bad(func(r *Rollup) { r.Hops[0].Recv = r.Hops[0].Sent + 1 }),
	} {
		if r.TS.Equal(good.TS) && name == "path listed twice" {
			r.Paths[0].Traces = r.Paths[1].Traces // keep the order valid
		}
		if err := s.AddRollups(ctx, id, Day, []Rollup{r}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := s.AddRollups(ctx, id, 2*time.Hour, []Rollup{good}); err == nil {
		t.Error("resolution of 2 h accepted")
	}
	if n := count(t, s, "rollups"); n != 0 {
		t.Fatalf("%d rollups stored by failed calls", n)
	}

	// A good one round-trips, with the addresses of its path.
	full := run(day0.Add(-Day), 20)
	empty := Summarize(day0.Add(-2*Day), []Ping{full, full}, nil)
	if err := s.AddRollups(ctx, id, Day, []Rollup{empty, good}); err != nil {
		t.Fatal(err)
	}
	got := rollups(t, s, id, Day)
	if want := []Rollup{empty, good}; !reflect.DeepEqual(got, want) {
		t.Errorf("round trip:\n got %+v\nwant %+v", got, want)
	}
	// A duplicate is an error and a batch with one stores nothing.
	other := Summarize(day0.Add(-3*Day), []Ping{full}, nil)
	if err := s.AddRollups(ctx, id, Day, []Rollup{other, good}); err == nil {
		t.Error("duplicate bucket accepted")
	}
	if n := count(t, s, "rollups"); n != 2 {
		t.Errorf("%d rollups, want 2", n)
	}
	// Day and hour are different buckets; a 1-h one must be aligned to the hour only.
	hourly := Summarize(day0.Add(-Day).Add(time.Hour), []Ping{full}, nil)
	if err := s.AddRollups(ctx, id, Hour, []Rollup{hourly}); err != nil {
		t.Errorf("hour rollup: %v", err)
	}
	if err := s.AddRollups(ctx, id, Day, []Rollup{hourly}); err == nil {
		t.Error("hour-aligned bucket accepted as a day")
	}
	// A rollup of a target that does not exist is refused by the key.
	if err := s.AddRollups(ctx, 4711, Day, []Rollup{other}); err == nil {
		t.Error("rollup of an unknown target accepted")
	}
}

// expireFixture is a target with raw data from 40 to 20 days before now,
// every hour (so that it is cheap), with traces.
func expireFixture(t *testing.T) (s *Store, id int64, now time.Time) {
	t.Helper()
	s, id = setup(t)
	now = day0.Add(500 * Day).Add(30 * time.Minute)
	start := day0.Add(460 * Day)
	var ps []Ping
	var trs []Trace
	for i := range 20 * 24 {
		ts := start.Add(time.Duration(i) * time.Hour)
		ps = append(ps, run(ts, 0, 1000, 2000))
		tr := route(0, true, "10.0.0.1", "10.0.0.2")
		tr.TS = ts
		trs = append(trs, tr)
	}
	if err := s.AddPings(context.Background(), id, ps); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTraces(context.Background(), id, trs); err != nil {
		t.Fatal(err)
	}
	return s, id, now
}

// rollUpOne rolls up one resolution of a target only.
func rollUpOne(s *Store, id int64, res time.Duration, now time.Time) error {
	_, err := s.rollUp(context.Background(), id, res, now, 5*time.Minute)
	return err
}

func TestExpire(t *testing.T) {
	ctx := context.Background()
	s, id, now := expireFixture(t)
	spans, paths, addrsN := count(t, s, "path_spans"), count(t, s, "paths"), count(t, s, "addrs")
	cutoff := now.Add(-RawRetention)

	// Without rollups nothing may go.
	if n, err := s.Expire(ctx, now); err != nil || n != 0 {
		t.Fatalf("Expire without rollups = %d, %v", n, err)
	}
	// Hourly rollups alone are not enough.
	if err := rollUpOne(s, id, Hour, now); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Expire(ctx, now); err != nil || n != 0 {
		t.Fatalf("Expire with only 1-h rollups = %d, %v", n, err)
	}
	if err := rollUpOne(s, id, Day, now); err != nil {
		t.Fatal(err)
	}
	// Both rollups cover the data up to the last complete day, which is after
	// the cutoff, so everything older than 30 days goes.
	before := count(t, s, "pings") + count(t, s, "traces")
	n, err := s.Expire(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := s.Pings(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	trs, _ := s.Traces(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	if len(ps) == 0 || ps[0].TS.Before(cutoff) || ps[0].TS.Sub(cutoff) >= time.Hour {
		t.Errorf("first ping after Expire: %v, cutoff %v", ps[0].TS, cutoff)
	}
	if len(trs) != len(ps) {
		t.Errorf("%d pings, %d traces", len(ps), len(trs))
	}
	if int(n) != before-len(ps)-len(trs) || n == 0 {
		t.Errorf("Expire = %d, want %d", n, before-len(ps)-len(trs))
	}
	if n, err := s.Expire(ctx, now); err != nil || n != 0 {
		t.Errorf("second Expire = %d, %v", n, err)
	}
	// Spans, paths and addresses stay.
	if got := count(t, s, "path_spans"); got != spans {
		t.Errorf("path_spans %d, was %d", got, spans)
	}
	if got := count(t, s, "paths"); got != paths {
		t.Errorf("paths %d, was %d", got, paths)
	}
	if got := count(t, s, "addrs"); got != addrsN {
		t.Errorf("addrs %d, was %d", got, addrsN)
	}
	// The rollups of the expired days are still there.
	if d := rollups(t, s, id, Day); len(d) != 20 && len(d) != 21 {
		t.Errorf("%d day rollups", len(d))
	}
}

func TestExpireKeepsUnrolledData(t *testing.T) {
	ctx := context.Background()
	s, id, now := expireFixture(t)
	// Roll up as of 35 days ago: the data up to then is covered, the rest,
	// although between 35 and 30 days old, is not.
	rollUp(t, s, now.Add(-35*Day))
	lastH, _, _ := s.LastRollup(ctx, id, Hour)
	lastD, _, _ := s.LastRollup(ctx, id, Day)
	end := lastH.Add(Hour)
	if e := lastD.Add(Day); e.Before(end) {
		end = e
	}
	if !end.Before(now.Add(-RawRetention)) {
		t.Fatalf("fixture: covered until %v, not before the cutoff", end)
	}
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	ps, _ := s.Pings(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	trs, _ := s.Traces(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	if len(ps) == 0 || !ps[0].TS.Equal(end) || !trs[0].TS.Equal(end) {
		t.Errorf("first ping %v, first trace %v; want both at %v", ps[0].TS, trs[0].TS, end)
	}
	// Once the rest is rolled up, the old data goes too.
	rollUp(t, s, now)
	if _, err := s.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	ps, _ = s.Pings(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	if len(ps) == 0 || ps[0].TS.Before(now.Add(-RawRetention)) {
		t.Errorf("first ping after the second Expire: %v", ps[0].TS)
	}
}

func TestExpireRollups(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	now := day0.Add(1000 * Day)
	full := func(ts time.Time) Rollup { return Summarize(ts, []Ping{run(ts, 20)}, nil) }
	hours := []time.Time{now.Add(-401 * Day), now.Add(-400*Day - time.Hour), now.Add(-400 * Day), now.Add(-399 * Day), now.Add(-time.Hour)}
	days := []time.Time{now.Add(-900 * Day), now.Add(-401 * Day)}
	for i := range hours {
		hours[i] = Bucket(hours[i], Hour)
	}
	for i := range days {
		days[i] = Bucket(days[i], Day)
	}
	var hr, dr []Rollup
	for _, h := range hours {
		hr = append(hr, full(h))
	}
	for _, d := range days {
		dr = append(dr, full(d))
	}
	if err := s.AddRollups(ctx, id, Hour, hr); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRollups(ctx, id, Day, dr); err != nil {
		t.Fatal(err)
	}
	// The cutoff, now - 400 days, is a bucket start in the second hour of the list.
	cutoff := now.Add(-HourRetention)
	var wantKept int
	for _, h := range hours {
		if !h.Before(cutoff) {
			wantKept++
		}
	}
	n, err := s.Expire(ctx, now)
	if err != nil || int(n) != len(hours)-wantKept {
		t.Errorf("Expire = %d, %v; want %d", n, err, len(hours)-wantKept)
	}
	if got := rollups(t, s, id, Hour); len(got) != wantKept {
		t.Errorf("%d hour rollups left, want %d", len(got), wantKept)
	}
	if got := rollups(t, s, id, Day); len(got) != 2 {
		t.Errorf("%d day rollups left, want 2", len(got))
	}
}

func TestPathID(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	a := route(0, true, "10.0.0.1", "", "10.0.0.2").Hops
	b := route(0, true, "10.0.0.1", "10.0.0.3").Hops
	pa, err := s.PathID(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := s.PathID(ctx, b)
	if err != nil || pb == pa {
		t.Fatalf("PathID(b) = %d, %v; a is %d", pb, err, pa)
	}
	if again, err := s.PathID(ctx, a); err != nil || again != pa {
		t.Errorf("PathID(a) again = %d, %v; want %d", again, err, pa)
	}
	if n := count(t, s, "paths"); n != 2 || count(t, s, "traces") != 0 {
		t.Errorf("%d paths, %d traces", n, count(t, s, "traces"))
	}
	// A trace over the same hops gets the same path.
	if err := s.AddTrace(ctx, id, route(0, true, "10.0.0.1", "", "10.0.0.2")); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Traces(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
	if len(got) != 1 || got[0].PathID != pa || count(t, s, "paths") != 2 {
		t.Errorf("trace path %v, want %d", got, pa)
	}
	if _, err := s.PathID(ctx, []TraceHop{{Addrs: addrs("10.0.0.1", "10.0.0.1")}}); err == nil {
		t.Error("duplicate address accepted")
	}
}
