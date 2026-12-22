package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tempDB(t *testing.T) string { return filepath.Join(t.TempDir(), "smokemtr.db") }

func TestTargets(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	a, err := s.PutTarget(ctx, "ISP/decix", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.PutTarget(ctx, "DNS/google", "dns.google")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.PutTarget(ctx, "ISP/decix", "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	if again != a || a == b {
		t.Errorf("ids: decix %d, then %d; google %d", a, again, b)
	}
	if id, ok, err := s.TargetID(ctx, "DNS/google"); id != b || !ok || err != nil {
		t.Errorf("TargetID(DNS/google) = %d, %v, %v; want %d", id, ok, err, b)
	}
	if _, ok, err := s.TargetID(ctx, "nope"); ok || err != nil {
		t.Errorf("TargetID(nope) = %v, %v", ok, err)
	}
	got, err := s.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Target{{b, "DNS/google", "dns.google"}, {a, "ISP/decix", "192.0.2.2"}}
	if !slices.Equal(got, want) {
		t.Errorf("Targets = %v, want %v", got, want)
	}
}

func TestMedian(t *testing.T) {
	for _, tc := range []struct {
		samples []uint32
		want    uint32
		ok      bool
	}{
		{nil, 0, false},
		{[]uint32{7}, 7, true},
		{[]uint32{1, 2}, 2, true},
		{[]uint32{1, 2, 3}, 2, true},
		{[]uint32{1, 2, 3, 4}, 3, true},
	} {
		got, ok := Ping{Samples: tc.samples}.Median()
		if got != tc.want || ok != tc.ok {
			t.Errorf("Median(%v) = %d, %v; want %d, %v", tc.samples, got, ok, tc.want, tc.ok)
		}
	}
}

func step(i int) time.Time { return time.Unix(1_760_000_000+int64(i)*300, 0) }

func equalPings(a, b []Ping) bool {
	return slices.EqualFunc(a, b, func(x, y Ping) bool {
		return x.TS.Equal(y.TS) && x.Loss == y.Loss && slices.Equal(x.Samples, y.Samples)
	})
}

func TestPingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	s := open(t, path)
	id, err := s.PutTarget(ctx, "ISP/decix", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.PutTarget(ctx, "other", "192.0.2.9")
	if err != nil {
		t.Fatal(err)
	}
	ps := []Ping{
		{TS: step(0), Loss: 0, Samples: []uint32{9_800, 10_100, 10_200, 12_000}},
		{TS: step(1), Loss: 20, Samples: nil}, // full loss
		{TS: step(2), Loss: 2, Samples: []uint32{1, 4_294_967_295}},
		{TS: step(3), Loss: 0, Samples: []uint32{5}},
	}
	// Out of order on purpose: reads come back ordered by time.
	if err := s.AddPings(ctx, id, []Ping{ps[2], ps[0], ps[3], ps[1]}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPings(ctx, other, []Ping{{TS: step(1), Samples: []uint32{1}}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		from, to time.Time
		want     []Ping
	}{
		{"all", step(0), step(4), ps},
		{"half-open", step(1), step(3), ps[1:3]},
		{"empty", step(4), step(9), nil},
	} {
		got, err := s.Pings(ctx, id, tc.from, tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if !equalPings(got, tc.want) {
			t.Errorf("%s: Pings = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Summaries carry loss and median, ordered, 0 for a full loss.
	sums, err := s.RunSummaries(ctx, id, step(1), step(4))
	if err != nil {
		t.Fatal(err)
	}
	want := []RunSummary{{step(1), 20, 0}, {step(2), 2, 4_294_967_295}, {step(3), 0, 5}}
	if !reflect.DeepEqual(sums, want) {
		t.Errorf("RunSummaries = %v, want %v", sums, want)
	}

	// The stored median follows the samples, NULL on full loss.
	var medians []sql.NullInt64
	rows, err := s.db.QueryContext(ctx, "SELECT median_us FROM pings WHERE target_id = ? ORDER BY ts", id)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var m sql.NullInt64
		if err := rows.Scan(&m); err != nil {
			t.Fatal(err)
		}
		medians = append(medians, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	wantMedians := []sql.NullInt64{{Int64: 10_200, Valid: true}, {}, {Int64: 4_294_967_295, Valid: true}, {Int64: 5, Valid: true}}
	if !slices.Equal(medians, wantMedians) {
		t.Errorf("median_us = %v, want %v", medians, wantMedians)
	}

	// Data survives closing and reopening.
	s.Close()
	s = open(t, path)
	got, err := s.Pings(ctx, id, step(0), step(4))
	if err != nil {
		t.Fatal(err)
	}
	if !equalPings(got, ps) {
		t.Errorf("after reopen: Pings = %v, want %v", got, ps)
	}
}

func TestAddPingsRejects(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id, err := s.PutTarget(ctx, "t", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddPings(ctx, id, []Ping{{TS: step(0), Samples: []uint32{1}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		targetID int64
		ps       []Ping
		want     string
	}{
		{"negative loss", id, []Ping{{TS: step(1), Loss: -1}}, "negative loss"},
		{"unsorted", id, []Ping{{TS: step(1), Samples: []uint32{2, 1}}}, "not sorted"},
		{"fractional ts", id, []Ping{{TS: step(1).Add(time.Millisecond)}}, "whole seconds"},
		// The first run is valid, the second duplicates a stored step: the
		// transaction must leave neither.
		{"duplicate", id, []Ping{{TS: step(1)}, {TS: step(0)}}, "UNIQUE"},
		{"unknown target", id + 100, []Ping{{TS: step(1)}}, "FOREIGN KEY"},
	} {
		err := s.AddPings(ctx, tc.targetID, tc.ps)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	got, err := s.Pings(ctx, id, step(0), step(9))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Ping{{TS: step(0), Samples: []uint32{1}}}; !equalPings(got, want) {
		t.Errorf("after rejected writes: Pings = %v, want %v", got, want)
	}
}

func TestSchemaVersion(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	s := open(t, path)
	var v int
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if v != Version || v != 4 || mode != "wal" {
		t.Errorf("user_version %d, journal_mode %s; want %d (4), wal", v, mode, Version)
	}

	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, path, Live); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("newer schema: err = %v", err)
	}
}

func TestForeignDatabase(t *testing.T) {
	ctx := context.Background()
	path := tempDB(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE x (y)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(ctx, path, Live); err == nil || !strings.Contains(err.Error(), "not a SmokeMTR database") {
		t.Errorf("foreign database: err = %v", err)
	}
}

func TestConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	const n = 8
	errc := make(chan error, n)
	for i := range n {
		go func() {
			id, err := s.PutTarget(ctx, string(rune('a'+i)), "192.0.2.1")
			if err == nil {
				for j := range 20 {
					if err = s.AddPings(ctx, id, []Ping{{TS: step(j), Samples: []uint32{uint32(j)}}}); err != nil {
						break
					}
				}
			}
			errc <- err
		}()
	}
	for range n {
		if err := <-errc; err != nil {
			t.Error(err)
		}
	}
	ts, err := s.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range ts {
		ps, err := s.Pings(ctx, tg.ID, step(0), step(20))
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != 20 {
			t.Errorf("target %s: %d pings, want 20", tg.Key, len(ps))
		}
	}
	if len(ts) != n {
		t.Errorf("%d targets, want %d", len(ts), n)
	}
}

func TestMode(t *testing.T) {
	ctx := context.Background()
	live, demo := tempDB(t), tempDB(t)
	open(t, live).Close()
	s, err := Open(ctx, demo, Demo)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, tc := range []struct {
		path string
		mode Mode
		ok   bool
	}{
		{live, Live, true},
		{live, Demo, false},
		{demo, Demo, true},
		{demo, Live, false},
		{live, "", false},
	} {
		s, err := Open(ctx, tc.path, tc.mode)
		if (err == nil) != tc.ok {
			t.Errorf("Open(%s, %q): err = %v, want ok %v", filepath.Base(filepath.Dir(tc.path)), tc.mode, err, tc.ok)
		}
		if err == nil {
			s.Close()
		}
	}
}

func TestLastPing(t *testing.T) {
	ctx := context.Background()
	s := open(t, tempDB(t))
	id, err := s.PutTarget(ctx, "t", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.LastPing(ctx, id); ok || err != nil {
		t.Errorf("LastPing on no data = %v, %v", ok, err)
	}
	if err := s.AddPings(ctx, id, []Ping{{TS: step(3)}, {TS: step(1)}}); err != nil {
		t.Fatal(err)
	}
	if ts, ok, err := s.LastPing(ctx, id); !ts.Equal(step(3)) || !ok || err != nil {
		t.Errorf("LastPing = %v, %v, %v; want %v", ts, ok, err, step(3))
	}
}
