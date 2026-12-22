package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/route"
	"github.com/lucron/smokemtr/internal/store"
)

// The status page (/) has one row per measured target: the current median and
// loss, a 30-h sparkline of the medians, the current route and the route
// changes of the last 24 h. It is rendered on the server, sparklines as
// inline SVG, so it needs no script and no API request per target.

const (
	sparkRange    = 30 * time.Hour
	sparkPoints   = 72 // buckets of the sparkline; 5 steps each at 300 s
	changesRange  = 24 * time.Hour
	statusWorkers = 8 // targets read at once
)

type statusView struct {
	Title, Remark string
	Count         int
	Groups        []statusGroup
}

// statusGroup is the targets of one group, in tree order.
type statusGroup struct {
	Title, URL string
	Rows       []statusRow
}

type statusRow struct {
	Menu, URL   string
	Unsupported bool // the probe type is not measured yet
	Err         bool // the data could not be read

	Current   bool   // there is a run in the current or the previous step
	Median    string // ms, "" on full loss
	LossPct   int
	LossClass string // the loss colour class (l0–l6)
	Spark     sparkline

	Traced    bool
	Route     routeRef // current AS path, as on the target page
	ASPath    string
	Changes   int // in changesRange
	ASChanges int
}

// sparkline is SVG path data in a sparkPoints × 20 box: the median line,
// broken at gaps, and a short red mark per bucket with only full losses.
type sparkline struct {
	Line, Lost string
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	root := s.opts.Config.Targets
	d := s.newPageData()
	d.Kind = "status"
	d.Nav = navTree(root, root)
	v := &statusView{Title: root.Title, Remark: root.Remark}
	d.Status = v

	// Rows in tree order, grouped by parent; filled concurrently below.
	type job struct {
		t   *config.Target
		row *statusRow
	}
	var targets []*config.Target
	var cur *config.Target
	for t := range root.All() {
		if t.Children != nil || !t.Measured() || hidden(t) {
			continue
		}
		if t.Parent != cur {
			cur = t.Parent
			v.Groups = append(v.Groups, statusGroup{Title: groupTitle(cur), URL: nodeURL(cur.Path)})
		}
		g := &v.Groups[len(v.Groups)-1]
		g.Rows = append(g.Rows, statusRow{Menu: t.Menu, URL: nodeURL(t.Path), Unsupported: t.Unsupported && !s.opts.Demo, Traced: t.TraceProbe != nil})
		targets = append(targets, t)
	}
	v.Count = len(targets)
	var jobs []job // the rows are final now: pointers stay valid
	for gi := range v.Groups {
		for ri := range v.Groups[gi].Rows {
			jobs = append(jobs, job{targets[len(jobs)], &v.Groups[gi].Rows[ri]})
		}
	}

	now := s.opts.Now()
	var wg sync.WaitGroup
	sem := make(chan struct{}, statusWorkers)
	for _, j := range jobs {
		if j.row.Unsupported {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := s.fillStatus(r.Context(), j.t, j.row, now); err != nil {
				s.opts.Logger.Error("status", "target", j.t.Path, "err", err)
				j.row.Err = true
			}
		}()
	}
	wg.Wait()
	s.render(w, http.StatusOK, "status.html", d)
}

// hidden reports whether t or a group above it is hidden.
func hidden(t *config.Target) bool {
	for ; t != nil; t = t.Parent {
		if t.Hide {
			return true
		}
	}
	return false
}

// groupTitle names a group by its menu path below the root.
func groupTitle(g *config.Target) string {
	var parts []string
	for ; g != nil && g.Parent != nil; g = g.Parent {
		parts = append([]string{g.Menu}, parts...)
	}
	if len(parts) == 0 {
		return "Top"
	}
	return strings.Join(parts, " › ")
}

func (s *Server) fillStatus(ctx context.Context, t *config.Target, row *statusRow, now time.Time) error {
	id, ok, err := s.opts.Store.TargetID(ctx, t.Path)
	if err != nil || !ok {
		return err
	}
	step := int64(t.Step)
	end := now.Unix() / step * step
	n := int64(sparkRange.Seconds()) / step
	start := end - (n-1)*step
	runs, err := s.opts.Store.RunSummaries(ctx, id, time.Unix(start, 0), time.Unix(end+step, 0))
	if err != nil {
		return err
	}
	if len(runs) > 0 {
		last := runs[len(runs)-1]
		if last.TS.Unix() >= end-step {
			row.Current = true
			if last.MedianUS > 0 {
				row.Median = fms(float64(last.MedianUS) / 1000)
			}
			row.LossPct = int(math.Round(float64(last.Loss) * 100 / float64(t.Pings)))
			row.LossClass = "l" + strconv.Itoa(lossIndex(last.Loss, t.Pings))
		}
	}
	row.Spark = newSparkline(runs, start, step, int(n))

	if !row.Traced {
		return nil
	}
	h, err := s.routeHistory(ctx, t, now)
	if err != nil {
		return err
	}
	row.Route, row.ASPath = h.current()
	since := time.Unix(end, 0).Add(-changesRange)
	for _, c := range h.Changes {
		if c.TS.After(since) {
			row.Changes++
			if c.Kind == route.KindAS {
				row.ASChanges++
			}
		}
	}
	return nil
}

// newSparkline buckets the runs of a grid of n steps from start into
// sparkPoints medians of their medians, scaled to the bucket range.
func newSparkline(runs []store.RunSummary, start, step int64, n int) sparkline {
	per := max(1, (n+sparkPoints-1)/sparkPoints)
	nb := (n + per - 1) / per
	vals := make([][]float64, nb)
	seen := make([]bool, nb)
	for _, r := range runs {
		b := int((r.TS.Unix()-start)/step) / per
		if b < 0 || b >= nb {
			continue
		}
		seen[b] = true
		if r.MedianUS > 0 {
			vals[b] = append(vals[b], float64(r.MedianUS)/1000)
		}
	}
	ys := make([]float64, nb)
	lo, hi := math.Inf(1), math.Inf(-1)
	for b, v := range vals {
		if len(v) == 0 {
			ys[b] = math.NaN()
			continue
		}
		slices.Sort(v)
		ys[b] = v[len(v)/2]
		lo, hi = min(lo, ys[b]), max(hi, ys[b])
	}
	if hi-lo < 0.1 {
		lo, hi = lo-0.05, lo+0.05
	}
	var line, lost strings.Builder
	open := false
	for b, y := range ys {
		x := float64(b) + 0.5
		if math.IsNaN(y) {
			open = false
			if seen[b] {
				fmt.Fprintf(&lost, "M%g 20V17", x)
			}
			continue
		}
		cmd := 'L'
		if !open {
			cmd = 'M'
		}
		fmt.Fprintf(&line, "%c%g %.1f", cmd, x, 19-(y-lo)/(hi-lo)*18)
		if !open {
			line.WriteString("h0") // a lone point shows as a dot
		}
		open = true
	}
	return sparkline{Line: line.String(), Lost: lost.String()}
}

// lossIndex is the loss colour index scaled to 20 pings, as graph.js does.
func lossIndex(loss, pings int) int {
	if pings <= 0 {
		return 0
	}
	l := int(math.Round(float64(loss) * 20 / float64(pings)))
	switch {
	case l <= 0:
		return 0
	case l <= 3:
		return l
	case l <= 9:
		return 4
	case l <= 18:
		return 5
	}
	return 6
}

// fms formats milliseconds like graph.js: one decimal below 100.
func fms(ms float64) string {
	if ms < 100 {
		return strconv.FormatFloat(ms, 'f', 1, 64)
	}
	return strconv.FormatFloat(math.Round(ms), 'f', 0, 64)
}

func asPathText(p []int) string {
	parts := make([]string, len(p))
	for i, a := range p {
		parts[i] = "AS" + strconv.Itoa(a)
	}
	return strings.Join(parts, " › ")
}
