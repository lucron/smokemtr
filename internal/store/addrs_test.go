package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// named is route with names "<name><TTL>" and the AS number on every
// answering hop.
func named(i int, name string, asn int, as ...string) Trace {
	t := route(i, true, as...)
	for k := range t.Hops {
		if len(t.Hops[k].Addrs) > 0 {
			t.Hops[k].Name, t.Hops[k].ASN = fmt.Sprintf("%s%d", name, k+1), asn
		}
	}
	return t
}

func info(t *testing.T, s *Store, addr string) (AddrInfo, bool) {
	t.Helper()
	m, err := s.AddrInfos(context.Background(), addrs(addr))
	if err != nil {
		t.Fatal(err)
	}
	i, ok := m[netip.MustParseAddr(addr).Unmap()]
	return i, ok
}

func TestMigrateV2(t *testing.T) {
	ctx := context.Background()
	old := route(0, true, "10.0.0.1", "192.0.2.1")
	hops, err := encodePath(old.Hops)
	if err != nil {
		t.Fatal(err)
	}
	// A database of schema version 2: pings and a trace, no addrs table.
	path := tempDB(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		migrations[0], migrations[1],
		"INSERT INTO meta VALUES ('mode', 'live')",
		"INSERT INTO targets (id, key, host) VALUES (7, 'ISP/decix', '192.0.2.1')",
		"INSERT INTO pings VALUES (7, 1760000000, 1, 1000, x'e8030000')",
		fmt.Sprintf("INSERT INTO paths (id, hash, hops) VALUES (1, x'%x', x'%x')", pathHash(hops), hops),
		fmt.Sprintf("INSERT INTO traces VALUES (7, 1760000000, 1, 1, x'%x')", encodeHopStats(old.Hops)),
		"INSERT INTO path_spans VALUES (7, 1, 1760000000, 1760000000)",
		"PRAGMA user_version = 2",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s := open(t, path)
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != Version || v != 4 {
		t.Fatalf("user_version %d, %v; want 4", v, err)
	}
	from, to := time.Unix(0, 0), time.Unix(1<<40, 0)
	ps, err := s.Pings(ctx, 7, from, to)
	if want := []Ping{{TS: time.Unix(1760000000, 0), Loss: 1, Samples: []uint32{1000}}}; err != nil || !equalPings(ps, want) {
		t.Errorf("pings after migration = %v, %v", ps, err)
	}
	got, err := s.Traces(ctx, 7, from, to)
	if err != nil || len(got) != 1 {
		t.Fatalf("traces after migration = %+v, %v", got, err)
	}
	equalTraces(t, got, []Trace{{TS: time.Unix(1760000000, 0), Reached: true, Hops: old.Hops}})
	if n := count(t, s, "addrs"); n != 0 {
		t.Errorf("%d addrs after migration, want none", n)
	}

	// The next trace with the same addresses is the same path, now with names.
	next := named(1, "r", 64500, "10.0.0.1", "192.0.2.1")
	if err := s.AddTrace(ctx, 7, next); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "paths") != 1 || count(t, s, "path_spans") != 1 {
		t.Errorf("%d paths, %d spans; want 1 and 1", count(t, s, "paths"), count(t, s, "path_spans"))
	}
	if i, ok := info(t, s, "10.0.0.1"); !ok || i.Name != "r1" || i.ASN != 64500 {
		t.Errorf("10.0.0.1 = %+v, %v", i, ok)
	}
}

func TestNamesDoNotChangePath(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "t")
	plain := func(i int) Trace { return route(i, true, "10.0.0.1", "192.0.2.1") }
	for _, tr := range []Trace{plain(0), named(1, "a", 64500, "10.0.0.1", "192.0.2.1"), named(2, "b", 64501, "10.0.0.1", "192.0.2.1")} {
		if err := s.AddTrace(ctx, id, tr); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, "paths"); n != 1 {
		t.Errorf("%d paths for three traces over the same addresses, want 1", n)
	}
	if n := count(t, s, "path_spans"); n != 1 {
		t.Errorf("%d spans, want 1", n)
	}
	got, err := s.Traces(ctx, id, step(0), step(3))
	if err != nil {
		t.Fatal(err)
	}
	equalTraces(t, got, []Trace{plain(0), plain(1), plain(2)})
	for _, h := range got[2].Hops {
		if h.Name != "" || h.ASN != 0 {
			t.Errorf("Traces returned %q/%d, want none", h.Name, h.ASN)
		}
	}
	// The encodings do not look at names either.
	a, b := named(1, "a", 1, "10.0.0.1"), plain(1)
	b.Hops = b.Hops[:1]
	ea, _ := encodePath(a.Hops)
	eb, _ := encodePath(b.Hops)
	if string(ea) != string(eb) || string(encodeHopStats(a.Hops)) != string(encodeHopStats(b.Hops)) {
		t.Error("names changed the path or hop statistics encoding")
	}
}

func TestAddrs(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	a, b := newTarget(t, s, "a"), newTarget(t, s, "b")

	const v6 = "2001:db8::1"
	if err := s.AddTrace(ctx, a, named(1, "r", 64500, "10.0.0.1", v6, "192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	m, err := s.AddrInfos(ctx, addrs("10.0.0.1", v6, "192.0.2.1", "192.0.2.99"))
	if err != nil || len(m) != 3 {
		t.Fatalf("infos = %v, %v", m, err)
	}
	if i, _ := info(t, s, "10.0.0.1"); i.Name != "r1" || i.ASN != 64500 || !i.Seen.Equal(step(1)) {
		t.Errorf("10.0.0.1 = %+v", i)
	}
	if i, _ := info(t, s, v6); i.Name != "r2" {
		t.Errorf("%s = %+v", v6, i)
	}
	// IPv4 is stored as 4 bytes, IPv6 as 16; a mapped address finds the IPv4 row.
	var n4, n6 int
	if err := s.db.QueryRow("SELECT length(addr) FROM addrs WHERE name = 'r1'").Scan(&n4); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT length(addr) FROM addrs WHERE name = 'r2'").Scan(&n6); err != nil {
		t.Fatal(err)
	}
	if n4 != 4 || n6 != 16 {
		t.Errorf("address lengths %d and %d, want 4 and 16", n4, n6)
	}
	if i, ok := info(t, s, "::ffff:10.0.0.1"); !ok || i.Name != "r1" {
		t.Errorf("mapped lookup = %+v, %v", i, ok)
	}

	// A newer step overwrites.
	if err := s.AddTrace(ctx, a, named(3, "new", 64501, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if i, _ := info(t, s, "10.0.0.1"); i.Name != "new1" || i.ASN != 64501 || !i.Seen.Equal(step(3)) {
		t.Errorf("after a newer trace: %+v", i)
	}
	// An older step (another target, stored later) does not,
	if err := s.AddTrace(ctx, b, named(2, "old", 1, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if i, _ := info(t, s, "10.0.0.1"); i.Name != "new1" || i.ASN != 64501 || !i.Seen.Equal(step(3)) {
		t.Errorf("an older trace overwrote: %+v", i)
	}
	// nor does the same step: the first report stays.
	if err := s.AddTrace(ctx, b, named(3, "same", 2, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if i, _ := info(t, s, "10.0.0.1"); i.Name != "new1" {
		t.Errorf("a trace of the same step overwrote: %+v", i)
	}
	// A newer report without a name or AS keeps the known ones (mtr could
	// not finish the lookup once), but counts as seen.
	if err := s.AddTrace(ctx, a, route(4, true, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if i, _ := info(t, s, "10.0.0.1"); i.Name != "new1" || i.ASN != 64501 || !i.Seen.Equal(step(4)) {
		t.Errorf("after a trace without names: %+v", i)
	}

	// Silent hops add nothing, and neither does a hop with several
	// addresses: whose name would it be?
	multi := route(5, true, "", "10.0.9.1")
	multi.Hops[1].Addrs = addrs("10.0.9.1", "10.0.9.2")
	multi.Hops[1].Name = "ambiguous"
	before := count(t, s, "addrs")
	if err := s.AddTrace(ctx, b, multi); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "addrs") != before {
		t.Error("silent or ambiguous hops were stored in addrs")
	}
}

func TestAddrsAtomicAndValidated(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id := newTarget(t, s, "t")
	if err := s.AddTrace(ctx, id, named(0, "x", 1, "10.0.0.1")); err != nil {
		t.Fatal(err)
	}
	// Same step again: the trace is rejected and so is everything with it.
	if err := s.AddTrace(ctx, id, named(0, "y", 2, "10.0.0.1", "10.0.0.2")); err == nil {
		t.Fatal("second trace for a step accepted")
	}
	if n := count(t, s, "addrs"); n != 1 {
		t.Errorf("%d addrs after a rejected trace, want 1", n)
	}
	// Bad names and AS numbers are rejected before anything is written.
	for name, tr := range map[string]Trace{
		"long name":   named(1, strings.Repeat("a", MaxNameLen), 1, "10.0.0.5"), // plus the TTL digit
		"not utf-8":   named(1, "\xff", 1, "10.0.0.5"),
		"negative AS": named(1, "n", -1, "10.0.0.5"),
		"huge AS":     named(1, "n", 1<<32, "10.0.0.5"),
	} {
		if err := s.AddTrace(ctx, id, tr); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if count(t, s, "traces") != 1 || count(t, s, "addrs") != 1 {
		t.Errorf("%d traces, %d addrs; want 1 and 1", count(t, s, "traces"), count(t, s, "addrs"))
	}
	// The largest values fit.
	long := named(1, "", 1<<32-1, "10.0.0.5")
	long.Hops[0].Name = strings.Repeat("a", MaxNameLen)
	if err := s.AddTrace(ctx, id, long); err != nil {
		t.Fatal(err)
	}
	if i, _ := info(t, s, "10.0.0.5"); i.ASN != 1<<32-1 || len(i.Name) != MaxNameLen {
		t.Errorf("extremes: ASN %d, name of %d bytes", i.ASN, len(i.Name))
	}
}

func TestAddrInfosMany(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	var as []netip.Addr
	for i := range 1200 { // more than one query's worth
		as = append(as, netip.AddrFrom4([4]byte{10, 1, byte(i / 256), byte(i)}))
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO addrs VALUES (?, 'n', 5, 1)", as[1100].AsSlice()); err != nil {
		t.Fatal(err)
	}
	m, err := s.AddrInfos(ctx, as)
	if err != nil || len(m) != 1 || m[as[1100]].ASN != 5 {
		t.Errorf("AddrInfos = %v, %v", m, err)
	}
	if m, err := s.AddrInfos(ctx, nil); err != nil || len(m) != 0 {
		t.Errorf("no addresses: %v, %v", m, err)
	}
	if _, err := s.AddrInfos(ctx, []netip.Addr{{}}); err == nil {
		t.Error("invalid address accepted")
	}
}
