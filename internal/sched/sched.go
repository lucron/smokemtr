// Package sched runs the probes of the measured targets once per step and
// stores the results: a ping run of FPing and FPing6 targets or an HTTP run of
// Curl targets and, where the target has a trace probe, an mtr trace under the
// same step timestamp. The other probe types are not implemented yet.
package sched

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/mtr"
	"github.com/lucron/smokemtr/internal/probe"
	"github.com/lucron/smokemtr/internal/store"
)

// DefaultConcurrency is the default number of runs at once. About 80
// targets with 21 s runs every 300 s need 6 on average; the limit only caps
// bursts.
const DefaultConcurrency = 16

// PingFunc runs one ping run, as probe.Ping.
type PingFunc func(ctx context.Context, host string, o probe.PingOptions) (probe.PingResult, error)

// TraceFunc runs one trace to an address literal, as mtr.Run.
type TraceFunc func(ctx context.Context, addr string, o mtr.Options) (mtr.Result, error)

// HTTPFunc runs one HTTP run to an address, as probe.HTTP.
type HTTPFunc func(ctx context.Context, ip net.IP, o probe.HTTPOptions) (probe.HTTPResult, error)

// ResolveFunc resolves a host name, as probe.Resolve.
type ResolveFunc func(ctx context.Context, host string, v6 bool) (net.IP, error)

// Scheduler measures the targets of Config into Store, which must be a live
// database.
type Scheduler struct {
	Config      *config.Config
	Store       *store.Store
	Log         *slog.Logger
	Concurrency int // runs at once; DefaultConcurrency if 0

	// Interval and Timeout of the pings; the probe's defaults (1 s) if 0. Set
	// by tests to keep runs short. Interval also spaces HTTP requests, whose
	// timeout is the target's. They do not apply to traces: mtr's interval is
	// fixed.
	Interval, Timeout time.Duration

	// TraceTime replaces mtr.Options.Duration, the run window reserved for a
	// trace and its hard time limit, if not 0. Set by tests, whose runner is
	// fast and whose steps are short.
	TraceTime time.Duration

	Resolve ResolveFunc      // probe.Resolve if nil
	Ping    PingFunc         // probe.Ping if nil
	HTTP    HTTPFunc         // probe.HTTP if nil
	Trace   TraceFunc        // mtr.Run if nil
	Now     func() time.Time // time.Now if nil
}

// job is the schedule of one target.
type job struct {
	t      *config.Target
	id     int64
	opts   probe.PingOptions  // of an HTTP job only Count and IPv6 are used
	http   *probe.HTTPOptions // nil for pings
	trace  *mtr.Options       // nil if the target has no trace
	step   int64              // seconds
	traceT time.Duration      // run window and time limit of the trace
	run    time.Duration      // longest duration of a run: ping or HTTP, trace and resolving
	offset time.Duration      // start of the run after the step's beginning
	last   int64              // the last stored or skipped step, 0 if none
}

// Run measures until ctx is done. It returns an error only if it cannot
// start; failed runs are logged and leave a gap.
func (s *Scheduler) Run(ctx context.Context) error {
	if s.Store.Mode() != store.Live {
		return fmt.Errorf("measurements go only into a live database, not a %s one", s.Store.Mode())
	}
	if s.Ping == nil {
		s.Ping = probe.Ping
	}
	if s.HTTP == nil {
		s.HTTP = probe.HTTP
	}
	if s.Resolve == nil {
		s.Resolve = probe.Resolve
	}
	if s.Trace == nil {
		s.Trace = mtr.Run
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	conc := s.Concurrency
	if conc == 0 {
		conc = DefaultConcurrency
	}
	if conc < 1 {
		return fmt.Errorf("concurrency %d: want at least 1", conc)
	}
	jobs, err := s.jobs(ctx)
	if err != nil {
		return err
	}
	s.Log.Info("scheduler started", "targets", len(jobs), "concurrency", conc)

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Go(func() { s.loop(ctx, j, sem) })
	}
	wg.Wait()
	return nil
}

// jobs registers the targets the scheduler runs in the store and logs the
// others once.
func (s *Scheduler) jobs(ctx context.Context) ([]*job, error) {
	var jobs []*job
	skipped := map[string]int{}
	for t := range s.Config.Measured() {
		if t.Probe == nil || t.Unsupported {
			skipped[probeType(t)]++
			continue
		}
		j := &job{t: t, step: int64(t.Step)}
		if err := s.probeOptions(j); err != nil {
			s.Log.Warn("target not measured", "target", t.Path, "err", err)
			skipped[probeType(t)]++
			continue
		}
		to, err := s.traceOptions(t)
		if err != nil {
			s.Log.Warn("no trace for target", "target", t.Path, "trace", t.Trace, "err", err)
		}
		// A twentieth of the step is left for resolving the host.
		step := time.Duration(t.Step) * time.Second
		j.trace, j.run = to, j.run+step/20
		if to != nil {
			j.traceT = cmp.Or(s.TraceTime, to.Duration())
			j.run += j.traceT
		}
		// HTTP requests may each take a long timeout: such a run would never
		// fit its step and so never start.
		if j.http != nil && j.run >= step {
			s.Log.Warn("target not measured: the longest run does not fit the step; lower pings or timeout",
				"target", t.Path, "run", j.run, "step", step)
			continue
		}
		if j.id, err = s.Store.PutTarget(ctx, t.Path, t.Host); err != nil {
			return nil, err
		}
		last, ok, err := s.Store.LastPing(ctx, j.id)
		if err != nil {
			return nil, err
		}
		if ok {
			j.last = last.Unix()
		}
		j.offset = offset(t.Path, step-j.run)
		jobs = append(jobs, j)
	}
	for typ, n := range skipped {
		s.Log.Info("targets not measured yet", "probe", typ, "targets", n)
	}
	return jobs, nil
}

// probeOptions sets the options of the job's ping or HTTP run, and j.run to
// that run's longest duration.
func (s *Scheduler) probeOptions(j *job) error {
	t := j.t
	o, err := probe.PingOptions{Count: t.Pings, Interval: s.Interval, Timeout: s.Timeout, IPv6: t.IPv6}.Resolved()
	if err != nil {
		return err
	}
	j.opts, j.run = o, o.Duration()
	if !t.HTTP() {
		return nil
	}
	h, err := probe.HTTPOptions{URL: t.URL, Count: t.Pings, Interval: s.Interval, Timeout: t.Timeout, Agent: t.Agent}.Resolved()
	if err != nil {
		return err
	}
	j.http, j.run = &h, h.Duration()
	return nil
}

// traceOptions returns the options of the target's trace from the variables
// of its MTR probe, nil if it has no trace probe, and an error (with nil
// options) if they are bad or ask for something not implemented yet. The
// target is then pinged without a trace.
func (s *Scheduler) traceOptions(t *config.Target) (*mtr.Options, error) {
	if t.TraceProbe == nil {
		return nil, nil
	}
	v := t.TraceProbe.Vars
	if p := strings.ToLower(v["protocol"]); p != "" && p != "icmp" {
		return nil, fmt.Errorf("protocol %s: only icmp is supported", p)
	}
	o := mtr.Options{IPv6: t.IPv6}
	for _, f := range []struct {
		name string
		to   *int
	}{{"cycles", &o.Cycles}, {"maxhops", &o.MaxHops}} {
		if val, ok := v[f.name]; ok {
			n, err := strconv.Atoi(val)
			if err != nil {
				return nil, fmt.Errorf("%s %q: not a number", f.name, val)
			}
			if n == 0 {
				return nil, fmt.Errorf("%s 0: want at least 1", f.name) // 0 would mean the default
			}
			*f.to = n
		}
	}
	o, err := o.Resolved()
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func probeType(t *config.Target) string {
	if t.Probe == nil {
		return "none"
	}
	return t.Probe.Type
}

// offset spreads the targets over the step, as SmokePing's offset does: a
// fixed point in [0, window) derived from the target's path, so it stays the
// same across restarts.
func offset(path string, window time.Duration) time.Duration {
	ms := window.Milliseconds()
	if ms <= 0 {
		return 0
	}
	h := fnv.New32a()
	h.Write([]byte(path))
	return time.Duration(int64(h.Sum32())%ms) * time.Millisecond
}

// next returns the next step to measure and when to start: at the step's
// offset, or now if that has passed but the run still ends within the step.
// Steps up to j.last are done.
func (j *job) next(now time.Time) (ts int64, at time.Time) {
	for ts = now.Unix() / j.step * j.step; ; ts += j.step {
		if ts <= j.last {
			continue
		}
		at = time.Unix(ts, 0).Add(j.offset)
		if now.Before(at) {
			return ts, at
		}
		if j.fits(ts, now) {
			return ts, now
		}
	}
}

// fits reports whether a run started at now ends before step ts is over.
func (j *job) fits(ts int64, now time.Time) bool {
	return !now.Add(j.run).After(time.Unix(ts+j.step, 0))
}

func (s *Scheduler) loop(ctx context.Context, j *job, sem chan struct{}) {
	log := s.Log.With("target", j.t.Path)
	for {
		ts, at := j.next(s.Now())
		if !sleep(ctx, at.Sub(s.Now())) {
			return
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		j.last = ts
		if !j.fits(ts, s.Now()) {
			<-sem
			log.Warn("run skipped: too many runs at once", "step", time.Unix(ts, 0))
			continue
		}
		s.measure(ctx, log, j, ts)
		<-sem
	}
}

// measure runs the ping or HTTP run and the trace of step ts and stores them, both under
// the step's timestamp. The host is resolved once, so that both go to the
// same address. The caller holds a slot of the semaphore.
func (s *Scheduler) measure(ctx context.Context, log *slog.Logger, j *job, ts int64) {
	// Enforce the resolution budget reserved by jobs, so a slow lookup
	// cannot keep a concurrency slot beyond the run's window.
	rctx, cancelResolve := context.WithTimeout(ctx, time.Duration(j.step)*time.Second/20)
	ip, err := s.Resolve(rctx, j.t.Host, j.opts.IPv6)
	cancelResolve()
	if ctx.Err() != nil {
		return
	}
	at := time.Unix(ts, 0)
	if err != nil {
		// Unreachable as far as anyone can tell: every ping or request lost,
		// no trace.
		p := store.Ping{TS: at, Loss: j.opts.Count}
		kind := "ping run"
		if j.http != nil {
			p.HTTP, kind = &store.HTTPRun{}, "http run"
		}
		log.Warn(kind, "err", fmt.Errorf("%w: %w", probe.ErrResolve, err))
		s.addPing(ctx, log, j, p)
		return
	}
	host := ip.String()

	var p store.Ping
	var ok bool
	if j.http != nil {
		p, ok = s.httpRun(ctx, log, j, ip, at)
	} else {
		p, ok = s.pingRun(ctx, log, j, host, at)
	}
	if !ok {
		return
	}
	s.addPing(ctx, log, j, p)
	if j.trace == nil {
		return
	}

	// A hard limit: a hung mtr must not hold a slot beyond its window.
	tctx, cancel := context.WithTimeout(ctx, j.traceT)
	defer cancel()
	tr, err := s.Trace(tctx, host, *j.trace)
	if ctx.Err() != nil {
		return // shutdown: nothing is stored
	}
	if err != nil {
		log.Error("trace run", "err", err)
		return
	}
	if err := s.Store.AddTrace(ctx, j.id, storeTrace(p.TS, tr)); err != nil && ctx.Err() == nil {
		log.Error("storing trace", "err", err)
	}
}

// pingRun pings host. It returns false if there is nothing to store: a
// cut-short run, or our own fault (socket, options), which leaves no data for
// the step; the trace would most likely fail the same way.
func (s *Scheduler) pingRun(ctx context.Context, log *slog.Logger, j *job, host string, at time.Time) (store.Ping, bool) {
	r, err := s.Ping(ctx, host, j.opts)
	switch {
	case ctx.Err() != nil:
		return store.Ping{}, false
	case err != nil:
		log.Error("ping run", "err", err)
		return store.Ping{}, false
	case r.SendErr != nil:
		log.Warn("ping run", "sent", r.Sent, "lost", r.Loss(), "send_err", r.SendErr)
	}
	return store.Ping{TS: at, Loss: r.Loss(), Samples: r.Samples()}, true
}

// httpRun is pingRun for HTTP requests to ip.
func (s *Scheduler) httpRun(ctx context.Context, log *slog.Logger, j *job, ip net.IP, at time.Time) (store.Ping, bool) {
	r, err := s.HTTP(ctx, ip, *j.http)
	switch {
	case ctx.Err() != nil:
		return store.Ping{}, false
	case err != nil:
		log.Error("http run", "err", err)
		return store.Ping{}, false
	}
	p := httpPing(at, r)
	if r.Err != nil {
		log.Warn("http run", "sent", r.Sent, "lost", p.Loss, "status", r.Status, "err", r.Err)
	}
	return p, true
}

// httpPing converts an HTTP result for the store: each phase rounded to µs,
// the total of a request the sum of its rounded phases, everything sorted.
func httpPing(at time.Time, r probe.HTTPResult) store.Ping {
	h := &store.HTTPRun{Status: r.Status, TLS: r.TLS}
	samples := make([]uint32, len(r.Timings))
	for k, t := range r.Timings {
		var total uint64
		for i, d := range [store.NumPhases]time.Duration{t.Connect, t.TLS, t.Wait, t.Body} {
			us := micros(d)
			h.Phases[i] = append(h.Phases[i], us)
			total += uint64(us)
		}
		samples[k] = uint32(min(total, math.MaxUint32))
	}
	slices.Sort(samples)
	for _, v := range h.Phases {
		slices.Sort(v)
	}
	return store.Ping{TS: at, Loss: r.Sent - len(r.Timings), Samples: samples, HTTP: h}
}

func (s *Scheduler) addPing(ctx context.Context, log *slog.Logger, j *job, p store.Ping) {
	if err := s.Store.AddPings(ctx, j.id, []store.Ping{p}); err != nil && ctx.Err() == nil {
		log.Error("storing ping run", "err", err)
	}
}

// storeTrace converts an mtr result for the store. RTTs are rounded to µs.
func storeTrace(ts time.Time, r mtr.Result) store.Trace {
	t := store.Trace{TS: ts, Reached: r.Reached, Hops: make([]store.TraceHop, len(r.Hops))}
	for i, h := range r.Hops {
		th := store.TraceHop{
			Sent: h.Sent, Recv: h.Recv, Name: h.Name, ASN: h.ASN,
			Best: micros(h.Best), Avg: micros(h.Avg), Worst: micros(h.Worst),
		}
		if h.Addr.IsValid() {
			th.Addrs = []netip.Addr{h.Addr}
		}
		t.Hops[i] = th
	}
	return t
}

// micros rounds d to µs, as probe.PingResult.Samples does.
func micros(d time.Duration) uint32 {
	return uint32(min(math.Round(float64(d)/float64(time.Microsecond)), math.MaxUint32))
}

// sleep waits for d or until ctx is done, whichever is first, and reports
// whether ctx is still running.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
