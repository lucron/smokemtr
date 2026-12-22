package web

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/store"
)

const phasesConfig = `*** Database ***
step = 300
pings = 3
*** Probes ***
+ FPing
+ Curl
urlformat = https://%host%/
++ Curl6
extraargs = -6
*** Targets ***
probe = Curl
+ a4
host = a.example
+ a6
probe = Curl6
host = a.example
+ ping
probe = FPing
host = a.example
+ all
host = /ping /a4 /a6
+ pings
host = /ping
+ web
++ a
host = a.example
`

// phasesServer serves phasesConfig with a run of a4 in the current step (one
// of three requests failed), a full loss with status 503 the step before, and
// a ping run.
func phasesServer(t *testing.T) *Server {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.Load(fstest.MapFS{"config": {Data: []byte(phasesConfig)}}, "config")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"), store.Live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := apiNow.Truncate(5 * time.Minute)
	for key, ps := range map[string][]store.Ping{
		"a4": {
			{TS: now.Add(-5 * time.Minute), Loss: 3, HTTP: &store.HTTPRun{Status: 503, TLS: 0x0304}},
			{TS: now, Loss: 1, Samples: []uint32{100, 1000}, HTTP: &store.HTTPRun{Status: 200, TLS: 0x0304,
				Phases: [store.NumPhases][]uint32{{10, 100}, {20, 200}, {30, 300}, {40, 400}}}},
		},
		"ping": {{TS: now, Samples: []uint32{7, 8, 9}}},
	} {
		id, err := st.PutTarget(ctx, key, cfg.Target(key).Host)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AddPings(ctx, id, ps); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Options{Config: cfg, Store: st, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAPISeriesPhases(t *testing.T) {
	s := phasesServer(t)
	want := phases{100, 200, 300, 400}
	got := getSeries(t, s, "a4", "3h")
	n := len(got.Points)
	if len(got.Phases) != n || got.Phases[n-1] == nil || *got.Phases[n-1] != want || got.Phases[n-2] != nil {
		t.Errorf("phases %v", got.Phases)
	}
	if len(got.Answers) != n || !slices.Equal(got.Answers[n-1], []int{200, 0x0304}) ||
		!slices.Equal(got.Answers[n-2], []int{503, 0x0304}) || got.Answers[0] != nil {
		t.Errorf("answers %v", got.Answers)
	}
	for _, rng := range []string{"10d", "360d"} {
		got := getSeries(t, s, "a4", rng)
		if n := len(got.Points); len(got.Phases) != n || got.Phases[n-1] == nil || *got.Phases[n-1] != want || got.Answers != nil {
			t.Errorf("%s: phases %v, answers %v", rng, got.Phases, got.Answers)
		}
	}
	for _, rng := range []string{"3h", "10d"} {
		if got := getSeries(t, s, "ping", rng); got.Phases != nil || got.Answers != nil {
			t.Errorf("%s: a ping target has phases", rng)
		}
	}
}

func TestAPIMultiMetric(t *testing.T) {
	s := phasesServer(t)
	for metric, want := range map[string]uint32{"": 1000, "total": 1000, "connect": 100, "tls": 200, "firstbyte": 300, "body": 400} {
		for _, rng := range []string{"3h", "10d"} {
			u := multiURL("all", rng)
			if metric != "" {
				u += "&metric=" + metric
			}
			res, body := get(t, s, u)
			if res.StatusCode != 200 {
				t.Fatalf("%s: status %d: %s", u, res.StatusCode, body)
			}
			var got multi
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
			lines := 2 // pings have no phases
			if want == 1000 {
				lines = 3
			}
			if len(got.Series) != lines {
				t.Fatalf("%s: %d series, want %d", u, len(got.Series), lines)
			}
			a4 := got.Series[lines-2]
			last := len(a4.Medians) - 1
			if a4.Key != "a4" || a4.Medians[last] == nil || *a4.Medians[last] != want {
				t.Errorf("%s: %s median %v, want %d", u, a4.Key, a4.Medians[last], want)
			}
			if a4.Phases == nil || *a4.Phases != (phases{100, 200, 300, 400}) {
				t.Errorf("%s: average phases %v", u, a4.Phases)
			}
			if a4.Dash != 1 || got.Series[lines-1].Dash != 2 { // the ping target keeps its line style
				t.Errorf("%s: dashes %d, %d", u, a4.Dash, got.Series[lines-1].Dash)
			}
		}
	}
	if res, _ := get(t, s, multiURL("all", "3h")+"&metric=dns"); res.StatusCode != 400 {
		t.Errorf("unknown metric: status %d", res.StatusCode)
	}
}

func TestPhasesPages(t *testing.T) {
	s := phasesServer(t)
	for path, want := range map[string][]string{
		"/target/a6":              {"https://a.example/ · IPv6, 3 requests every 5 min", "median time for"},
		"/target/all":             {`<a href="/target/all" class="cur">Total</a>`, `<a href="/target/all?metric=tls">TLS</a>`, `data-multi="total"`},
		"/target/all?metric=tls":  {`<a href="/target/all?metric=tls" class="cur">TLS</a>`, `data-multi="tls"`},
		"/target/all?metric=evil": {`data-multi="total"`},
		"/target/pings":           {`data-multi="total"`},
		"/target/web":             {"median time for"},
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
		if path == "/target/pings" && strings.Contains(body, `class="metrics"`) {
			t.Error("a graph of pings offers phases")
		}
	}
}
