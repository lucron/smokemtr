package web

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/demo"
	"github.com/lucron/smokemtr/internal/store"
)

// Log cold and cached requests against a full raw history, rather than a
// tiny fixture that hides repeated trace decoding.
func TestStatusTiming(t *testing.T) {
	ctx := context.Background()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st := openEmptyDemo(t)
	if _, err := demo.Fill(ctx, st, cfg, apiNow.Add(-demo.History), apiNow); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Demo: true, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	var previous string
	for _, state := range []string{"cold", "cached"} {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		res, body := get(t, s, "/")
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if res.StatusCode != 200 || previous != "" && body != previous {
			t.Fatal("cached status differs from the initial page")
		}
		previous = body
		t.Logf("%s status, 10 days of demo data: %v, %.1f MiB allocated", state, elapsed,
			float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
	}
}

func TestSparkline(t *testing.T) {
	const step = 300
	run := func(i int, loss int, ms float64) store.RunSummary {
		return store.RunSummary{TS: time.Unix(int64(i)*step, 0), Loss: loss, MedianUS: uint32(ms * 1000)}
	}
	// 30 h of 300-s steps: 72 buckets of 5 steps.
	var runs []store.RunSummary
	for i := range 360 {
		switch {
		case i < 5:
			runs = append(runs, run(i, 0, 10)) // bucket 0: 10 ms
		case i < 10:
			runs = append(runs, run(i, 0, 20)) // bucket 1: 20 ms
		case i < 15:
			runs = append(runs, run(i, 20, 0)) // bucket 2: full loss
		case i >= 20 && i < 25:
			runs = append(runs, run(i, 0, 15)) // bucket 4 after a gap
		}
	}
	got := newSparkline(runs, 0, step, 360)
	if want := "M0.5 19.0h0L1.5 1.0M4.5 10.0h0"; got.Line != want {
		t.Errorf("line %q, want %q", got.Line, want)
	}
	if want := "M2.5 20V17"; got.Lost != want {
		t.Errorf("lost %q, want %q", got.Lost, want)
	}
	if empty := newSparkline(nil, 0, step, 360); empty.Line != "" || empty.Lost != "" {
		t.Errorf("empty %+v", empty)
	}
}

func TestLossIndex(t *testing.T) {
	for _, c := range []struct{ loss, pings, want int }{
		{0, 20, 0}, {1, 20, 1}, {3, 20, 3}, {4, 20, 4}, {9, 20, 4}, {10, 20, 5}, {18, 20, 5}, {19, 20, 6}, {20, 20, 6},
		{1, 10, 2}, {5, 10, 5}, {0, 0, 0},
	} {
		if got := lossIndex(c.loss, c.pings); got != c.want {
			t.Errorf("lossIndex(%d, %d) = %d, want %d", c.loss, c.pings, got, c.want)
		}
	}
}
