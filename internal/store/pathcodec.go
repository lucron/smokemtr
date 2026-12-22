package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
)

// Limits of a trace, as the design's Storage section fixes them.
const (
	MaxHops        = 64
	MaxAddrsPerHop = 16
)

// encodePath returns paths.hops: the canonical encoding of the hop
// addresses and flags of a trace. Addresses are sorted bytewise within a hop
// and IPv4 is always 4 bytes, so equal paths encode equal whatever order the
// tracer found the addresses in. Only Addrs are looked at; the flag string of
// the format is always empty (mtr reports no unreachable flags).
func encodePath(hops []TraceHop) ([]byte, error) {
	if len(hops) > MaxHops {
		return nil, fmt.Errorf("%d hops, want at most %d", len(hops), MaxHops)
	}
	b := []byte{byte(len(hops))}
	for i, h := range hops {
		if len(h.Addrs) > MaxAddrsPerHop {
			return nil, fmt.Errorf("hop %d: %d addresses, want at most %d", i+1, len(h.Addrs), MaxAddrsPerHop)
		}
		raw := make([][]byte, len(h.Addrs))
		for k, a := range h.Addrs {
			if !a.IsValid() {
				return nil, fmt.Errorf("hop %d: invalid address", i+1)
			}
			raw[k] = a.Unmap().AsSlice()
		}
		slices.SortFunc(raw, bytes.Compare)
		for k := 1; k < len(raw); k++ {
			if bytes.Equal(raw[k-1], raw[k]) {
				return nil, fmt.Errorf("hop %d: address listed twice", i+1)
			}
		}
		b = append(b, 0) // flag string, always empty
		b = append(b, byte(len(raw)))
		for _, a := range raw {
			b = append(b, byte(len(a)))
			b = append(b, a...)
		}
	}
	return b, nil
}

// pathHash is paths.hash: the first 16 bytes of SHA-256 over paths.hops.
func pathHash(hops []byte) []byte {
	h := sha256.Sum256(hops)
	return h[:16]
}

var errTruncated = errors.New("truncated")

// decodePath is the inverse of encodePath. The hops have addresses and flags
// only. It returns an error, never panics, on input that encodePath cannot
// have produced.
func decodePath(b []byte) ([]TraceHop, error) {
	if len(b) == 0 {
		return nil, fmt.Errorf("path: %w", errTruncated)
	}
	n := int(b[0])
	if n > MaxHops {
		return nil, fmt.Errorf("path: %d hops, want at most %d", n, MaxHops)
	}
	b = b[1:]
	// take returns the next k bytes.
	take := func(k int) ([]byte, error) {
		if len(b) < k {
			return nil, fmt.Errorf("path: %w", errTruncated)
		}
		x := b[:k]
		b = b[k:]
		return x, nil
	}
	hops := make([]TraceHop, n)
	for i := range hops {
		l, err := take(1)
		if err != nil {
			return nil, err
		}
		// The flag string: empty since the traces come from mtr; the
		// removed built-in tracer could have stored one before.
		if _, err := take(int(l[0])); err != nil {
			return nil, err
		}
		c, err := take(1)
		if err != nil {
			return nil, err
		}
		if int(c[0]) > MaxAddrsPerHop {
			return nil, fmt.Errorf("path: hop %d: %d addresses, want at most %d", i+1, c[0], MaxAddrsPerHop)
		}
		for range c[0] {
			l, err := take(1)
			if err != nil {
				return nil, err
			}
			if l[0] != 4 && l[0] != 16 {
				return nil, fmt.Errorf("path: hop %d: address of %d bytes", i+1, l[0])
			}
			raw, err := take(int(l[0]))
			if err != nil {
				return nil, err
			}
			a, _ := netip.AddrFromSlice(raw)
			hops[i].Addrs = append(hops[i].Addrs, a)
		}
	}
	if len(b) != 0 {
		return nil, fmt.Errorf("path: %d bytes after the last hop", len(b))
	}
	return hops, nil
}

// encodeHopStats returns traces.hopstats: per hop, five unsigned varints:
// probes sent, replies, best, avg and worst RTT in µs.
func encodeHopStats(hops []TraceHop) []byte {
	b := make([]byte, 0, 8*len(hops))
	for _, h := range hops {
		for _, v := range []uint64{uint64(h.Sent), uint64(h.Recv), uint64(h.Best), uint64(h.Avg), uint64(h.Worst)} {
			b = binary.AppendUvarint(b, v)
		}
	}
	return b
}

// decodeHopStats fills the statistics of hops, which must be the hops of the
// trace's path, from b. It returns an error, never panics, on input that
// does not have exactly their length.
func decodeHopStats(b []byte, hops []TraceHop) error {
	for i := range hops {
		var v [5]uint64
		for k := range v {
			x, n := binary.Uvarint(b)
			if n <= 0 {
				return fmt.Errorf("hop statistics of hop %d: truncated or overflowing", i+1)
			}
			v[k], b = x, b[n:]
		}
		if v[0] > math.MaxInt32 || v[1] > v[0] || v[2] > math.MaxUint32 || v[3] > math.MaxUint32 || v[4] > math.MaxUint32 {
			return fmt.Errorf("hop statistics of hop %d: implausible values %v", i+1, v)
		}
		h := &hops[i]
		h.Sent, h.Recv = int(v[0]), int(v[1])
		h.Best, h.Avg, h.Worst = uint32(v[2]), uint32(v[3]), uint32(v[4])
	}
	if len(b) != 0 {
		return fmt.Errorf("hop statistics: %d bytes after the last hop", len(b))
	}
	return nil
}
