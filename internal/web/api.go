package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

// The JSON API is the only interface between the pages' scripts and the
// data (AGENTS.md, "Principles"). It is read-only and takes no host to probe
// (AGENTS.md, "Public exposure"); its cost per request is bounded by the
// config, never by a number the client chooses.

// ranges are the ranges /api/series serves from raw data; longRanges come
// from rollups.
var ranges = map[string]time.Duration{
	"3h":  3 * time.Hour,
	"30h": 30 * time.Hour,
}

// treeNode is a node of /api/tree. Groups have Children; measured targets
// have Host, Probe, Pings and Step; multi-host graphs have Hosts.
type treeNode struct {
	Key         string      `json:"key"`
	Menu        string      `json:"menu"`
	Title       string      `json:"title"`
	Remark      string      `json:"remark,omitempty"`
	Hide        bool        `json:"hide,omitempty"`
	Host        string      `json:"host,omitempty"`
	Hosts       []string    `json:"hosts,omitempty"`
	Probe       string      `json:"probe,omitempty"`
	Unsupported bool        `json:"unsupported,omitempty"`
	Pings       int         `json:"pings,omitempty"`
	Step        int         `json:"step,omitempty"`
	Trace       bool        `json:"trace,omitempty"`
	Children    []*treeNode `json:"children,omitempty"`
}

func newTreeNode(t *config.Target, demo bool) *treeNode {
	n := &treeNode{
		Key: t.Path, Menu: t.Menu, Title: t.Title, Remark: t.Remark, Hide: t.Hide,
		Hosts: t.HostRefs,
	}
	if t.Measured() {
		n.Host, n.Pings, n.Step, n.Unsupported = t.Host, t.Pings, t.Step, t.Unsupported && !demo
		if t.Probe != nil {
			n.Probe = t.Probe.Type
		}
		n.Trace = t.TraceProbe != nil
	}
	for _, c := range t.Children {
		n.Children = append(n.Children, newTreeNode(c, demo))
	}
	return n
}

func (s *Server) apiTree(w http.ResponseWriter, r *http.Request) {
	if !s.hasData(w) {
		return
	}
	writeJSON(w, http.StatusOK, "max-age=60", newTreeNode(s.opts.Config.Targets, s.opts.Demo))
}

// series is the answer of /api/series: raw ping runs on a grid of Step
// seconds from Start, the last point being the current step. A point is null
// if there is no run for its step, otherwise [loss, s0, s1-s0, s2-s1, ...]:
// the number of lost pings, then the sorted RTTs in µs, delta-encoded
// (smaller numbers compress better), so a full loss is [loss].
type series struct {
	Target string    `json:"target"`
	Range  string    `json:"range"`
	Step   int       `json:"step"`
	Start  int64     `json:"start"`
	Points [][]int64 `json:"points"`

	// Long ranges only: exact bucket medians in µs (null without replies),
	// [lost, sent] counts, and for traced targets the AS path mix (see asMix).
	Medians []*uint32 `json:"medians,omitempty"`
	Lost    [][]int   `json:"lost,omitempty"`
	ASPaths [][]int   `json:"aspaths,omitempty"`
	Mix     [][]int   `json:"mix,omitempty"`

	// HTTP targets only: per point the median of each phase in µs (connect,
	// TLS, first byte, body; null without a successful request) and, for raw
	// runs, the [status, TLS version] of the last answer.
	Phases  []*phases `json:"phases,omitempty"`
	Answers [][]int   `json:"answers,omitempty"`
}

type phases = [store.NumPhases]uint32

func (s *Server) apiSeries(w http.ResponseWriter, r *http.Request) {
	if !s.hasData(w) {
		return
	}
	q := r.URL.Query()
	key, rng := q.Get("target"), q.Get("range")
	length, ok := ranges[rng]
	if _, long := longRanges[rng]; !ok && !long {
		apiError(w, http.StatusBadRequest, "range must be 3h, 30h, 10d or 360d")
		return
	}
	t := s.opts.Config.Target(key)
	if t == nil || !t.Measured() {
		apiError(w, http.StatusNotFound, "no such measured target")
		return
	}
	if !ok {
		s.longSeries(w, r, t, rng)
		return
	}

	step := int64(t.Step)
	n := int64(length.Seconds()) / step
	end := s.opts.Now().Unix() / step * step
	start := end - (n-1)*step
	out := series{Target: key, Range: rng, Step: t.Step, Start: start, Points: make([][]int64, n)}

	id, ok, err := s.opts.Store.TargetID(r.Context(), key)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	if t.HTTP() {
		out.Phases, out.Answers = make([]*phases, n), make([][]int, n)
	}
	if ok {
		ps, err := s.opts.Store.Pings(r.Context(), id, time.Unix(start, 0), time.Unix(end+step, 0))
		if err != nil {
			s.apiFail(w, err)
			return
		}
		for _, p := range ps {
			i := (p.TS.Unix() - start) / step
			pt := make([]int64, 1, 1+len(p.Samples))
			pt[0] = int64(p.Loss)
			prev := int64(0)
			for _, v := range p.Samples {
				pt = append(pt, int64(v)-prev)
				prev = int64(v)
			}
			out.Points[i] = pt
			if p.HTTP != nil && t.HTTP() {
				if m, ok := p.HTTP.Medians(); ok {
					out.Phases[i] = &m
				}
				out.Answers[i] = []int{p.HTTP.Status, int(p.HTTP.TLS)}
			}
		}
	}
	writeJSON(w, http.StatusOK, "max-age=30", out)
}

// traceAddr is an address of a traced hop with what is known of it.
type traceAddr struct {
	Addr string `json:"addr"`
	Name string `json:"name"`
	ASN  int    `json:"asn"`
}

// traceHop is one TTL of a trace; a hop that never answered has no Addrs
// (an empty array). Times are in µs.
type traceHop struct {
	Addrs []traceAddr `json:"addrs"`
	Sent  int         `json:"sent"`
	Recv  int         `json:"recv"`
	Best  uint32      `json:"best"`
	Avg   uint32      `json:"avg"`
	Worst uint32      `json:"worst"`
}

// prevTrace is the target's trace before the requested one, reduced to the
// addresses per hop, so that the client can mark the hops that changed.
type prevTrace struct {
	TS   int64      `json:"ts"`
	Path int64      `json:"path"`
	Hops [][]string `json:"hops"`
}

// traceAnswer is the answer of /api/trace.
type traceAnswer struct {
	Target  string     `json:"target"`
	TS      int64      `json:"ts"`
	Reached bool       `json:"reached"`
	Path    int64      `json:"path"`
	Hops    []traceHop `json:"hops"`
	Prev    *prevTrace `json:"prev"`
	Traces  int        `json:"traces,omitempty"` // a bucket's: traces of its dominant path
}

func (s *Server) apiTrace(w http.ResponseWriter, r *http.Request) {
	if !s.hasData(w) {
		return
	}
	q := r.URL.Query()
	key := q.Get("target")
	ts, err := strconv.ParseInt(q.Get("ts"), 10, 64)
	if err != nil || ts < 0 {
		apiError(w, http.StatusBadRequest, "ts must be a unix time in seconds")
		return
	}
	t := s.opts.Config.Target(key)
	if t == nil || !t.Measured() {
		apiError(w, http.StatusNotFound, "no such measured target")
		return
	}
	if rng := q.Get("range"); rng != "" {
		lr, ok := longRanges[rng]
		if !ok {
			apiError(w, http.StatusBadRequest, "range must be 10d or 360d, or none for a step")
			return
		}
		s.bucketTrace(w, r, t, ts, lr.res)
		return
	}
	if ts%int64(t.Step) != 0 {
		apiError(w, http.StatusBadRequest, "ts must be a multiple of the target's step")
		return
	}
	ctx := r.Context()
	id, ok, err := s.opts.Store.TargetID(ctx, key)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	var tr store.Trace
	if ok {
		if tr, ok, err = s.opts.Store.TraceAt(ctx, id, time.Unix(ts, 0)); err != nil {
			s.apiFail(w, err)
			return
		}
	}
	if !ok {
		apiError(w, http.StatusNotFound, "no trace at this step")
		return
	}
	prev, hasPrev, err := s.opts.Store.TraceBefore(ctx, id, time.Unix(ts, 0))
	if err != nil {
		s.apiFail(w, err)
		return
	}

	hops, err := s.traceHops(ctx, tr.Hops)
	if err != nil {
		s.apiFail(w, err)
		return
	}
	out := traceAnswer{Target: key, TS: ts, Reached: tr.Reached, Path: tr.PathID, Hops: hops}
	if hasPrev {
		p := &prevTrace{TS: prev.TS.Unix(), Path: prev.PathID, Hops: make([][]string, len(prev.Hops))}
		for i, h := range prev.Hops {
			p.Hops[i] = make([]string, len(h.Addrs))
			for k, a := range h.Addrs {
				p.Hops[i][k] = a.Unmap().String()
			}
		}
		out.Prev = p
	}
	writeJSON(w, http.StatusOK, "max-age=300", out)
}

// traceHops are the hops of a trace or bucket as /api/trace shows them, with
// the names and AS numbers known of their addresses.
func (s *Server) traceHops(ctx context.Context, hs []store.TraceHop) ([]traceHop, error) {
	var addrs []netip.Addr
	for _, h := range hs {
		addrs = append(addrs, h.Addrs...)
	}
	infos, err := s.opts.Store.AddrInfos(ctx, addrs)
	if err != nil {
		return nil, err
	}
	out := make([]traceHop, len(hs))
	for i, h := range hs {
		oh := traceHop{Addrs: make([]traceAddr, len(h.Addrs)), Sent: h.Sent, Recv: h.Recv, Best: h.Best, Avg: h.Avg, Worst: h.Worst}
		for k, a := range h.Addrs {
			a = a.Unmap()
			info := infos[a]
			oh.Addrs[k] = traceAddr{Addr: a.String(), Name: info.Name, ASN: info.ASN}
		}
		out[i] = oh
	}
	return out, nil
}

// hasData answers 503 if the server has no config and store (only in tests;
// serve always has both).
func (s *Server) hasData(w http.ResponseWriter) bool {
	if s.opts.Config == nil || s.opts.Store == nil {
		apiError(w, http.StatusServiceUnavailable, "no data source")
		return false
	}
	return true
}

func (s *Server) apiFail(w http.ResponseWriter, err error) {
	s.opts.Logger.Error("api", "err", err)
	apiError(w, http.StatusInternalServerError, "internal error")
}

func apiError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, "no-store", struct {
		Error string `json:"error"`
	}{msg})
}

func writeJSON(w http.ResponseWriter, code int, cache string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(code)
	w.Write(append(b, '\n'))
}
