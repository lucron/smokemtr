package web

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

// multi is the answer of /api/multi: the targets of a multi-host graph in the
// order of its host line, each with a grid of its own.
type multi struct {
	Target string        `json:"target"`
	Range  string        `json:"range"`
	Metric string        `json:"metric"`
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

	// Phases are the averages over the range of the phase medians of an HTTP
	// target in µs, whatever the metric; null without any.
	Phases *phases `json:"phases,omitempty"`
}

// metrics are what a multi-host graph can show of its HTTP targets, in the
// order of the page: the total time, or one phase (an index into phases).
var metrics = []struct {
	ID, Label string
	phase     int
}{
	{"total", "Total", -1}, {"connect", "Connect", 0}, {"tls", "TLS", 1}, {"firstbyte", "First byte", 2}, {"body", "Body", 3},
}

// metricPhase is the phase of a metric, -1 for the total ("" is the total).
func metricPhase(id string) (int, bool) {
	for _, m := range metrics {
		if m.ID == id || id == "" {
			return m.phase, true
		}
	}
	return 0, false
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
	metric := cmp.Or(q.Get("metric"), "total")
	phase, ok := metricPhase(metric)
	if !ok {
		apiError(w, http.StatusBadRequest, "metric must be total, connect, tls, firstbyte or body")
		return
	}
	out := multi{Target: key, Range: rng, Metric: metric, Series: []multiSeries{}}
	// Targets of the same host share a colour and differ by line style, so
	// that a host over IPv4 and IPv6 reads as a pair.
	colors, dashes := map[string]int{}, map[string]int{}
	for _, m := range s.members(t) {
		if _, ok := colors[m.Host]; !ok {
			colors[m.Host] = len(colors)
		}
		ms, err := s.multiSeries(r.Context(), m, rng, phase)
		if err != nil {
			s.apiFail(w, err)
			return
		}
		ms.Color, ms.Dash = colors[m.Host], dashes[m.Host]
		dashes[m.Host]++
		if phase >= 0 && !m.HTTP() {
			continue // pings have no phases; colours stay the same for all metrics
		}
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

// multiSeries reads the line of one target: its total, or a phase if >= 0.
func (s *Server) multiSeries(ctx context.Context, t *config.Target, rng string, phase int) (multiSeries, error) {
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
	var sum [store.NumPhases]uint64
	runs := uint64(0)
	add := func(ts time.Time, median uint32, ph *phases, lost, sent int) {
		i := (ts.Unix() - out.Start) / step
		loss := 0.0
		if sent > 0 {
			loss = math.Round(float64(lost)*1e4/float64(sent)) / 100
		}
		out.Loss[i] = &loss
		if ph != nil {
			runs++
			for k, v := range ph {
				sum[k] += uint64(v)
			}
			if phase >= 0 {
				median = ph[phase]
			}
		}
		if lost < sent && (phase < 0 || ph != nil) {
			out.Medians[i] = &median
		}
	}
	average := func() {
		if runs > 0 {
			out.Phases = new(phases)
			for k := range sum {
				out.Phases[k] = uint32(sum[k] / runs)
			}
		}
	}
	from, to := time.Unix(out.Start, 0), time.Unix(end+step, 0)
	if long {
		rs, err := s.buckets(ctx, id, lr.res, from, to)
		for _, b := range rs {
			add(b.TS, b.MedianUS, b.Phases, b.Loss, b.Sent)
		}
		average()
		return out, err
	}
	ps, err := s.opts.Store.Pings(ctx, id, from, to)
	for _, p := range ps {
		m, _ := p.Median()
		var ph *phases
		if p.HTTP != nil {
			if v, ok := p.HTTP.Medians(); ok {
				ph = &v
			}
		}
		add(p.TS, m, ph, p.Loss, p.Loss+len(p.Samples))
	}
	average()
	return out, err
}

// multiView fills the page of a multi-host graph. An unknown metric is the
// total; the choice is offered if any target is measured over HTTP.
func (s *Server) multiView(v *nodeView, t *config.Target, metric string) {
	ms := s.members(t)
	v.Multi, v.Metric = len(ms), "total"
	if !slices.ContainsFunc(ms, (*config.Target).HTTP) {
		return
	}
	if _, ok := metricPhase(metric); ok && metric != "" {
		v.Metric = metric
	}
	for _, m := range metrics {
		u := nodeURL(t.Path)
		if m.ID != "total" {
			u += "?metric=" + m.ID
		}
		v.Metrics = append(v.Metrics, metricView{m.Label, u, m.ID == v.Metric})
	}
}
