package demo

import (
	"context"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

// miniConfig has three targets of the demo tree, with the names of their
// profiles: a traced normal one, an always dead traced one and an untraced one.
func miniConfig(t *testing.T) *config.Config {
	t.Helper()
	const text = `*** General ***
owner = test

*** Database ***
step  = 300
pings = 20

*** Probes ***
+ FPing
+ MTR
cycles = 10

*** Targets ***
probe = FPing
trace = MTR
menu = Top
title = Top

+ ISP
menu = ISP

++ gateway
menu = gateway
host = 198.51.100.10

+ EdgeCases
menu = Edge

++ dead
menu = dead
host = 192.0.2.10

++ plain
menu = plain
host = 192.0.2.11
trace = none
`
	cfg, err := config.Load(fstest.MapFS{"demo": {Data: []byte(text)}}, "demo")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

var firstDay = time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)

// filled is a demo store with three days of raw data from firstDay.
func filled(t *testing.T, cfg *config.Config) *store.Store {
	t.Helper()
	st := openDemo(t, store.Demo)
	if _, err := Fill(context.Background(), st, cfg, firstDay, firstDay.Add(3*store.Day-time.Second)); err != nil {
		t.Fatal(err)
	}
	return st
}

func allRollups(t *testing.T, st *store.Store, cfg *config.Config) map[string][]store.Rollup {
	t.Helper()
	ids := targetIDs(t, st)
	m := map[string][]store.Rollup{}
	for tg := range cfg.Measured() {
		rs, err := st.Rollups(context.Background(), ids[tg.Path], store.Day, time.Unix(0, 0), time.Unix(1<<40, 0))
		if err != nil {
			t.Fatal(err)
		}
		m[tg.Path] = rs
	}
	return m
}

func TestFillHistoryRefusesLive(t *testing.T) {
	st := openDemo(t, store.Live)
	if n, err := FillHistory(context.Background(), st, miniConfig(t)); err == nil || n != 0 {
		t.Fatalf("FillHistory into a live store: %d, %v", n, err)
	}
}

func TestHistoryRollups(t *testing.T) {
	ctx := context.Background()
	cfg := miniConfig(t)
	st := filled(t, cfg)
	var pings, traces int
	count := func() {
		for tg := range cfg.Measured() {
			id := targetIDs(t, st)[tg.Path]
			ps, _ := st.Pings(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
			ts, _ := st.Traces(ctx, id, time.Unix(0, 0), time.Unix(1<<40, 0))
			pings += len(ps)
			traces += len(ts)
		}
	}
	count()
	rawPings, rawTraces := pings, traces

	n, err := FillHistory(ctx, st, cfg)
	if err != nil || n != 3*HistoryDays {
		t.Fatalf("FillHistory = %d, %v; want %d", n, err, 3*HistoryDays)
	}
	pings, traces = 0, 0
	count()
	if pings != rawPings || traces != rawTraces {
		t.Errorf("raw data changed: %d pings, %d traces; was %d, %d", pings, traces, rawPings, rawTraces)
	}

	got := allRollups(t, st, cfg)
	for path, rs := range got {
		if len(rs) != HistoryDays {
			t.Fatalf("%s: %d rollups, want %d", path, len(rs), HistoryDays)
		}
		for i, r := range rs {
			want := firstDay.Add(time.Duration(i-HistoryDays) * store.Day)
			if !r.TS.Equal(want) {
				t.Fatalf("%s: rollup %d at %v, want %v", path, i, r.TS, want)
			}
			if r.Runs != 288/historyStride || r.Sent != r.Runs*20 {
				t.Fatalf("%s at %v: %d runs, %d pings", path, r.TS, r.Runs, r.Sent)
			}
		}
	}
	for _, r := range got["EdgeCases/dead"] {
		if r.Loss != r.Sent || r.MedianUS != 0 || len(r.Quantiles) != 0 {
			t.Fatalf("dead at %v: %+v", r.TS, r)
		}
	}
	someLoss := 0
	for _, r := range got["ISP/gateway"] {
		if r.MedianUS < 1000 || r.MedianUS > 3500 || len(r.Quantiles) == 0 {
			t.Fatalf("gateway at %v: median %d, %d quantiles", r.TS, r.MedianUS, len(r.Quantiles))
		}
		if r.Loss > 0 {
			someLoss++
		}
	}
	if someLoss == 0 {
		t.Error("gateway lost nothing in 350 days")
	}
	// Traces: a path mix and hop statistics for traced targets, none otherwise.
	for _, r := range got["ISP/gateway"] {
		if len(r.Paths) == 0 || len(r.Hops) == 0 {
			t.Fatalf("gateway at %v: paths %v, %d hops", r.TS, r.Paths, len(r.Hops))
		}
		total := 0
		for _, p := range r.Paths {
			total += p.Traces
		}
		if total != r.Runs {
			t.Fatalf("gateway at %v: %d traces in the mix, %d runs", r.TS, total, r.Runs)
		}
	}
	for _, r := range got["EdgeCases/plain"] {
		if len(r.Paths) != 0 || r.Hops != nil {
			t.Fatalf("untraced target at %v has paths %v", r.TS, r.Paths)
		}
	}

	// Once: a second call finds the history and adds nothing.
	if n, err := FillHistory(ctx, st, cfg); err != nil || n != 0 {
		t.Errorf("second FillHistory = %d, %v", n, err)
	}

	// Deterministic: another database filled the same way gets the same rollups.
	other := filled(t, cfg)
	if _, err := FillHistory(ctx, other, cfg); err != nil {
		t.Fatal(err)
	}
	if again := allRollups(t, other, cfg); !reflect.DeepEqual(again, got) {
		t.Error("history differs between two databases")
	}
}

func TestHistoryThenRollUp(t *testing.T) {
	ctx := context.Background()
	cfg := miniConfig(t)
	st := filled(t, cfg)
	if _, err := FillHistory(ctx, st, cfg); err != nil {
		t.Fatal(err)
	}
	// The job after the 3 days: three days and 72 hours per target.
	n, err := st.RollUp(ctx, firstDay.Add(3*store.Day+10*time.Minute), 5*time.Minute)
	if err != nil || n != 3*(3+72) {
		t.Fatalf("RollUp = %d, %v; want %d", n, err, 3*(3+72))
	}
	got := allRollups(t, st, cfg)
	for path, rs := range got {
		if len(rs) != HistoryDays+3 {
			t.Fatalf("%s: %d day rollups, want %d", path, len(rs), HistoryDays+3)
		}
		for i := 1; i < len(rs); i++ {
			if !rs[i].TS.Equal(rs[i-1].TS.Add(store.Day)) {
				t.Fatalf("%s: days %v and %v are not consecutive", path, rs[i-1].TS, rs[i].TS)
			}
		}
		// The raw days have all 288 runs.
		if r := rs[HistoryDays]; !r.TS.Equal(firstDay) || r.Runs != 288 {
			t.Errorf("%s: first raw day %v with %d runs", path, r.TS, r.Runs)
		}
	}
	if n, err := st.RollUp(ctx, firstDay.Add(3*store.Day+10*time.Minute), 5*time.Minute); err != nil || n != 0 {
		t.Errorf("second RollUp = %d, %v", n, err)
	}
	// A job that ran first does not prevent the history: it only needs the
	// days before the raw data.
	late := filled(t, cfg)
	if _, err := late.RollUp(ctx, firstDay.Add(3*store.Day+10*time.Minute), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if n, err := FillHistory(ctx, late, cfg); err != nil || n != 3*HistoryDays {
		t.Errorf("FillHistory after the job = %d, %v; want %d", n, err, 3*HistoryDays)
	}
	if again := allRollups(t, late, cfg); !reflect.DeepEqual(again, got) {
		t.Error("history before the job differs from history after it")
	}
}

// The whole tree: every target gets its history, in a reasonable time.
func TestHistoryFullTree(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about 10 s")
	}
	ctx := context.Background()
	cfg := demoConfig(t)
	st := filled(t, cfg)
	begin := time.Now()
	n, err := FillHistory(ctx, st, cfg)
	took := time.Since(begin)
	if err != nil || n != len(bases)*HistoryDays {
		t.Fatalf("FillHistory = %d, %v; want %d", n, err, len(bases)*HistoryDays)
	}
	t.Logf("%d rollups of %d targets in %v", n, len(bases), took.Round(time.Millisecond))
	if took > 60*time.Second {
		t.Errorf("FillHistory took %v", took)
	}
}
