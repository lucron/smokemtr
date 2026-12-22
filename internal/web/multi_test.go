package web

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

const multiConfig = `*** Database ***
step = 300
pings = 4
*** Probes ***
+ FPing
+ FPing6
+ MTR
*** Targets ***
probe = FPing
trace = MTR
menu = Top
+ web
menu = Web
++ a4
menu = a over IPv4
host = a.example
++ b4
host = b.example
++ a6
probe = FPing6
host = a.example
++ all
menu = All of them
host = /web/a4 /web/b4 /web/a6 /web/missing /web/a4 /web
++ broken
host = /web/missing
`

// multiServer serves multiConfig with one lossy run of a4 at the current step,
// a full loss of b4 a step earlier, and nothing for a6.
func multiServer(t *testing.T) *Server {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.Load(fstest.MapFS{"config": {Data: []byte(multiConfig)}}, "config")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"), store.Live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := apiNow.Truncate(5 * time.Minute)
	for key, p := range map[string]store.Ping{
		"web/a4": {TS: now, Loss: 1, Samples: []uint32{9000, 10000, 11000}},
		"web/b4": {TS: now.Add(-5 * time.Minute), Loss: 4},
	} {
		id, err := st.PutTarget(ctx, key, cfg.Target(key).Host)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AddPings(ctx, id, []store.Ping{p}); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Options{Config: cfg, Store: st, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func multiURL(target, rng string) string {
	return "/api/multi?" + url.Values{"target": {target}, "range": {rng}}.Encode()
}

func TestAPIMulti(t *testing.T) {
	s := multiServer(t)
	for rng, want := range map[string]struct{ step, n int64 }{
		"3h": {300, 36}, "30h": {300, 360}, "10d": {3600, 240}, "360d": {86400, 360},
	} {
		res, body := get(t, s, multiURL("web/all", rng))
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", rng, res.StatusCode, body)
		}
		var got multi
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Series) != 3 { // each target once, missing ones and groups left out
			t.Fatalf("%s: %d series", rng, len(got.Series))
		}
		a4, b4, a6 := got.Series[0], got.Series[1], got.Series[2]
		if a4.Key != "web/a4" || a4.Menu != "a over IPv4" || b4.Key != "web/b4" || a6.Key != "web/a6" {
			t.Errorf("%s: keys %s, %s, %s", rng, a4.Key, b4.Key, a6.Key)
		}
		if a4.Color != 0 || b4.Color != 1 || a6.Color != 0 || a4.Dash != 0 || b4.Dash != 0 || a6.Dash != 1 {
			t.Errorf("%s: same host, same colour, other dash: %d/%d %d/%d %d/%d", rng, a4.Color, a4.Dash, b4.Color, b4.Dash, a6.Color, a6.Dash)
		}
		for _, l := range got.Series {
			if l.Step != want.step || int64(len(l.Medians)) != want.n || int64(len(l.Loss)) != want.n ||
				l.Start != apiNow.Unix()/want.step*want.step-(want.n-1)*want.step {
				t.Errorf("%s %s: step %d, start %d, %d medians, %d losses", rng, l.Key, l.Step, l.Start, len(l.Medians), len(l.Loss))
			}
		}
		last := want.n - 1
		if m, l := a4.Medians[last], a4.Loss[last]; m == nil || *m != 10000 || l == nil || *l != 25 {
			t.Errorf("%s a4: median %v, loss %v", rng, m, l)
		}
		i := (apiNow.Unix()/300*300 - 300 - b4.Start) / want.step // the full loss's step or bucket
		if m, l := b4.Medians[i], b4.Loss[i]; m != nil || l == nil || *l != 100 {
			t.Errorf("%s b4: median %v, loss %v", rng, m, l)
		}
		if a6.Medians[last] != nil || a6.Loss[last] != nil {
			t.Errorf("%s a6 has data", rng)
		}
	}
}

func TestAPIMultiErrors(t *testing.T) {
	s := multiServer(t)
	for u, want := range map[string]int{
		multiURL("web/all", "1y"):    400,
		multiURL("web/a4", "3h"):     404, // measured, not a graph of others
		multiURL("web", "3h"):        404,
		multiURL("nope", "3h"):       404,
		multiURL("web/broken", "3h"): 200, // no line; the page says so
		seriesURL("web/all", "3h"):   404,
	} {
		if res, body := get(t, s, u); res.StatusCode != want {
			t.Errorf("%s: status %d, want %d: %s", u, res.StatusCode, want, body)
		}
	}
}

func TestMultiPages(t *testing.T) {
	s := multiServer(t)
	for path, want := range map[string][]string{
		"/target/web/all": {`Medians of 3 targets`, `data-target="web/all" data-range="360d" data-h="220" data-multi`},
		"/target/web":     {`<a href="/target/web/all">All of them</a>`, `data-target="web/all" data-range="30h" data-h="150" data-multi`},
	} {
		res, body := get(t, s, path)
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d", path, res.StatusCode)
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q", path, w)
			}
		}
	}
}
