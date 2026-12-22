package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/demo"
	"github.com/lucron/smokemtr/internal/store"
)

// longServer serves the demo config with demo.History of data up to apiNow,
// rolled up by the job as it would be at apiNow; with history, also the
// demo's 1-d rollups before it.
func longServer(t *testing.T, history bool) (*Server, *config.Config, *store.Store) {
	t.Helper()
	ctx := context.Background()
	cfg, err := demo.Config()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "demo.db"), store.Demo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := demo.Fill(ctx, st, cfg, apiNow.Add(-demo.History), apiNow); err != nil {
		t.Fatal(err)
	}
	if history {
		if _, err := demo.FillHistory(ctx, st, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RollUp(ctx, apiNow, 300*time.Second); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Config: cfg, Store: st, Demo: true, Now: func() time.Time { return apiNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg, st
}

func getSeries(t *testing.T, s *Server, target, rng string) series {
	t.Helper()
	res, body := get(t, s, seriesURL(target, rng))
	if res.StatusCode != 200 {
		t.Fatalf("%s %s: status %d: %s", target, rng, res.StatusCode, body)
	}
	var got series
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAPILongSeriesMedians(t *testing.T) {
	for rng, res := range map[string]time.Duration{"10d": store.Hour, "360d": store.Day} {
		for _, tc := range []struct {
			name  string
			runs  [][]uint32
			want  uint32
			valid bool
		}{
			{"even samples", [][]uint32{{10_000, 20_000}, {30_000, 40_000}}, 30_000, true},
			{"exact median, rounded smoke", [][]uint32{{10_003, 20_003}, {30_003, 40_003}}, 30_003, true},
			{"no quantiles", [][]uint32{{5_000}, nil, nil}, 5_000, true},
			{"full loss", [][]uint32{nil, nil}, 0, false},
			{"zero RTT", [][]uint32{{0}}, 0, true},
		} {
			t.Run(rng+"/"+tc.name, func(t *testing.T) {
				s, st, id, tg := routeServer(t)
				ctx := context.Background()
				start := store.Bucket(apiNow, res).Add(-res)
				var ps []store.Ping
				for i, samples := range tc.runs {
					ps = append(ps, store.Ping{TS: start.Add(time.Duration(i*tg.Step) * time.Second), Loss: tg.Pings - len(samples), Samples: samples})
				}
				if err := st.AddPings(ctx, id, ps); err != nil {
					t.Fatal(err)
				}
				for _, stored := range []bool{false, true} {
					if stored {
						if _, err := st.RollUp(ctx, apiNow.Add(res), 300*time.Second); err != nil {
							t.Fatal(err)
						}
					}
					got := getSeries(t, s, tg.Path, rng)
					i := (start.Unix() - got.Start) / int64(got.Step)
					median := got.Medians[i]
					if tc.valid && (median == nil || *median != tc.want) || !tc.valid && median != nil {
						t.Errorf("stored=%v: median %v, want %d (valid %v)", stored, median, tc.want, tc.valid)
					}
					if tc.name == "no quantiles" && len(got.Points[i]) != 1 {
						t.Fatalf("expected no smoke quantiles, got %v", got.Points[i])
					}
					if tc.name == "exact median, rounded smoke" && !reflect.DeepEqual(got.Points[i], []int64{18, 20_000, 20_000}) {
						t.Errorf("smoke point %v, want loss 18 and 20/40 ms quantiles", got.Points[i])
					}
				}
			})
		}
	}
}

// Every bucket of a long series is the rollup of the raw data in it,
// whether the job stored it or the API computed it (the open bucket and the
// complete one the job has not reached yet, 11:00 at 12:02:30).
func TestAPILongSeries(t *testing.T) {
	s, _, st := longServer(t, false)
	ctx := context.Background()
	const target = "Europe/Germany/Heise"
	id, _, _ := st.TargetID(ctx, target)
	if last, ok, _ := st.LastRollup(ctx, id, store.Hour); !ok || last.Unix() != apiNow.Unix()/3600*3600-7200 {
		t.Fatalf("latest stored 1-h rollup %v, %v; want 10:00", last.UTC(), ok)
	}

	for _, tc := range []struct {
		rng  string
		res  time.Duration
		n    int
		full int // buckets with data: History is 240 hours, 10 days
	}{
		{"10d", store.Hour, 240, 240},
		{"360d", store.Day, 360, 11},
	} {
		got := getSeries(t, s, target, tc.rng)
		res := int64(tc.res / time.Second)
		end := store.Bucket(apiNow, tc.res).Unix()
		if got.Step != int(res) || got.Start != end-int64(tc.n-1)*res || len(got.Points) != tc.n ||
			len(got.Lost) != tc.n || len(got.Medians) != tc.n || len(got.Mix) != tc.n || len(got.ASPaths) == 0 {
			t.Fatalf("%s: header %d %d, %d points, %d lost, %d mix, %d AS paths", tc.rng, got.Step, got.Start,
				len(got.Points), len(got.Lost), len(got.Mix), len(got.ASPaths))
		}
		full := 0
		for i, pt := range got.Points {
			b := time.Unix(got.Start+int64(i)*res, 0)
			ps, _ := st.Pings(ctx, id, b, b.Add(tc.res))
			trs, _ := st.Traces(ctx, id, b, b.Add(tc.res))
			if len(ps) == 0 {
				if pt != nil || got.Lost[i] != nil || got.Medians[i] != nil || got.Mix[i] != nil {
					t.Errorf("%s %v: no data, but point %v", tc.rng, b.UTC(), pt)
				}
				continue
			}
			full++
			r := store.Summarize(b, ps, trs)
			if r.Sent > r.Loss {
				if got.Medians[i] == nil || *got.Medians[i] != r.MedianUS {
					t.Errorf("%s %v: median %v, want %d", tc.rng, b.UTC(), got.Medians[i], r.MedianUS)
				}
			} else if got.Medians[i] != nil {
				t.Errorf("%s %v: full loss has a median", tc.rng, b.UTC())
			}
			want := []int64{int64((2*r.Sent+r.Runs)/(2*r.Runs) - len(r.Quantiles))}
			prev := int64(0)
			for _, v := range r.Quantiles {
				sample := (int64(v) + 5) / 10 * 10
				want = append(want, sample-prev)
				prev = sample
			}
			if !reflect.DeepEqual(pt, want) || !reflect.DeepEqual(got.Lost[i], []int{r.Loss, r.Sent}) {
				t.Errorf("%s %v: point %v lost %v, want %v %v", tc.rng, b.UTC(), pt, got.Lost[i], want, []int{r.Loss, r.Sent})
			}
			m := got.Mix[i]
			if len(m) < 3 || m[0] != len(trs) || len(m)%2 != 1 {
				t.Errorf("%s %v: mix %v of %d traces", tc.rng, b.UTC(), m, len(trs))
				continue
			}
			sum := 0
			for k := 1; k < len(m); k += 2 {
				if m[k] < 0 || m[k] >= len(got.ASPaths) || k > 1 && m[k+1] > m[k-1] {
					t.Errorf("%s %v: mix %v", tc.rng, b.UTC(), m)
				}
				sum += m[k+1]
			}
			if sum > m[0] {
				t.Errorf("%s %v: mix %v counts more than its traces", tc.rng, b.UTC(), m)
			}
		}
		if full != tc.full {
			t.Errorf("%s: %d buckets with data, want %d", tc.rng, full, tc.full)
		}
	}

	// Untraced targets get no mix.
	if got := getSeries(t, s, "DNSProbes/Quad9", "10d"); got.Mix != nil || got.ASPaths != nil || got.Lost == nil {
		t.Errorf("DNSProbes/Quad9: mix %v, AS paths %v", got.Mix, got.ASPaths)
	}
}

func bucketTraceURL(target, rng string, ts int64) string {
	return "/api/trace?" + url.Values{"target": {target}, "ts": {fmt.Sprint(ts)}, "range": {rng}}.Encode()
}

func TestAPIBucketTrace(t *testing.T) {
	s, _, st := longServer(t, false)
	ctx := context.Background()
	const target = "Europe/Germany/Heise"
	id, _, _ := st.TargetID(ctx, target)
	// 09:00 is stored, 11:00 and 12:00 computed.
	for _, h := range []int64{3, 1, 0} {
		ts := apiNow.Unix()/3600*3600 - h*3600
		res, body := get(t, s, bucketTraceURL(target, "10d", ts))
		if res.StatusCode != 200 {
			t.Fatalf("%d: status %d: %s", ts, res.StatusCode, body)
		}
		var got traceAnswer
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		b := time.Unix(ts, 0)
		ps, _ := st.Pings(ctx, id, b, b.Add(time.Hour))
		trs, _ := st.Traces(ctx, id, b, b.Add(time.Hour))
		r := store.Summarize(b, ps, trs)
		if got.TS != ts || got.Path != r.Paths[0].PathID || got.Traces != r.Paths[0].Traces ||
			len(got.Hops) != len(r.Hops) || got.Prev != nil {
			t.Fatalf("%d: %+v, want path %d of %d traces, %d hops", ts, got, r.Paths[0].PathID, r.Paths[0].Traces, len(r.Hops))
		}
		for i, h := range got.Hops {
			w := r.Hops[i]
			if h.Sent != w.Sent || h.Recv != w.Recv || h.Best != w.Best || h.Avg != w.Avg || h.Worst != w.Worst ||
				len(h.Addrs) != len(w.Addrs) || len(h.Addrs) > 0 && h.Addrs[0].Name == "" {
				t.Errorf("%d: hop %d %+v, want %+v", ts, i+1, h, w)
			}
		}
		if last := r.Hops[len(r.Hops)-1]; got.Reached != (last.Recv > 0) {
			t.Errorf("%d: reached %v, last hop %+v", ts, got.Reached, last)
		}
	}

	day := store.Bucket(apiNow, store.Day).Unix()
	for _, tc := range []struct {
		path string
		code int
	}{
		{bucketTraceURL(target, "360d", day), 200},
		{bucketTraceURL(target, "360d", day+3600), 400}, // not a day
		{bucketTraceURL(target, "10d", day+1800), 400},
		{bucketTraceURL(target, "3h", day), 400},
		{bucketTraceURL(target, "10d", day-30*86400), 404},   // no data
		{bucketTraceURL("DNSProbes/Quad9", "10d", day), 404}, // no traces
		{bucketTraceURL("nope", "10d", day), 404},
	} {
		if res, body := get(t, s, tc.path); res.StatusCode != tc.code {
			t.Errorf("%s: status %d, want %d: %s", tc.path, res.StatusCode, tc.code, body)
		}
	}
}

// TestAPILongSeriesBudget: the 20-KB budget for the 10d and 360d graphs of
// every target, with a year of demo history.
func TestAPILongSeriesBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("fills a year of demo history")
	}
	s, cfg, _ := longServer(t, true)
	for _, rng := range []string{"10d", "360d"} {
		maxSize, maxKey, raw := 0, "", 0
		for tg := range cfg.Measured() {
			_, body := get(t, s, seriesURL(tg.Path, rng))
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
			zw.Write([]byte(body))
			zw.Close()
			if buf.Len() > maxSize {
				maxSize, maxKey, raw = buf.Len(), tg.Path, len(body)
			}
		}
		t.Logf("largest %s series: %s, %d bytes, %d gzipped", rng, maxKey, raw, maxSize)
		if maxSize > 20_000 {
			t.Errorf("%s: %s series is %d bytes gzipped, budget 20000", maxKey, rng, maxSize)
		}
	}
}
