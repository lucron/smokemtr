// Command smokemtr is a SmokePing-style latency monitor that also traces the route on every probe run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/demo"
	"github.com/lucron/smokemtr/internal/probe"
	"github.com/lucron/smokemtr/internal/sched"
	"github.com/lucron/smokemtr/internal/store"
	"github.com/lucron/smokemtr/internal/web"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	defaultListen = ":8080"
	defaultConfig = "/config"
	defaultData   = "/data"

	// The demo database has its own file name next to the live one; the store
	// also marks each database as live or demo and refuses a mix-up.
	liveDB = "smokemtr.db"
	demoDB = "demo.db"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	var err error
	switch args[0] {
	case "serve":
		err = serve(args[1:], stderr)
	case "healthcheck":
		err = healthcheck(args[1:], stderr)
	case "check-config":
		err = checkConfig(args[1:], stdout, stderr)
	case "ping":
		err = pingCmd(args[1:], stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, version)
	case "help", "-h", "-help", "--help":
		usage(stdout)
	default:
		fmt.Fprintf(stderr, "smokemtr: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "smokemtr:", err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Usage: smokemtr <command> [flags]

Commands:
  serve        measure the configured targets and serve the web pages
  healthcheck  exit 0 if the local server answers /healthz (for container health checks)
  check-config load a SmokePing config, print warnings and the target tree, exit 1 on errors
  ping         ping a host as the FPing probe does and print the run, exit 1 if all pings are lost
  version      print the version

Run "smokemtr <command> -h" for the flags of a command.
`)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func serve(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", envOr("SMOKEMTR_LISTEN", defaultListen), "listen address (env SMOKEMTR_LISTEN)")
	webDir := fs.String("web-dir", os.Getenv("SMOKEMTR_WEB_DIR"), "serve templates and static files from this directory instead of the embedded copy, re-read on every request (development; env SMOKEMTR_WEB_DIR)")
	dataDir := fs.String("data", envOr("SMOKEMTR_DATA", defaultData), "directory of the database, "+liveDB+" (env SMOKEMTR_DATA)")
	cfgPath := fs.String("config", envOr("SMOKEMTR_CONFIG", defaultConfig), "SmokePing config file or directory (env SMOKEMTR_CONFIG)")
	conc := fs.Int("concurrency", sched.DefaultConcurrency, "probe runs at once")
	// Deliberately no environment variable: demo mode is chosen on the
	// command line only.
	demoMode := fs.Bool("demo", false, "serve generated demo targets and data from "+demoDB+" in the data directory instead of measuring; never touches a live database")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("serve: unexpected arguments %q", fs.Args())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(stderr, nil))
	errc := make(chan error, 2)
	opts := web.Options{Version: version, Dir: *webDir, Logger: log}
	var stopData func()
	var err error
	if *demoMode {
		stopData, err = startDemo(ctx, filepath.Join(*dataDir, demoDB), &opts, errc)
	} else {
		stopData, err = startLive(ctx, *cfgPath, filepath.Join(*dataDir, liveDB), *conc, &opts, errc)
	}
	if err != nil {
		return err
	}
	defer stopData()

	handler, err := web.New(opts)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	go func() { errc <- srv.Serve(ln) }()
	log.Info("listening", "addr", ln.Addr().String(), "version", version, "web_dir", *webDir, "demo", *demoMode)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// startDemo opens the demo database, sets it and the demo config as the
// server's data and fills it in the background; an error of the generator
// ends the server through errc. The returned function stops the generator,
// waits for it and closes the database.
func startDemo(ctx context.Context, path string, opts *web.Options, errc chan<- error) (func(), error) {
	log := opts.Logger
	cfg, err := demo.Config()
	if err != nil {
		return nil, fmt.Errorf("demo config: %w", err)
	}
	st, err := store.Open(ctx, path, store.Demo)
	if err != nil {
		return nil, err
	}
	log.Info("demo mode: generated data, no measurements", "db", path)
	opts.Config, opts.Store, opts.Demo = cfg, st, true
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var jobs sync.WaitGroup
	go func() {
		defer close(done)
		// The rollup job starts when the data is complete: it must find a
		// target's runs and traces together.
		err := demo.Init(ctx, st, cfg, log)
		if err == nil {
			jobs.Go(func() { maintain(ctx, st, jobInterval(cfg), log) })
			err = demo.Follow(ctx, st, cfg)
		}
		if err != nil && ctx.Err() == nil {
			errc <- fmt.Errorf("demo: %w", err)
		}
	}()
	return func() {
		cancel()
		<-done
		jobs.Wait()
		st.Close()
	}, nil
}

// startLive loads the config, opens the live database, sets both as the
// server's data and starts the scheduler; if the scheduler cannot start, the
// server ends through errc. The returned function stops the scheduler, waits
// for it and closes the database.
func startLive(ctx context.Context, cfgPath, dbPath string, conc int, opts *web.Options, errc chan<- error) (func(), error) {
	log := opts.Logger
	cfg, err := config.LoadOS(cfgPath)
	if err != nil {
		return nil, err
	}
	for _, w := range cfg.Warnings {
		log.Warn("config", "warning", w.String())
	}
	if conc < 1 {
		return nil, fmt.Errorf("-concurrency %d: want at least 1", conc)
	}
	st, err := store.Open(ctx, dbPath, store.Live)
	if err != nil {
		return nil, err
	}
	s := &sched.Scheduler{Config: cfg, Store: st, Log: log, Concurrency: conc}
	opts.Config, opts.Store = cfg, st
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var jobs sync.WaitGroup
	jobs.Go(func() { maintain(ctx, st, jobInterval(cfg), log) })
	go func() {
		defer close(done)
		if err := s.Run(ctx); err != nil {
			errc <- fmt.Errorf("scheduler: %w", err)
		}
	}()
	return func() {
		cancel()
		<-done
		jobs.Wait()
		st.Close()
	}, nil
}

// jobInterval is how often the rollup job runs, and its margin: the longest
// step of the measured targets, since the runs of a step end within that step.
func jobInterval(cfg *config.Config) time.Duration {
	step := 300 // the default step
	for t := range cfg.Measured() {
		step = max(step, t.Step)
	}
	return time.Duration(step) * time.Second
}

// maintain runs the rollup job and then the expiry at start and once per
// step, until ctx is done. Errors are logged and the next run tries again.
func maintain(ctx context.Context, st *store.Store, step time.Duration, log *slog.Logger) {
	tick := time.NewTicker(step)
	defer tick.Stop()
	for {
		now := time.Now()
		added, err := st.RollUp(ctx, now, step)
		if err != nil && ctx.Err() == nil {
			log.Error("rollups", "err", err)
		}
		if added > 0 {
			log.Info("rollups added", "buckets", added)
		}
		expired, err := st.Expire(ctx, now)
		if err != nil && ctx.Err() == nil {
			log.Error("expiry", "err", err)
		}
		if expired > 0 {
			log.Info("expired", "rows", expired)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// healthURL derives the local health check URL from a listen address such as ":8080".
func healthURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("listen address %q: %w", listen, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

func healthcheck(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	def, err := healthURL(envOr("SMOKEMTR_LISTEN", defaultListen))
	if err != nil {
		return err
	}
	url := fs.String("url", def, "health endpoint to query")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(*url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", *url, resp.Status)
	}
	return nil
}

func checkConfig(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", envOr("SMOKEMTR_CONFIG", defaultConfig), "config file or directory (env SMOKEMTR_CONFIG)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadOS(*path)
	if err != nil {
		return err
	}
	for _, w := range cfg.Warnings {
		fmt.Fprintln(stderr, w)
	}
	return cfg.WriteTree(stdout)
}

func pingCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ping", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: smokemtr ping [flags] <host>")
		fs.PrintDefaults()
	}
	var o probe.PingOptions
	fs.IntVar(&o.Count, "c", 20, "echo requests")
	fs.DurationVar(&o.Interval, "i", time.Second, "interval between requests (at least 10ms)")
	fs.DurationVar(&o.Timeout, "W", time.Second, "timeout per reply")
	fs.BoolVar(&o.IPv6, "6", false, "use IPv6 (as FPing6)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("ping: want exactly one host")
	}
	// Zero would mean the default in PingOptions.
	if o.Count < 1 || o.Interval <= 0 || o.Timeout <= 0 {
		return errors.New("ping: -c, -i and -W must be positive")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := probe.Ping(ctx, fs.Arg(0), o)
	if err != nil && r.Sent == 0 {
		return err
	}
	writePing(stdout, r)
	if err != nil {
		return err
	}
	if len(r.RTTs) == 0 {
		return fmt.Errorf("%s: no replies", r.Host)
	}
	return nil
}

// writePing prints a ping run like SmokePing would store it.
func writePing(w io.Writer, r probe.PingResult) {
	fmt.Fprintf(w, "%s (%s): %d sent, %d received, %d lost (%.0f %%)\n",
		r.Host, r.Addr, r.Sent, len(r.RTTs), r.Loss(), float64(r.Loss())/float64(max(r.Sent, 1))*100)
	if r.SendErr != nil {
		fmt.Fprintf(w, "send error: %v\n", r.SendErr)
	}
	if len(r.RTTs) == 0 {
		return
	}
	ms := func(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d)/float64(time.Millisecond)) }
	fmt.Fprintf(w, "median %s ms, min %s ms, max %s ms\nrtt ms:", ms(r.RTTs[len(r.RTTs)/2]), ms(r.RTTs[0]), ms(r.RTTs[len(r.RTTs)-1]))
	for _, d := range r.RTTs {
		fmt.Fprint(w, " ", ms(d))
	}
	fmt.Fprintln(w)
}
