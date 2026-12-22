package config

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// mapFS builds a file system from path/content pairs.
func mapFS(files map[string]string) fs.FS {
	m := fstest.MapFS{}
	for name, content := range files {
		m[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return m
}

// dump renders sections compactly: "[Name]" per section, "++name" per
// subsection, each followed by " key=value" per variable and " row: f1|f2" per
// table row.
func dump(sections []*Node) string {
	var sb strings.Builder
	var walk func(n *Node)
	walk = func(n *Node) {
		if n.Depth == 0 {
			fmt.Fprintf(&sb, "[%s]\n", n.Name)
		} else {
			fmt.Fprintf(&sb, "%s%s\n", strings.Repeat("+", n.Depth), n.Name)
		}
		for _, v := range n.Vars {
			fmt.Fprintf(&sb, " %s=%s\n", v.Key, v.Value)
		}
		for _, r := range n.Rows {
			fmt.Fprintf(&sb, " row: %s\n", strings.Join(r.Fields, "|"))
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	for _, s := range sections {
		walk(s)
	}
	return sb.String()
}

func parseFiles(files map[string]string) ([]*Node, []Warning, error) {
	p := newParser(mapFS(files), nil)
	err := p.file("main", Pos{})
	return p.sections, p.warnings, err
}

func warningTexts(ws []Warning) []string {
	var out []string
	for _, w := range ws {
		out = append(out, w.String())
	}
	return out
}

func TestParseLines(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		want  string   // dump of the result
		warns []string // exact warnings
	}{
		{
			name: "comments and blank lines",
			in:   "# top\n\n*** General ***\n  # indented comment\n\t# tab comment\nowner = me\n",
			want: "[General]\n owner=me\n",
		},
		{
			name: "hash inside a value belongs to the value",
			in:   "*** Presentation ***\ncolor = #ff0000\nbg=#fff # not a comment\n",
			want: "[Presentation]\n color=#ff0000\n bg=#fff # not a comment\n",
		},
		{
			name: "continuation",
			in:   "*** General ***\nremark = Welcome \\\n         to the site\nnext = 1\n",
			want: "[General]\n remark=Welcome to the site\n next=1\n",
		},
		{
			name: "chained continuation",
			in:   "*** General ***\nremark = a \\\n   b \\\n\tc\\\nd\n",
			want: "[General]\n remark=a b c d\n",
		},
		{
			name: "continuation keeps hash and ignores trailing blanks after the backslash",
			in:   "*** General ***\nx = a \\  \n  #b\n",
			want: "[General]\n x=a #b\n",
		},
		{
			name: "comment ending in a backslash is not continued",
			in:   "*** General ***\n# note \\\nx = 1\n",
			want: "[General]\n x=1\n",
		},
		{
			name: "backslash at end of file is dropped",
			in:   "*** General ***\nx = 1 \\",
			want: "[General]\n x=1\n",
		},
		{
			name: "CRLF",
			in:   "*** General ***\r\nowner = me\r\nremark = a \\\r\n  b\r\n\r\n",
			want: "[General]\n owner=me\n remark=a b\n",
		},
		{
			name: "tabs as whitespace",
			in:   "***\tGeneral\t***\n\towner\t=\tme\t\n",
			want: "[General]\n owner=me\n",
		},
		{
			name: "byte order mark",
			in:   "\xEF\xBB\xBF*** General ***\nx = 1\n",
			want: "[General]\n x=1\n",
		},
		{
			name: "section name with surrounding blanks or none",
			in:   "***General***\n*** Alerts   ***\n",
			want: "[General]\n[Alerts]\n",
		},
		{
			name: "subsections with and without space",
			in:   "*** Targets ***\n+ a\n++b\n+++ c\n+d\n+ e-1_x\nk = v\n",
			want: "[Targets]\n+a\n++b\n+++c\n+d\n+e-1_x\n k=v\n",
		},
		{
			name: "split on the first equals sign",
			in:   "*** Targets ***\nurl = http://x/?a=b\nsorter=Max(entries=>5)\nempty =\n",
			want: "[Targets]\n url=http://x/?a=b\n sorter=Max(entries=>5)\n empty=\n",
		},
		{
			name: "no spaces around equals",
			in:   "*** Slaves ***\nsecrets=/etc/smokeping/smokeping_secrets\n",
			want: "[Slaves]\n secrets=/etc/smokeping/smokeping_secrets\n",
		},
		{
			name:  "repeated key: last wins with a warning",
			in:    "*** General ***\nx = 1\ny = 2\nx = 3\n",
			want:  "[General]\n x=3\n y=2\n",
			warns: []string{"main:4: warning: x set again, the last value wins (first set at main:2)"},
		},
		{
			name: "table rows in Database",
			in:   "*** Database ***\nstep = 300\n\nAVERAGE  0.5  12  4320\n    MIN\t0.5 12 4320\n",
			want: "[Database]\n step=300\n row: AVERAGE|0.5|12|4320\n row: MIN|0.5|12|4320\n",
		},
		{
			name: "table rows in Presentation subsections with quoted fields",
			in:   "*** Presentation ***\n+ detail\n\"Last 3 Hours\"    3h\n\"Last 30 Hours\"   30h\n",
			want: "[Presentation]\n+detail\n row: Last 3 Hours|3h\n row: Last 30 Hours|30h\n",
		},
		{
			name:  "table row elsewhere warns and is kept",
			in:    "*** Targets ***\n+ a\nstray words here\n",
			want:  "[Targets]\n+a\n row: stray|words|here\n",
			warns: []string{`main:3: warning: table row in section Targets ignored: "stray words here"`},
		},
		{
			name:  "unsupported directive",
			in:    "*** General ***\n@define x y\n@includefoo\nz = 1\n",
			want:  "[General]\n z=1\n",
			warns: []string{`main:2: warning: unsupported directive "@define" ignored`, `main:3: warning: unsupported directive "@includefoo" ignored`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sections, warns, err := parseFiles(map[string]string{"main": tt.in})
			if err != nil {
				t.Fatal(err)
			}
			if got := dump(sections); got != tt.want {
				t.Errorf("tree:\n%s\nwant:\n%s", got, tt.want)
			}
			if got := warningTexts(warns); !slices.Equal(got, tt.warns) {
				t.Errorf("warnings = %q, want %q", got, tt.warns)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string // exact error text
	}{
		{"variable before section", "# c\n\nx = 1\n", "main:3: variable \"x\" before the first section"},
		{"table row before section", "AVERAGE 0.5 1 1\n", `main:1: table row before the first section: "AVERAGE 0.5 1 1"`},
		{"subsection before section", "+ a\n", `main:1: subsection "a" before the first section`},
		{"depth jump", "*** Targets ***\n+ a\n+++ b\n", `main:3: subsection "b" has depth 3, more than one below the current depth 1`},
		{"depth jump from section", "*** Targets ***\n++ a\n", `main:2: subsection "a" has depth 2, more than one below the current depth 0`},
		{"depth jump after going back up", "*** Targets ***\n+ a\n++ b\n+ c\n+++ d\n", `main:5: subsection "d" has depth 3, more than one below the current depth 1`},
		{"duplicate sibling", "*** Targets ***\n+ a\n++ x\n++ x\n", `main:4: subsection "x" already defined at main:3`},
		{"duplicate sibling at top", "*** Targets ***\n+ a\n+ a\n", `main:3: subsection "a" already defined at main:2`},
		{"duplicate section", "*** General ***\n*** General ***\n", `main:2: section "General" already defined at main:1`},
		{"malformed section", "*** General\n", `main:1: malformed section header "*** General"`},
		{"invalid subsection name", "*** Targets ***\n+ a b\n", `main:2: invalid subsection name "a b"`},
		{"empty subsection name", "*** Targets ***\n+\n", `main:2: invalid subsection name ""`},
		{"include without path", "@include\n", "main:1: @include without a path"},
		{"error position of a continued line", "*** Targets ***\n+ a \\\n  b\n", `main:2: invalid subsection name "a b"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseFiles(map[string]string{"main": tt.in})
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSameChildNameUnderDifferentParents(t *testing.T) {
	sections, _, err := parseFiles(map[string]string{"main": "*** Targets ***\n+ a\n++ x\n+ b\n++ x\n"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := dump(sections), "[Targets]\n+a\n++x\n+b\n++x\n"; got != want {
		t.Errorf("tree:\n%s", got)
	}
}

func TestParsePositions(t *testing.T) {
	sections, _, err := parseFiles(map[string]string{"main": "*** Targets ***\nprobe = FPing\nremark = a \\\n b \\\n c\n+ x\nhost = h\n"})
	if err != nil {
		t.Fatal(err)
	}
	sec := sections[0]
	checks := map[string]int{"section": sec.Pos.Line, "probe": sec.Vars[0].Pos.Line, "remark": sec.Vars[1].Pos.Line, "sub": sec.Children[0].Pos.Line, "host": sec.Children[0].Vars[0].Pos.Line}
	want := map[string]int{"section": 1, "probe": 2, "remark": 3, "sub": 6, "host": 7}
	for k, w := range want {
		if checks[k] != w {
			t.Errorf("line of %s = %d, want %d", k, checks[k], w)
		}
	}
	if got := sec.Vars[1].Pos.String(); got != "main:3" {
		t.Errorf("Pos.String() = %q", got)
	}
}

func TestSplitFields(t *testing.T) {
	tests := map[string][]string{
		`AVERAGE  0.5  12  4320`:   {"AVERAGE", "0.5", "12", "4320"},
		`"Last 3 Hours"    3h`:     {"Last 3 Hours", "3h"},
		"a\t\"b  c\"\td":           {"a", "b  c", "d"},
		`"" x`:                     {"", "x"},
		`pre"fix ed" tail`:         {"prefix ed", "tail"},
		`"unterminated quote here`: {"unterminated quote here"},
		``:                         nil,
	}
	for in, want := range tests {
		if got := splitFields(in); !slices.Equal(got, want) {
			t.Errorf("splitFields(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIncludes(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		want    string
		wantErr string
	}{
		{
			name: "relative to the including file",
			files: map[string]string{
				"main":  "*** General ***\n@include sub/a\nlast = 1\n",
				"sub/a": "x = 1\n@include b\n@include ../top\n",
				"sub/b": "y = 2\n",
				"top":   "z = 3\n",
			},
			want: "[General]\n x=1\n y=2\n z=3\n last=1\n",
		},
		{
			name: "absolute paths start at the root of the file system",
			files: map[string]string{
				"main":             "*** General ***\n@include /config/pathnames\n",
				"config/pathnames": "datadir = /data\n",
			},
			want: "[General]\n datadir=/data\n",
		},
		{
			name: "included file continues the current subsection, and the state flows back out",
			files: map[string]string{
				"main": "*** Targets ***\n+ a\n@include inc\nafter = 1\n",
				"inc":  "in = 1\n++ b\nb = 2\n",
			},
			want: "[Targets]\n+a\n in=1\n++b\n b=2\n after=1\n",
		},
		{
			name: "include before the first section",
			files: map[string]string{
				"main": "@include inc\n",
				"inc":  "*** General ***\nx = 1\n",
			},
			want: "[General]\n x=1\n",
		},
		{
			name:    "missing file",
			files:   map[string]string{"main": "*** General ***\n\n@include nothing\n"},
			wantErr: "main:3: include: open nothing: file does not exist",
		},
		{
			name:    "self include",
			files:   map[string]string{"main": "@include main\n"},
			wantErr: "main:1: include cycle: main -> main",
		},
		{
			name: "cycle through two files",
			files: map[string]string{
				"main": "*** General ***\n@include a\n",
				"a":    "@include b\n",
				"b":    "x = 1\n@include a\n",
			},
			wantErr: "b:2: include cycle: a -> b -> a",
		},
		{
			name: "cycle through a differently spelled path",
			files: map[string]string{
				"main": "@include d/../main\n",
			},
			wantErr: "main:1: include cycle: main -> main",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sections, _, err := parseFiles(tt.files)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := dump(sections); got != tt.want {
				t.Errorf("tree:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestIncludePositionsNameTheIncludedFile(t *testing.T) {
	sections, _, err := parseFiles(map[string]string{"main": "*** General ***\n@include sub/a\n", "sub/a": "\n\nx = 1\n"})
	if err != nil {
		t.Fatal(err)
	}
	if got := sections[0].Vars[0].Pos.String(); got != "sub/a:3" {
		t.Errorf("Pos = %q, want sub/a:3", got)
	}
}

func TestIncludeDepthLimit(t *testing.T) {
	chain := func(n int) map[string]string {
		files := map[string]string{}
		for i := 0; i < n; i++ {
			files[fmt.Sprintf("f%d", i)] = fmt.Sprintf("@include f%d\n", i+1)
		}
		files[fmt.Sprintf("f%d", n)] = "*** General ***\n"
		return files
	}
	// main is depth 1, so f0..f14 plus main is 16 files.
	files := chain(14)
	files["main"] = "@include f0\n"
	if _, _, err := parseFiles(files); err != nil {
		t.Errorf("16 nested files: %v", err)
	}
	files = chain(15)
	files["main"] = "@include f0\n"
	_, _, err := parseFiles(files)
	if err == nil || !strings.Contains(err.Error(), "includes nested deeper than 16 levels") {
		t.Errorf("17 nested files: error = %v", err)
	}
}

func TestErrorUnwrap(t *testing.T) {
	_, _, err := parseFiles(map[string]string{"main": "@include nothing\n"})
	var ce *Error
	if !errors.As(err, &ce) || ce.Pos != (Pos{File: "main", Line: 1}) {
		t.Errorf("error %v: want *Error at main:1", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %v: want fs.ErrNotExist in the chain", err)
	}
}
