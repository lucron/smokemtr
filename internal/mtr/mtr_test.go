package mtr

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestArgs(t *testing.T) {
	for _, tc := range []struct {
		addr string
		o    Options
		want string
	}{
		{"192.0.2.1", Options{Cycles: 10, MaxHops: 30}, "-j -z -b -c 10 -m 30 --gracetime 2 -4 192.0.2.1"},
		{"2001:db8::1", Options{Cycles: 3, MaxHops: 12, IPv6: true}, "-j -z -b -c 3 -m 12 --gracetime 2 -6 2001:db8::1"},
	} {
		if got := strings.Join(Args(tc.addr, tc.o), " "); got != tc.want {
			t.Errorf("Args(%s, %+v) = %q, want %q", tc.addr, tc.o, got, tc.want)
		}
	}
}

func TestResolved(t *testing.T) {
	o, err := Options{}.Resolved()
	if want := (Options{Cycles: 10, MaxHops: 30}); err != nil || o != want {
		t.Errorf("defaults = %+v, %v; want %+v", o, err, want)
	}
	for _, bad := range []Options{{Cycles: -1}, {Cycles: 101}, {MaxHops: 65}} {
		if _, err := bad.Resolved(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if d := o.Duration(); d != 20*time.Second {
		t.Errorf("Duration of 10 cycles = %v, want 20s", d)
	}
}

func TestParseFiles(t *testing.T) {
	type wantFile struct {
		file          string
		target        string
		hops          int
		reached       bool
		last          Hop
		silent        []int
		names, noName []int // TTLs
	}
	for _, w := range []wantFile{
		{file: "mtr-heise.de.json", target: "2a02:2e0:3fe:1001:302::", hops: 8, reached: true,
			last:   Hop{TTL: 8, Addr: netip.MustParseAddr("2a02:2e0:3fe:1001:302::"), Name: "redirector.heise.de", ASN: 12306, Sent: 3, Recv: 3},
			silent: []int{2}, noName: []int{6, 7}},
		{file: "mtr-heise6.json", target: "2a02:2e0:3fe:1001:302::", hops: 8, reached: true,
			last:   Hop{TTL: 8, Addr: netip.MustParseAddr("2a02:2e0:3fe:1001:302::"), Name: "redirector.heise.de", ASN: 12306, Sent: 3, Recv: 3},
			silent: []int{2}, noName: []int{6, 7}},
		// The last hop has no PTR name: mtr prints "3.5.167.40 (3.5.167.40)".
		{file: "mtr-s3-ap-southeast-2.amazonaws.com.json", target: "3.5.167.40", hops: 23, reached: true,
			last:   Hop{TTL: 23, Addr: netip.MustParseAddr("3.5.167.40"), ASN: 16509, Sent: 3, Recv: 3},
			silent: []int{15, 16, 17, 18, 19, 20, 21, 22}, noName: []int{23}},
		// Not reached: trailing silent hops are not in the report.
		{file: "mtr-unreach.json", target: "192.0.2.1", hops: 3, reached: false,
			last:   Hop{TTL: 3, Addr: netip.MustParseAddr("198.51.100.113"), Name: "core3.isp.example", ASN: 64500, Sent: 3, Recv: 1},
			noName: nil},
	} {
		r, err := Parse(testdata(t, w.file), netip.MustParseAddr(w.target))
		if err != nil {
			t.Errorf("%s: %v", w.file, err)
			continue
		}
		if len(r.Hops) != w.hops || r.Reached != w.reached {
			t.Errorf("%s: %d hops, reached %v; want %d, %v", w.file, len(r.Hops), r.Reached, w.hops, w.reached)
			continue
		}
		for i, h := range r.Hops {
			if h.TTL != i+1 {
				t.Errorf("%s: hop %d has TTL %d", w.file, i+1, h.TTL)
			}
			if slices.Contains(w.silent, h.TTL) {
				if h.Addr.IsValid() || h.Name != "" || h.ASN != 0 || h.Sent != 3 || h.Recv != 0 || h.Best != 0 || h.Avg != 0 || h.Worst != 0 {
					t.Errorf("%s: silent hop %+v", w.file, h)
				}
			} else if !h.Addr.IsValid() || h.Recv == 0 || h.Best == 0 || h.Best > h.Avg || h.Avg > h.Worst {
				t.Errorf("%s: hop %+v", w.file, h)
			}
			if slices.Contains(w.noName, h.TTL) && h.Name != "" {
				t.Errorf("%s: hop %d name %q, want none", w.file, h.TTL, h.Name)
			}
		}
		l := r.Hops[len(r.Hops)-1]
		// Times are checked on the first hop below; here the identity.
		l.Best, l.Avg, l.Worst = 0, 0, 0
		if l != w.last {
			t.Errorf("%s: last hop %+v, want %+v", w.file, l, w.last)
		}
	}

	// Details of one hop: times in µs, receives from the loss.
	r, err := Parse(testdata(t, "mtr-unreach.json"), netip.MustParseAddr("192.0.2.1"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Hop{
		{TTL: 1, Addr: netip.MustParseAddr("192.168.0.1"), Name: "192-168-0-1.lan", Sent: 3, Recv: 2,
			Best: 802 * time.Microsecond, Avg: 836 * time.Microsecond, Worst: 870 * time.Microsecond},
		{TTL: 2, Addr: netip.MustParseAddr("198.51.100.1"), Name: "bras1.isp.example", ASN: 64500, Sent: 3, Recv: 3,
			Best: 5428 * time.Microsecond, Avg: 5514 * time.Microsecond, Worst: 5606 * time.Microsecond},
		{TTL: 3, Addr: netip.MustParseAddr("198.51.100.113"), Name: "core3.isp.example", ASN: 64500, Sent: 3, Recv: 1,
			Best: 6868 * time.Microsecond, Avg: 6868 * time.Microsecond, Worst: 6868 * time.Microsecond},
	}
	if !slices.Equal(r.Hops, want) {
		t.Errorf("unreach hops = %+v\nwant %+v", r.Hops, want)
	}
}

// hub renders one entry of the report.
func rep(hubs ...string) []byte {
	return []byte(`{"report":{"mtr":{"dst":"x"},"hubs":[` + strings.Join(hubs, ",") + `]}}`)
}

func hubJSON(count, host, asn, loss, snt string) string {
	return `{"count":` + count + `,"host":"` + host + `","ASN":"` + asn + `","Loss%":` + loss +
		`,"Snt":` + snt + `,"Last":1,"Avg":2.5,"Best":1.5,"Wrst":3.2,"StDev":0,"Extra":{"x":[1]}}`
}

func TestParseEdges(t *testing.T) {
	tgt := netip.MustParseAddr("10.0.0.3")
	h1 := hubJSON("1", "gw.example (10.0.0.1)", "AS64500", "0.0", "10")

	// Gap: TTL 2 skipped. Unknown fields are ignored. Mapped IPv6 is IPv4.
	r, err := Parse(rep(h1, hubJSON("3", "::ffff:10.0.0.3", "AS???", "10.0", "10")), tgt)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Hops) != 3 || !r.Reached {
		t.Fatalf("gap: %+v", r)
	}
	if g := r.Hops[1]; g.TTL != 2 || g.Addr.IsValid() || g.Sent != 10 || g.Recv != 0 {
		t.Errorf("filled hop = %+v", g)
	}
	if l := r.Hops[2]; l.Recv != 9 || l.Addr != tgt || l.Best != 1500*time.Microsecond || l.Worst != 3200*time.Microsecond {
		t.Errorf("last hop = %+v", l)
	}
	// First TTL not 1: filled from 1.
	if r, err = Parse(rep(hubJSON("2", "10.0.0.3", "AS1", "0", "5")), tgt); err != nil || len(r.Hops) != 2 || r.Hops[0].Addr.IsValid() {
		t.Errorf("start at TTL 2: %+v, %v", r, err)
	}

	// Name oddities: dropped, hop kept. Names with parentheses are split at the last " (".
	for host, name := range map[string]string{
		"10.0.0.1":                               "",
		"10.0.0.1 (10.0.0.1)":                    "",
		"a (b) c (10.0.0.1)":                     "a (b) c",
		strings.Repeat("a", 254) + " (10.0.0.1)": "",
		"bad\\u0001name (10.0.0.1)":              "",
		"ünï.example (10.0.0.1)":                 "ünï.example",
	} {
		r, err := Parse(rep(hubJSON("1", host, "AS1", "0", "1")), tgt)
		if err != nil || len(r.Hops) != 1 || r.Hops[0].Name != name || r.Hops[0].Addr != netip.MustParseAddr("10.0.0.1") {
			t.Errorf("host %.30q: %+v, %v; want name %q", host, r, err, name)
		}
	}

	// ASNs.
	for asn, want := range map[string]int{"AS64500": 64500, "AS???": 0, "": 0, "AS": 0, "ASx": 0, "12": 0, "AS-5": 0, "AS4294967295": 4294967295, "AS4294967296": 0} {
		r, err := Parse(rep(hubJSON("1", "10.0.0.1", asn, "0", "1")), tgt)
		if err != nil || r.Hops[0].ASN != want {
			t.Errorf("ASN %q = %d, %v; want %d", asn, r.Hops[0].ASN, err, want)
		}
	}

	// Reached only if the last hop is the target.
	if r, _ = Parse(rep(h1), tgt); r.Reached {
		t.Error("reached with another last hop")
	}
	if r, _ = Parse(rep(h1, hubJSON("2", "???", "AS???", "100", "10")), tgt); r.Reached {
		t.Error("reached with a silent last hop")
	}
	if r, _ = Parse(rep(hubJSON("1", "2001:db8::1", "AS1", "0", "1")), netip.MustParseAddr("2001:db8::1")); !r.Reached {
		t.Error("IPv6 target not reached")
	}

	// Errors.
	for name, data := range map[string][]byte{
		"empty":         nil,
		"not json":      []byte("mtr: error"),
		"no report":     []byte(`{}`),
		"no hubs":       []byte(`{"report":{}}`),
		"no hops":       rep(),
		"ttl 0":         rep(hubJSON("0", "10.0.0.1", "AS1", "0", "1")),
		"ttl 65":        rep(hubJSON("65", "10.0.0.1", "AS1", "0", "1")),
		"ttl missing":   rep(`{"host":"10.0.0.1","Loss%":0,"Snt":1}`),
		"ttl repeated":  rep(h1, h1),
		"ttl backwards": rep(hubJSON("2", "10.0.0.1", "AS1", "0", "1"), hubJSON("1", "10.0.0.2", "AS1", "0", "1")),
		"bad host":      rep(hubJSON("1", "gw.example", "AS1", "0", "1")),
		"bad addr":      rep(hubJSON("1", "gw.example (10.0.0.256)", "AS1", "0", "1")),
		"loss > 100":    rep(hubJSON("1", "10.0.0.1", "AS1", "100.5", "1")),
		"loss < 0":      rep(hubJSON("1", "10.0.0.1", "AS1", "-1", "1")),
		"loss missing":  rep(`{"count":1,"host":"10.0.0.1","Snt":1}`),
		"snt negative":  rep(hubJSON("1", "10.0.0.1", "AS1", "0", "-1")),
		"snt huge":      rep(hubJSON("1", "10.0.0.1", "AS1", "0", "1000000")),
		"time negative": rep(`{"count":1,"host":"10.0.0.1","Loss%":0,"Snt":1,"Best":-1}`),
	} {
		if r, err := Parse(data, tgt); err == nil {
			t.Errorf("%s: accepted: %+v", name, r)
		}
	}
	var hubs []string
	for i := 1; i <= 64; i++ {
		hubs = append(hubs, hubJSON(strconv.Itoa(i), "???", "AS???", "100", "1"))
	}
	if r, err := Parse(rep(hubs...), tgt); err != nil || len(r.Hops) != 64 {
		t.Errorf("64 hops: %d, %v", len(r.Hops), err)
	}
}

func fake(out, errOut string, err error, gotArgs *[]string) Runner {
	return func(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
		if gotArgs != nil {
			*gotArgs = append([]string{name}, args...)
		}
		return []byte(out), []byte(errOut), err
	}
}

func TestRunWith(t *testing.T) {
	ctx := context.Background()
	good := string(testdata(t, "mtr-unreach.json"))
	var args []string
	r, err := RunWith(ctx, fake(good, "", nil, &args), "192.0.2.1", Options{Cycles: 3})
	if err != nil || len(r.Hops) != 3 || r.Reached {
		t.Errorf("RunWith = %+v, %v", r, err)
	}
	if want := "mtr -j -z -b -c 3 -m 30 --gracetime 2 -4 192.0.2.1"; strings.Join(args, " ") != want {
		t.Errorf("command %q, want %q", strings.Join(args, " "), want)
	}

	// mtr fails: the first line of stderr is in the error.
	_, err = RunWith(ctx, fake("", "mtr: Failed to resolve\nmore\n", errors.New("exit status 1"), nil), "192.0.2.1", Options{})
	if err == nil || !strings.Contains(err.Error(), "exit status 1: mtr: Failed to resolve") || strings.Contains(err.Error(), "more") {
		t.Errorf("failure: %v", err)
	}
	// Garbage on stdout.
	if _, err = RunWith(ctx, fake("hello", "", nil, nil), "192.0.2.1", Options{}); err == nil {
		t.Error("garbage accepted")
	}
	// Cancelled: ctx.Err() itself, so callers can tell.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = RunWith(cctx, fake("", "", errors.New("signal: killed"), nil), "192.0.2.1", Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	// Bad options, bad address, wrong family: mtr is not run.
	never := func(context.Context, string, []string) ([]byte, []byte, error) {
		t.Error("runner called")
		return nil, nil, nil
	}
	for _, c := range []struct {
		addr string
		o    Options
	}{{"192.0.2.1", Options{Cycles: 1000}}, {"heise.de", Options{}}, {"192.0.2.1", Options{IPv6: true}}, {"2001:db8::1", Options{}}} {
		if _, err := RunWith(ctx, never, c.addr, c.o); err == nil {
			t.Errorf("%s %+v accepted", c.addr, c.o)
		}
	}
}

// fakeBin makes Binary a script, so that Exec is tested without mtr.
func fakeBin(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mtr")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := Binary
	Binary = path
	t.Cleanup(func() { Binary = old })
}

// These tests change Binary and so do not run in parallel.
func TestExec(t *testing.T) {
	ctx := context.Background()
	src, _ := filepath.Abs("testdata/mtr-unreach.json")
	fakeBin(t, `echo "$@" > "$0.args"; cat `+src)
	r, err := Run(ctx, "192.0.2.1", Options{Cycles: 2})
	if err != nil || len(r.Hops) != 3 {
		t.Fatalf("Run = %+v, %v", r, err)
	}
	got, _ := os.ReadFile(Binary + ".args")
	if want := "-j -z -b -c 2 -m 30 --gracetime 2 -4 192.0.2.1\n"; string(got) != want {
		t.Errorf("args %q, want %q", got, want)
	}

	fakeBin(t, `echo "mtr: no permission" >&2; echo "second line" >&2; exit 1`)
	if _, err = Run(ctx, "192.0.2.1", Options{}); err == nil || !strings.Contains(err.Error(), "exit status 1: mtr: no permission") || strings.Contains(err.Error(), "second") {
		t.Errorf("failing mtr: %v", err)
	}

	// Output over the cap: an error, and the endless writer is killed.
	fakeBin(t, `exec yes`)
	start := time.Now()
	if _, err = Run(ctx, "192.0.2.1", Options{}); err == nil || !strings.Contains(err.Error(), "output over") {
		t.Errorf("endless output: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("endless output took %v", time.Since(start))
	}

	// The caller's timeout kills the process.
	fakeBin(t, `exec sleep 30`)
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err = Run(tctx, "192.0.2.1", Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("timeout took %v", time.Since(start))
	}

	Binary = "/nonexistent/mtr"
	if _, err = Run(ctx, "192.0.2.1", Options{}); err == nil {
		t.Error("missing binary: no error")
	}
}
