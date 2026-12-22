package demo

import (
	"fmt"
	"math"
	"net/netip"
	"path"
	"strings"
	"time"

	"github.com/lucron/smokemtr/internal/store"
)

// probes is the number of probes per hop, as the MTR probe's cycles.
const probes = 10

// routeHop is a hop of a generated route. Addresses are documentation
// addresses (RFC 5737), names and AS numbers are made up.
type routeHop struct {
	name string
	addr netip.Addr
	asn  int  // 0 if none
	slow bool // a congested router: higher latency and spread
	rl   bool // rate-limits ICMP time-exceeded: partial loss
	star bool // never answers
}

func hopAt(name, addr string, asn int) routeHop {
	return routeHop{name: name, addr: netip.MustParseAddr(addr), asn: asn}
}

// route is the hops of the target's route p, as the mock's hopsFor. The same
// route always has the same addresses, so the store deduplicates its path.
// Destination and edge addresses are the target's own (index), unlike the
// mock's hashed ones.
func (g generator) route(p int) []routeHop {
	hops := []routeHop{hopAt("gateway.lan", "192.168.0.1", 0)}

	literal, err := netip.ParseAddr(g.host)
	isIP := err == nil && literal.Is4()
	destAddr, destAS := literal, 64510+int(g.h%30)
	if !isIP {
		destAddr = netip.AddrFrom4([4]byte{192, 0, 2, byte(100 + g.index)})
	}
	if g.parent == "ISP" || strings.HasPrefix(g.host, "198.51.100.") {
		destAS = 64500
	}
	dest := routeHop{name: g.host, addr: destAddr, asn: destAS}

	if g.short {
		if p == 2 {
			hops = append(hops, hopAt("bras2.isp.example", "198.51.100.2", 64500))
		} else {
			hops = append(hops, hopAt("bras1.isp.example", "198.51.100.1", 64500))
		}
		if p == 1 {
			slow := hopAt("cr1.rz2.isp.example", "198.51.100.94", 64500)
			slow.slow = true
			hops = append(hops, slow)
		}
		return append(hops, dest)
	}

	hops = append(hops, hopAt("bras1.isp.example", "198.51.100.1", 64500))
	if p == 1 {
		slow := hopAt("cr1.rz2.isp.example", "198.51.100.94", 64500)
		slow.slow = true
		hops = append(hops, slow, hopAt("ams1.transit-b.example", "203.0.113.130", 64502))
		if g.base > 60 {
			hops = append(hops, hopAt("lon2.transit-b.example", "203.0.113.138", 64502),
				hopAt("iad1.transit-b.example", "203.0.113.150", 64502))
		}
	} else {
		ffm := hopAt("ffm1.transit-a.example", "203.0.113.9", 64501)
		if p == 2 {
			ffm = hopAt("ffm2.transit-a.example", "203.0.113.10", 64501)
		}
		ffm.rl = true
		hops = append(hops, hopAt("cr1.rz1.isp.example", "198.51.100.81", 64500), ffm, routeHop{star: true})
		if g.base > 60 {
			hops = append(hops, hopAt("lon1.transit-a.example", "203.0.113.33", 64501),
				hopAt("nyc1.transit-a.example", "203.0.113.41", 64501))
		}
	}
	if g.base > 150 {
		hops = append(hops, hopAt("far1.transit-x.example", "203.0.113.77", 64503))
	}
	edge := "dest.example"
	if !isIP {
		edge = strings.TrimPrefix(g.host, "www.")
	}
	hops = append(hops, hopAt("edge1."+edge, fmt.Sprintf("203.0.113.%d", 160+g.index), destAS), dest)
	return hops
}

// traceAt generates the trace of step ts, taking the destination's loss and
// latency from the ping run of the same step, as the mock's hopStats.
func (g generator) traceAt(ts int64, ping store.Ping) store.Trace {
	r := rng(g.h ^ (uint32(ts/300)+1+77)*2654435761)
	hops := g.route(g.path(ts))
	n := len(hops)
	destMed, hasMed := ping.Median()
	dead := !hasMed
	destMS := float64(destMed) / 1000
	destLoss := float64(ping.Loss) / float64(g.pings)

	out := store.Trace{TS: time.Unix(ts, 0), Hops: make([]store.TraceHop, n)}
	for k, h := range hops {
		last := k == n-1
		th := store.TraceHop{Sent: probes}
		// Beyond the third hop of a dead target nothing answers, as mtr
		// shows it: no address.
		if h.star || dead && k > 2 {
			out.Hops[k] = th
			continue
		}
		th.Addrs, th.Name, th.ASN = []netip.Addr{h.addr}, h.name, h.asn

		var lat float64
		switch {
		case k == 0:
			lat = 0.35 + r.next()*0.3
		case last:
			lat = destMS
		default:
			ref := destMS
			if dead {
				ref = g.base
			}
			lat = 0.4 + (ref-0.4)*math.Pow(float64(k)/float64(n-1), 1.25)*(0.92+r.next()*0.12)
		}
		if h.slow {
			lat += 3 + r.next()*7
		}
		var lossP float64
		switch {
		case last:
			lossP = destLoss * 100
		case h.rl:
			lossP = float64(20 + int(r.next()*5)*10)
		}
		got := int(math.Round(probes * (1 - lossP/100)))

		var sum, best, worst float64
		best = math.Inf(1)
		for range got {
			v := lat * (0.97 + r.next()*0.06)
			spread := 0.15 + lat*0.02
			if h.slow {
				spread = 3
			}
			v -= math.Log(1-r.next()*0.99) * spread
			sum += v
			best, worst = min(best, v), max(worst, v)
		}
		th.Recv = got
		if got > 0 {
			th.Best, th.Avg, th.Worst = us(best), us(sum/float64(got)), us(worst)
		}
		out.Hops[k] = th
		if last {
			out.Reached = got > 0
		}
	}
	return out
}

// us converts ms to whole µs.
func us(ms float64) uint32 { return uint32(math.Round(ms * 1000)) }

// groupOf returns the id of the group a target path is in.
func groupOf(p string) string { return path.Base(path.Dir(p)) }
