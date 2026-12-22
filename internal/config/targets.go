package config

import (
	"cmp"
	"iter"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// targetKeys are the variables that make sense in the Targets section. Others
// produce a warning.
var targetKeys = []string{
	"probe", "menu", "title", "remark", "host", "hide", "alerts", "alertee", "slaves",
	"menuextra", "nomasterpoll", "parents", "trace", "pings", "lookup", "server", "port",
	"url", "timeout", "packetsize", "urlformat", "agent", "extraargs",
}

// localKeys are not inherited by descendants; every other variable is.
var localKeys = []string{"menu", "title", "remark", "host", "hide"}

// Target is a node of the target tree: the Targets section is the root, each
// "+ name" a child.
type Target struct {
	ID     string // the node's name; "" for the root
	Path   string // names joined by "/", e.g. "ISP/decix"; "" for the root
	Depth  int    // 0 for the root
	Parent *Target
	Pos    Pos

	Children []*Target

	Menu   string // defaults to ID
	Title  string // defaults to Menu
	Remark string
	Host   string
	Hide   bool

	// HostRefs is set instead of a measurement if Host starts with "/": the
	// space-separated target paths of a multi-host graph, as written.
	HostRefs []string

	Vars map[string]string // set on this node
	Eff  map[string]string // effective: inherited variables overridden by Vars

	// The following are set for measured targets only.
	Probe       *Probe
	Pings, Step int
	Unsupported bool // SmokeMTR cannot run the probe: its type, or a bad variable
	IPv6        bool // measure over IPv6: FPing6, or Curl with extraargs -6

	// URL, Timeout (per request) and Agent ("" for the probe's default) are
	// set for Curl targets only; see HTTP.
	URL     string
	Timeout time.Duration
	Agent   string

	// Trace is the effective value of "trace": "" if never set, "none" if
	// traces are off, otherwise the name of an MTR probe (TraceProbe).
	Trace      string
	TraceProbe *Probe
}

// Measured reports whether the target has a host of its own to measure, as
// opposed to a group or a multi-host graph.
func (t *Target) Measured() bool { return t.Host != "" && t.HostRefs == nil }

// HTTP reports whether the target is measured with HTTP requests (probe type
// Curl) instead of pings.
func (t *Target) HTTP() bool { return t.Probe != nil && t.Probe.Type == httpType }

// All iterates over the target and its descendants in tree order (parents
// before children, in file order).
func (t *Target) All() iter.Seq[*Target] {
	return func(yield func(*Target) bool) { t.walk(yield) }
}

func (t *Target) walk(yield func(*Target) bool) bool {
	if !yield(t) {
		return false
	}
	for _, c := range t.Children {
		if !c.walk(yield) {
			return false
		}
	}
	return true
}

// Target returns the target with the given path ("" is the root), or nil.
func (c *Config) Target(path string) *Target { return c.byPath[path] }

// Measured iterates over the targets with a host to measure, in tree order.
func (c *Config) Measured() iter.Seq[*Target] {
	return func(yield func(*Target) bool) {
		for t := range c.Targets.All() {
			if t.Measured() && !yield(t) {
				return
			}
		}
	}
}

type multiRef struct {
	ref string
	pos Pos
}

func (b *builder) targetTree(sec *Node) {
	b.cfg.byPath = map[string]*Target{}
	b.cfg.Targets = b.target(sec, nil)
	for _, r := range b.refs {
		switch t := b.cfg.byPath[strings.Trim(r.ref, "/")]; {
		case t == nil:
			b.warn(r.pos, "multi-host reference %s: no such target", r.ref)
		case !t.Measured():
			b.warn(r.pos, "multi-host reference %s: not a measured target", r.ref)
		}
	}
}

func (b *builder) target(n *Node, parent *Target) *Target {
	t := &Target{Pos: n.Pos, Vars: map[string]string{}, Eff: map[string]string{}}
	if parent != nil {
		t.ID, t.Path, t.Depth, t.Parent = n.Name, n.Name, parent.Depth+1, parent
		if parent.Path != "" {
			t.Path = parent.Path + "/" + n.Name
		}
		maps.Copy(t.Eff, parent.Eff)
		for _, k := range localKeys {
			delete(t.Eff, k)
		}
	}
	b.cfg.byPath[t.Path] = t
	for _, v := range n.Vars {
		t.Vars[v.Key] = v.Value
		t.Eff[v.Key] = v.Value
		b.checkVar(v)
	}
	t.Menu = cmp.Or(t.Vars["menu"], t.ID)
	t.Title = cmp.Or(t.Vars["title"], t.Menu)
	t.Remark, t.Host = t.Vars["remark"], t.Vars["host"]
	t.Hide = slices.Contains([]string{"yes", "true", "1"}, strings.ToLower(t.Vars["hide"]))
	t.Trace = t.Eff["trace"]
	t.TraceProbe = b.probes[t.Trace]

	if strings.HasPrefix(t.Host, "/") {
		t.HostRefs = strings.Fields(t.Host)
		t.Trace, t.TraceProbe = "", nil // inherited, but there is no route to trace
		hostPos := n.Pos
		for _, v := range n.Vars {
			if v.Key == "host" {
				hostPos = v.Pos
			}
		}
		for _, r := range t.HostRefs {
			b.refs = append(b.refs, multiRef{r, hostPos})
		}
	} else if t.Host != "" {
		b.measure(t)
	}
	if parent != nil {
		parent.Children = append(parent.Children, t)
	}
	for _, c := range n.Children {
		b.target(c, t)
	}
	return t
}

// checkVar validates one variable where it is set, so that an error is
// reported once and not for every descendant that inherits the value.
func (b *builder) checkVar(v Var) {
	switch {
	case !slices.Contains(targetKeys, v.Key):
		b.warn(v.Pos, "unknown target variable %s", v.Key)
	case v.Key == "probe":
		if b.probes[v.Value] == nil {
			b.fail(v.Pos, "probe %q is not defined in the Probes section", v.Value)
		}
	case v.Key == "pings":
		b.positive(v)
	case v.Key == "trace" && v.Value != "none":
		switch p := b.probes[v.Value]; {
		case p == nil:
			b.fail(v.Pos, "trace %q: no such probe, want none or an MTR probe", v.Value)
		case p.Type != traceType:
			b.fail(v.Pos, "trace %q: probe is of type %s, want %s", v.Value, p.Type, traceType)
		}
	}
}

// measure sets the effective probe, pings and step of a target with a host.
func (b *builder) measure(t *Target) {
	name := t.Eff["probe"]
	if name == "" {
		b.fail(t.Pos, "target %q has a host but no probe", t.Path)
		return
	}
	t.Probe = b.probes[name]
	if t.Probe == nil {
		return // reported where the variable is set
	}
	t.Unsupported = !t.Probe.CanPing()
	t.Pings, t.Step = b.cfg.Database.Pings, b.cfg.Database.Step
	if t.Probe.Pings != 0 {
		t.Pings = t.Probe.Pings
	}
	if t.Probe.Step != 0 {
		t.Step = t.Probe.Step
	}
	if n, err := strconv.Atoi(t.Eff["pings"]); err == nil && n > 0 {
		t.Pings = n
	}
	t.IPv6 = t.Probe.Type == "FPing6"
	if t.HTTP() {
		b.curl(t)
	}
}

// SmokePing's Curl defaults, and the longest accepted timeout in seconds,
// which keeps the durations of a run from overflowing.
const (
	defaultURLFormat   = "http://%host%/"
	defaultHTTPTimeout = 10
	maxHTTPTimeout     = 3600
)

// curlVar returns a variable of a Curl target, the target's value over the
// probe's as in SmokePing, and where it is set: the position of the node, for
// warnings.
func curlVar(t *Target, key string) (string, Pos) {
	for n := t; n != nil; n = n.Parent {
		if v, ok := n.Vars[key]; ok {
			return v, n.Pos
		}
	}
	return t.Probe.Vars[key], t.Probe.Pos
}

// curl sets the fields of a Curl target. Bad values make it unsupported, not
// the config invalid: SmokePing's Curl accepts more than this probe does.
func (b *builder) curl(t *Target) {
	args, pos := curlVar(t, "extraargs")
	var ignored []string
	for _, a := range strings.Fields(args) {
		switch a {
		case "-4", "--ipv4":
			t.IPv6 = false
		case "-6", "--ipv6":
			t.IPv6 = true
		default:
			ignored = append(ignored, a)
		}
	}
	if ignored != nil {
		b.warnOnce(pos, "extraargs %q ignored, only -4 and -6 are supported", strings.Join(ignored, " "))
	}

	t.Agent, _ = curlVar(t, "agent")

	timeout := defaultHTTPTimeout
	if v, pos := curlVar(t, "timeout"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHTTPTimeout {
			b.warnOnce(pos, "timeout %q: want 1 to %d seconds, targets are unsupported", v, maxHTTPTimeout)
			t.Unsupported = true
		}
		timeout = n
	}
	t.Timeout = time.Duration(timeout) * time.Second

	format, pos := curlVar(t, "urlformat")
	if format == "" {
		format = defaultURLFormat
	}
	host := t.Host
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() {
		host = "[" + host + "]"
	}
	s := strings.ReplaceAll(format, "%host%", host)
	if u, err := url.Parse(s); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		b.warnOnce(pos, "urlformat %q: not an http or https URL with a host, targets are unsupported", format)
		t.Unsupported = true
		return
	}
	t.URL = s
}
