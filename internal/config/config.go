package config

import (
	"errors"
	"maps"
	"slices"
	"strconv"
)

// SmokePing's defaults for the Database section.
const (
	DefaultStep  = 300
	DefaultPings = 20
)

// Probe types SmokeMTR knows. Pinger types measure a target's latency; MTR is
// the trace probe.
var (
	pingerTypes = []string{"FPing", "FPing6", "DNS", "TCPPing", "Curl"}
	traceType   = "MTR"
	httpType    = "Curl"
)

var knownSections = []string{"General", "Alerts", "Database", "Presentation", "Probes", "Slaves", "Targets"}

// Config is a loaded configuration.
type Config struct {
	Sections []*Node // generic view of every section, in file order
	Warnings []Warning
	General  map[string]string // all General variables, including those of included pathnames
	Database Database
	Probes   []*Probe // in file order; derived probes follow their parent
	Targets  *Target  // the root of the target tree, path ""

	byPath map[string]*Target
}

// Section returns the generic section with the given name, or nil.
func (c *Config) Section(name string) *Node {
	for _, s := range c.Sections {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// Probe returns the probe (derived or not) with the given name, or nil.
func (c *Config) Probe(name string) *Probe {
	for _, p := range c.Probes {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// Database holds the Database section. Pos is the zero Pos if the section is
// missing.
type Database struct {
	Step  int // seconds between probe runs
	Pings int // pings per run
	RRAs  []Row
	Pos   Pos
}

// Probe is a probe defined in the Probes section. "+ Name" defines a probe of
// type Name; "++ Sub" below it defines a derived probe of the same type that
// inherits the variables of its parent.
type Probe struct {
	Name   string
	Type   string
	Parent *Probe
	Pos    Pos
	Vars   map[string]string // own variables over the parent's
	Pings  int               // 0 if not set
	Step   int               // 0 if not set
}

// Known reports whether SmokeMTR recognises the probe's type, including
// latency probes whose implementation is planned.
func (p *Probe) Known() bool { return p.pinger() || p.Type == traceType }

func (p *Probe) pinger() bool { return slices.Contains(pingerTypes, p.Type) }

// CanPing reports whether the scheduler can run this probe for latency
// measurements. Derived probes use their parent's type.
func (p *Probe) CanPing() bool { return p.Type == "FPing" || p.Type == "FPing6" || p.Type == httpType }

type builder struct {
	cfg    *Config
	errs   []error
	refs   []multiRef
	probes map[string]*Probe
	warned map[Warning]bool // by warnOnce
}

func (b *builder) warn(pos Pos, format string, args ...any) {
	b.cfg.Warnings = append(b.cfg.Warnings, newWarning(pos, format, args...))
}

// warnOnce warns unless the same warning was given before: a bad value that
// many targets inherit is reported once.
func (b *builder) warnOnce(pos Pos, format string, args ...any) {
	if w := newWarning(pos, format, args...); !b.warned[w] {
		b.warned[w] = true
		b.cfg.Warnings = append(b.cfg.Warnings, w)
	}
}

func (b *builder) fail(pos Pos, format string, args ...any) {
	b.errs = append(b.errs, errorf(pos, format, args...))
}

// build interprets the parsed sections.
func build(sections []*Node, warnings []Warning) (*Config, error) {
	b := &builder{
		cfg:    &Config{Sections: sections, Warnings: warnings, General: map[string]string{}},
		probes: map[string]*Probe{},
		warned: map[Warning]bool{},
	}
	for _, s := range sections {
		if !slices.Contains(knownSections, s.Name) {
			b.warn(s.Pos, "unknown section %s ignored", s.Name)
		}
	}
	if g := b.cfg.Section("General"); g != nil {
		for _, v := range g.Vars {
			b.cfg.General[v.Key] = v.Value
		}
	}
	b.database(b.cfg.Section("Database"))
	if n := b.cfg.Section("Probes"); n != nil {
		b.probeSection(n)
	}
	if n := b.cfg.Section("Targets"); n != nil {
		b.targetTree(n)
	} else {
		b.errs = append(b.errs, errors.New("no Targets section"))
	}
	if len(b.errs) > 0 {
		return nil, errors.Join(b.errs...)
	}
	return b.cfg, nil
}

// positive parses a variable as an integer greater than zero.
func (b *builder) positive(v Var) (int, bool) {
	n, err := strconv.Atoi(v.Value)
	if err != nil || n < 1 {
		b.fail(v.Pos, "%s must be a positive integer, got %q", v.Key, v.Value)
		return 0, false
	}
	return n, true
}

func (b *builder) database(n *Node) {
	d := Database{Step: DefaultStep, Pings: DefaultPings}
	if n != nil {
		d.Pos, d.RRAs = n.Pos, n.Rows
		for _, v := range n.Vars {
			switch v.Key {
			case "step":
				if x, ok := b.positive(v); ok {
					d.Step = x
				}
			case "pings":
				if x, ok := b.positive(v); ok {
					d.Pings = x
				}
			}
		}
	}
	b.cfg.Database = d
}

func (b *builder) probeSection(sec *Node) {
	for _, v := range sec.Vars {
		b.warn(v.Pos, "variable %s outside a probe ignored", v.Key)
	}
	for _, c := range sec.Children {
		b.probe(c, nil)
	}
}

func (b *builder) probe(n *Node, parent *Probe) {
	p := &Probe{Name: n.Name, Type: n.Name, Parent: parent, Pos: n.Pos, Vars: map[string]string{}}
	if parent != nil {
		p.Type, p.Pings, p.Step = parent.Type, parent.Pings, parent.Step
		maps.Copy(p.Vars, parent.Vars)
	}
	for _, v := range n.Vars {
		p.Vars[v.Key] = v.Value
		switch v.Key {
		case "pings":
			p.Pings, _ = b.positive(v)
		case "step":
			p.Step, _ = b.positive(v)
		}
	}
	if prev := b.probes[p.Name]; prev != nil {
		b.fail(n.Pos, "probe %s already defined at %s", p.Name, prev.Pos)
		return
	}
	b.probes[p.Name] = p
	b.cfg.Probes = append(b.cfg.Probes, p)
	if parent == nil && !p.Known() {
		b.warn(n.Pos, "unknown probe type %s, targets using it are unsupported", p.Name)
	}
	for _, c := range n.Children {
		b.probe(c, p)
	}
}
