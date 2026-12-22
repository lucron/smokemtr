package web

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/route"
	"github.com/lucron/smokemtr/internal/store"
)

// longRanges are the ranges /api/series serves from rollups: 240 hours and
// 360 days, as in the mock (design, "Rollups and retention").
var longRanges = map[string]struct {
	length, res time.Duration
}{
	"10d":  {240 * time.Hour, store.Hour},
	"360d": {360 * store.Day, store.Day},
}

// buckets returns the rollups of a target at resolution res with from <= TS
// < to: the stored ones, and after the latest of them (or from from on, if
// none is stored in the range) the buckets computed from the raw data, which
// covers the open bucket and a complete one the job has not rolled up yet.
func (s *Server) buckets(ctx context.Context, id int64, res time.Duration, from, to time.Time) ([]store.Rollup, error) {
	rs, err := s.opts.Store.Rollups(ctx, id, res, from, to)
	if err != nil {
		return nil, err
	}
	rawFrom := from
	if len(rs) > 0 {
		rawFrom = rs[len(rs)-1].TS.Add(res)
	}
	if !rawFrom.Before(to) {
		return rs, nil
	}
	ps, err := s.opts.Store.Pings(ctx, id, rawFrom, to)
	if err != nil || len(ps) == 0 {
		return rs, err
	}
	trs, err := s.opts.Store.Traces(ctx, id, rawFrom, to)
	if err != nil {
		return nil, err
	}
	// Both are ordered by time: one bucket after the other.
	for len(ps) > 0 {
		b := store.Bucket(ps[0].TS, res)
		end := b.Add(res)
		n := 0
		for n < len(ps) && ps[n].TS.Before(end) {
			n++
		}
		for len(trs) > 0 && trs[0].TS.Before(b) {
			trs = trs[1:]
		}
		m := 0
		for m < len(trs) && trs[m].TS.Before(end) {
			m++
		}
		rs = append(rs, store.Summarize(b, ps[:n], trs[:m]))
		ps, trs = ps[n:], trs[m:]
	}
	return rs, nil
}

// asMix turns the path mix of every bucket into a mix of AS paths, by the
// rule of internal/route (a path whose last hop answered has its own AS
// path, from the latest known AS numbers). It returns the AS paths, most
// traces over all buckets first, ties by first appearance, and per bucket
// [traces, i0, c0, i1, c1, ...]: all its traces, then the AS paths' indexes
// with their trace counts, most first. Traces without an AS path count only
// in the total.
func (s *Server) asMix(ctx context.Context, rs []store.Rollup) ([][]int, [][]int, error) {
	var ids []int64
	seen := map[int64]bool{}
	for _, r := range rs {
		for _, p := range r.Paths {
			if !seen[p.PathID] {
				seen[p.PathID] = true
				ids = append(ids, p.PathID)
			}
		}
	}
	paths, err := s.opts.Store.Paths(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var addrs []netip.Addr
	have := map[netip.Addr]bool{}
	for _, p := range paths {
		for _, h := range p {
			for _, a := range h {
				if a = a.Unmap(); !have[a] {
					have[a] = true
					addrs = append(addrs, a)
				}
			}
		}
	}
	infos, err := s.opts.Store.AddrInfos(ctx, addrs)
	if err != nil {
		return nil, nil, err
	}

	// AS path per path id, interned: -1 for none.
	var aspaths [][]int
	keys := map[string]int{}
	of := map[int64]int{}
	for _, id := range ids {
		p := route.ASPath(paths[id], func(a netip.Addr) int { return infos[a].ASN })
		if p == nil {
			of[id] = -1
			continue
		}
		var b strings.Builder
		for _, a := range p {
			b.WriteString(strconv.Itoa(a))
			b.WriteByte(',')
		}
		k, ok := keys[b.String()]
		if !ok {
			k = len(aspaths)
			keys[b.String()] = k
			aspaths = append(aspaths, p)
		}
		of[id] = k
	}

	per := make([]map[int]int, len(rs))
	total := make([]int, len(aspaths))
	for i, r := range rs {
		per[i] = map[int]int{}
		for _, p := range r.Paths {
			if k := of[p.PathID]; k >= 0 {
				per[i][k] += p.Traces
				total[k] += p.Traces
			}
		}
	}
	// Reorder: most traces first, ties by first appearance.
	order := make([]int, len(aspaths))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return total[b] - total[a] })
	newIdx := make([]int, len(aspaths))
	sorted := make([][]int, len(aspaths))
	for n, old := range order {
		newIdx[old] = n
		sorted[n] = aspaths[old]
	}

	mix := make([][]int, len(rs))
	for i, r := range rs {
		if len(r.Paths) == 0 {
			continue
		}
		n := 0
		for _, p := range r.Paths {
			n += p.Traces
		}
		var ks []int
		for k := range per[i] {
			ks = append(ks, k)
		}
		slices.SortFunc(ks, func(a, b int) int {
			if per[i][a] != per[i][b] {
				return per[i][b] - per[i][a]
			}
			return newIdx[a] - newIdx[b]
		})
		m := []int{n}
		for _, k := range ks {
			m = append(m, newIdx[k], per[i][k])
		}
		mix[i] = m
	}
	return sorted, mix, nil
}

// longSeries answers /api/series for a range of longRanges: a grid of
// buckets ending with the open one, each point [round(sent/runs) − k, q0,
// q1-q0, ...] (design, "Rollups and retention"), with the exact losses as
// [lost, sent] in Lost, and for a traced target the AS path mix per bucket.
func (s *Server) longSeries(w http.ResponseWriter, r *http.Request, t *config.Target, rng string) {
	lr := longRanges[rng]
	res := int64(lr.res / time.Second)
	n := int64(lr.length / lr.res)
	end := store.Bucket(s.opts.Now(), lr.res).Unix()
	start := end - (n-1)*res
	out := series{Target: t.Path, Range: rng, Step: int(res), Start: start, Points: make([][]int64, n), Medians: make([]*uint32, n), Lost: make([][]int, n)}

	if t.HTTP() {
		out.Phases = make([]*phases, n)
	}

	ctx := r.Context()
	id, ok, err := s.opts.Store.TargetID(ctx, t.Path)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	if ok {
		rs, err := s.buckets(ctx, id, lr.res, time.Unix(start, 0), time.Unix(end+res, 0))
		if err != nil {
			s.apiFail(w, err)
			return
		}
		for _, b := range rs {
			i := (b.TS.Unix() - start) / res
			k := len(b.Quantiles)
			pt := make([]int64, 1, 1+k)
			pt[0] = int64((2*b.Sent+b.Runs)/(2*b.Runs) - k)
			prev := int64(0)
			for _, v := range b.Quantiles {
				// Smoke needs less precision than the exact median. Rounding
				// to 10 µs keeps a year, including medians, within 20 KB gzipped.
				sample := (int64(v) + 5) / 10 * 10
				pt = append(pt, sample-prev)
				prev = sample
			}
			out.Points[i] = pt
			if b.Sent > b.Loss {
				median := b.MedianUS
				out.Medians[i] = &median
			}
			out.Lost[i] = []int{b.Loss, b.Sent}
			if out.Phases != nil {
				out.Phases[i] = b.Phases
			}
		}
		if t.TraceProbe != nil {
			aspaths, mix, err := s.asMix(ctx, rs)
			if err != nil {
				s.apiFail(w, err)
				return
			}
			out.ASPaths, out.Mix = aspaths, make([][]int, n)
			if out.ASPaths == nil {
				out.ASPaths = [][]int{}
			}
			for j, b := range rs {
				out.Mix[(b.TS.Unix()-start)/res] = mix[j]
			}
		}
	}
	cache := "max-age=60"
	if rng == "360d" {
		cache = "max-age=300"
	}
	writeJSON(w, http.StatusOK, cache, out)
}

// bucketTrace answers /api/trace for a bucket of a long range: the hops of
// the bucket's dominant path with the statistics aggregated over its traces.
// Reached says whether the last hop answered; there is no Prev.
func (s *Server) bucketTrace(w http.ResponseWriter, r *http.Request, t *config.Target, ts int64, res time.Duration) {
	if ts%int64(res/time.Second) != 0 {
		apiError(w, http.StatusBadRequest, "ts must be the start of a bucket of the range")
		return
	}
	ctx := r.Context()
	id, ok, err := s.opts.Store.TargetID(ctx, t.Path)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	var b store.Rollup
	if ok {
		rs, err := s.buckets(ctx, id, res, time.Unix(ts, 0), time.Unix(ts, 0).Add(res))
		if err != nil {
			s.apiFail(w, err)
			return
		}
		ok = len(rs) == 1 && len(rs[0].Paths) > 0
		if ok {
			b = rs[0]
		}
	}
	if !ok {
		apiError(w, http.StatusNotFound, "no trace in this bucket")
		return
	}
	hops, err := s.traceHops(ctx, b.Hops)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	reached := len(b.Hops) > 0 && b.Hops[len(b.Hops)-1].Recv > 0
	out := traceAnswer{Target: t.Path, TS: ts, Reached: reached, Path: b.Paths[0].PathID, Hops: hops, Traces: b.Paths[0].Traces}
	writeJSON(w, http.StatusOK, "max-age=300", out)
}
