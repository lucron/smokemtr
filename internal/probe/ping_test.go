package probe

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// fakeConn answers echo requests like a datagram ICMP socket: the kernel's
// id replaces ours, the reply comes after delay(seq), or not at all if delay
// returns a negative value. extra(seq) may add more packets.
type fakeConn struct {
	v6      bool
	delay   func(seq int) time.Duration
	extra   func(seq int, req *icmp.Echo) [][]byte
	sendErr func(seq int) error

	inbox    chan []byte
	mu       sync.Mutex
	deadline time.Time
	wake     chan struct{}
	closed   chan struct{}
	once     sync.Once
}

func newFake(v6 bool, delay func(int) time.Duration) *fakeConn {
	return &fakeConn{v6: v6, delay: delay, inbox: make(chan []byte, 64), wake: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (f *fakeConn) proto() (int, icmp.Type) {
	if f.v6 {
		return 58, ipv6.ICMPTypeEchoReply
	}
	return 1, ipv4.ICMPTypeEchoReply
}

func (f *fakeConn) WriteTo(b []byte, dst net.Addr) (int, error) {
	proto, replyType := f.proto()
	m, err := icmp.ParseMessage(proto, b)
	if err != nil {
		return 0, err
	}
	req := m.Body.(*icmp.Echo)
	if f.sendErr != nil {
		if err := f.sendErr(req.Seq); err != nil {
			return 0, err
		}
	}
	out, _ := (&icmp.Message{Type: replyType, Body: &icmp.Echo{ID: 4242, Seq: req.Seq, Data: req.Data}}).Marshal(nil)
	if d := f.delay(req.Seq); d >= 0 {
		time.AfterFunc(d, func() { f.deliver(out) })
	}
	if f.extra != nil {
		for _, x := range f.extra(req.Seq, req) {
			f.deliver(x)
		}
	}
	return len(b), nil
}

func (f *fakeConn) deliver(b []byte) {
	select {
	case f.inbox <- b:
	case <-f.closed:
	}
}

func (f *fakeConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		f.mu.Lock()
		dl := f.deadline
		f.mu.Unlock()
		var timeout <-chan time.Time
		if !dl.IsZero() {
			t := time.NewTimer(time.Until(dl))
			defer t.Stop()
			timeout = t.C
		}
		select {
		case p := <-f.inbox:
			return copy(b, p), &net.UDPAddr{}, nil
		case <-timeout:
			return 0, nil, os.ErrDeadlineExceeded
		case <-f.wake: // deadline changed
		case <-f.closed:
			return 0, nil, net.ErrClosed
		}
	}
}

func (f *fakeConn) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	f.deadline = t
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeConn) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

var (
	v4 = net.ParseIP("192.0.2.1")
	v6 = net.ParseIP("2001:db8::1")
)

// fast keeps the tests short: 10 requests 10 ms apart, 50 ms timeout.
var fast = PingOptions{Count: 10, Interval: 10 * time.Millisecond, Timeout: 50 * time.Millisecond}

func run(t *testing.T, f *fakeConn, ip net.IP, o PingOptions) PingResult {
	t.Helper()
	o, err := o.Resolved()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := ping(context.Background(), f, ip, o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPingAllReplies(t *testing.T) {
	for _, ip := range []net.IP{v4, v6} {
		f := newFake(ip.To4() == nil, func(seq int) time.Duration { return time.Duration(9-seq) * time.Millisecond })
		r := run(t, f, ip, fast)
		if r.Sent != 10 || len(r.RTTs) != 10 || r.Loss() != 0 || r.SendErr != nil || !r.Addr.Equal(ip) {
			t.Fatalf("%v: sent %d, %d replies, err %v", ip, r.Sent, len(r.RTTs), r.SendErr)
		}
		if !slices.IsSorted(r.RTTs) {
			t.Errorf("%v: RTTs not sorted: %v", ip, r.RTTs)
		}
		// The replies of seq 0 and 9 came after about 9 ms and 0 ms.
		if r.RTTs[0] > 5*time.Millisecond || r.RTTs[9] < 9*time.Millisecond || r.RTTs[9] > 40*time.Millisecond {
			t.Errorf("%v: RTTs %v", ip, r.RTTs)
		}
	}
}

func TestPingLossLateAndDuplicate(t *testing.T) {
	f := newFake(false, func(seq int) time.Duration {
		switch seq {
		case 1, 3:
			return -1 // dropped
		case 5:
			return 200 * time.Millisecond // after the timeout
		}
		return time.Millisecond
	})
	_, replyType := f.proto()
	f.extra = func(seq int, req *icmp.Echo) [][]byte {
		var out [][]byte
		if seq == 2 { // a duplicate of seq 2
			b, _ := (&icmp.Message{Type: replyType, Body: &icmp.Echo{ID: 1, Seq: 2, Data: req.Data}}).Marshal(nil)
			out = append(out, b)
		}
		if seq == 4 { // another program's reply for seq 3, and a request
			b, _ := (&icmp.Message{Type: replyType, Body: &icmp.Echo{ID: 1, Seq: 3, Data: []byte("someone else")}}).Marshal(nil)
			q, _ := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 1, Seq: 3, Data: req.Data}}).Marshal(nil)
			out = append(out, b, q, []byte{1, 2})
		}
		if seq == 6 { // a reply for a request not sent yet
			b, _ := (&icmp.Message{Type: replyType, Body: &icmp.Echo{ID: 1, Seq: 8, Data: req.Data}}).Marshal(nil)
			out = append(out, b)
		}
		return out
	}
	r := run(t, f, v4, fast)
	if r.Sent != 10 || r.Loss() != 3 {
		t.Errorf("sent %d, loss %d (RTTs %v), want 10 and 3 (seq 1, 3, 5)", r.Sent, r.Loss(), r.RTTs)
	}
}

func TestPingSendError(t *testing.T) {
	f := newFake(false, func(int) time.Duration { return time.Millisecond })
	boom := errors.New("network is unreachable")
	f.sendErr = func(seq int) error {
		if seq%2 == 0 {
			return boom
		}
		return nil
	}
	r := run(t, f, v4, fast)
	if r.Sent != 10 || r.Loss() != 5 || !errors.Is(r.SendErr, boom) {
		t.Errorf("sent %d, loss %d, err %v", r.Sent, r.Loss(), r.SendErr)
	}
}

func TestPingCancel(t *testing.T) {
	f := newFake(false, func(int) time.Duration { return time.Millisecond })
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	o, _ := PingOptions{Count: 100, Interval: 10 * time.Millisecond, Timeout: time.Second}.Resolved()
	start := time.Now()
	r, err := ping(ctx, f, v4, o)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 500*time.Millisecond {
		t.Errorf("err %v after %v", err, time.Since(start))
	}
	if r.Sent == 0 || r.Sent >= 100 {
		t.Errorf("sent %d before the cancel", r.Sent)
	}
}

func TestPingOptions(t *testing.T) {
	o, err := PingOptions{}.Resolved()
	if err != nil || o.Count != 20 || o.Interval != time.Second || o.Timeout != time.Second {
		t.Errorf("defaults %+v, %v", o, err)
	}
	for _, bad := range []PingOptions{
		{Count: -1}, {Count: MaxCount + 1}, {Interval: time.Millisecond}, {Timeout: -1},
	} {
		if _, err := bad.Resolved(); err == nil {
			t.Errorf("%+v: want error", bad)
		}
	}
}

func TestResolveLiterals(t *testing.T) {
	ctx := context.Background()
	if ip, err := Resolve(ctx, "192.0.2.1", false); err != nil || !ip.Equal(v4) {
		t.Errorf("v4 literal: %v, %v", ip, err)
	}
	if ip, err := Resolve(ctx, "2001:db8::1", true); err != nil || !ip.Equal(v6) {
		t.Errorf("v6 literal: %v, %v", ip, err)
	}
	if _, err := Resolve(ctx, "192.0.2.1", true); err == nil {
		t.Error("v4 literal with IPv6: want error")
	}
	if _, err := Resolve(ctx, "2001:db8::1", false); err == nil {
		t.Error("v6 literal with IPv4: want error")
	}
}

func TestSamples(t *testing.T) {
	r := PingResult{Sent: 4, RTTs: []time.Duration{1499 * time.Nanosecond, 1500 * time.Nanosecond, 9812345 * time.Nanosecond}}
	if got, want := r.Samples(), []uint32{1, 2, 9812}; !slices.Equal(got, want) {
		t.Errorf("Samples = %v, want %v", got, want)
	}
	if r.Loss() != 1 {
		t.Errorf("Loss = %d", r.Loss())
	}
}
