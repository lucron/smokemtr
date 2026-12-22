package sched

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/mtr"
	"github.com/lucron/smokemtr/internal/probe"
	"github.com/lucron/smokemtr/internal/store"
)

// testConfig has a step of 1 s, so a test sees a few steps. It has no trace
// probe: its targets are only pinged.
const testConfig = `*** Database ***
step  = 1
pings = 3

*** Probes ***
+ FPing
+ FPing6
+ DNS

*** Targets ***
probe = FPing
menu = Top
title = Test

+ ok
host = ok.example

+ v6
host = v6.example
probe = FPing6

+ gone
host = gone.example

+ broken
host = broken.example

+ dns
host = 192.0.2.1
probe = DNS
`

// traceConfig is testConfig with traces on, by default and in variants.
const traceConfig = `*** Database ***
step  = 1
pings = 3

*** Probes ***
+ FPing
+ FPing6
+ MTR
cycles = 4
maxhops = 12
++ MTRshort
maxhops = 8
++ MTRtcp
protocol = tcp
++ MTRbad
cycles = lots

*** Targets ***
probe = FPing
trace = MTR
menu = Top
title = Test

+ ok
host = ok.example

+ short
host = short.example
trace = MTRshort

+ v6
host = v6.example
probe = FPing6

+ plain
host = plain.example
trace = none

+ tcp
host = tcp.example
trace = MTRtcp

+ bad
host = bad.example
trace = MTRbad

+ gone
host = gone.example

+ tracefail
host = tracefail.example

+ hang
host = hang.example
`

// addrs are the addresses the fake resolver gives the hosts; a host that is
// not here does not resolve.
var addrs = map[string]string{
	"ok.example":        "192.0.2.1",
	"broken.example":    "192.0.2.2",
	"short.example":     "192.0.2.3",
	"plain.example":     "192.0.2.4",
	"tcp.example":       "192.0.2.5",
	"bad.example":       "192.0.2.6",
	"tracefail.example": "192.0.2.7",
	"hang.example":      "192.0.2.8",
	"v6.example":        "2001:db8::6",
}

func setup(t *testing.T, mode store.Mode) (*config.Config, *store.Store) {
	return setupConfig(t, mode, testConfig)
}

func setupConfig(t *testing.T, mode store.Mode, text string) (*config.Config, *store.Store) {
	t.Helper()
	cfg, err := config.Load(fstest.MapFS{"cfg": {Data: []byte(text)}}, "cfg")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "smokemtr.db"), mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return cfg, st
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakes stand in for the resolver, the pinger and the tracer. They answer by
// the address they are given and record the calls.
type fakes struct {
	mu        sync.Mutex
	resolved  map[string]int // by host
	calls     map[string][]time.Time
	traced    map[string][]mtr.Options
	requested map[string]probe.HTTPOptions // by address
	inFlight  atomic.Int32                 // pings and traces running
	maxIn     atomic.Int32
	hold      time.Duration // how long each ping and trace takes
}

func (f *fakes) enter() func() {
	n := f.inFlight.Add(1)
	for m := f.maxIn.Load(); n > m && !f.maxIn.CompareAndSwap(m, n); m = f.maxIn.Load() {
	}
	time.Sleep(f.hold)
	return func() { f.inFlight.Add(-1) }
}

func (f *fakes) resolve(ctx context.Context, host string, v6 bool) (net.IP, error) {
	f.mu.Lock()
	if f.resolved == nil {
		f.resolved = map[string]int{}
	}
	f.resolved[host]++
	f.mu.Unlock()
	ip := net.ParseIP(addrs[host])
	if ip == nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if (ip.To4() == nil) != v6 {
		return nil, fmt.Errorf("%s has no address of the wanted family", host)
	}
	return ip, nil
}

func (f *fakes) ping(ctx context.Context, host string, o probe.PingOptions) (probe.PingResult, error) {
	defer f.enter()()
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string][]time.Time{}
	}
	f.calls[host] = append(f.calls[host], time.Now())
	f.mu.Unlock()

	r := probe.PingResult{Host: host, Sent: o.Count}
	ms := time.Millisecond
	switch host {
	case "192.0.2.1": // ok
		if o.IPv6 || o.Count != 3 {
			return r, errors.New("wrong options")
		}
		r.RTTs = []time.Duration{ms, 2 * ms, 3 * ms}
	case "2001:db8::6": // v6
		if !o.IPv6 {
			return r, errors.New("want IPv6")
		}
		r.RTTs = []time.Duration{5 * ms, 6 * ms}
		r.SendErr = errors.New("network is unreachable")
	case "192.0.2.2": // broken
		return probe.PingResult{}, errors.New("icmp socket: permission denied")
	default:
		r.RTTs = []time.Duration{ms, ms, ms}
	}
	return r, nil
}

// trace answers with a path of two hops, the second the destination; it
// reaches it unless the host is short.example's. tracefail.example fails and
// hang.example waits for the shutdown or the time limit.
func (f *fakes) trace(ctx context.Context, host string, o mtr.Options) (mtr.Result, error) {
	defer f.enter()()
	f.mu.Lock()
	if f.traced == nil {
		f.traced = map[string][]mtr.Options{}
	}
	f.traced[host] = append(f.traced[host], o)
	f.mu.Unlock()

	switch host {
	case addrs["tracefail.example"]:
		return mtr.Result{}, errors.New("mtr: exit status 1: Failed to open raw socket")
	case addrs["hang.example"]:
		<-ctx.Done()
		return mtr.Result{}, ctx.Err()
	}
	us := time.Microsecond
	return mtr.Result{
		Reached: host != addrs["short.example"],
		Hops: []mtr.Hop{
			{TTL: 1, Addr: netip.MustParseAddr("10.0.0.2"), Name: "gw.example", ASN: 64500, Sent: 4, Recv: 3,
				Best: 1499*us + 600, Avg: 2000 * us, Worst: 2500*us - 400},
			{TTL: 2, Addr: netip.MustParseAddr(host), Sent: 4, Recv: 4, Best: 5 * 1000 * us, Avg: 5 * 1000 * us, Worst: 5 * 1000 * us},
		},
	}, nil
}

func (f *fakes) scheduler(cfg *config.Config, st *store.Store, log *slog.Logger) *Scheduler {
	return &Scheduler{Config: cfg, Store: st, Log: log, Interval: 10 * time.Millisecond, Timeout: 50 * time.Millisecond,
		TraceTime: 300 * time.Millisecond, Resolve: f.resolve, Ping: f.ping, Trace: f.trace}
}

func pingsOf(t *testing.T, st *store.Store, key string) []store.Ping {
	t.Helper()
	id, ok, err := st.TargetID(context.Background(), key)
	if err != nil || !ok {
		t.Fatalf("%s: not in the store (%v)", key, err)
	}
	ps, err := st.Pings(context.Background(), id, time.Unix(0, 0), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func tracesOf(t *testing.T, st *store.Store, key string) []store.Trace {
	t.Helper()
	id, ok, err := st.TargetID(context.Background(), key)
	if err != nil || !ok {
		t.Fatalf("%s: not in the store (%v)", key, err)
	}
	ts, err := st.Traces(context.Background(), id, time.Unix(0, 0), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestRun(t *testing.T) {
	t.Parallel()
	cfg, st := setup(t, store.Live)
	f := &fakes{}
	s := f.scheduler(cfg, st, quiet)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}

	runs := func(key string) []store.Ping { return pingsOf(t, st, key) }
	ok := runs("ok")
	if len(ok) < 2 || len(ok) > 3 {
		t.Fatalf("ok: %d runs in 2.5 s with a 1 s step", len(ok))
	}
	f.mu.Lock()
	calls := f.calls["192.0.2.1"]
	f.mu.Unlock()
	for i, p := range ok {
		if p.Loss != 0 || !slices.Equal(p.Samples, []uint32{1000, 2000, 3000}) {
			t.Errorf("ok run %d = %+v", i, p)
		}
		if i > 0 && p.TS.Sub(ok[i-1].TS) != time.Second {
			t.Errorf("ok: steps %v and %v", ok[i-1].TS, p.TS)
		}
		// Each run started within its step.
		if c := calls[i]; c.Before(p.TS) || !c.Before(p.TS.Add(time.Second)) {
			t.Errorf("ok run for %v started at %v", p.TS, c)
		}
	}
	for _, p := range runs("v6") {
		if p.Loss != 1 || len(p.Samples) != 2 {
			t.Errorf("v6 run = %+v", p)
		}
	}
	gone := runs("gone")
	if len(gone) < 2 {
		t.Errorf("gone: %d runs", len(gone))
	}
	for _, p := range gone {
		if p.Loss != 3 || len(p.Samples) != 0 {
			t.Errorf("unresolvable host: run %+v, want full loss", p)
		}
	}
	if b := runs("broken"); len(b) != 0 {
		t.Errorf("socket errors stored %d runs, want gaps", len(b))
	}
	if _, ok, _ := st.TargetID(context.Background(), "dns"); ok {
		t.Error("the DNS target was registered, but nothing measures it yet")
	}
	// No trace probe, no traces, and the tracer was never called.
	if len(f.traced) != 0 {
		t.Errorf("tracer called for %v, but the config has no trace probe", f.traced)
	}
	for _, key := range []string{"ok", "v6", "gone"} {
		if ts := tracesOf(t, st, key); len(ts) != 0 {
			t.Errorf("%s: %d traces without a trace probe", key, len(ts))
		}
	}
}

func TestRunTraces(t *testing.T) {
	t.Parallel()
	cfg, st := setupConfig(t, store.Live, traceConfig)
	f := &fakes{}
	var logs bytes.Buffer
	s := f.scheduler(cfg, st, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}

	// A trace in every step, under the ping's timestamp, to the address that
	// was resolved once.
	for _, key := range []string{"ok", "short", "v6", "tracefail"} {
		ps, ts := pingsOf(t, st, key), tracesOf(t, st, key)
		if key == "tracefail" {
			if len(ps) < 2 || len(ts) != 0 {
				t.Errorf("tracefail: %d pings, %d traces; want pings and no traces", len(ps), len(ts))
			}
			continue
		}
		// A run cut short by the end of the test may have a ping only.
		if len(ts) < 2 || len(ps)-len(ts) < 0 || len(ps)-len(ts) > 1 {
			t.Fatalf("%s: %d pings, %d traces", key, len(ps), len(ts))
		}
		for i := range ts {
			if !ps[i].TS.Equal(ts[i].TS) {
				t.Errorf("%s: ping at %v, trace at %v", key, ps[i].TS, ts[i].TS)
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range []string{"ok", "short", "v6"} {
		host := key + ".example"
		pings, traces := len(f.calls[addrs[host]]), len(f.traced[addrs[host]])
		// The last run may be cut short between the calls.
		if d := f.resolved[host] - pings; d < 0 || d > 1 || pings-traces < 0 || pings-traces > 1 {
			t.Errorf("%s: resolved %d times, pinged %d, traced %d; want the same", key, f.resolved[host], pings, traces)
		}
	}
	if f.calls["ok.example"] != nil || f.traced["ok.example"] != nil {
		t.Error("probes were given the host name, not the resolved address")
	}

	// The trace is stored as mtr reported it: addresses, names, AS numbers and
	// RTTs rounded to µs.
	ok := tracesOf(t, st, "ok")[0]
	if !ok.Reached || len(ok.Hops) != 2 {
		t.Fatalf("ok trace = %+v", ok)
	}
	h := ok.Hops[0]
	if len(h.Addrs) != 1 || h.Addrs[0].String() != "10.0.0.2" {
		t.Errorf("hop 1 addresses %v, want 10.0.0.2", h.Addrs)
	}
	if h.Sent != 4 || h.Recv != 3 || h.Best != 1500 || h.Avg != 2000 || h.Worst != 2500 {
		t.Errorf("hop 1 = %+v", h)
	}
	if a := ok.Hops[1].Addrs; len(a) != 1 || a[0].String() != "192.0.2.1" {
		t.Errorf("hop 2 addresses %v", a)
	}
	ids, err := st.AddrInfos(context.Background(), []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("192.0.2.1")})
	if err != nil || len(ids) != 2 {
		t.Fatalf("AddrInfos = %v, %v", ids, err)
	}
	if i := ids[netip.MustParseAddr("10.0.0.2")]; i.Name != "gw.example" || i.ASN != 64500 || i.Seen.Unix() < ok.TS.Unix() {
		t.Errorf("hop 1 info = %+v", i)
	}
	if i := ids[netip.MustParseAddr("192.0.2.1")]; i.Name != "" || i.ASN != 0 {
		t.Errorf("destination info = %+v, want none", i)
	}
	if udp := tracesOf(t, st, "short"); udp[0].Reached {
		t.Error("short: stored as reached, but the destination did not answer")
	}

	// Options come from the MTR probe's variables.
	check := func(host string, want mtr.Options) {
		t.Helper()
		got := f.traced[addrs[host]]
		if len(got) == 0 || got[0] != want {
			t.Errorf("%s: trace options %+v, want %+v", host, got, want)
		}
	}
	check("ok.example", mtr.Options{Cycles: 4, MaxHops: 12})
	check("short.example", mtr.Options{Cycles: 4, MaxHops: 8})
	check("v6.example", mtr.Options{Cycles: 4, MaxHops: 12, IPv6: true})

	// No trace for trace = none, an unusable probe, or an unresolvable host;
	// the pings are stored all the same.
	for _, key := range []string{"plain", "tcp", "bad", "gone"} {
		if len(pingsOf(t, st, key)) < 2 {
			t.Errorf("%s: pings missing", key)
		}
		if ts := tracesOf(t, st, key); len(ts) != 0 {
			t.Errorf("%s: %d traces", key, len(ts))
		}
	}
	for _, host := range []string{"plain.example", "tcp.example", "bad.example", "gone.example"} {
		if n := len(f.traced[addrs[host]]); n != 0 {
			t.Errorf("%s: tracer called %d times", host, n)
		}
	}
	for _, key := range []string{"tcp", "bad"} {
		if n := strings.Count(logs.String(), "msg=\"no trace for target\" target="+key+" "); n != 1 {
			t.Errorf("%s: %d warnings, want 1 at the start", key, n)
		}
	}
	if !strings.Contains(logs.String(), "only icmp is supported") || !strings.Contains(logs.String(), "not a number") {
		t.Errorf("warnings do not say why:\n%s", logs.String())
	}
	if full := pingsOf(t, st, "gone"); full[0].Loss != 3 {
		t.Errorf("gone: %+v, want full loss", full[0])
	}

	// A trace that outlives its time limit (TraceTime here, the mtr duration
	// otherwise) is a failed trace: the ping stays, and the next step is
	// measured as usual.
	if ps, ts := pingsOf(t, st, "hang"), tracesOf(t, st, "hang"); len(ps) < 2 || len(ts) != 0 {
		t.Errorf("hang: %d pings, %d traces; want pings and no traces", len(ps), len(ts))
	}
	if !strings.Contains(logs.String(), "target=hang") || !strings.Contains(logs.String(), "deadline exceeded") {
		t.Errorf("the hung trace was not logged:\n%s", logs.String())
	}
}

// A trace cut short by shutdown stores nothing; its ping, which was
// finished, stays.
func TestRunTraceShutdown(t *testing.T) {
	t.Parallel()
	cfg, st := setupConfig(t, store.Live, traceConfig)
	f := &fakes{}
	s := f.scheduler(cfg, st, quiet)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	s.Trace = func(tctx context.Context, addr string, o mtr.Options) (mtr.Result, error) {
		if addr != addrs["ok.example"] {
			return mtr.Result{}, errors.New("not this one")
		}
		cancel() // shutdown during the trace; a partial result is not stored
		<-tctx.Done()
		return mtr.Result{Hops: []mtr.Hop{{TTL: 1, Sent: 1}}}, tctx.Err()
	}
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if ts := tracesOf(t, st, "ok"); len(ts) != 0 {
		t.Errorf("ok: %d traces after shutdown", len(ts))
	}
}

// The trace gets the address literal, a hard limit and nothing else of the
// ping's options.
func TestRunTraceLimit(t *testing.T) {
	t.Parallel()
	cfg, st := setupConfig(t, store.Live, traceConfig)
	f := &fakes{}
	s := f.scheduler(cfg, st, quiet)
	s.TraceTime = 0 // the mtr duration of 4 cycles is longer than the 1 s step
	jobs, err := s.jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.trace == nil {
			continue
		}
		if want := j.trace.Duration(); j.traceT != want || j.run < want {
			t.Errorf("%s: trace limit %v, run window %v; want %v inside the window", j.t.Path, j.traceT, j.run, want)
		}
		if j.trace.Cycles == 4 && j.traceT != 4*time.Second+mtr.Gracetime+8*time.Second {
			t.Errorf("%s: limit %v for 4 cycles", j.t.Path, j.traceT)
		}
	}
}

func TestRunConcurrency(t *testing.T) {
	t.Parallel()
	cfg, st := setup(t, store.Live)
	f := &fakes{hold: 50 * time.Millisecond}
	s := f.scheduler(cfg, st, quiet)
	s.Concurrency = 1
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if m := f.maxIn.Load(); m != 1 {
		t.Errorf("%d runs at once, limit 1", m)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 3 { // gone does not resolve, so it is not pinged
		t.Errorf("runs for %v, want 3 hosts", f.calls)
	}
}

// A job is a ping and a trace; one slot covers both, so with one slot a
// trace never overlaps another target's ping or trace.
func TestRunConcurrencyTraces(t *testing.T) {
	t.Parallel()
	cfg, st := setupConfig(t, store.Live, traceConfig)
	f := &fakes{hold: 15 * time.Millisecond}
	s := f.scheduler(cfg, st, quiet)
	s.Concurrency = 1
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if m := f.maxIn.Load(); m != 1 {
		t.Errorf("%d pings and traces at once, limit 1 job", m)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.traced) == 0 {
		t.Error("no traces ran")
	}
}

// The run duration, which sets the offset window and the "fits" check, is
// ping, trace and the margin for resolving.
func TestJobRunDuration(t *testing.T) {
	cfg, st := setupConfig(t, store.Live, traceConfig)
	f := &fakes{}
	s := f.scheduler(cfg, st, quiet)
	jobs, err := s.jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ping := 2*10*time.Millisecond + 50*time.Millisecond // 3 pings
	tr := 300 * time.Millisecond                        // TraceTime of the fakes' scheduler
	margin := 50 * time.Millisecond                     // a twentieth of the 1 s step
	want := map[string]time.Duration{
		"ok": ping + tr + margin, "short": ping + tr + margin, "v6": ping + tr + margin,
		"plain": ping + margin, "tcp": ping + margin, "bad": ping + margin,
	}
	seen := 0
	for _, j := range jobs {
		w, ok := want[j.t.Path]
		if !ok {
			continue
		}
		seen++
		if j.run != w {
			t.Errorf("%s: run %v, want %v", j.t.Path, j.run, w)
		}
		if (j.trace != nil) != (w > ping+margin) {
			t.Errorf("%s: trace options %+v", j.t.Path, j.trace)
		}
	}
	if seen != len(want) {
		t.Errorf("saw %d of %d jobs", seen, len(want))
	}
	// A job that no longer fits in what is left of its step waits for the next.
	j := &job{step: 1, run: want["ok"]}
	if j.fits(10, time.Unix(10, 900_000_000)) || !j.fits(10, time.Unix(10, 570_000_000)) {
		t.Error("fits ignores the run duration")
	}
}

func TestRunRefusesDemo(t *testing.T) {
	cfg, st := setup(t, store.Demo)
	f := &fakes{}
	s := f.scheduler(cfg, st, quiet)
	if err := s.Run(context.Background()); err == nil {
		t.Fatal("measured into a demo database")
	}
	if ts, _ := st.Targets(context.Background()); len(ts) != 0 {
		t.Errorf("registered %d targets in a demo database", len(ts))
	}
}

func TestResolveBudget(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%v", shutdown), func(t *testing.T) {
			cfg, st := setup(t, store.Live)
			f := &fakes{}
			s := f.scheduler(cfg, st, quiet)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			jobs, err := s.jobs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			j := jobs[0]
			s.Resolve = func(rctx context.Context, _ string, _ bool) (net.IP, error) {
				deadline, ok := rctx.Deadline()
				if !ok || time.Until(deadline) > 50*time.Millisecond {
					t.Fatal("resolver has no deadline within the reserved 50 ms")
				}
				if shutdown {
					cancel()
				}
				<-rctx.Done()
				return nil, rctx.Err()
			}
			s.Ping = func(context.Context, string, probe.PingOptions) (probe.PingResult, error) {
				t.Fatal("ping after a failed lookup")
				return probe.PingResult{}, nil
			}
			start := time.Now()
			s.measure(ctx, quiet, j, time.Now().Unix()/j.step*j.step)
			if time.Since(start) > 500*time.Millisecond {
				t.Fatal("resolver held the run past its budget")
			}
			ps := pingsOf(t, st, j.t.Path)
			if shutdown {
				if len(ps) != 0 {
					t.Fatal("shutdown stored a partial run")
				}
			} else if len(ps) != 1 || ps[0].Loss != j.opts.Count || len(ps[0].Samples) != 0 {
				t.Fatalf("DNS timeout: %+v, want one full-loss run", ps)
			}
		})
	}
}

func TestOffset(t *testing.T) {
	w := 264 * time.Second
	seen := map[time.Duration]bool{}
	for _, p := range []string{"a", "b", "ISP/decix", "DNS/Quad9", "AWS/us-east-1"} {
		o := offset(p, w)
		if o < 0 || o >= w || o != offset(p, w) {
			t.Errorf("%s: offset %v", p, o)
		}
		seen[o] = true
	}
	if len(seen) < 4 {
		t.Errorf("offsets not spread: %v", seen)
	}
	if o := offset("a", -time.Second); o != 0 {
		t.Errorf("no window: offset %v", o)
	}
}

func TestNext(t *testing.T) {
	base := int64(1_800_000_000) // a multiple of 300
	at := func(s int64) time.Time { return time.Unix(base+s, 0) }
	j := &job{step: 300, run: 36 * time.Second, offset: 10 * time.Second}
	for _, tc := range []struct {
		name  string
		now   int64
		last  int64
		ts    int64
		start int64
	}{
		{"before the offset", 5, 0, 0, 10},
		{"offset passed, run fits", 20, 0, 0, 20},
		{"last moment that fits", 264, 0, 0, 264},
		{"too late for this step", 265, 0, 300, 310},
		{"step done", 20, base, 300, 310},
		{"an earlier step done", 20, base - 300, 0, 20},
	} {
		j.last = tc.last
		ts, start := j.next(at(tc.now))
		if ts != base+tc.ts || !start.Equal(at(tc.start)) {
			t.Errorf("%s: step %+d at %+d, want %+d at %+d", tc.name, ts-base, start.Unix()-base, tc.ts, tc.start)
		}
	}
}

const httpConfig = `*** Database ***
step  = 60
pings = 3

*** Probes ***
+ Curl
urlformat = https://%host%/
timeout = 1
++ Six
extraargs = -6
+ MTR

*** Targets ***
probe = Curl
trace = MTR
menu = Top
title = Test

+ web
host = ok.example
agent = test-agent

+ six
probe = Six
host = v6.example

+ gone
host = gone.example
trace = none

+ bad
host = ok.example
urlformat = ftp://%host%/
`

// http answers with two of three requests, their phases not in order of the
// totals.
func (f *fakes) http(_ context.Context, ip net.IP, o probe.HTTPOptions) (probe.HTTPResult, error) {
	f.mu.Lock()
	if f.requested == nil {
		f.requested = map[string]probe.HTTPOptions{}
	}
	f.requested[ip.String()] = o
	f.mu.Unlock()
	ms := time.Millisecond
	return probe.HTTPResult{Sent: o.Count, Status: 200, TLS: 0x0304, Err: errors.New("status 503"), Timings: []probe.HTTPTiming{
		{Connect: 2 * ms, TLS: 3 * ms, Wait: 40 * ms, Body: ms},
		{Connect: ms, TLS: 5 * ms, Wait: 10 * ms, Body: 2*ms + 600*time.Nanosecond},
	}}, nil
}

func TestRunHTTP(t *testing.T) {
	t.Parallel()
	cfg, st := setupConfig(t, store.Live, httpConfig)
	f := &fakes{}
	var logs bytes.Buffer
	s := f.scheduler(cfg, st, slog.New(slog.NewTextHandler(&logs, nil)))
	s.HTTP = f.http
	jobs, err := s.jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 3 {
		t.Fatalf("%d jobs, want web, six and gone", len(jobs))
	}
	at := time.Now().Unix() / 60 * 60
	for _, j := range jobs {
		s.measure(context.Background(), s.Log.With("target", j.t.Path), j, at)
	}

	p := pingsOf(t, st, "web")[0]
	want := &store.HTTPRun{Status: 200, TLS: 0x0304, Phases: [store.NumPhases][]uint32{
		{1000, 2000}, {3000, 5000}, {10000, 40000}, {1000, 2001},
	}}
	if p.Loss != 1 || !slices.Equal(p.Samples, []uint32{18001, 46000}) || !reflect.DeepEqual(p.HTTP, want) {
		t.Errorf("web: %+v, http %+v", p, p.HTTP)
	}
	o := f.requested[addrs["ok.example"]]
	if o.URL != "https://ok.example/" || o.Count != 3 || o.Timeout != time.Second || o.Agent != "test-agent" || o.Interval != 10*time.Millisecond {
		t.Errorf("web: options %+v", o)
	}
	// IPv6 by extraargs: resolved, requested and traced over it.
	if tr := f.traced[addrs["v6.example"]]; len(tr) != 1 || !tr[0].IPv6 || f.requested[addrs["v6.example"]].URL != "https://v6.example/" {
		t.Errorf("six: traces %+v", tr)
	}
	if len(tracesOf(t, st, "web")) != 1 || len(f.calls) != 0 {
		t.Errorf("web: want a trace and no pings, pinged %v", f.calls)
	}
	if g := pingsOf(t, st, "gone")[0]; g.Loss != 3 || len(g.Samples) != 0 || g.HTTP == nil || g.HTTP.Status != 0 || len(g.HTTP.Phases[0]) != 0 {
		t.Errorf("gone: %+v, %+v", g, g.HTTP)
	}
	for _, want := range []string{`msg="http run" target=web sent=3 lost=1 status=200 err="status 503"`, "cannot resolve host"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs.String())
		}
	}
}

// A run that could not end within its step is not scheduled.
func TestHTTPRunTooLong(t *testing.T) {
	cfg, st := setupConfig(t, store.Live, strings.Replace(httpConfig, "timeout = 1", "timeout = 30", 1))
	var logs bytes.Buffer
	s := (&fakes{}).scheduler(cfg, st, slog.New(slog.NewTextHandler(&logs, nil)))
	jobs, err := s.jobs(context.Background())
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs = %d, %v", len(jobs), err)
	}
	if !strings.Contains(logs.String(), "does not fit the step") || !strings.Contains(logs.String(), "target=web run=") {
		t.Errorf("log:\n%s", logs.String())
	}
}
