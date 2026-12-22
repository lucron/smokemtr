// Package config reads SmokePing configuration files (Config::Grammar syntax).
//
// The generic layer (Node, Var, Row) is a plain tree of sections and
// subsections as written in the files. The typed layer (Config, Database,
// Probe, Target) interprets it the way SmokeMTR needs it.
package config

import "fmt"

// Pos is a position in a configuration file. For continued lines Line is the
// first physical line.
type Pos struct {
	File string
	Line int
}

func (p Pos) String() string { return fmt.Sprintf("%s:%d", p.File, p.Line) }

// Warning is a problem that does not stop the configuration from loading.
type Warning struct {
	Pos Pos
	Msg string
}

func (w Warning) String() string { return fmt.Sprintf("%s: warning: %s", w.Pos, w.Msg) }

// Error is a configuration error with the position it was found at.
type Error struct {
	Pos Pos
	Err error
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %v", e.Pos, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

func errorf(pos Pos, format string, args ...any) *Error {
	return &Error{Pos: pos, Err: fmt.Errorf(format, args...)}
}

// Var is a "key = value" assignment.
type Var struct {
	Key   string
	Value string
	Pos   Pos
}

// Row is a table row: a line that is neither a variable nor a header.
type Row struct {
	Text   string   // the line, trimmed
	Fields []string // split on whitespace, a double-quoted string is one field
	Pos    Pos
}

// Node is a section (Depth 0, written "*** Name ***") or a subsection
// (Depth n, written with n plus signs).
type Node struct {
	Name     string
	Depth    int
	Pos      Pos
	Parent   *Node
	Vars     []Var // in file order; a repeated key keeps one entry holding the last value
	Rows     []Row
	Children []*Node
}

// Get returns the value of a variable set directly on the node.
func (n *Node) Get(key string) (string, bool) {
	for _, v := range n.Vars {
		if v.Key == key {
			return v.Value, true
		}
	}
	return "", false
}

// Child returns the subsection with the given name, or nil.
func (n *Node) Child(name string) *Node {
	for _, c := range n.Children {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func newWarning(pos Pos, format string, args ...any) Warning {
	return Warning{Pos: pos, Msg: fmt.Sprintf(format, args...)}
}
