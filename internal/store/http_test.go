package store

import (
	"context"
	"database/sql"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// httpRun is a run with one successful request per total, whose phases are
// 1, 2, 3 and 4 tenths of it.
func httpRun(ts time.Time, loss int, totals ...uint32) Ping {
	h := &HTTPRun{Status: 200, TLS: 0x0304}
	for i := range h.Phases {
		h.Phases[i] = make([]uint32, len(totals))
		for j, v := range totals {
			h.Phases[i][j] = v / 10 * uint32(i+1)
		}
	}
	return Ping{TS: ts, Loss: loss, Samples: append([]uint32{}, totals...), HTTP: h}
}

func TestHTTPRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	ps := []Ping{
		httpRun(day0, 1, 1000, 2000),
		{TS: day0.Add(5 * time.Minute), Loss: 5, Samples: []uint32{}, HTTP: &HTTPRun{Status: 503, Phases: [NumPhases][]uint32{{}, {}, {}, {}}}},
		{TS: day0.Add(10 * time.Minute), Loss: 0, Samples: []uint32{7}},
	}
	if err := s.AddPings(ctx, id, ps); err != nil {
		t.Fatal(err)
	}
	got, err := s.Pings(ctx, id, day0, day0.Add(Day))
	if err != nil || !reflect.DeepEqual(got, ps) {
		t.Errorf("Pings = %+v, %v; want %+v", got, err, ps)
	}
}

func TestAddPingsRejectsHTTP(t *testing.T) {
	s, id := setup(t)
	for name, change := range map[string]func(*HTTPRun){
		"status":   func(h *HTTPRun) { h.Status = 70000 },
		"length":   func(h *HTTPRun) { h.Phases[2] = h.Phases[2][:1] },
		"unsorted": func(h *HTTPRun) { h.Phases[3] = []uint32{2, 1} },
	} {
		p := httpRun(day0, 0, 1000, 2000)
		change(p.HTTP)
		if err := s.AddPings(context.Background(), id, []Ping{p}); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
}

func TestMalformedHTTPBlobs(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	if err := s.AddPings(ctx, id, []Ping{httpRun(day0, 0, 1000, 2000)}); err != nil {
		t.Fatal(err)
	}
	good := encodeHTTP(*httpRun(day0, 0, 1000, 2000).HTTP)
	unsorted := append([]byte{}, good...)
	unsorted[4] = 0xff
	for name, b := range map[string][]byte{
		"empty": {}, "header only": good[:4], "truncated": good[:len(good)-1], "extra": append(good, 0), "unsorted": unsorted,
	} {
		if _, err := decodeHTTP(b, 2); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE pings SET http = x'c8000403ff'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pings(ctx, id, day0, day0.Add(Day)); err == nil || !strings.Contains(err.Error(), "http blob") {
		t.Errorf("err = %v", err)
	}
	if _, err := s.RollUp(ctx, day0.Add(2*Day), time.Minute); err == nil {
		t.Error("rolled up a malformed run")
	}
}

func TestSummarizePhases(t *testing.T) {
	// Totals 1000, 3000 and 2000 pooled: the median of each phase is that of
	// the middle one. The ping run counts for the totals only.
	ps := []Ping{httpRun(day0, 2, 1000, 3000), httpRun(day0, 4, 2000), run(day0, 5)}
	got := Summarize(day0, ps, nil)
	if want := [NumPhases]uint32{200, 400, 600, 800}; got.Phases == nil || *got.Phases != want || got.MedianUS != 2000 {
		t.Errorf("phases %v, median %d; want %v, 2000", got.Phases, got.MedianUS, want)
	}
	for name, ps := range map[string][]Ping{
		"pings only": {run(day0, 0, 1, 2)},
		"all lost":   {httpRun(day0, 5)},
		"no runs":    nil,
	} {
		if r := Summarize(day0, ps, nil); r.Phases != nil {
			t.Errorf("%s: phases %v", name, *r.Phases)
		}
	}
}

func TestRollupPhases(t *testing.T) {
	ctx := context.Background()
	s, id := setup(t)
	if err := s.AddPings(ctx, id, []Ping{httpRun(day0, 0, 1000), run(day0.Add(Hour), 0, 5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RollUp(ctx, day0.Add(Day+time.Hour), time.Minute); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Rollups(ctx, id, Hour, day0, day0.Add(Day))
	if err != nil || len(rs) != 2 {
		t.Fatalf("Rollups = %+v, %v", rs, err)
	}
	if want := [NumPhases]uint32{100, 200, 300, 400}; rs[0].Phases == nil || *rs[0].Phases != want || rs[1].Phases != nil {
		t.Errorf("phases %v and %v", rs[0].Phases, rs[1].Phases)
	}
	bad := Rollup{TS: day0.Add(3 * Hour), Runs: 1, Sent: 1, Loss: 1, Phases: &[NumPhases]uint32{}}
	if err := s.AddRollups(ctx, id, Hour, []Rollup{bad}); err == nil {
		t.Error("stored phases of a bucket without answers")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE rollups SET phases = x'00'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rollups(ctx, id, Hour, day0, day0.Add(Day)); err == nil || !strings.Contains(err.Error(), "phases blob") {
		t.Errorf("err = %v", err)
	}
}

func TestMigrateV4(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	// A database as schema version 4 left it, with a run and a rollup.
	ts := strconv.FormatInt(day0.Unix(), 10)
	for _, q := range append(append([]string{}, migrations[:4]...),
		"INSERT INTO meta VALUES ('mode', 'live')",
		"INSERT INTO targets (id, key, host) VALUES (7, 'ISP/decix', '192.0.2.1')",
		"INSERT INTO pings VALUES (7, "+ts+", 1, 1000, x'e8030000')",
		"INSERT INTO rollups VALUES (7, 3600, "+ts+", 1, 2, 1, 1000, x'e8030000', x'', NULL, NULL)",
		"PRAGMA user_version = 4") {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s := open(t, path)
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 5 {
		t.Fatalf("user_version %d, %v; want 5", v, err)
	}
	ps, err := s.Pings(ctx, 7, day0, day0.Add(Day))
	if want := []Ping{{TS: day0, Loss: 1, Samples: []uint32{1000}}}; err != nil || !reflect.DeepEqual(ps, want) {
		t.Errorf("pings after migration = %+v, %v", ps, err)
	}
	rs, err := s.Rollups(ctx, 7, Hour, day0, day0.Add(Day))
	want := []Rollup{{TS: day0, Runs: 1, Sent: 2, Loss: 1, MedianUS: 1000, Quantiles: []uint32{1000}}}
	if err != nil || !reflect.DeepEqual(rs, want) {
		t.Errorf("rollups after migration = %+v, %v", rs, err)
	}
	if err := s.AddPings(ctx, 7, []Ping{httpRun(day0.Add(5*time.Minute), 0, 1000)}); err != nil {
		t.Errorf("HTTP run after migration: %v", err)
	}
}
