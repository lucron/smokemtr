package web

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/route"
)

// routeRange is the range of the route history of /api/routes and the
// target page: the ribbon and the change table. The status and group pages
// use the same range to keep route letters consistent.
const routeRange = 10 * 24 * time.Hour

// routeHistory is the route history of a target over a range, on the grid
// of its step like /api/series: Steps[i] is the step Start+i*Step.
type routeHistory struct {
	Step    int64
	Start   int64
	ASPaths [][]int
	Steps   []int // index into ASPaths, -1 if no trace at that step or no AS path known yet
	Changes []route.Change
}

// routeCache shares immutable analysis across the status page, group and
// target pages and API. A new trace or a new step invalidates it. The lock
// keeps concurrent requests from repeating the same analysis.
type routeCache struct {
	mu     sync.Mutex
	start  int64
	latest time.Time
	h      *routeHistory
}

// routeHistory loads the traces of a measured target for routeRange,
// ending at the current step of now (and 24 h earlier, for the lookback) and
// applies the rules of internal/route. A target without traces gets an empty
// history.
func (s *Server) routeHistory(ctx context.Context, t *config.Target, now time.Time) (routeHistory, error) {
	step := int64(t.Step)
	n := int64(routeRange.Seconds()) / step
	end := now.Unix() / step * step
	start := end - (n-1)*step
	h := routeHistory{Step: step, Start: start}

	id, ok, err := s.opts.Store.TargetID(ctx, t.Path)
	if err != nil {
		return h, err
	}
	c := s.routes[t.Path]
	c.mu.Lock()
	defer c.mu.Unlock()
	var latest time.Time
	if ok {
		if latest, _, err = s.opts.Store.LastTrace(ctx, id); err != nil {
			return h, err
		}
	}
	if c.h != nil && c.start == start && c.latest.Equal(latest) {
		return *c.h, nil
	}
	h.Steps = make([]int, n)
	for i := range h.Steps {
		h.Steps[i] = -1
	}
	if ok {
		h, err = s.loadRouteHistory(ctx, id, h, end)
	}
	if err == nil {
		c.start, c.latest, c.h = start, latest, &h
	}
	return h, err
}

func (s *Server) loadRouteHistory(ctx context.Context, id int64, h routeHistory, end int64) (routeHistory, error) {
	trs, err := s.opts.Store.TracePaths(ctx, id, time.Unix(h.Start, 0).Add(-route.Lookback), time.Unix(end+h.Step, 0))
	if err != nil || len(trs) == 0 {
		return h, err
	}

	// Decode each distinct path once, and share its addresses across traces.
	pathIDs := map[int64]bool{}
	var ids []int64
	for _, tr := range trs {
		if !pathIDs[tr.PathID] {
			pathIDs[tr.PathID] = true
			ids = append(ids, tr.PathID)
		}
	}
	paths, err := s.opts.Store.Paths(ctx, ids)
	if err != nil {
		return h, err
	}
	seen := map[netip.Addr]bool{}
	var addrs []netip.Addr
	for _, p := range paths {
		for _, hop := range p {
			for _, a := range hop {
				if a = a.Unmap(); !seen[a] {
					seen[a] = true
					addrs = append(addrs, a)
				}
			}
		}
	}
	infos, err := s.opts.Store.AddrInfos(ctx, addrs)
	if err != nil {
		return h, err
	}
	in := make([]route.Trace, len(trs))
	for i, tr := range trs {
		in[i] = route.Trace{TS: tr.TS, Reached: tr.Reached, Hops: paths[tr.PathID]}
	}
	res := route.Analyze(in, func(a netip.Addr) (string, int) {
		i := infos[a.Unmap()]
		return i.Name, i.ASN
	}, time.Unix(h.Start, 0))

	h.ASPaths, h.Changes = res.ASPaths, res.Changes
	for _, st := range res.Steps {
		if i := (st.TS.Unix() - h.Start) / h.Step; i >= 0 && i < int64(len(h.Steps)) {
			h.Steps[i] = st.Path
		}
	}
	return h, nil
}

// optIdx is an index into aspaths that is null for -1.
type optIdx int

func (i optIdx) MarshalJSON() ([]byte, error) {
	if i < 0 {
		return []byte("null"), nil
	}
	return strconv.AppendInt(nil, int64(i), 10), nil
}

type routeHopJSON struct {
	TTL  int    `json:"ttl"`
	Addr string `json:"addr"`
	Name string `json:"name"`
	ASN  int    `json:"asn"`
}

type routeChangeJSON struct {
	TS   int64          `json:"ts"`
	Kind string         `json:"kind"`
	From optIdx         `json:"from"`
	To   optIdx         `json:"to"`
	Hops []routeHopJSON `json:"hops"`
}

// routesAnswer is the answer of /api/routes.
type routesAnswer struct {
	Target  string            `json:"target"`
	Step    int64             `json:"step"`
	Start   int64             `json:"start"`
	ASPaths [][]int           `json:"aspaths"`
	Steps   []optIdx          `json:"steps"`
	Changes []routeChangeJSON `json:"changes"`
}

func (s *Server) apiRoutes(w http.ResponseWriter, r *http.Request) {
	if !s.hasData(w) {
		return
	}
	key := r.URL.Query().Get("target")
	t := s.opts.Config.Target(key)
	if t == nil || !t.Measured() {
		apiError(w, http.StatusNotFound, "no such measured target")
		return
	}
	h, err := s.routeHistory(r.Context(), t, s.opts.Now())
	if err != nil {
		s.apiFail(w, err)
		return
	}
	out := routesAnswer{
		Target: key, Step: h.Step, Start: h.Start,
		ASPaths: h.ASPaths, Steps: make([]optIdx, len(h.Steps)), Changes: make([]routeChangeJSON, len(h.Changes)),
	}
	if out.ASPaths == nil {
		out.ASPaths = [][]int{}
	}
	for i, p := range h.Steps {
		out.Steps[i] = optIdx(p)
	}
	for i, c := range h.Changes {
		oc := routeChangeJSON{TS: c.TS.Unix(), Kind: c.Kind, From: optIdx(c.From), To: optIdx(c.To), Hops: make([]routeHopJSON, len(c.Hops))}
		for k, hop := range c.Hops {
			oc.Hops[k] = routeHopJSON{hop.TTL, hop.Addr.String(), hop.Name, hop.ASN}
		}
		out.Changes[i] = oc
	}
	writeJSON(w, http.StatusOK, "max-age=60", out)
}
