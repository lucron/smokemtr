package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Bucket lengths of the rollups and how long data is kept, as the design's
// "Rollups and retention" fixes them. Ping runs and traces older than
// RawRetention, and 1-h rollups older than HourRetention, are expired; 1-d
// rollups, paths, path spans and addresses are kept.
const (
	Hour = time.Hour
	Day  = 24 * time.Hour

	RawRetention  = 30 * Day
	HourRetention = 400 * Day
)

// Bucket returns the start of the bucket of length res (Hour or Day) that
// holds t: buckets are aligned to UTC.
func Bucket(t time.Time, res time.Duration) time.Time {
	return time.Unix(floorTo(t.Unix(), int64(res/time.Second)), 0)
}

func floorTo(unix, res int64) int64 {
	return unix - ((unix%res)+res)%res
}

func validRes(res time.Duration) error {
	if res != Hour && res != Day {
		return fmt.Errorf("rollup resolution %v, want %v or %v", res, Hour, Day)
	}
	return nil
}

// Rollup summarises the ping runs and traces of one bucket of a target.
type Rollup struct {
	TS       time.Time // start of the bucket
	Runs     int       // ping runs in the bucket
	Sent     int       // pings sent in them
	Loss     int       // pings without an answer
	MedianUS uint32    // median of the pooled RTTs in µs; 0 if all pings were lost

	// Phases are the medians of the phases of the pooled successful HTTP
	// requests in µs; nil if there was none.
	Phases *[NumPhases]uint32

	// Quantiles are round(received / Runs) values in µs of the pooled RTTs,
	// ascending: the bucket drawn like one run of round(Sent / Runs) pings.
	Quantiles []uint32

	// Paths are the paths of the bucket's traces with their trace counts,
	// most traces first, ties by lower path id; empty without traces.
	Paths []PathCount

	// Hops are the hops of the dominant path (Paths[0]) with the statistics
	// aggregated over its traces; nil without traces. Rollups stores only
	// the statistics, the addresses come from the path.
	Hops []TraceHop
}

// PathCount is the number of traces of a bucket that took a path.
type PathCount struct {
	PathID int64
	Traces int
}

// roundDiv returns a / b rounded half up, for a ≥ 0 and b > 0.
func roundDiv(a, b int) int {
	return (2*a + b) / (2 * b)
}

// Summarize is the rollup of the given ping runs and traces, which are those
// of the bucket starting at ts (the caller selects them; ts is not checked
// against them). It is a pure function and the single definition of a
// rollup, also used for the open bucket of a graph and the demo history.
//
//   - Runs, Sent and Loss are sums over the runs.
//   - The received samples of all runs are pooled and sorted, n of them.
//     MedianUS is the one at index n/2 (0 if n is 0). With k = round(n / Runs),
//     Quantiles has k values: value q, 0 ≤ q < k, is the sample at index
//     min(n−1, floor((2q+1)·n / (2k))). A bucket in which every ping was lost
//     has none.
//   - Phases pools each phase of the HTTP runs on its own and takes the
//     sample at index n/2 of each, like MedianUS.
//   - Paths counts the traces per PathID, which every trace must have (as
//     Traces returns them).
//   - Hops belong to the dominant path: the addresses are the path's and the
//     statistics are aggregated over its traces per hop: Sent and Recv are
//     sums, Best the lowest best of the traces that had a reply, Avg the
//     mean of their avgs weighted by their replies, and Worst the highest
//     worst. Hops without any reply have 0 for all three.
//
// "Rounded" always means half up in integer arithmetic: round(a / b) is
// (2a + b) / 2b. Only Avg and the quantile count are rounded.
func Summarize(ts time.Time, pings []Ping, traces []Trace) Rollup {
	r := Rollup{TS: ts, Runs: len(pings)}
	var pool []uint32
	var phases HTTPRun
	for _, p := range pings {
		r.Sent += p.Loss + len(p.Samples)
		r.Loss += p.Loss
		pool = append(pool, p.Samples...)
		if p.HTTP != nil {
			for i, v := range p.HTTP.Phases {
				phases.Phases[i] = append(phases.Phases[i], v...)
			}
		}
	}
	for _, v := range phases.Phases {
		slices.Sort(v)
	}
	if m, ok := phases.Medians(); ok {
		r.Phases = &m
	}
	slices.Sort(pool)
	n := len(pool)
	if n > 0 {
		r.MedianUS = pool[n/2]
	}
	k := 0
	if r.Runs > 0 {
		k = roundDiv(n, r.Runs)
	}
	r.Quantiles = make([]uint32, k)
	for q := range k {
		r.Quantiles[q] = pool[min(n-1, (2*q+1)*n/(2*k))]
	}

	counts := map[int64]int{}
	for _, t := range traces {
		counts[t.PathID]++
	}
	for id, c := range counts {
		r.Paths = append(r.Paths, PathCount{id, c})
	}
	slices.SortFunc(r.Paths, func(a, b PathCount) int {
		if a.Traces != b.Traces {
			return b.Traces - a.Traces
		}
		return int(a.PathID - b.PathID)
	})
	if len(r.Paths) > 0 {
		r.Hops = aggregateHops(traces, r.Paths[0].PathID)
	}
	return r
}

// aggregateHops is the hop part of Summarize over the traces of one path.
func aggregateHops(traces []Trace, pathID int64) []TraceHop {
	var hops []TraceHop
	var sumAvg []uint64
	seen := make([]bool, 0) // per hop: some trace had a reply
	for _, t := range traces {
		if t.PathID != pathID {
			continue
		}
		if hops == nil {
			hops = make([]TraceHop, len(t.Hops))
			sumAvg = make([]uint64, len(t.Hops))
			seen = make([]bool, len(t.Hops))
			for i, h := range t.Hops {
				hops[i].Addrs = slices.Clone(h.Addrs)
			}
		}
		if len(t.Hops) != len(hops) {
			continue // not possible for traces of one path
		}
		for i, h := range t.Hops {
			a := &hops[i]
			a.Sent += h.Sent
			a.Recv += h.Recv
			if h.Recv == 0 {
				continue
			}
			if !seen[i] || h.Best < a.Best {
				a.Best = h.Best
			}
			a.Worst = max(a.Worst, h.Worst)
			sumAvg[i] += uint64(h.Avg) * uint64(h.Recv)
			seen[i] = true
		}
	}
	for i := range hops {
		if hops[i].Recv > 0 {
			hops[i].Avg = uint32((2*sumAvg[i] + uint64(hops[i].Recv)) / (2 * uint64(hops[i].Recv)))
		}
	}
	return hops
}

// encodePathMix returns rollups.path_mix: the number of entries and then the
// path id and trace count of each, as unsigned varints. No entries encode as
// no bytes.
func encodePathMix(ps []PathCount) []byte {
	b := []byte{}
	if len(ps) == 0 {
		return b
	}
	b = binary.AppendUvarint(b, uint64(len(ps)))
	for _, p := range ps {
		b = binary.AppendUvarint(b, uint64(p.PathID))
		b = binary.AppendUvarint(b, uint64(p.Traces))
	}
	return b
}

// decodePathMix is the inverse of encodePathMix. It returns an error, never
// panics, on input that encodePathMix cannot have produced: entries must
// have a positive path id and count, and nothing may follow the last one.
func decodePathMix(b []byte) ([]PathCount, error) {
	if len(b) == 0 {
		return nil, nil
	}
	next := func() (uint64, error) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, errors.New("path mix: truncated or overflowing")
		}
		b = b[n:]
		return v, nil
	}
	n, err := next()
	if err != nil {
		return nil, err
	}
	// An entry takes at least two bytes: do not trust n for allocation.
	if n == 0 || n > uint64(len(b))/2 {
		return nil, fmt.Errorf("path mix: %d entries in %d bytes", n, len(b))
	}
	ps := make([]PathCount, n)
	for i := range ps {
		id, err := next()
		if err != nil {
			return nil, err
		}
		c, err := next()
		if err != nil {
			return nil, err
		}
		if id == 0 || id > math.MaxInt64 || c == 0 || c > math.MaxInt32 {
			return nil, fmt.Errorf("path mix: implausible entry %d, %d", id, c)
		}
		ps[i] = PathCount{int64(id), int(c)}
	}
	if len(b) != 0 {
		return nil, fmt.Errorf("path mix: %d bytes after the last entry", len(b))
	}
	return ps, nil
}

const insertRollupSQL = `
INSERT INTO rollups (target_id, res, ts, runs, sent, loss, median_us, quantiles, path_mix, path_id, hopstats, phases)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// insertRollup stores a rollup with the statement of insertRollupSQL.
func insertRollup(ctx context.Context, st *sql.Stmt, targetID int64, res time.Duration, r Rollup) error {
	var median, pathID sql.NullInt64
	if r.Sent > r.Loss {
		median = sql.NullInt64{Int64: int64(r.MedianUS), Valid: true}
	}
	var stats []byte // NULL without traces
	if len(r.Paths) > 0 {
		pathID = sql.NullInt64{Int64: r.Paths[0].PathID, Valid: true}
		stats = encodeHopStats(r.Hops)
	}
	var phases []byte // NULL without successful HTTP requests
	if r.Phases != nil {
		phases = encodeSamples(r.Phases[:])
	}
	_, err := st.ExecContext(ctx, targetID, int64(res/time.Second), r.TS.Unix(), r.Runs, r.Sent, r.Loss,
		median, encodeSamples(r.Quantiles), encodePathMix(r.Paths), pathID, stats, phases)
	return err
}

// AddRollups stores rollups of a target at resolution res (Hour or Day) in
// one transaction. Each must start on a bucket boundary, have at least one
// run, consistent counts, ascending quantiles (at most as many as pings
// received), paths in the order Summarize gives with ids that exist (see
// PathID) and, with paths, one Hop per hop of the dominant path (only their
// statistics are stored). A bucket that already has a rollup is an error, and
// nothing is stored.
func (s *Store) AddRollups(ctx context.Context, targetID int64, res time.Duration, rs []Rollup) error {
	if err := validRes(res); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := tx.PrepareContext(ctx, insertRollupSQL)
	if err != nil {
		return err
	}
	defer st.Close()
	hopCounts := map[int64]int{} // path id -> number of hops, as far as seen
	for _, r := range rs {
		if err := r.validate(ctx, tx, res, hopCounts); err != nil {
			return fmt.Errorf("rollup at %v: %w", r.TS, err)
		}
		if err := insertRollup(ctx, st, targetID, res, r); err != nil {
			return fmt.Errorf("rollup at %v: %w", r.TS, err)
		}
	}
	return tx.Commit()
}

func (r Rollup) validate(ctx context.Context, q querier, res time.Duration, hopCounts map[int64]int) error {
	switch {
	case r.TS.Nanosecond() != 0 || r.TS.Unix()%int64(res/time.Second) != 0:
		return fmt.Errorf("start not aligned to %v", res)
	case r.Runs < 1:
		return errors.New("no ping runs")
	case r.Loss < 0 || r.Loss > r.Sent:
		return fmt.Errorf("%d of %d pings lost", r.Loss, r.Sent)
	case len(r.Quantiles) > r.Sent-r.Loss:
		return fmt.Errorf("%d quantiles of %d received pings", len(r.Quantiles), r.Sent-r.Loss)
	case !slices.IsSorted(r.Quantiles):
		return errors.New("quantiles not sorted")
	case r.Phases != nil && r.Loss == r.Sent:
		return errors.New("phases without a received ping")
	case len(r.Paths) == 0 && r.Hops != nil:
		return errors.New("hops without paths")
	}
	seen := map[int64]bool{}
	for i, p := range r.Paths {
		if p.Traces < 1 || seen[p.PathID] {
			return fmt.Errorf("path %d: %d traces or listed twice", p.PathID, p.Traces)
		}
		seen[p.PathID] = true
		if i > 0 && (p.Traces > r.Paths[i-1].Traces || p.Traces == r.Paths[i-1].Traces && p.PathID < r.Paths[i-1].PathID) {
			return errors.New("paths not ordered by traces, then id")
		}
		if _, ok := hopCounts[p.PathID]; ok {
			continue
		}
		var hops []byte
		err := q.QueryRowContext(ctx, "SELECT hops FROM paths WHERE id = ?", p.PathID).Scan(&hops)
		if errors.Is(err, sql.ErrNoRows) || err == nil && len(hops) == 0 {
			return fmt.Errorf("path %d does not exist", p.PathID)
		}
		if err != nil {
			return err
		}
		hopCounts[p.PathID] = int(hops[0])
	}
	if len(r.Paths) > 0 && len(r.Hops) != hopCounts[r.Paths[0].PathID] {
		return fmt.Errorf("%d hops, the dominant path has %d", len(r.Hops), hopCounts[r.Paths[0].PathID])
	}
	for i, h := range r.Hops {
		if h.Sent < 0 || h.Recv < 0 || h.Recv > h.Sent {
			return fmt.Errorf("hop %d: %d replies to %d probes", i+1, h.Recv, h.Sent)
		}
	}
	return nil
}

// Rollups returns the rollups of a target at resolution res with from <= TS
// < to, ordered by time. Hops are decoded with the addresses of the dominant
// path.
func (s *Store) Rollups(ctx context.Context, targetID int64, res time.Duration, from, to time.Time) ([]Rollup, error) {
	if err := validRes(res); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT r.ts, r.runs, r.sent, r.loss, coalesce(r.median_us, 0), r.quantiles, r.path_mix, r.path_id, r.hopstats, p.hops, r.phases
FROM rollups r LEFT JOIN paths p ON p.id = r.path_id
WHERE r.target_id = ? AND r.res = ? AND r.ts >= ? AND r.ts < ?
ORDER BY r.ts`, targetID, int64(res/time.Second), from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []Rollup
	for rows.Next() {
		var ts int64
		var median int64
		var quantiles, mix, stats, path, phases []byte
		var pathID sql.NullInt64
		var r Rollup
		if err := rows.Scan(&ts, &r.Runs, &r.Sent, &r.Loss, &median, &quantiles, &mix, &pathID, &stats, &path, &phases); err != nil {
			return nil, err
		}
		r.TS, r.MedianUS = time.Unix(ts, 0), uint32(median)
		if err := r.decode(quantiles, mix, pathID, stats, path); err != nil {
			return nil, fmt.Errorf("rollup at %d: %w", ts, err)
		}
		if phases != nil {
			if len(phases) != 4*NumPhases {
				return nil, fmt.Errorf("rollup at %d: phases blob of %d bytes, want %d", ts, len(phases), 4*NumPhases)
			}
			r.Phases = new([NumPhases]uint32)
			for i := range r.Phases {
				r.Phases[i] = binary.LittleEndian.Uint32(phases[4*i:])
			}
		}
		rs = append(rs, r)
	}
	return rs, rows.Err()
}

// decode fills Quantiles, Paths and Hops from the stored columns.
func (r *Rollup) decode(quantiles, mix []byte, pathID sql.NullInt64, stats, path []byte) (err error) {
	if r.Quantiles, err = decodeSamples(quantiles); err != nil {
		return err
	}
	if r.Paths, err = decodePathMix(mix); err != nil {
		return err
	}
	if len(r.Paths) == 0 {
		if pathID.Valid || stats != nil {
			return errors.New("path or hop statistics without a path mix")
		}
		return nil
	}
	if !pathID.Valid || pathID.Int64 != r.Paths[0].PathID || stats == nil {
		return errors.New("path and hop statistics do not match the path mix")
	}
	if r.Hops, err = decodePath(path); err == nil {
		err = decodeHopStats(stats, r.Hops)
	}
	return err
}

// FirstPing returns the timestamp of the earliest stored ping run of a
// target, and false if there is none.
func (s *Store) FirstPing(ctx context.Context, targetID int64) (time.Time, bool, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT min(ts) FROM pings WHERE target_id = ?", targetID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(ts.Int64, 0), true, nil
}

// LastRollup returns the start of the latest rollup of a target at
// resolution res, and false if there is none.
func (s *Store) LastRollup(ctx context.Context, targetID int64, res time.Duration) (time.Time, bool, error) {
	if err := validRes(res); err != nil {
		return time.Time{}, false, err
	}
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT max(ts) FROM rollups WHERE target_id = ? AND res = ?",
		targetID, int64(res/time.Second)).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(ts.Int64, 0), true, nil
}

// RollUp adds the rollups that are due, for every target of the store and
// both resolutions, and returns how many it added. Per target and
// resolution it continues after the latest stored bucket, or starts at the
// bucket of the target's first ping run, and adds each bucket that has ping
// runs and is complete: now >= start + res + margin, margin being the longest
// step, since the runs of a step may be stored until the step is over (whole
// seconds). A bucket is computed from the raw runs and traces, the 1-d ones
// too, never from the 1-h rollups. Rollups are only inserted, so a run stored
// after its bucket was rolled up is not counted. Each target and resolution
// is one transaction, reading one bucket at a time. An error for one target
// does not stop the others; the errors are joined.
func (s *Store) RollUp(ctx context.Context, now time.Time, margin time.Duration) (int, error) {
	targets, err := s.Targets(ctx)
	if err != nil {
		return 0, err
	}
	added := 0
	var errs []error
	for _, t := range targets {
		for _, res := range []time.Duration{Hour, Day} {
			n, err := s.rollUp(ctx, t.ID, res, now, margin)
			added += n
			if err != nil {
				if ctx.Err() != nil {
					return added, ctx.Err()
				}
				errs = append(errs, fmt.Errorf("roll up %s per %v: %w", t.Key, res, err))
			}
		}
	}
	return added, errors.Join(errs...)
}

func (s *Store) rollUp(ctx context.Context, targetID int64, res time.Duration, now time.Time, margin time.Duration) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	st, err := tx.PrepareContext(ctx, insertRollupSQL)
	if err != nil {
		return 0, err
	}
	defer st.Close()

	resSec := int64(res / time.Second)
	limit := now.Unix() - int64(margin/time.Second) // a bucket is complete if ts + res <= limit
	cursor := int64(math.MinInt64)                  // no bucket before this one
	var latest sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT max(ts) FROM rollups WHERE target_id = ? AND res = ?", targetID, resSec).Scan(&latest)
	if err != nil {
		return 0, err
	}
	if latest.Valid {
		cursor = latest.Int64 + resSec
	}
	added := 0
	for {
		// Jump to the next bucket with runs: a gap costs one query, not one
		// per empty bucket.
		var next sql.NullInt64
		err := tx.QueryRowContext(ctx, "SELECT min(ts) FROM pings WHERE target_id = ? AND ts >= ?", targetID, cursor).Scan(&next)
		if err != nil {
			return 0, err
		}
		if !next.Valid {
			break
		}
		start := floorTo(next.Int64, resSec)
		if start+resSec > limit {
			break
		}
		from, to := time.Unix(start, 0), time.Unix(start+resSec, 0)
		pings, err := queryPings(ctx, tx, targetID, from, to)
		if err != nil {
			return 0, err
		}
		traces, err := queryTraces(ctx, tx, targetID, from, to)
		if err != nil {
			return 0, err
		}
		if err := insertRollup(ctx, st, targetID, res, Summarize(from, pings, traces)); err != nil {
			return 0, err
		}
		added++
		cursor = start + resSec
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return added, nil
}

// Expire deletes what is past its retention and returns the number of rows
// deleted: ping runs and traces older than RawRetention, but only those
// before the end of the target's latest 1-h and latest 1-d rollup (a target
// lacking either keeps all its raw data), and 1-h rollups older than
// HourRetention. Nothing else is touched: not 1-d rollups, paths, path spans
// or addresses. Each transaction deletes at most a day of data of one
// target, so that the scheduler's writes are not held up.
func (s *Store) Expire(ctx context.Context, now time.Time) (int64, error) {
	targets, err := s.Targets(ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, t := range targets {
		n, err := s.expire(ctx, t.ID, now)
		total += n
		if err != nil {
			return total, fmt.Errorf("expire %s: %w", t.Key, err)
		}
	}
	return total, nil
}

func (s *Store) expire(ctx context.Context, targetID int64, now time.Time) (int64, error) {
	rawEnd := now.Add(-RawRetention).Unix()
	for _, res := range []time.Duration{Hour, Day} {
		last, ok, err := s.LastRollup(ctx, targetID, res)
		if err != nil {
			return 0, err
		}
		if !ok {
			rawEnd = math.MinInt64
			break
		}
		rawEnd = min(rawEnd, last.Unix()+int64(res/time.Second))
	}
	n, err := s.deleteBefore(ctx, targetID, rawEnd, expiry{"pings", ""}, expiry{"traces", ""})
	if err != nil {
		return n, err
	}
	hourly := expiry{"rollups", fmt.Sprintf("res = %d", int64(Hour/time.Second))}
	m, err := s.deleteBefore(ctx, targetID, now.Add(-HourRetention).Unix(), hourly)
	return n + m, err
}

// expiry names rows of a table of a target by ts, optionally narrowed by a
// further condition.
type expiry struct{ table, filter string }

func (e expiry) where() string {
	if e.filter == "" {
		return "target_id = ?"
	}
	return "target_id = ? AND " + e.filter
}

// deleteBefore deletes the rows with ts < end, a day of rows after the
// earliest one per transaction, and returns the number deleted.
func (s *Store) deleteBefore(ctx context.Context, targetID, end int64, es ...expiry) (int64, error) {
	var total int64
	for {
		var first int64
		found := false
		for _, e := range es {
			var ts sql.NullInt64
			err := s.db.QueryRowContext(ctx, "SELECT min(ts) FROM "+e.table+" WHERE "+e.where(), targetID).Scan(&ts)
			if err != nil {
				return total, err
			}
			if ts.Valid && (!found || ts.Int64 < first) {
				first, found = ts.Int64, true
			}
		}
		if !found || first >= end {
			return total, nil
		}
		until := min(first+int64(Day/time.Second), end)
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, err
		}
		for _, e := range es {
			res, err := tx.ExecContext(ctx, "DELETE FROM "+e.table+" WHERE "+e.where()+" AND ts < ?", targetID, until)
			if err != nil {
				tx.Rollback()
				return total, err
			}
			n, _ := res.RowsAffected()
			total += n
		}
		if err := tx.Commit(); err != nil {
			return total, err
		}
	}
}
