package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

// NumPhases is the number of phases of an HTTP request, in order: connect,
// TLS, wait for the first byte, body.
const NumPhases = 4

// HTTPRun is what a run of HTTP requests has beyond a ping run.
type HTTPRun struct {
	Status int    // of the last answer; 0 if none
	TLS    uint16 // crypto/tls version constant; 0 if none
	// Phases are the times of each phase in µs, one per successful request,
	// each phase sorted on its own; as long as Ping.Samples.
	Phases [NumPhases][]uint32
}

// Medians returns the median of each phase (the sample at index n/2, like
// Ping.Median), and false if there are no samples.
func (h HTTPRun) Medians() ([NumPhases]uint32, bool) {
	var m [NumPhases]uint32
	for i, v := range h.Phases {
		if len(v) == 0 {
			return [NumPhases]uint32{}, false
		}
		m[i] = v[len(v)/2]
	}
	return m, true
}

// validate checks a run with n successful requests.
func (h HTTPRun) validate(n int) error {
	if h.Status < 0 || h.Status > math.MaxUint16 {
		return fmt.Errorf("status %d out of range", h.Status)
	}
	for i, v := range h.Phases {
		if len(v) != n {
			return fmt.Errorf("phase %d: %d times for %d samples", i, len(v), n)
		}
		if !slices.IsSorted(v) {
			return fmt.Errorf("phase %d: not sorted", i)
		}
	}
	return nil
}

// encodeHTTP returns pings.http: status and TLS version as little-endian
// uint16, then the phase times as uint32, phase by phase.
func encodeHTTP(h HTTPRun) []byte {
	b := binary.LittleEndian.AppendUint16(nil, uint16(h.Status))
	b = binary.LittleEndian.AppendUint16(b, h.TLS)
	for _, v := range h.Phases {
		b = append(b, encodeSamples(v)...)
	}
	return b
}

// decodeHTTP is the inverse of encodeHTTP for a run with n samples.
func decodeHTTP(b []byte, n int) (*HTTPRun, error) {
	if len(b) != 4+4*NumPhases*n {
		return nil, fmt.Errorf("http blob of %d bytes for %d samples", len(b), n)
	}
	h := &HTTPRun{Status: int(binary.LittleEndian.Uint16(b)), TLS: binary.LittleEndian.Uint16(b[2:])}
	b = b[4:]
	for i := range h.Phases {
		v, err := decodeSamples(b[:4*n])
		if err != nil {
			return nil, err
		}
		if !slices.IsSorted(v) {
			return nil, errors.New("http blob: phase not sorted")
		}
		h.Phases[i], b = v, b[4*n:]
	}
	return h, nil
}
