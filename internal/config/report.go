package config

import (
	"fmt"
	"io"
	"strings"
)

// WriteTree prints the target tree, one line per target, indented by depth.
// Measured targets show host, probe, pings, step and trace setting; groups
// show their menu name. The output is stable: check-config's golden test
// compares it.
func (c *Config) WriteTree(w io.Writer) error {
	var sb strings.Builder
	for t := range c.Targets.All() {
		sb.WriteString(strings.Repeat("  ", t.Depth))
		sb.WriteString(describe(t))
		sb.WriteByte('\n')
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

func describe(t *Target) string {
	path := t.Path
	if path == "" {
		path = "/"
	}
	switch {
	case t.HostRefs != nil:
		return fmt.Sprintf("%s  multi-host %s", path, strings.Join(t.HostRefs, " "))
	case t.Measured():
		s := fmt.Sprintf("%s  %s  %s  pings %d  step %d  trace %s", path, t.Host, t.Probe.Name, t.Pings, t.Step, traceText(t.Trace))
		if t.Unsupported {
			s += "  unsupported"
		}
		return s
	}
	return fmt.Sprintf("%s  %s", path, t.Menu)
}

func traceText(trace string) string {
	if trace == "" {
		return "unset"
	}
	return trace
}
