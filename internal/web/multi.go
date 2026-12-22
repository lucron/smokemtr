package web

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/lucron/smokemtr/internal/config"
)

// multi is the answer of /api/multi: the targets of a multi-host graph in the
// order of its host line, each with a grid of its own.
type multi struct {
	Target string        `json:"target"`
	Range  string        `json:"range"`
	Series []multiSeries `json:"series"`
}

// multiSeries is one line of a multi-host graph: like series, a grid of Step
// seconds from Start that ends with the current step or bucket, but only the
// medians (µs, null without a run or a reply) and the loss in percent (null
// without a run). Color and Dash number the colours and the line
// styles within one colour.
type multiSeries struct {
	Key     string     `json:"key"`
	Menu    string     `json:"menu"`
	Color   int        `json:"color"`
	Dash    int        `json:"dash"`
	Step    int64      `json:"step"`
	Start   int64      `json:"start"`
	Medians []*uint32  `json:"medians"`
	Loss    []*float64 `json:"loss"`
}

// members are the measured targets a multi-host graph refers to, in order and
// each once. References to anything else were warned about by the config.
func (s *Server) members(t *config.Target) []*config.Target {
	var ts []*config.Target
	seen := map[*config.Target]bool{}
	for _, ref := range t.HostRefs {
		m := s.opts.Config.Target(strings.Trim(ref, "/"))
		if m != nil && m.Measured() && !seen[m] {
			seen[m] = true
			ts = append(ts, m)
		}
	}
	return ts
}

func (s *Server) apiMulti(w http.ResponseWriter, r *http.Request) {
	if !s.hasData(w) {
		return
	}
	q := r.URL.Query()
	key, rng := q.Get("target"), q.Get("range")
	_, short := ranges[rng]
	if _, long := longRanges[rng]; !short && !long {
		apiError(w, http.StatusBadRequest, "range must be 3h, 30h, 10d or 360d")
		return
	}
	t := s.opts.Config.Target(key)
	if t == nil || t.HostRefs == nil {
		apiError(w, http.StatusNotFound, "no such multi-host graph")
		return
	}
	out := multi{Target: key, Range: rng, Series: []multiSeries{}}
	// Targets of the same host share a colour and differ by line style, so
	// that a host over IPv4 and IPv6 reads as a pair.
	colors, dashes := map[string]int{}, map[string]int{}
	for _, m := range s.members(t) {
		if _, ok := colors[m.Host]; !ok {
			colors[m.Host] = len(colors)
		}
		ms, err := s.multiSeries(r.Context(), m, rng)
		if err != nil {
			s.apiFail(w, err)
			return
		}
		ms.Color, ms.Dash = colors[m.Host], dashes[m.Host]
		dashes[m.Host]++
		out.Series = append(out.Series, ms)
	}
	cache := "max-age=30"
	switch rng {
	case "10d":
		cache = "max-age=60"
	case "360d":
		cache = "max-age=300"
	}
	writeJSON(w, http.StatusOK, cache, out)
}

// multiSeries reads the line of one target.
func (s *Server) multiSeries(ctx context.Context, t *config.Target, rng string) (multiSeries, error) {
	step, length := int64(t.Step), ranges[rng]
	lr, long := longRanges[rng]
	if long {
		step, length = int64(lr.res/time.Second), lr.length
	}
	n := int64(length/time.Second) / step
	end := s.opts.Now().Unix() / step * step
	out := multiSeries{
		Key: t.Path, Menu: t.Menu, Step: step, Start: end - (n-1)*step,
		Medians: make([]*uint32, n), Loss: make([]*float64, n),
	}
	id, ok, err := s.opts.Store.TargetID(ctx, t.Path)
	if err != nil || !ok {
		return out, err
	}
	add := func(ts time.Time, median uint32, lost, sent int) {
		i := (ts.Unix() - out.Start) / step
		loss := 0.0
		if sent > 0 {
			loss = math.Round(float64(lost)*1e4/float64(sent)) / 100
		}
		out.Loss[i] = &loss
		if lost < sent {
			out.Medians[i] = &median
		}
	}
	from, to := time.Unix(out.Start, 0), time.Unix(end+step, 0)
	if long {
		rs, err := s.buckets(ctx, id, lr.res, from, to)
		for _, b := range rs {
			add(b.TS, b.MedianUS, b.Loss, b.Sent)
		}
		return out, err
	}
	ps, err := s.opts.Store.Pings(ctx, id, from, to)
	for _, p := range ps {
		m, _ := p.Median()
		add(p.TS, m, p.Loss, p.Loss+len(p.Samples))
	}
	return out, err
}
