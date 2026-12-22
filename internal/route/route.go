// Package route finds route changes in the traces of a target, by the rules
// of docs/design.md, "Path changes". It is pure: traces and an address lookup
// in, steps and changes out, no I/O, so the rules can change without a
// migration.
package route

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// Lookback is how far back a trace's addresses and AS paths count as
	// known.
	Lookback = 24 * time.Hour
	// WarmUp is the history a target needs within the lookback before a
	// trace is checked.
	WarmUp = 6 * time.Hour
)

// Trace is what the rules need of a stored trace. Hops run from TTL 1; a hop
// that never answered has no addresses.
type Trace struct {
	TS      time.Time
	Reached bool
	Hops    [][]netip.Addr
}

// Kinds of change.
const (
	KindAS = "as" // a reached trace with an AS path not seen in the lookback
	KindIP = "ip" // new router addresses without a new AS path
)

// Hop is a hop address that is new in a change.
type Hop struct {
	TTL  int
	Addr netip.Addr
	Name string
	ASN  int
}

// Change is a route change at the trace at TS. From and To index
// Result.ASPaths: the AS path shown at the previous trace and at this one, -1
// if none is known.
type Change struct {
	TS       time.Time
	Kind     string
	From, To int
	Hops     []Hop
}

// Step is the AS path shown for the trace at TS, an index into
// Result.ASPaths, or -1 before the first AS path is known.
type Step struct {
	TS   time.Time
	Path int
}

// Result of Analyze.
type Result struct {
	// ASPaths are the AS paths that occur, in letter order: by the number of
	// traces from the reported window that show them (own or carried), most
	// first, ties by first appearance; paths only a change's From refers to
	// (from the lookback) come last.
	ASPaths [][]int
	Steps   []Step   // one per input trace with TS >= from
	Changes []Change // oldest first, TS >= from only
}

// ASPath is the AS path of a path that reached the destination: the AS
// numbers of its responding hops in TTL order, AS 0 skipped, consecutive
// repeats collapsed. It is nil if the last hop did not answer or no hop has
// an AS number: such a path has no AS path of its own. asn returns the
// origin AS of an address (unmapped), 0 if none.
func ASPath(hops [][]netip.Addr, asn func(netip.Addr) int) []int {
	if len(hops) == 0 || len(hops[len(hops)-1]) == 0 {
		return nil
	}
	var p []int
	for _, h := range hops {
		for _, a := range h {
			if n := asn(a.Unmap()); n != 0 && (len(p) == 0 || p[len(p)-1] != n) {
				p = append(p, n)
			}
		}
	}
	return p
}

// Letter names an AS path by its index in Result.ASPaths: A, B, …, Z, then
// numbers from 27.
func Letter(i int) string {
	if i < 26 {
		return string(rune('A' + i))
	}
	return strconv.Itoa(i + 1)
}

type nameASN struct {
	name string
	asn  int
}

// Analyze applies the rules to traces sorted by TS. They should cover the
// window to report, which starts at from, and Lookback before it; the
// lookback and the destination ASes use all of them, Steps and Changes only
// those from from on. info returns the name and origin AS (0 if none) of an
// address.
func Analyze(traces []Trace, info func(netip.Addr) (name string, asn int), from time.Time) Result {
	infos := map[netip.Addr]nameASN{}
	look := func(a netip.Addr) nameASN {
		i, ok := infos[a]
		if !ok {
			i.name, i.asn = info(a)
			infos[a] = i
		}
		return i
	}

	// AS paths are interned: one id per distinct path.
	var paths [][]int
	ids := map[string]int{}
	intern := func(p []int) int {
		var b strings.Builder
		for _, a := range p {
			b.WriteString(strconv.Itoa(a))
			b.WriteByte(',')
		}
		k := b.String()
		id, ok := ids[k]
		if !ok {
			id = len(paths)
			ids[k] = id
			paths = append(paths, p)
		}
		return id
	}

	n := len(traces)
	own := make([]int, n) // own AS path id, -1 if none
	dest := map[int]bool{}
	for i, t := range traces {
		own[i] = -1
		if !t.Reached {
			continue
		}
		p := ASPath(t.Hops, func(a netip.Addr) int { return look(a).asn })
		if p == nil {
			continue
		}
		own[i] = intern(p)
		for _, a := range t.Hops[len(t.Hops)-1] {
			if asn := look(a.Unmap()).asn; asn != 0 {
				dest[asn] = true
			}
		}
	}

	// The lookback is traces[lo:i]: their addresses and own AS paths, counted.
	addrs := map[netip.Addr]int{}
	known := map[int]int{}
	lo := 0
	drop := func(j int) {
		for _, h := range traces[j].Hops {
			for _, a := range h {
				a = a.Unmap()
				if addrs[a]--; addrs[a] == 0 {
					delete(addrs, a)
				}
			}
		}
		if own[j] >= 0 {
			if known[own[j]]--; known[own[j]] == 0 {
				delete(known, own[j])
			}
		}
	}

	type change struct {
		ts       time.Time
		kind     string
		from, to int // path ids
		hops     []Hop
	}
	var changes []change
	shown := make([]int, n) // displayed AS path id per trace
	cur := -1
	for i, t := range traces {
		for lo < i && traces[lo].TS.Before(t.TS.Add(-Lookback)) {
			drop(lo)
			lo++
		}
		prev := cur
		if own[i] >= 0 {
			cur = own[i]
		}
		shown[i] = cur

		warm := lo < i && !traces[lo].TS.After(t.TS.Add(-WarmUp))
		if warm && !t.TS.Before(from) {
			var hops []Hop
			kind := ""
			// An AS path is new only against known ones: a lookback of
			// traces without an own AS path says nothing about it.
			if own[i] >= 0 && len(known) > 0 && known[own[i]] == 0 {
				kind = KindAS
			}
			for ttl, h := range t.Hops {
				for _, a := range h {
					if a = a.Unmap(); addrs[a] != 0 {
						continue
					}
					in := look(a)
					if kind == KindAS || (in.asn != 0 && !dest[in.asn]) {
						hops = append(hops, Hop{ttl + 1, a, in.name, in.asn})
					}
				}
			}
			if kind == "" && len(hops) > 0 {
				kind = KindIP
			}
			if kind != "" {
				changes = append(changes, change{t.TS, kind, prev, cur, hops})
			}
		}

		for _, h := range t.Hops {
			for _, a := range h {
				addrs[a.Unmap()]++
			}
		}
		if own[i] >= 0 {
			known[own[i]]++
		}
	}

	// Letter order: the traces of the window showing a path, most first.
	count := map[int]int{}
	var order []int // by first appearance
	for i, t := range traces {
		if t.TS.Before(from) || shown[i] < 0 {
			continue
		}
		if count[shown[i]]++; count[shown[i]] == 1 {
			order = append(order, shown[i])
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return count[b] - count[a] })
	for _, c := range changes {
		for _, id := range []int{c.from, c.to} {
			if id >= 0 && count[id] == 0 {
				count[id] = -1 // not in the window, listed once
				order = append(order, id)
			}
		}
	}
	letter := make([]int, len(paths))
	res := Result{ASPaths: make([][]int, len(order))}
	for l, id := range order {
		letter[id] = l
		res.ASPaths[l] = paths[id]
	}
	idx := func(id int) int {
		if id < 0 {
			return -1
		}
		return letter[id]
	}
	for i, t := range traces {
		if !t.TS.Before(from) {
			res.Steps = append(res.Steps, Step{t.TS, idx(shown[i])})
		}
	}
	for _, c := range changes {
		res.Changes = append(res.Changes, Change{c.ts, c.kind, idx(c.from), idx(c.to), c.hops})
	}
	return res
}
