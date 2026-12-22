package demo

import (
	"context"
	"fmt"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

// HistoryDays is how many days of 1-d rollups FillHistory writes before a
// target's raw data: with the 10 days of History, the 360-d graph.
const HistoryDays = 350

// historyStride is the number of steps between the runs a history day is
// computed from: every step takes 45 s for the whole tree, every third about
// 15 s. A history day thus has a third of the runs a stored day has (96 of
// 288), from the same generator; the rollup's sums and quantiles are those
// of fewer runs. Not every fourth step: the flapping edge case changes its
// route every two steps, and every fourth step would always meet one route.
const historyStride = 3

// FillHistory writes the 1-d rollups of the HistoryDays days before the UTC
// day of each measured target's first stored ping run, for the targets that
// have no rollup for the day before it yet. Each day is computed by
// store.Summarize from runs and traces generated on the fly, as Fill would
// generate them, and not stored. Rollups are only inserted, and only for
// days before the raw data, so they never clash with those of the rollup
// job. It refuses a store not opened in store.Demo mode, and returns the
// number of rollups added.
func FillHistory(ctx context.Context, st *store.Store, cfg *config.Config) (int, error) {
	if st.Mode() != store.Demo {
		return 0, fmt.Errorf("demo data goes only into a demo database, not a %s one", st.Mode())
	}
	added := 0
	for t := range cfg.Measured() {
		id, err := st.PutTarget(ctx, t.Path, t.Host)
		if err != nil {
			return added, err
		}
		first, ok, err := st.FirstPing(ctx, id)
		if err != nil {
			return added, err
		}
		if !ok {
			continue
		}
		firstDay := store.Bucket(first, store.Day)
		have, err := st.Rollups(ctx, id, store.Day, firstDay.Add(-store.Day), firstDay)
		if err != nil {
			return added, err
		}
		if len(have) > 0 {
			continue
		}
		rs, err := historyRollups(ctx, st, t, firstDay)
		if err != nil {
			return added, err
		}
		if err := st.AddRollups(ctx, id, store.Day, rs); err != nil {
			return added, fmt.Errorf("demo target %s: %w", t.Path, err)
		}
		added += len(rs)
	}
	return added, nil
}

// historyRollups computes the target's 1-d rollups for the HistoryDays days
// before firstDay.
func historyRollups(ctx context.Context, st *store.Store, t *config.Target, firstDay time.Time) ([]store.Rollup, error) {
	gen := newGenerator(t)
	step := int64(t.Step) * historyStride
	// The generator's route differs by variant and by whether the
	// destination answered; the path id of each is looked up once.
	type routeKey struct {
		variant int
		dead    bool
	}
	pathIDs := map[routeKey]int64{}
	var rs []store.Rollup
	for d := HistoryDays; d >= 1; d-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		day := firstDay.Add(-time.Duration(d) * store.Day)
		var pings []store.Ping
		var traces []store.Trace
		for ts := day.Unix() + (step-day.Unix()%step)%step; ts < day.Unix()+86400; ts += step {
			p := gen.ping(ts)
			pings = append(pings, p)
			if !gen.trace {
				continue
			}
			tr := gen.traceAt(ts, p)
			key := routeKey{gen.path(ts), len(p.Samples) == 0}
			if _, ok := pathIDs[key]; !ok {
				pid, err := st.PathID(ctx, tr.Hops)
				if err != nil {
					return nil, fmt.Errorf("demo target %s: %w", t.Path, err)
				}
				pathIDs[key] = pid
			}
			tr.PathID = pathIDs[key]
			traces = append(traces, tr)
		}
		rs = append(rs, store.Summarize(day, pings, traces))
	}
	return rs, nil
}
