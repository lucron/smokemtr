package store

import (
	"bytes"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func addrs(ss ...string) []netip.Addr {
	var as []netip.Addr
	for _, s := range ss {
		as = append(as, netip.MustParseAddr(s))
	}
	return as
}

// goldenPath is paths.hops of goldenHops, written out by hand: the format
// must not drift silently.
var goldenPath = []byte{
	3, // hops
	// TTL 1: no flag, two addresses, 10.0.0.1 and 10.0.0.2 (the input has them swapped)
	0, 2, 4, 10, 0, 0, 1, 4, 10, 0, 0, 2,
	// TTL 2: no flag, 2001:db8::1
	0, 1, 16, 0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1,
	// TTL 3: never answered
	0, 0,
}

// goldenStats is traces.hopstats of goldenHops: five varints per hop.
var goldenStats = []byte{
	10, 9, 0xb0, 0x09, 0xdc, 0x0b, 0xe0, 0xa7, 0x12, // 10 sent, 9 received, 1200, 1500, 300000 µs
	10, 0, 0, 0, 0,
	3, 3, 1, 1, 1,
}

func goldenHops() []TraceHop {
	return []TraceHop{
		{Addrs: addrs("10.0.0.2", "::ffff:10.0.0.1"), Sent: 10, Recv: 9, Best: 1200, Avg: 1500, Worst: 300000},
		{Addrs: addrs("2001:db8::1"), Sent: 10},
		{Sent: 3, Recv: 3, Best: 1, Avg: 1, Worst: 1},
	}
}

func TestPathGolden(t *testing.T) {
	got, err := encodePath(goldenHops())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, goldenPath) {
		t.Errorf("encodePath = % x\nwant % x", got, goldenPath)
	}
	if h := pathHash(goldenPath); len(h) != 16 {
		t.Errorf("hash of %d bytes", len(h))
	}
	if got := encodeHopStats(goldenHops()); !bytes.Equal(got, goldenStats) {
		t.Errorf("encodeHopStats = % x\nwant % x", got, goldenStats)
	}
}

func TestPathRoundTrip(t *testing.T) {
	hops, err := decodePath(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeHopStats(goldenStats, hops); err != nil {
		t.Fatal(err)
	}
	want := goldenHops()
	want[0].Addrs = addrs("10.0.0.1", "10.0.0.2") // sorted, unmapped
	if len(hops) != 3 {
		t.Fatalf("%d hops", len(hops))
	}
	for i := range hops {
		if !slices.Equal(hops[i].Addrs, want[i].Addrs) {
			t.Errorf("hop %d addrs %v, want %v", i+1, hops[i].Addrs, want[i].Addrs)
		}
		h, w := hops[i], want[i]
		h.Addrs, w.Addrs = nil, nil
		if h.Sent != w.Sent || h.Recv != w.Recv || h.Best != w.Best || h.Avg != w.Avg || h.Worst != w.Worst {
			t.Errorf("hop %d = %+v, want %+v", i+1, h, w)
		}
	}

	// No hops at all is a valid path.
	b, err := encodePath(nil)
	if err != nil || !bytes.Equal(b, []byte{0}) {
		t.Errorf("empty path = % x, %v", b, err)
	}
	if h, err := decodePath(b); err != nil || len(h) != 0 {
		t.Errorf("decode empty = %v, %v", h, err)
	}
}

func TestEncodePathRejects(t *testing.T) {
	many := make([]netip.Addr, MaxAddrsPerHop+1)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{10, 0, 0, byte(i)})
	}
	for _, tc := range []struct {
		name string
		hops []TraceHop
		want string
	}{
		{"too many hops", make([]TraceHop, MaxHops+1), "hops"},
		{"too many addresses", []TraceHop{{Addrs: many}}, "addresses"},
		{"invalid address", []TraceHop{{Addrs: []netip.Addr{{}}}}, "invalid address"},
		{"duplicate address", []TraceHop{{Addrs: addrs("10.0.0.1", "::ffff:10.0.0.1")}}, "twice"},
	} {
		if _, err := encodePath(tc.hops); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	// The limits themselves are fine.
	if _, err := encodePath(make([]TraceHop, MaxHops)); err != nil {
		t.Error(err)
	}
	if _, err := encodePath([]TraceHop{{Addrs: many[:MaxAddrsPerHop]}}); err != nil {
		t.Error(err)
	}
}

// A path the built-in tracer stored with a flag ("!H") still decodes; the
// flag is dropped.
func TestDecodeLegacyFlag(t *testing.T) {
	hops, err := decodePath([]byte{1, 2, '!', 'H', 1, 4, 10, 0, 0, 1})
	if err != nil || len(hops) != 1 || !slices.Equal(hops[0].Addrs, addrs("10.0.0.1")) {
		t.Errorf("legacy path: %+v, %v", hops, err)
	}
}

// Every prefix of valid input, and garbage, must give an error, not a panic.
func TestDecodeBroken(t *testing.T) {
	for n := range goldenPath {
		if _, err := decodePath(goldenPath[:n]); err == nil {
			t.Errorf("path truncated to %d bytes decoded", n)
		}
	}
	for n := range goldenStats {
		if err := decodeHopStats(goldenStats[:n], goldenHops()); err == nil {
			t.Errorf("hop statistics truncated to %d bytes decoded", n)
		}
	}
	for name, b := range map[string][]byte{
		"trailing byte":     append(slices.Clone(goldenPath), 0),
		"too many hops":     {65},
		"long flag":         {1, 200, 'x'},
		"too many addrs":    {1, 0, 17},
		"odd address size":  {1, 0, 1, 5, 1, 2, 3, 4, 5},
		"zero address size": {1, 0, 1, 0},
	} {
		if _, err := decodePath(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if err := decodeHopStats(append(slices.Clone(goldenStats), 0), goldenHops()); err == nil {
		t.Error("hop statistics with a trailing byte decoded")
	}
	// Replies above probes, and varints that overflow.
	if err := decodeHopStats([]byte{1, 2, 0, 0, 0}, make([]TraceHop, 1)); err == nil {
		t.Error("more replies than probes decoded")
	}
	over := bytes.Repeat([]byte{0xff}, 11)
	if err := decodeHopStats(over, make([]TraceHop, 1)); err == nil {
		t.Error("overflowing varint decoded")
	}
	if err := decodeHopStats([]byte{1, 1, 0xff, 0xff, 0xff, 0xff, 0x7f, 0, 0}, make([]TraceHop, 1)); err == nil {
		t.Error("best above 32 bits decoded")
	}
	// Garbage of all lengths.
	for i := range 2000 {
		b := make([]byte, i%40)
		for k := range b {
			b[k] = byte(i*31 + k*17 + k*k)
		}
		decodePath(b)
		decodeHopStats(b, make([]TraceHop, i%5))
	}
}
