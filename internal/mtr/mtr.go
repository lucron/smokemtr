// Package mtr runs the real mtr for the scheduled traces and reads its JSON
// report. Hop names and AS numbers are mtr's own (-b, -z); there are no
// lookups here.
package mtr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits of Options.
const (
	MaxCycles  = 100
	MaxMaxHops = 64
)

// Gracetime is how long mtr waits for late replies after the last probe
// (--gracetime).
const Gracetime = 2 * time.Second

// margin covers mtr's start and its DNS lookups (-b, -z), which it finishes
// before it prints: runs of 10 cycles took 12 to 14.4 s in production.
const margin = 8 * time.Second

// maxOutput caps what is read from mtr's stdout; a 64-hop report is about
// 15 KB.
const maxOutput = 1 << 20

// Binary is the mtr executable, looked up in PATH unless it has a slash.
var Binary = "mtr"

// Options configure an ICMP trace. Zero values take the defaults.
type Options struct {
	Cycles  int  // probes per hop (mtr -c); default 10
	MaxHops int  // highest TTL probed (mtr -m); default 30
	IPv6    bool // -6 instead of -4
}

// Resolved returns the options with the defaults filled in, or an error if
// they are out of range.
func (o Options) Resolved() (Options, error) {
	if o.Cycles == 0 {
		o.Cycles = 10
	}
	if o.MaxHops == 0 {
		o.MaxHops = 30
	}
	switch {
	case o.Cycles < 1 || o.Cycles > MaxCycles:
		return o, fmt.Errorf("cycles %d: want 1 to %d", o.Cycles, MaxCycles)
	case o.MaxHops < 1 || o.MaxHops > MaxMaxHops:
		return o, fmt.Errorf("max hops %d: want 1 to %d", o.MaxHops, MaxMaxHops)
	}
	return o, nil
}

// Duration is the longest a run of resolved options takes: one probe round
// per second for the cycles, the grace time, and a margin for mtr's start
// and its lookups. The scheduler reserves this much of the step and uses it
// as the hard limit.
func (o Options) Duration() time.Duration {
	return time.Duration(o.Cycles)*time.Second + Gracetime + margin
}

// Args returns the command line of mtr (without the binary) for a trace to
// addr, which must be an address literal, so that mtr does not resolve it
// again. The options must be resolved.
func Args(addr string, o Options) []string {
	a := []string{"-j", "-z", "-b",
		"-c", strconv.Itoa(o.Cycles),
		"-m", strconv.Itoa(o.MaxHops),
		"--gracetime", strconv.Itoa(int(Gracetime / time.Second))}
	if o.IPv6 {
		a = append(a, "-6")
	} else {
		a = append(a, "-4")
	}
	return append(a, addr)
}

// Runner executes a command and returns its stdout and stderr. Tests inject
// their own, so they never run mtr.
type Runner func(ctx context.Context, name string, args []string) (stdout, stderr []byte, err error)

// Run traces the route to addr (an address literal of the family in o) with
// the mtr binary and parses its report. The caller sets the timeout on ctx
// (see Duration). Errors are bad options, mtr failing (with the first line of
// its stderr), cancellation (ctx.Err()), and a report that does not parse.
func Run(ctx context.Context, addr string, o Options) (Result, error) {
	return RunWith(ctx, Exec, addr, o)
}

// RunWith is Run with the given Runner.
func RunWith(ctx context.Context, run Runner, addr string, o Options) (Result, error) {
	o, err := o.Resolved()
	if err != nil {
		return Result{}, err
	}
	target, err := parseAddr(addr)
	if err != nil {
		return Result{}, fmt.Errorf("mtr target: %w", err)
	}
	if target.Is6() != o.IPv6 {
		return Result{}, fmt.Errorf("mtr target %s: not of the wanted address family", addr)
	}
	out, errOut, err := run(ctx, Binary, Args(addr, o))
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if line := firstLine(errOut); line != "" {
			err = fmt.Errorf("%w: %s", err, line)
		}
		return Result{}, fmt.Errorf("mtr: %w", err)
	}
	r, err := Parse(out, target)
	if err != nil {
		return Result{}, fmt.Errorf("mtr: %w", err)
	}
	return r, nil
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(truncate(s, 200))
}

// Exec is the Runner that executes the command. Stdout is capped at 1 MB (an
// error, and the process is killed) and stderr at 4 KB.
func Exec(ctx context.Context, name string, args []string) (stdout, stderr []byte, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out := &capWriter{max: maxOutput, cancel: cancel}
	errOut := &capWriter{max: 4096, discard: true}
	cmd.Stdout, cmd.Stderr = out, errOut
	cmd.WaitDelay = 2 * time.Second // do not hang on pipes a child keeps open
	err = cmd.Run()
	if out.over {
		err = fmt.Errorf("output over %d bytes", maxOutput)
	}
	return out.bytes(), errOut.bytes(), err
}

// capWriter keeps what is written up to max bytes. Over the limit it drops
// the rest (discard) or fails and cancels the command.
type capWriter struct {
	mu      sync.Mutex
	max     int
	buf     bytes.Buffer
	discard bool
	over    bool
	cancel  context.CancelFunc
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := w.max - w.buf.Len(); len(p) > room {
		if w.discard {
			w.buf.Write(p[:room])
			return len(p), nil
		}
		w.over = true
		w.cancel()
		return 0, errors.New("output too long")
	}
	return w.buf.Write(p)
}

func (w *capWriter) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Bytes()
}
