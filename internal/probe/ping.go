// Package probe measures targets: ICMP echo (ping) and HTTP(S) requests; DNS
// and TCP probes come later.
package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"slices"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// PingOptions configure a ping run. Zero values take the defaults, which
// match fping under SmokePing.
type PingOptions struct {
	Count    int           // echo requests; default 20
	Interval time.Duration // between requests; default 1 s
	Timeout  time.Duration // a reply later than this after its request is lost; default 1 s
	IPv6     bool          // resolve and ping over IPv6 (FPing6) instead of IPv4
}

// ErrResolve marks errors of resolving the host: the target is unreachable,
// as opposed to a fault of this program (options, socket).
var ErrResolve = errors.New("cannot resolve host")

// Limits of PingOptions.
const (
	MaxCount    = 1000
	MinInterval = 10 * time.Millisecond
)

// Resolved returns the options with the defaults filled in, or an error if
// they are out of range.
func (o PingOptions) Resolved() (PingOptions, error) {
	if o.Count == 0 {
		o.Count = 20
	}
	if o.Interval == 0 {
		o.Interval = time.Second
	}
	if o.Timeout == 0 {
		o.Timeout = time.Second
	}
	switch {
	case o.Count < 1 || o.Count > MaxCount:
		return o, fmt.Errorf("count %d: want 1 to %d", o.Count, MaxCount)
	case o.Interval < MinInterval:
		return o, fmt.Errorf("interval %v: want at least %v", o.Interval, MinInterval)
	case o.Timeout <= 0:
		return o, fmt.Errorf("timeout %v: want more than 0", o.Timeout)
	}
	return o, nil
}

// Duration is the longest a run of resolved options takes once the host is
// resolved: the last request is sent after (Count-1) intervals and waits
// Timeout for its reply.
func (o PingOptions) Duration() time.Duration {
	return time.Duration(o.Count-1)*o.Interval + o.Timeout
}

// PingResult is the outcome of a ping run.
type PingResult struct {
	Host    string
	Addr    net.IP
	Sent    int
	RTTs    []time.Duration // of the replies received in time, sorted
	SendErr error           // the first failed send, if any; such requests count as lost
}

// Loss is the number of requests without a reply in time.
func (r PingResult) Loss() int { return r.Sent - len(r.RTTs) }

// Samples returns the RTTs in µs, rounded, as the store keeps them.
func (r PingResult) Samples() []uint32 {
	s := make([]uint32, len(r.RTTs))
	for i, d := range r.RTTs {
		s[i] = uint32(min(math.Round(float64(d)/float64(time.Microsecond)), math.MaxUint32))
	}
	return s
}

// Ping resolves host and sends it Count ICMP echo requests from an
// unprivileged datagram socket (net.ipv4.ping_group_range must include the
// process's group; no NET_RAW). The kernel gives each socket its own echo
// id and delivers only its replies, so concurrent runs do not mix.
//
// Errors are returned for bad options, resolution (wrapping ErrResolve) and
// the socket; failed sends count as lost (SendErr).
func Ping(ctx context.Context, host string, o PingOptions) (PingResult, error) {
	o, err := o.Resolved()
	if err != nil {
		return PingResult{}, err
	}
	ip, err := Resolve(ctx, host, o.IPv6)
	if err != nil {
		return PingResult{}, fmt.Errorf("%w: %w", ErrResolve, err)
	}
	network := "udp4"
	if o.IPv6 {
		network = "udp6"
	}
	c, err := listen(network)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			err = fmt.Errorf("%w (is the group in net.ipv4.ping_group_range?)", err)
		}
		return PingResult{}, fmt.Errorf("icmp socket: %w", err)
	}
	defer c.Close()
	r, err := ping(ctx, c, ip, o)
	r.Host = host
	return r, err
}

// Resolve returns the first address of host in the wanted family; an address
// literal of that family is returned as it is. Callers wrap its errors in
// ErrResolve. The scheduler resolves once per step and hands the literal to
// the ping and the trace.
func Resolve(ctx context.Context, host string, v6 bool) (net.IP, error) {
	family := "ip4"
	if v6 {
		family = "ip6"
	}
	if ip := net.ParseIP(host); ip != nil {
		if (ip.To4() != nil) == v6 {
			return nil, fmt.Errorf("%s is not an %s address", host, family)
		}
		return ip, nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, family, host)
	if err != nil {
		return nil, err
	}
	return ips[0], nil
}

// conn is the part of icmp.PacketConn that ping uses, so tests can fake it.
type conn interface {
	WriteTo(b []byte, dst net.Addr) (int, error)
	ReadFrom(b []byte) (int, net.Addr, error)
	SetReadDeadline(t time.Time) error
	Close() error
}

var listen = func(network string) (conn, error) {
	addr := "0.0.0.0"
	if network == "udp6" {
		addr = "::"
	}
	return icmp.ListenPacket(network, addr)
}

type reply struct {
	seq int
	at  time.Time
}

func ping(ctx context.Context, c conn, ip net.IP, o PingOptions) (PingResult, error) {
	r := PingResult{Addr: ip}
	proto, reqType, replyType := 1, icmp.Type(ipv4.ICMPTypeEcho), icmp.Type(ipv4.ICMPTypeEchoReply)
	if ip.To4() == nil {
		proto, reqType, replyType = 58, ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	// The payload carries a random token, so that replies are checked
	// beyond the sequence number. The id is set by the kernel.
	token := make([]byte, 8)
	rand.Read(token)

	replies := make(chan reply, 2*o.Count)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(replies)
		buf := make([]byte, 1500)
		for {
			n, _, err := c.ReadFrom(buf)
			at := time.Now()
			if err != nil {
				return // deadline after the last request, or closed
			}
			m, err := icmp.ParseMessage(proto, buf[:n])
			if err != nil || m.Type != replyType {
				continue
			}
			e, ok := m.Body.(*icmp.Echo)
			if !ok || !bytes.Equal(e.Data, token) {
				continue
			}
			select {
			case replies <- reply{e.Seq, at}:
			case <-done:
				return
			}
		}
	}()

	sent := make([]time.Time, o.Count)
	got := make([]bool, o.Count)
	record := func(rp reply) {
		i := rp.seq
		if i < 0 || i >= r.Sent || got[i] || sent[i].IsZero() {
			return // unknown, duplicate or failed request
		}
		if d := rp.at.Sub(sent[i]); d <= o.Timeout {
			got[i] = true
			r.RTTs = append(r.RTTs, d)
		}
	}
	finish := func(err error) (PingResult, error) {
		slices.Sort(r.RTTs)
		return r, err
	}

	dst := &net.UDPAddr{IP: ip}
	next := time.Now()
	for i := range o.Count {
		for wait := time.Until(next); wait > 0; wait = time.Until(next) {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return finish(ctx.Err())
			case rp := <-replies:
				record(rp)
			case <-t.C:
			}
			t.Stop()
		}
		b, err := (&icmp.Message{Type: reqType, Body: &icmp.Echo{Seq: i, Data: token}}).Marshal(nil)
		if err != nil {
			return finish(err)
		}
		at := time.Now()
		r.Sent++
		if _, err := c.WriteTo(b, dst); err != nil {
			if r.SendErr == nil {
				r.SendErr = err
			}
		} else {
			sent[i] = at
		}
		next = at.Add(o.Interval)
	}

	// Wait for the last replies; the reader stops at the deadline.
	c.SetReadDeadline(time.Now().Add(o.Timeout))
	for {
		select {
		case <-ctx.Done():
			return finish(ctx.Err())
		case rp, ok := <-replies:
			if !ok {
				return finish(nil)
			}
			record(rp)
		}
	}
}
