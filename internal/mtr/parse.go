package mtr

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxNameLen is the longest reverse DNS name kept; a DNS name has at most
// 253 characters. A longer or malformed name is dropped, not an error: it is
// remote data, and the hop is still worth storing.
const MaxNameLen = 253

// Hop is the outcome at one TTL. A hop that never answered has no Addr.
type Hop struct {
	TTL              int
	Addr             netip.Addr // invalid if no reply; IPv4-mapped IPv6 is unmapped
	Name             string     // reverse DNS name, "" if none
	ASN              int        // origin AS, 0 if none
	Sent, Recv       int
	Best, Avg, Worst time.Duration // rounded to µs; 0 without replies
}

// Result is a parsed mtr report. Hops run from TTL 1 to the last one mtr
// printed; mtr itself drops trailing silent hops.
type Result struct {
	Hops    []Hop
	Reached bool // the last hop is the target
}

// report is the part of mtr's JSON that is used; the rest is ignored.
type report struct {
	Report *struct {
		Hubs *[]hub `json:"hubs"`
	} `json:"report"`
}

type hub struct {
	Count *int     `json:"count"`
	Host  string   `json:"host"`
	ASN   string   `json:"ASN"`
	Loss  *float64 `json:"Loss%"`
	Snt   *int     `json:"Snt"`
	Best  float64  `json:"Best"`
	Avg   float64  `json:"Avg"`
	Wrst  float64  `json:"Wrst"`
}

// Parse reads the JSON report of mtr (-j). The target is the address that was
// traced; Reached says whether the last hop is it.
//
// A report that is not as expected is an error and nothing is stored from
// it, since a wrong path would count as a route change: TTLs outside 1 to 64
// or not increasing, a host that is no address, impossible counts or times.
// A TTL that mtr skipped becomes a silent hop. Names and AS numbers that
// make no sense are dropped, the hop stays.
func Parse(data []byte, target netip.Addr) (Result, error) {
	var rep report
	if err := json.Unmarshal(data, &rep); err != nil {
		return Result{}, fmt.Errorf("report: %w", err)
	}
	if rep.Report == nil || rep.Report.Hubs == nil {
		return Result{}, errors.New("report: no hubs")
	}
	hubs := *rep.Report.Hubs
	if len(hubs) == 0 {
		return Result{}, errors.New("report: no hops")
	}
	var r Result
	for i, h := range hubs {
		hop, err := h.hop()
		if err != nil {
			return Result{}, fmt.Errorf("report: hop %d: %w", i+1, err)
		}
		last := len(r.Hops) // TTL of the previous hop
		if hop.TTL <= last {
			return Result{}, fmt.Errorf("report: hop %d: TTL %d after %d", i+1, hop.TTL, last)
		}
		for ttl := last + 1; ttl < hop.TTL; ttl++ { // skipped TTLs
			r.Hops = append(r.Hops, Hop{TTL: ttl, Sent: hop.Sent})
		}
		r.Hops = append(r.Hops, hop)
	}
	if end := r.Hops[len(r.Hops)-1].Addr; end.IsValid() {
		r.Reached = end == target.Unmap()
	}
	return r, nil
}

func (h hub) hop() (Hop, error) {
	if h.Count == nil || *h.Count < 1 || *h.Count > MaxMaxHops {
		return Hop{}, fmt.Errorf("TTL missing or not in 1 to %d", MaxMaxHops)
	}
	if h.Snt == nil || *h.Snt < 0 || *h.Snt > 10*MaxCycles {
		return Hop{}, errors.New("probe count missing or out of range")
	}
	if h.Loss == nil || math.IsNaN(*h.Loss) || *h.Loss < 0 || *h.Loss > 100 {
		return Hop{}, errors.New("loss missing or not in 0 to 100")
	}
	hop := Hop{TTL: *h.Count, Sent: *h.Snt}
	addr, name, err := splitHost(h.Host)
	if err != nil {
		return Hop{}, err
	}
	hop.Addr, hop.Name = addr, cleanName(name, addr)
	hop.ASN = parseASN(h.ASN)
	if !addr.IsValid() {
		return hop, nil // silent: whatever mtr put in the other fields
	}
	hop.Recv = int(math.Round(float64(hop.Sent) * (1 - *h.Loss/100)))
	hop.Recv = min(max(hop.Recv, 0), hop.Sent)
	if hop.Recv == 0 {
		return hop, nil
	}
	for _, t := range []struct {
		ms float64
		d  *time.Duration
	}{{h.Best, &hop.Best}, {h.Avg, &hop.Avg}, {h.Wrst, &hop.Worst}} {
		if math.IsNaN(t.ms) || t.ms < 0 || t.ms > 3600e3 {
			return Hop{}, fmt.Errorf("time %v ms out of range", t.ms)
		}
		*t.d = time.Duration(math.Round(t.ms*1000)) * time.Microsecond
	}
	return hop, nil
}

// splitHost splits mtr's host field: "name (address)", "address", or "???"
// for no reply (no address then).
func splitHost(s string) (addr netip.Addr, name string, err error) {
	s = strings.TrimSpace(s)
	if s == "???" {
		return netip.Addr{}, "", nil
	}
	lit := s
	if strings.HasSuffix(s, ")") {
		if i := strings.LastIndex(s, " ("); i >= 0 {
			name, lit = s[:i], s[i+2:len(s)-1]
		}
	}
	addr, err = parseAddr(lit)
	if err != nil {
		return netip.Addr{}, "", fmt.Errorf("host %s: %w", truncate(s, 80), err)
	}
	return addr, name, nil
}

// parseAddr parses an address literal; an IPv4-mapped one is IPv4, and a zone
// is dropped.
func parseAddr(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, err
	}
	return a.WithZone("").Unmap(), nil
}

// cleanName returns the name to store: none if mtr printed just the address
// (it does when there is no PTR record; it can print the address twice, as
// "a (a)"), or if it is too long or not clean text.
func cleanName(name string, addr netip.Addr) string {
	if name == "" || len(name) > MaxNameLen || !utf8.ValidString(name) {
		return ""
	}
	for _, c := range name {
		if c < ' ' || c == 0x7f {
			return ""
		}
	}
	if a, err := parseAddr(name); err == nil && a == addr {
		return ""
	}
	return name
}

// parseASN reads "AS64500"; "AS???", "" and anything else is 0.
func parseASN(s string) int {
	n, err := strconv.ParseUint(strings.TrimPrefix(s, "AS"), 10, 32)
	if err != nil || !strings.HasPrefix(s, "AS") {
		return 0
	}
	return int(n)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
