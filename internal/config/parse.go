package config

import (
	"bytes"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// maxIncludeDepth limits how deep @include may nest.
const maxIncludeDepth = 16

// Sections that hold table rows (RRA definitions, graph ranges).
var tableSections = []string{"Database", "Presentation"}

var (
	sectionRe = regexp.MustCompile(`^\*\*\*\s*(\w+)\s*\*\*\*$`)
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	varRe     = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*=(.*)$`)
)

// parser reads files into a list of sections. Includes are textual: the
// parser state (current section and subsection) flows into and out of an
// included file.
type parser struct {
	fsys     fs.FS
	show     func(name string) string // file name as shown in positions; nil means as is
	sections []*Node
	stack    []*Node // stack[0] is the current section, stack[i] its open subsection of depth i
	warnings []Warning
	open     []string // files being read, outermost first
}

func newParser(fsys fs.FS, show func(string) string) *parser { return &parser{fsys: fsys, show: show} }

func (p *parser) display(name string) string {
	if p.show == nil {
		return name
	}
	return p.show(name)
}

// fsError shows the path of an fs error the way positions show file names.
func (p *parser) fsError(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok && p.show != nil {
		pe.Path = p.show(pe.Path)
	}
	return err
}

// file parses the named file. from is the position of the @include line, or
// the zero Pos for a file named by the caller.
func (p *parser) file(name string, from Pos) error {
	name = path.Clean(name)
	if i := slices.Index(p.open, name); i >= 0 {
		var chain []string
		for _, f := range append(slices.Clone(p.open[i:]), name) {
			chain = append(chain, p.display(f))
		}
		return errorf(from, "include cycle: %s", strings.Join(chain, " -> "))
	}
	if len(p.open) >= maxIncludeDepth {
		return errorf(from, "includes nested deeper than %d levels", maxIncludeDepth)
	}
	data, err := fs.ReadFile(p.fsys, name)
	if err != nil {
		err = p.fsError(err)
		if from.File == "" {
			return err
		}
		return errorf(from, "include: %w", err)
	}
	p.open = append(p.open, name)
	defer func() { p.open = p.open[:len(p.open)-1] }()

	text := string(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF")))
	shown := p.display(name)
	return forEachLine(text, func(line int, s string) error {
		return p.line(Pos{File: shown, Line: line}, s)
	})
}

// forEachLine calls fn for every logical line: continuations joined, trimmed,
// blank lines and comments dropped. The line number is that of the first
// physical line.
func forEachLine(text string, fn func(line int, s string) error) error {
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		first := i + 1
		s := strings.TrimRight(lines[i], " \t\r")
		if t := strings.TrimLeft(s, " \t"); t == "" || t[0] == '#' {
			continue
		}
		for strings.HasSuffix(s, `\`) {
			s = strings.TrimRight(strings.TrimSuffix(s, `\`), " \t")
			next := ""
			if i+1 < len(lines) {
				i++
				next = strings.Trim(lines[i], " \t\r")
			}
			s += " " + next
			s = strings.TrimRight(s, " \t")
		}
		if err := fn(first, strings.TrimSpace(s)); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) line(pos Pos, s string) error {
	switch {
	case s == "":
		return nil
	case s[0] == '@':
		return p.directive(pos, s)
	case strings.HasPrefix(s, "***"):
		return p.section(pos, s)
	case s[0] == '+':
		return p.subsection(pos, s)
	}
	if m := varRe.FindStringSubmatch(s); m != nil {
		return p.variable(pos, m[1], strings.TrimSpace(m[2]))
	}
	return p.row(pos, s)
}

func (p *parser) directive(pos Pos, s string) error {
	rest, ok := strings.CutPrefix(s, "@include")
	if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		p.warn(pos, "unsupported directive %q ignored", strings.Fields(s)[0])
		return nil
	}
	target := strings.TrimSpace(rest)
	if target == "" {
		return errorf(pos, "@include without a path")
	}
	if strings.HasPrefix(target, "/") {
		target = strings.TrimLeft(target, "/")
	} else {
		target = path.Join(path.Dir(p.open[len(p.open)-1]), target)
	}
	return p.file(target, pos)
}

func (p *parser) section(pos Pos, s string) error {
	m := sectionRe.FindStringSubmatch(s)
	if m == nil {
		return errorf(pos, "malformed section header %q", s)
	}
	for _, sec := range p.sections {
		if sec.Name == m[1] {
			return errorf(pos, "section %q already defined at %s", m[1], sec.Pos)
		}
	}
	n := &Node{Name: m[1], Pos: pos}
	p.sections = append(p.sections, n)
	p.stack = []*Node{n}
	return nil
}

func (p *parser) subsection(pos Pos, s string) error {
	rest := strings.TrimLeft(s, "+")
	depth := len(s) - len(rest)
	name := strings.TrimSpace(rest)
	if !nameRe.MatchString(name) {
		return errorf(pos, "invalid subsection name %q", name)
	}
	if len(p.stack) == 0 {
		return errorf(pos, "subsection %q before the first section", name)
	}
	if depth > len(p.stack) {
		return errorf(pos, "subsection %q has depth %d, more than one below the current depth %d", name, depth, len(p.stack)-1)
	}
	parent := p.stack[depth-1]
	if dup := parent.Child(name); dup != nil {
		return errorf(pos, "subsection %q already defined at %s", name, dup.Pos)
	}
	n := &Node{Name: name, Depth: depth, Pos: pos, Parent: parent}
	parent.Children = append(parent.Children, n)
	p.stack = append(p.stack[:depth], n)
	return nil
}

func (p *parser) variable(pos Pos, key, value string) error {
	if len(p.stack) == 0 {
		return errorf(pos, "variable %q before the first section", key)
	}
	n := p.current()
	for i, v := range n.Vars {
		if v.Key == key {
			p.warn(pos, "%s set again, the last value wins (first set at %s)", key, v.Pos)
			n.Vars[i] = Var{Key: key, Value: value, Pos: pos}
			return nil
		}
	}
	n.Vars = append(n.Vars, Var{Key: key, Value: value, Pos: pos})
	return nil
}

func (p *parser) row(pos Pos, s string) error {
	if len(p.stack) == 0 {
		return errorf(pos, "table row before the first section: %q", s)
	}
	if !slices.Contains(tableSections, p.stack[0].Name) {
		p.warn(pos, "table row in section %s ignored: %q", p.stack[0].Name, s)
	}
	n := p.current()
	n.Rows = append(n.Rows, Row{Text: s, Fields: splitFields(s), Pos: pos})
	return nil
}

func (p *parser) current() *Node { return p.stack[len(p.stack)-1] }

func (p *parser) warn(pos Pos, format string, args ...any) {
	p.warnings = append(p.warnings, newWarning(pos, format, args...))
}

// splitFields splits s on whitespace; a double-quoted string is one field
// without its quotes. An unterminated quote runs to the end of the line.
func splitFields(s string) []string {
	var fields []string
	var cur strings.Builder
	inField, inQuote := false, false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			inField = true
		case !inQuote && (r == ' ' || r == '\t'):
			if inField {
				fields = append(fields, cur.String())
				cur.Reset()
				inField = false
			}
		default:
			cur.WriteRune(r)
			inField = true
		}
	}
	if inField {
		fields = append(fields, cur.String())
	}
	return fields
}
