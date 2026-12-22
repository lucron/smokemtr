package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/probe"
	"github.com/lucron/smokemtr/internal/store"
)

func TestRunVersion(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"version"}, &out, io.Discard); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if got := strings.TrimSpace(out.String()); got != version {
		t.Errorf("version = %q, want %q", got, version)
	}
}

func TestRunUnknownCommand(t *testing.T) {
	var errOut bytes.Buffer
	if code := run([]string{"nope"}, io.Discard, &errOut); code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), `unknown command "nope"`) {
		t.Errorf("stderr = %q", errOut.String())
	}
	if code := run(nil, io.Discard, io.Discard); code != 2 {
		t.Errorf("no command: exit code %d, want 2", code)
	}
}

func TestHealthURL(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		"[::]:8080":      "http://127.0.0.1:8080/healthz",
		"10.0.0.5:8080":  "http://10.0.0.5:8080/healthz",
		"[fd00::1]:8080": "http://[fd00::1]:8080/healthz",
	} {
		got, err := healthURL(listen)
		if err != nil || got != want {
			t.Errorf("healthURL(%q) = %q, %v; want %q", listen, got, err, want)
		}
	}
	if _, err := healthURL("8080"); err == nil {
		t.Error("healthURL(\"8080\"): want error")
	}
}

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if code := run([]string{"healthcheck", "-url", srv.URL}, io.Discard, io.Discard); code != 0 {
		t.Errorf("healthy server: exit code %d, want 0", code)
	}
	status = http.StatusServiceUnavailable
	if code := run([]string{"healthcheck", "-url", srv.URL}, io.Discard, io.Discard); code != 1 {
		t.Errorf("unhealthy server: exit code %d, want 1", code)
	}
	srv.Close()
	if code := run([]string{"healthcheck", "-url", srv.URL}, io.Discard, io.Discard); code != 1 {
		t.Errorf("no server: exit code %d, want 1", code)
	}
}

const validConfig = `*** Probes ***
+ FPing
+ MTR
*** Targets ***
probe = FPing
trace = MTR
menu = Top
colour = red
+ g
menu = Group
++ a
host = 192.0.2.1
`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckConfigValid(t *testing.T) {
	path := writeConfig(t, validConfig)
	var out, errOut bytes.Buffer
	if code := run([]string{"check-config", "-config", path}, &out, &errOut); code != 0 {
		t.Fatalf("exit code %d, stderr %q", code, errOut.String())
	}
	wantOut := "/  Top\n  g  Group\n    g/a  192.0.2.1  FPing  pings 20  step 300  trace MTR\n"
	if out.String() != wantOut {
		t.Errorf("stdout = %q, want %q", out.String(), wantOut)
	}
	wantErr := path + ":8: warning: unknown target variable colour\n"
	if errOut.String() != wantErr {
		t.Errorf("stderr = %q, want %q", errOut.String(), wantErr)
	}
}

func TestCheckConfigPathFromEnvironment(t *testing.T) {
	t.Setenv("SMOKEMTR_CONFIG", writeConfig(t, validConfig))
	var out bytes.Buffer
	if code := run([]string{"check-config"}, &out, io.Discard); code != 0 || !strings.HasPrefix(out.String(), "/  Top\n") {
		t.Errorf("exit code %d, stdout %q", code, out.String())
	}
}

func TestCheckConfigBroken(t *testing.T) {
	broken := map[string]string{
		"unknown probe": "*** Targets ***\nprobe = Nope\n",
		"syntax":        "x = 1\n",
		"no targets":    "*** General ***\n",
	}
	for name, content := range broken {
		path := writeConfig(t, content)
		var out, errOut bytes.Buffer
		if code := run([]string{"check-config", "-config", path}, &out, &errOut); code != 1 {
			t.Errorf("%s: exit code %d, want 1", name, code)
		}
		if out.Len() != 0 || !strings.HasPrefix(errOut.String(), "smokemtr: ") {
			t.Errorf("%s: stdout %q, stderr %q", name, out.String(), errOut.String())
		}
	}
	var errOut bytes.Buffer
	missing := filepath.Join(t.TempDir(), "nothing")
	if code := run([]string{"check-config", "-config", missing}, io.Discard, &errOut); code != 1 {
		t.Errorf("missing file: exit code %d, want 1", code)
	}
}

func TestUsageListsCheckConfig(t *testing.T) {
	var out bytes.Buffer
	run([]string{"help"}, &out, io.Discard)
	if !strings.Contains(out.String(), "check-config") {
		t.Errorf("usage: %q", out.String())
	}
}

// serve -demo must not write into a live database, even one named like the
// demo database.
func TestServeDemoRefusesLiveDatabase(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, demoDB), store.Live)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	var errOut bytes.Buffer
	code := run([]string{"serve", "-demo", "-data", dir, "-listen", "127.0.0.1:0"}, io.Discard, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "holds live data") {
		t.Errorf("exit code %d, stderr %q", code, errOut.String())
	}
}

// serve must not measure into a demo database, and needs a config.
func TestServeLiveRefusesDemoDatabase(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte("*** Targets ***\nmenu = Top\ntitle = T\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, liveDB), store.Demo)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	for _, tc := range []struct{ config, want string }{
		{cfg, "holds demo data"},
		{filepath.Join(dir, "missing"), "missing"},
	} {
		var errOut bytes.Buffer
		code := run([]string{"serve", "-config", tc.config, "-data", dir, "-listen", "127.0.0.1:0"}, io.Discard, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), tc.want) {
			t.Errorf("config %s: exit code %d, stderr %q", tc.config, code, errOut.String())
		}
	}
}

func TestPingFlags(t *testing.T) {
	for _, args := range [][]string{
		{"ping"},
		{"ping", "a", "b"},
		{"ping", "-c", "0", "192.0.2.1"},
		{"ping", "-i", "1ms", "192.0.2.1"},
		{"ping", "-6", "192.0.2.1"},
	} {
		var errOut bytes.Buffer
		if code := run(args, io.Discard, &errOut); code != 1 {
			t.Errorf("%q: exit code %d, stderr %q", args, code, errOut.String())
		}
	}
}

func TestWritePing(t *testing.T) {
	var out bytes.Buffer
	writePing(&out, probe.PingResult{Host: "h", Addr: net.ParseIP("192.0.2.1"), Sent: 4,
		RTTs: []time.Duration{9 * time.Millisecond, 10 * time.Millisecond, 12500 * time.Microsecond}})
	want := "h (192.0.2.1): 4 sent, 3 received, 1 lost (25 %)\nmedian 10.00 ms, min 9.00 ms, max 12.50 ms\nrtt ms: 9.00 10.00 12.50\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

// The rollup job runs once per step and leaves open buckets alone for one
// step: the longest step of the measured targets.
func TestJobInterval(t *testing.T) {
	cfg, err := config.LoadOS(writeConfig(t, validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if got := jobInterval(cfg); got != 300*time.Second {
		t.Errorf("jobInterval = %v, want 5m", got)
	}
	slow := strings.Replace(validConfig, "+ FPing\n", "+ FPing\nstep = 900\n", 1)
	cfg, err = config.LoadOS(writeConfig(t, slow))
	if err != nil {
		t.Fatal(err)
	}
	if got := jobInterval(cfg); got != 900*time.Second {
		t.Errorf("jobInterval with a 900 s probe = %v, want 15m", got)
	}
}
