package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func hop(addr string, sent, recv int, rtt uint32) TraceHop {
	h := TraceHop{Sent: sent, Recv: recv, Best: rtt, Avg: rtt, Worst: rtt}
	if addr != "" {
		h.Addrs = addrs(addr)
	}
	return h
}

// route builds a trace over the given addresses; "" is a silent hop.
func route(i int, reached bool, as ...string) Trace {
	t := Trace{TS: step(i), Reached: reached}
	for k, a := range as {
		if a == "" {
			t.Hops = append(t.Hops, TraceHop{Sent: 10})
		} else {
			t.Hops = append(t.Hops, hop(a, 10, 10, uint32(1000*(k+1))))
		}
	}
	return t
}

// canon sorts the addresses of every hop bytewise and unmaps them, as
// Traces returns them.
func canon(t Trace) Trace {
	t.Hops = slices.Clone(t.Hops)
	for i := range t.Hops {
		as := slices.Clone(t.Hops[i].Addrs)
		for k, a := range as {
			as[k] = a.Unmap()
		}
		slices.SortFunc(as, func(a, b netip.Addr) int { return bytes.Compare(a.AsSlice(), b.AsSlice()) })
		t.Hops[i].Addrs = as
	}
	return t
}

func equalTraces(t *testing.T, got, want []Trace) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d traces, want %d: %+v", len(got), len(want), got)
	}
	for i := range got {
		g, w := got[i], canon(want[i])
		if !g.TS.Equal(w.TS) || g.Reached != w.Reached || len(g.Hops) != len(w.Hops) {
			t.Errorf("trace %d = %+v, want %+v", i, g, w)
			continue
		}
		for k := range g.Hops {
			gh, wh := g.Hops[k], w.Hops[k]
			if !slices.Equal(gh.Addrs, wh.Addrs) || gh.Sent != wh.Sent ||
				gh.Recv != wh.Recv || gh.Best != wh.Best || gh.Avg != wh.Avg || gh.Worst != wh.Worst {
				t.Errorf("trace %d hop %d = %+v, want %+v", i, k+1, gh, wh)
			}
		}
	}
}

func newTarget(t *testing.T, s *Store, key string) int64 {
	t.Helper()
	id, err := s.PutTarget(context.Background(), key, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func count(t *testing.T, s *Store, table string) (n int) {
	t.Helper()
	if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTracesRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	s := open(t, path)
	id := newTarget(t, s, "ISP/decix")
	other := newTarget(t, s, "other")

	ecmp := route(1, true, "10.0.0.1", "10.0.1.1", "192.0.2.1")
	ecmp.Hops[1].Addrs = addrs("2001:db8::2", "10.0.1.9", "::ffff:10.0.1.1") // unsorted, mapped, mixed
	ts := []Trace{
		route(0, true, "10.0.0.1", "", "192.0.2.1"),
		ecmp,
		{TS: step(2)}, // nothing answered at all
		{TS: step(3), Hops: []TraceHop{hop("10.0.0.1", 10, 10, 7), {Addrs: addrs("10.0.0.254"), Sent: 10, Recv: 4, Best: 1, Avg: 2, Worst: 4_294_967_295}}},
	}
	for _, tr := range []Trace{ts[2], ts[0], ts[3], ts[1]} { // out of order on purpose
		if err := s.AddTrace(ctx, id, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddTrace(ctx, other, ts[0]); err != nil {
		t.Fatal(err)
	}

	got, err := s.Traces(ctx, id, step(0), step(4))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, got, ts)
	if got[0].PathID == 0 || got[0].PathID == got[1].PathID {
		t.Errorf("path ids %d, %d", got[0].PathID, got[1].PathID)
	}
	half, err := s.Traces(ctx, id, step(1), step(3))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, half, ts[1:3])
	if none, err := s.Traces(ctx, id, step(4), step(9)); err != nil || len(none) != 0 {
		t.Errorf("empty range = %v, %v", none, err)
	}

	if _, ok, err := s.LastTrace(ctx, newTarget(t, s, "empty")); ok || err != nil {
		t.Errorf("LastTrace on no data = %v, %v", ok, err)
	}
	if last, ok, err := s.LastTrace(ctx, id); !last.Equal(step(3)) || !ok || err != nil {
		t.Errorf("LastTrace = %v, %v, %v; want %v", last, ok, err, step(3))
	}

	s.Close()
	s = open(t, path)
	got, err = s.Traces(ctx, id, step(0), step(4))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, got, ts)
}

func TestTracePaths(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "target")
	other := newTarget(t, s, "other")
	traces := []Trace{
		route(0, true, "10.0.0.1", "", "192.0.2.1"),
		route(1, false, "10.0.0.1", "192.0.2.2"),
		route(3, true, "10.0.0.1", "", "192.0.2.1"),
	}
	if err := s.AddTraces(ctx, id, traces); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrace(ctx, other, route(2, true, "192.0.2.9")); err != nil {
		t.Fatal(err)
	}
	got, err := s.TracePaths(ctx, id, step(1), step(4))
	if err != nil || len(got) != 2 {
		t.Fatalf("TracePaths = %+v, %v", got, err)
	}
	full, err := s.Traces(ctx, id, step(1), step(4))
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i, tr := range got {
		if tr.PathID != full[i].PathID || tr.Reached != full[i].Reached || !tr.TS.Equal(full[i].TS) {
			t.Errorf("identity %+v differs from full trace %+v", tr, full[i])
		}
		ids = append(ids, tr.PathID)
	}
	paths, err := s.Paths(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range full {
		for i, h := range tr.Hops {
			if !slices.Equal(paths[tr.PathID][i], h.Addrs) {
				t.Errorf("path %d hop %d differs", tr.PathID, i+1)
			}
		}
	}
	if got, err := s.TracePaths(ctx, id, step(2), step(3)); err != nil || len(got) != 0 {
		t.Fatalf("gap includes another target or upper boundary: %+v, %v", got, err)
	}
}

func TestPathDedup(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	a, b := newTarget(t, s, "a"), newTarget(t, s, "b")

	base := route(0, true, "10.0.0.1", "10.0.1.1", "192.0.2.1")
	reordered := route(1, true, "10.0.0.1", "10.0.1.1", "192.0.2.1")
	reordered.Hops[1].Addrs = addrs("10.0.1.9", "10.0.1.1")
	reordered2 := route(2, true, "10.0.0.1", "10.0.1.1", "192.0.2.1")
	reordered2.Hops[1].Addrs = addrs("10.0.1.1", "10.0.1.9")
	otherStats := route(3, true, "10.0.0.1", "10.0.1.1", "192.0.2.1")
	otherStats.Hops[0].Avg = 99999
	otherStats.Hops[2].Recv = 3
	otherAddr := route(5, true, "10.0.0.1", "10.0.1.2", "192.0.2.1")
	shorter := route(6, true, "10.0.0.1", "10.0.1.1")
	longer := route(7, true, "10.0.0.1", "10.0.1.1", "192.0.2.1", "")
	mapped := route(8, true, "::ffff:10.0.0.1", "10.0.1.1", "192.0.2.1")

	for _, tr := range []Trace{base, reordered, reordered2, otherStats, otherAddr, shorter, longer, mapped} {
		if err := s.AddTrace(ctx, a, tr); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Traces(ctx, a, step(0), step(9))
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, g := range got {
		ids = append(ids, g.PathID)
	}
	// base, otherStats and mapped share a path; reordered and reordered2 do.
	same := func(i, j int) bool { return ids[i] == ids[j] }
	if !same(0, 3) || !same(0, 7) || !same(1, 2) {
		t.Errorf("path ids %v: equal paths got different ids", ids)
	}
	for _, i := range []int{1, 4, 5, 6} {
		if same(0, i) {
			t.Errorf("trace %d shares base's path id %d, but differs", i, ids[0])
		}
	}
	if n := count(t, s, "paths"); n != 5 {
		t.Errorf("%d paths, want 5", n)
	}
	// Another target with the same path reuses it.
	if err := s.AddTrace(ctx, b, route(0, false, "10.0.0.1", "10.0.1.1", "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "paths"); n != 5 {
		t.Errorf("%d paths after another target, want 5", n)
	}
	gb, err := s.Traces(ctx, b, step(0), step(1))
	if err != nil || len(gb) != 1 || gb[0].PathID != ids[0] || gb[0].Reached {
		t.Errorf("target b = %+v, %v", gb, err)
	}
	// The hash is what paths.hops hashes to.
	rows, err := s.db.Query("SELECT hash, hops FROM paths")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var h, p []byte
		if err := rows.Scan(&h, &p); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(h, pathHash(p)) {
			t.Errorf("hash %x does not match hops %x", h, p)
		}
	}
}

func TestPathSpans(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id, other := newTarget(t, s, "a"), newTarget(t, s, "b")
	pa := func(i int) Trace { return route(i, true, "10.0.0.1", "192.0.2.1") }
	pb := func(i int) Trace { return route(i, true, "10.0.0.2", "192.0.2.1") }
	for _, tr := range []Trace{pa(0), pa(1), pa(4), pb(5), pb(6), pa(7), pa(8), pb(9)} {
		// Steps 2 and 3 have no trace: the span goes on over the gap.
		if err := s.AddTrace(ctx, id, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddTrace(ctx, other, pa(2)); err != nil {
		t.Fatal(err)
	}
	trs, err := s.Traces(ctx, id, step(0), step(10))
	if err != nil {
		t.Fatal(err)
	}
	a, b := trs[0].PathID, trs[3].PathID
	want := []PathSpan{
		{a, step(0), step(4)},
		{b, step(5), step(6)},
		{a, step(7), step(8)}, // back to a: a new span
		{b, step(9), step(9)},
	}
	check := func(name string, from, to time.Time, want []PathSpan) {
		t.Helper()
		got, err := s.PathSpans(ctx, id, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(got, want, func(x, y PathSpan) bool {
			return x.PathID == y.PathID && x.First.Equal(y.First) && x.Last.Equal(y.Last)
		}) {
			t.Errorf("%s: spans %v, want %v", name, got, want)
		}
	}
	check("all", step(0), step(10), want)
	check("overlap at both ends", step(3), step(6), want[:2])
	check("in the gap", step(2), step(3), want[:1])
	check("from is inclusive of last_ts", step(4), step(5), want[:1])
	check("to is exclusive", step(0), step(5), want[:1])
	check("after the end", step(10), step(20), nil)
	if got, err := s.PathSpans(ctx, other, step(0), step(10)); err != nil || len(got) != 1 {
		t.Errorf("other target: %v, %v", got, err)
	}
}

func TestAddTraceRejects(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "t")
	good := route(0, true, "10.0.0.1", "192.0.2.1")
	if err := s.AddTrace(ctx, id, good); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		return fmt.Sprint(count(t, s, "paths"), count(t, s, "traces"), count(t, s, "path_spans"))
	}
	before := snapshot()

	withHops := func(h ...TraceHop) Trace { return Trace{TS: step(1), Hops: h} }
	many := make([]netip.Addr, MaxAddrsPerHop+1)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{10, 0, 0, byte(i)})
	}
	otherPath := route(1, true, "10.0.0.7")
	dup := otherPath
	dup.TS = step(0)
	for _, tc := range []struct {
		name     string
		targetID int64
		tr       Trace
		want     string
	}{
		{"fractional ts", id, Trace{TS: step(1).Add(time.Millisecond)}, "whole seconds"},
		{"too many hops", id, Trace{TS: step(1), Hops: make([]TraceHop, MaxHops+1)}, "hops"},
		{"too many addresses", id, withHops(TraceHop{Addrs: many}), "addresses"},
		{"more replies than probes", id, withHops(TraceHop{Sent: 3, Recv: 4}), "replies"},
		{"negative probes", id, withHops(TraceHop{Sent: -1}), "replies"},
		{"invalid address", id, withHops(TraceHop{Addrs: []netip.Addr{{}}}), "address"},
		// A new path with a duplicate step: the path must not stay.
		{"duplicate step", id, dup, "UNIQUE"},
		{"unknown target", id + 100, otherPath, "FOREIGN KEY"},
	} {
		err := s.AddTrace(ctx, tc.targetID, tc.tr)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if after := snapshot(); after != before {
		t.Errorf("rejected traces changed the tables: (paths traces spans) %s, was %s", after, before)
	}
	got, err := s.Traces(ctx, id, step(0), step(9))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, got, []Trace{good})

	// The limits themselves are fine.
	full := Trace{TS: step(1), Hops: make([]TraceHop, MaxHops)}
	full.Hops[0].Addrs = many[:MaxAddrsPerHop]
	if err := s.AddTrace(ctx, id, full); err != nil {
		t.Errorf("trace at the limits: %v", err)
	}
}

func TestMigrateV1(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	// A database as the first release left it.
	for _, q := range []string{
		migrations[0],
		"INSERT INTO meta VALUES ('mode', 'live')",
		"INSERT INTO targets (id, key, host) VALUES (7, 'ISP/decix', '192.0.2.1')",
		"INSERT INTO pings VALUES (7, 1760000000, 1, 1000, x'e8030000')",
		"PRAGMA user_version = 1",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s := open(t, path)
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != Version {
		t.Fatalf("user_version %d, %v; want %d", v, err, Version)
	}
	ps, err := s.Pings(ctx, 7, time.Unix(0, 0), time.Unix(1<<40, 0))
	want := []Ping{{TS: time.Unix(1760000000, 0), Loss: 1, Samples: []uint32{1000}}}
	if err != nil || !equalPings(ps, want) {
		t.Errorf("pings after migration = %v, %v; want %v", ps, err, want)
	}
	if id, ok, err := s.TargetID(ctx, "ISP/decix"); id != 7 || !ok || err != nil {
		t.Errorf("target after migration = %d, %v, %v", id, ok, err)
	}
	if err := s.AddTrace(ctx, 7, route(1, true, "10.0.0.1")); err != nil {
		t.Errorf("trace after migration: %v", err)
	}
	// The mode survives, and a demo open still refuses.
	s.Close()
	if _, err := Open(ctx, path, Demo); err == nil {
		t.Error("migrated live database opened as demo")
	}
}

func TestTraceForeignKeys(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "t")
	if err := s.AddTrace(ctx, id, route(0, true, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO traces VALUES (999, 1, 1, 0, x'')",
		"INSERT INTO traces VALUES (1, 1, 999, 0, x'')",
		"INSERT INTO path_spans VALUES (999, 1, 1, 1)",
		"INSERT INTO path_spans VALUES (1, 999, 1, 1)",
		"INSERT INTO traces VALUES (1, 5, 1, 2, x'')", // reached not 0 or 1
	} {
		if _, err := s.db.ExecContext(ctx, q); err == nil {
			t.Errorf("%s: accepted", q)
		}
	}
}

func TestTraceAtBefore(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id, other := newTarget(t, s, "t"), newTarget(t, s, "other")
	if _, ok, err := s.TraceAt(ctx, id, step(0)); ok || err != nil {
		t.Errorf("empty TraceAt: %v, %v", ok, err)
	}
	if _, ok, err := s.TraceBefore(ctx, id, step(9)); ok || err != nil {
		t.Errorf("empty TraceBefore: %v, %v", ok, err)
	}
	a, b, c := route(1, true, "10.0.0.1", "192.0.2.1"), route(3, true, "10.0.0.2", "192.0.2.1"), route(6, false, "10.0.0.1", "")
	for _, tr := range []Trace{a, b, c} {
		if err := s.AddTrace(ctx, id, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddTrace(ctx, other, route(2, true, "10.9.9.9")); err != nil {
		t.Fatal(err)
	}

	check := func(name string, i int, fn func(context.Context, int64, time.Time) (Trace, bool, error), want *Trace) {
		t.Helper()
		got, ok, err := fn(ctx, id, step(i))
		if err != nil || ok != (want != nil) {
			t.Fatalf("%s(%d) = %v, %v", name, i, ok, err)
		}
		if want != nil {
			equalTraces(t, []Trace{got}, []Trace{*want})
			if got.PathID == 0 {
				t.Errorf("%s(%d): PathID not set", name, i)
			}
		}
	}
	check("TraceAt", 1, s.TraceAt, &a)
	check("TraceAt", 3, s.TraceAt, &b)
	check("TraceAt", 2, s.TraceAt, nil)
	check("TraceAt", 7, s.TraceAt, nil)
	check("TraceBefore", 1, s.TraceBefore, nil)
	check("TraceBefore", 2, s.TraceBefore, &a)
	check("TraceBefore", 3, s.TraceBefore, &a)
	check("TraceBefore", 4, s.TraceBefore, &b)
	check("TraceBefore", 100, s.TraceBefore, &c)
}

// TestAddTracesLikeAddTrace: a batch, which memoises paths, spans and
// address updates, ends in the same state as the same traces one by one, also
// out of order and with changing names.
func TestAddTracesLikeAddTrace(t *testing.T) {
	ctx := context.Background()
	named := func(i int, name string, asn int, as ...string) Trace {
		tr := route(i, true, as...)
		for k := range tr.Hops {
			if len(tr.Hops[k].Addrs) == 1 {
				tr.Hops[k].Name, tr.Hops[k].ASN = fmt.Sprintf("%s%d", name, k), asn
			}
		}
		return tr
	}
	seq := []Trace{
		named(5, "a", 1, "10.0.0.1", "192.0.2.1"), named(6, "a", 1, "10.0.0.1", "192.0.2.1"),
		named(2, "b", 2, "10.0.0.1", "192.0.2.1"), // older, out of order
		named(8, "", 0, "10.0.0.1", "192.0.2.9"),  // names unknown: keep the known ones
		named(9, "c", 3, "10.0.0.1", "192.0.2.9"), named(7, "d", 4, "10.0.0.3", "192.0.2.1"),
		named(10, "c", 3, "10.0.0.1", "192.0.2.9"),
	}
	a, b := open(t, tempDB(t)), open(t, tempDB(t))
	ida, idb := newTarget(t, a, "t"), newTarget(t, b, "t")
	for _, tr := range seq {
		if err := a.AddTrace(ctx, ida, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.AddTraces(ctx, idb, seq); err != nil {
		t.Fatal(err)
	}
	dump := func(s *Store) string {
		var out strings.Builder
		for _, q := range []string{
			"SELECT addr, name, asn, seen FROM addrs ORDER BY addr",
			"SELECT path_id, first_ts, last_ts FROM path_spans ORDER BY first_ts",
			"SELECT ts, path_id, reached, hopstats FROM traces ORDER BY ts",
			"SELECT id, hash FROM paths ORDER BY id",
		} {
			rows, err := s.db.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				vals := make([]any, len(cols))
				for i := range vals {
					vals[i] = new(any)
				}
				if err := rows.Scan(vals...); err != nil {
					t.Fatal(err)
				}
				for _, v := range vals {
					fmt.Fprintf(&out, "%v ", *v.(*any))
				}
				out.WriteString("\n")
			}
			rows.Close()
		}
		return out.String()
	}
	if da, db := dump(a), dump(b); da != db {
		t.Errorf("batch differs from single adds:\n%s\nvs\n%s", db, da)
	}
}

func TestAddTraces(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "t")
	batch := []Trace{
		route(0, true, "10.0.0.1", "192.0.2.1"), route(1, true, "10.0.0.1", "192.0.2.1"),
		route(2, true, "10.0.0.2", "192.0.2.1"), route(3, true, "10.0.0.1", "192.0.2.1"),
	}
	if err := s.AddTraces(ctx, id, batch); err != nil {
		t.Fatal(err)
	}
	got, err := s.Traces(ctx, id, step(0), step(10))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, got, batch)
	if n := count(t, s, "paths"); n != 2 {
		t.Errorf("%d paths, want 2", n)
	}
	spans, err := s.PathSpans(ctx, id, step(0), step(10))
	if err != nil || len(spans) != 3 || !spans[0].Last.Equal(step(1)) {
		t.Errorf("spans %+v, %v", spans, err)
	}
	if err := s.AddTraces(ctx, id, nil); err != nil {
		t.Errorf("empty batch: %v", err)
	}

	// A duplicate step, in the store or within the batch, fails the whole
	// batch, new paths included.
	snapshot := func() string {
		return fmt.Sprint(count(t, s, "paths"), count(t, s, "traces"), count(t, s, "path_spans"), count(t, s, "addrs"))
	}
	before := snapshot()
	for name, bad := range map[string][]Trace{
		"stored step":   {route(4, true, "10.0.0.7"), route(3, true, "10.0.0.8")},
		"repeated step": {route(5, true, "10.0.0.7"), route(5, true, "10.0.0.8")},
		"invalid trace": {route(6, true, "10.0.0.7"), {TS: step(7), Hops: []TraceHop{{Sent: 1, Recv: 2}}}},
	} {
		if err := s.AddTraces(ctx, id, bad); err == nil {
			t.Errorf("%s: no error", name)
		}
		if after := snapshot(); after != before {
			t.Errorf("%s: tables changed: %s, was %s", name, after, before)
		}
	}
}
