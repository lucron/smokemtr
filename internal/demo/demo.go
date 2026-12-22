// Package demo generates measurements for UI work and the public demo: the
// mock's targets and data generator (mock/index.html), ported to Go and
// written through the real store. It never sends a packet.
//
// Generated data is deterministic: a target's run at a timestamp is always
// the same, so a restart only fills the gap since the last stored step.
package demo

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

// History is how far back Init fills an empty database: the 10-day range of
// the target page and its route-change table.
const History = 10 * 24 * time.Hour

// Init fills an empty database, or the gap of an old one, with History of
// generated data up to now, and writes the 1-d rollups before it (FillHistory)
// where they are missing. The rollup job should only start after it: it must
// find a target's runs and traces together.
func Init(ctx context.Context, st *store.Store, cfg *config.Config, log *slog.Logger) error {
	now := time.Now()
	n, err := Fill(ctx, st, cfg, now.Add(-History), now)
	if err != nil {
		return err
	}
	log.Info("demo data filled", "runs", n, "since", now.Add(-History).Format(time.RFC3339))
	start := time.Now()
	r, err := FillHistory(ctx, st, cfg)
	if err != nil {
		return err
	}
	if r > 0 {
		log.Info("demo history filled", "rollups", r, "days", HistoryDays, "took", time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// Follow adds each new step as it is due, until ctx is done.
func Follow(ctx context.Context, st *store.Store, cfg *config.Config) error {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-tick.C:
			if _, err := Fill(ctx, st, cfg, now.Add(-History), now); err != nil {
				return err
			}
		}
	}
}

// Fill adds the generated ping runs of every measured target for the steps
// in [from, to] that come after the target's last stored run, and the traces
// of the targets that have a trace probe, after their last stored trace. It
// never changes or deletes stored data, and refuses a store not opened in
// store.Demo mode. It returns the number of ping runs added.
func Fill(ctx context.Context, st *store.Store, cfg *config.Config, from, to time.Time) (int, error) {
	if st.Mode() != store.Demo {
		return 0, fmt.Errorf("demo data goes only into a demo database, not a %s one", st.Mode())
	}
	added := 0
	for t := range cfg.Measured() {
		id, err := st.PutTarget(ctx, t.Path, t.Host)
		if err != nil {
			return added, err
		}
		step := int64(t.Step)
		start := from.Unix() + (step-from.Unix()%step)%step // first step boundary >= from
		last, ok, err := st.LastPing(ctx, id)
		if err != nil {
			return added, err
		}
		if ok && last.Unix()+step > start {
			start = last.Unix() + step
		}
		gen := newGenerator(t)
		var ps []store.Ping
		for ts := start; ts <= to.Unix(); ts += step {
			ps = append(ps, gen.ping(ts))
		}
		if err := st.AddPings(ctx, id, ps); err != nil {
			return added, fmt.Errorf("demo target %s: %w", t.Path, err)
		}
		added += len(ps)

		// Traces follow their own last step, so a database with pings but
		// no traces gets them backfilled. A trace depends on the ping run of
		// its step, which is regenerated.
		if !gen.trace {
			continue
		}
		tstart := from.Unix() + (step-from.Unix()%step)%step
		lastTrace, ok, err := st.LastTrace(ctx, id)
		if err != nil {
			return added, err
		}
		if ok && lastTrace.Unix()+step > tstart {
			tstart = lastTrace.Unix() + step
		}
		var ts []store.Trace
		for at := tstart; at <= to.Unix(); at += step {
			ts = append(ts, gen.traceAt(at, gen.ping(at)))
		}
		if err := st.AddTraces(ctx, id, ts); err != nil {
			return added, fmt.Errorf("demo target %s: %w", t.Path, err)
		}
	}
	return added, nil
}

// profile is a target's behaviour; most are normal.
type profile int

const (
	normal profile = iota
	dead           // every ping lost
	outage         // full loss for an hour every day
	lossy          // 10 to 60 % loss
	flap           // the route changes every 10 minutes
	slow           // high RTT, wide spread
)

var profiles = map[string]profile{
	"EdgeCases/dead": dead, "EdgeCases/outage": outage, "EdgeCases/lossy": lossy,
	"EdgeCases/flap": flap, "EdgeCases/slow": slow,
}

type generator struct {
	h       uint32  // hash of the target path, the seed of everything
	base    float64 // ms
	pings   int
	trace   bool
	profile profile
	host    string // the target's host
	parent  string // id of the target's group
	short   bool   // a short route: the destination is inside the ISP
	index   int    // position in the demo tree, for unique addresses

	// Of HTTP targets: the server's time per request in ms, and whether it is
	// slow in the evening.
	http        bool
	server      float64
	slowEvening bool
}

// serverTimes are how long the server of an HTTP target thinks, in ms, before
// the variation over the day.
var serverTimes = map[string]float64{
	"HTTPS/Shop4": 90, "HTTPS/Shop6": 90, "HTTPS/Video4": 35, "HTTPS/Video6": 35,
	"HTTPS/News4": 60, "HTTPS/News6": 60,
}

func newGenerator(t *config.Target) generator {
	base, ok := bases[t.Path]
	if !ok {
		base = 10
	}
	return generator{
		h: h32(t.Path), base: base, pings: t.Pings,
		trace: t.Trace != "" && t.Trace != "none", profile: profiles[t.Path],
		host: t.Host, parent: groupOf(t.Path), short: shorts[t.Path], index: indexes[t.Path],
		http: t.HTTP(), server: serverTimes[t.Path], slowEvening: t.Path == "HTTPS/Video6",
	}
}

// h32 is 32-bit FNV-1a, as in the mock.
func h32(s string) uint32 {
	h := uint32(2166136261)
	for i := range len(s) {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// rng is mulberry32, as in the mock.
type rng uint32

func (a *rng) next() float64 {
	*a += 0x6D2B79F5
	t := uint32(*a)
	t = (t ^ t>>15) * (1 | t)
	t = (t + (t^t>>7)*(61|t)) ^ t
	return float64(t^t>>14) / 4294967296
}

func (g generator) daily(ts int64, salt uint32) *rng {
	r := rng(g.h ^ (uint32(ts/86400)+salt)*0x9E3779B1)
	return &r
}

// path is the route at ts: 0 the usual one, 1 another transit (slower), 2 the
// same AS through another router. On some days a target takes another route
// for a few hours.
func (g generator) path(ts int64) int {
	if !g.trace {
		return 0
	}
	if g.profile == flap {
		return int(ts/600) % 2
	}
	r := g.daily(ts, 7)
	on, start := r.next(), ts-ts%86400+int64(r.next()*24)*3600
	length := (1 + int64(r.next()*10)) * 3600
	which := 1
	if r.next() < 0.3 {
		which = 2
	}
	if on < 0.16 && ts >= start && ts < start+length {
		return which
	}
	return 0
}

// incident reports a short period of loss and higher latency, on some days.
func (g generator) incident(ts int64) bool {
	r := g.daily(ts, 99)
	on, start := r.next(), ts-ts%86400+int64(r.next()*86400/300)*300
	return on < 0.08 && ts >= start && ts < start+(2+int64(r.next()*12))*300
}

// ping generates the ping run of step ts, as the mock's stepData, or the HTTP
// run of an HTTP target, with the same loss and incidents.
func (g generator) ping(ts int64) store.Ping {
	r := rng(g.h ^ (uint32(ts/300)+1)*2654435761)
	n := g.pings
	hour := math.Mod(float64(ts)/3600+2, 24) // roughly local time in Germany
	eve := max(0, math.Sin((hour-14)/24*2*math.Pi))
	base := g.base * (1 + 0.05*eve)
	switch g.path(ts) {
	case 1:
		base += g.base*0.22 + 3
	case 2:
		base += 0.4
	}
	spread := 0.12 + g.base*0.015 + eve*g.base*0.035

	loss := 0
	lr := r.next()
	if lr < 0.04 {
		loss = 1
	}
	if lr < 0.012 {
		loss = 2 + int(r.next()*4)
	}
	if lr < 0.0015 {
		loss = n
	}
	if g.incident(ts) {
		loss = max(loss, 1+int(r.next()*9))
		base *= 1.35
	}
	switch g.profile {
	case dead:
		loss = n
	case outage:
		if ts%86400 >= 3*3600 && ts%86400 < 4*3600 {
			loss = n
		}
	case lossy:
		loss = max(loss, n/10+int(r.next()*float64(n)/2))
	case slow:
		spread *= 6
	}
	loss = min(loss, n)
	if g.http {
		return g.httpRun(ts, &r, base, spread, eve, loss)
	}

	samples := make([]uint32, 0, n-loss)
	for range n - loss {
		tail := 1.0
		v := r.next()
		if r.next() < 0.07 {
			tail = 7
		}
		ms := base - math.Log(1-v*0.999)*spread*tail
		samples = append(samples, uint32(math.Round(ms*1000)))
	}
	slices.Sort(samples)
	return store.Ping{TS: time.Unix(ts, 0), Loss: loss, Samples: samples}
}

// httpRun generates the phases of the n - loss successful requests of an HTTP
// run: connect about one round trip, TLS 1.2 to 2, the wait one round trip
// and the server's time, and a small body. A run without one has no status.
func (g generator) httpRun(ts int64, r *rng, base, spread, eve float64, loss int) store.Ping {
	rtt := func() float64 {
		tail := 1.0
		v := r.next()
		if r.next() < 0.07 {
			tail = 7
		}
		return base - math.Log(1-v*0.999)*spread*tail
	}
	tlsSlow, server := 1.0, g.server*(1+0.3*eve)
	if g.slowEvening {
		tlsSlow, server = 1+1.5*eve, server+120*eve
	}
	h := &store.HTTPRun{}
	samples := make([]uint32, 0, g.pings-loss)
	for range g.pings - loss {
		phases := [store.NumPhases]uint32{
			us(rtt()),
			us(rtt() * (1.2 + 0.8*r.next()) * tlsSlow),
			us(rtt() + server*(0.85+0.3*r.next())),
			us(0.5 + base*0.3*r.next()),
		}
		var total uint32
		for i, v := range phases {
			h.Phases[i] = append(h.Phases[i], v)
			total += v
		}
		samples = append(samples, total)
	}
	if len(samples) > 0 {
		h.Status, h.TLS = 200, tls.VersionTLS13
	}
	slices.Sort(samples)
	for _, v := range h.Phases {
		slices.Sort(v)
	}
	return store.Ping{TS: time.Unix(ts, 0), Loss: loss, Samples: samples, HTTP: h}
}
