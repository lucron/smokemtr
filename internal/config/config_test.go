package config

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// probesSection defines every probe the tests use.
const probesSection = `*** Probes ***
+ FPing
+ FPing6
+ DNS
pings = 5
step = 60
++ DNSBig
pings = 7
+++ DNSBigger
lookup = example.org
+ MTR
cycles = 10
`

// unknownProbe is a probe type SmokeMTR does not implement.
const unknownProbe = "+ EchoPingHttp\n"

// firstBodyLine is the line of the first line of a targets() body.
const firstBodyLine = 14

func loadText(text string) (*Config, error) {
	return Load(mapFS(map[string]string{"config": text}), "config")
}

func mustLoad(t *testing.T, text string) *Config {
	t.Helper()
	cfg, err := loadText(text)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// targets wraps a Targets section body with the standard probes.
func targets(body string) string {
	return probesSection + "*** Targets ***\n" + body
}

// targetsWithUnknownProbe is targets() with an extra probe of an unknown type.
func targetsWithUnknownProbe(body string) string {
	return probesSection + unknownProbe + "*** Targets ***\n" + body
}

var lineRe = regexp.MustCompile(`@(\d+)`)

// atLines replaces "@n" with the position of line n of a targets() body.
func atLines(s string) string {
	return lineRe.ReplaceAllStringFunc(s, func(m string) string {
		n, _ := strconv.Atoi(m[1:])
		return fmt.Sprintf("config:%d", firstBodyLine+n-1)
	})
}

func mustTarget(t *testing.T, cfg *Config, path string) *Target {
	t.Helper()
	tg := cfg.Target(path)
	if tg == nil {
		t.Fatalf("no target %q", path)
	}
	return tg
}

func TestInheritance(t *testing.T) {
	cfg := mustLoad(t, targets(`probe = FPing
alerts = a1
menuextra = x
menu = Root
title = Root title
remark = Root remark
host = /g/h
+ g
menu = Group
title = Group title
remark = Group remark
alertee = me
++ h
host = 192.0.2.1
+++ i
probe = DNS
alerts = a2
host = i.example
++ plain
host = 192.0.2.2
`))
	h := mustTarget(t, cfg, "g/h")
	if h.ID != "h" || h.Path != "g/h" || h.Depth != 2 || h.Parent != mustTarget(t, cfg, "g") {
		t.Errorf("h = %+v", h)
	}
	if h.Menu != "h" || h.Title != "h" || h.Remark != "" || h.Host != "192.0.2.1" {
		t.Errorf("menu, title, remark and host are not inherited: %q %q %q %q", h.Menu, h.Title, h.Remark, h.Host)
	}
	wantEff := map[string]string{"probe": "FPing", "alerts": "a1", "menuextra": "x", "alertee": "me", "host": "192.0.2.1"}
	if !mapsEqual(h.Eff, wantEff) {
		t.Errorf("h.Eff = %v, want %v", h.Eff, wantEff)
	}
	if !mapsEqual(h.Vars, map[string]string{"host": "192.0.2.1"}) {
		t.Errorf("h.Vars = %v", h.Vars)
	}

	i := mustTarget(t, cfg, "g/h/i")
	if i.Eff["probe"] != "DNS" || i.Eff["alerts"] != "a2" || i.Eff["alertee"] != "me" || i.Probe.Name != "DNS" {
		t.Errorf("i.Eff = %v", i.Eff)
	}
	for _, k := range localKeys {
		if k != "host" && i.Eff[k] != "" {
			t.Errorf("local key %s inherited: %q", k, i.Eff[k])
		}
	}
	if p := mustTarget(t, cfg, "g/plain"); p.Eff["probe"] != "FPing" {
		t.Errorf("plain.Eff = %v", p.Eff)
	}

	g := mustTarget(t, cfg, "g")
	if g.Menu != "Group" || g.Title != "Group title" || g.Remark != "Group remark" || g.Measured() {
		t.Errorf("g = %+v", g)
	}
	root := cfg.Targets
	if root != cfg.Target("") || root.Path != "" || root.ID != "" || root.Parent != nil || root.Menu != "Root" || root.Title != "Root title" {
		t.Errorf("root = %+v", root)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestMenuAndTitleDefaults(t *testing.T) {
	cfg := mustLoad(t, targets("probe = FPing\n+ a\n+ b\ntitle = Only title\n+ c\nmenu = Only menu\n"))
	for path, want := range map[string][2]string{"a": {"a", "a"}, "b": {"b", "Only title"}, "c": {"Only menu", "Only menu"}} {
		if tg := mustTarget(t, cfg, path); tg.Menu != want[0] || tg.Title != want[1] {
			t.Errorf("%s: menu %q title %q, want %q", path, tg.Menu, tg.Title, want)
		}
	}
}

func TestHide(t *testing.T) {
	cfg := mustLoad(t, targets("probe = FPing\n+ a\nhide = yes\n++ b\nhost = x\n+ c\nhide = no\n"))
	if !mustTarget(t, cfg, "a").Hide || mustTarget(t, cfg, "a/b").Hide || mustTarget(t, cfg, "c").Hide {
		t.Error("hide is local to the node that sets it, and yes means hidden")
	}
}

func TestProbes(t *testing.T) {
	cfg := mustLoad(t, targetsWithUnknownProbe("probe = FPing\n+ a\nhost = x\n"))
	var got []string
	for _, p := range cfg.Probes {
		got = append(got, p.Name+":"+p.Type)
	}
	want := []string{"FPing:FPing", "FPing6:FPing6", "DNS:DNS", "DNSBig:DNS", "DNSBigger:DNS", "MTR:MTR", "EchoPingHttp:EchoPingHttp"}
	if !slices.Equal(got, want) {
		t.Errorf("probes = %v, want %v", got, want)
	}
	big := cfg.Probe("DNSBigger")
	if big.Parent != cfg.Probe("DNSBig") || big.Parent.Parent != cfg.Probe("DNS") || big.Parent.Parent.Parent != nil {
		t.Error("parent chain")
	}
	// Derived probes inherit the parent's variables and may override them.
	wantVars := map[string]string{"pings": "7", "step": "60", "lookup": "example.org"}
	if !mapsEqual(big.Vars, wantVars) {
		t.Errorf("DNSBigger.Vars = %v, want %v", big.Vars, wantVars)
	}
	if big.Pings != 7 || big.Step != 60 || cfg.Probe("DNS").Pings != 5 || cfg.Probe("FPing").Pings != 0 {
		t.Errorf("probe pings/step: %d %d", big.Pings, big.Step)
	}
	if cfg.Probe("nothing") != nil {
		t.Error("Probe of an unknown name")
	}
	if !cfg.Probe("MTR").Known() || cfg.Probe("EchoPingHttp").Known() {
		t.Error("Known")
	}
}

func TestEffectivePingsAndStep(t *testing.T) {
	tests := []struct {
		name        string
		db          string
		targets     string
		path        string
		pings, step int
	}{
		{"database defaults", "", "probe = FPing\n+ a\nhost = x\n", "a", 20, 300},
		{"database values", "*** Database ***\nstep = 30\npings = 10\n", "probe = FPing\n+ a\nhost = x\n", "a", 10, 30},
		{"probe overrides database", "*** Database ***\nstep = 30\npings = 10\n", "probe = DNS\n+ a\nhost = x\n", "a", 5, 60},
		{"derived probe", "", "probe = DNSBig\n+ a\nhost = x\n", "a", 7, 60},
		{"target overrides probe", "", "probe = DNS\n+ a\nhost = x\npings = 3\n", "a", 3, 60},
		{"inherited target pings", "", "probe = DNS\npings = 4\n+ g\n++ a\nhost = x\n", "g/a", 4, 60},
		{"nearest target pings wins", "", "probe = DNS\npings = 4\n+ g\npings = 6\n++ a\nhost = x\n", "g/a", 6, 60},
		{"target pings over derived probe", "", "probe = DNSBig\n+ a\nhost = x\npings = 9\n", "a", 9, 60},
		{"step is not a target variable", "", "probe = FPing\n+ a\nhost = x\nstep = 10\n", "a", 20, 300},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := tt.db + probesSection + "*** Targets ***\n" + tt.targets
			cfg := mustLoad(t, text)
			if tg := mustTarget(t, cfg, tt.path); tg.Pings != tt.pings || tg.Step != tt.step {
				t.Errorf("pings %d step %d, want %d %d", tg.Pings, tg.Step, tt.pings, tt.step)
			}
		})
	}
}

func TestDatabase(t *testing.T) {
	cfg := mustLoad(t, "*** Targets ***\n")
	if d := cfg.Database; d.Step != 300 || d.Pings != 20 || d.RRAs != nil || d.Pos != (Pos{}) {
		t.Errorf("defaults: %+v", d)
	}
	cfg = mustLoad(t, "*** Database ***\nstep = 60\nAVERAGE 0.5 1 1008\n    MAX 0.5 12 4320\n*** Targets ***\n")
	d := cfg.Database
	if d.Step != 60 || d.Pings != 20 || d.Pos.Line != 1 || len(d.RRAs) != 2 || d.RRAs[1].Text != "MAX 0.5 12 4320" || d.RRAs[1].Fields[2] != "12" {
		t.Errorf("database: %+v", d)
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string // exact error text
	}{
		{"step not a number", "*** Database ***\nstep = often\n*** Targets ***\n", `config:2: step must be a positive integer, got "often"`},
		{"pings zero", "*** Database ***\npings = 0\n*** Targets ***\n", `config:2: pings must be a positive integer, got "0"`},
		{"pings negative", "*** Database ***\npings = -3\n*** Targets ***\n", `config:2: pings must be a positive integer, got "-3"`},
		{"pings decimal", "*** Database ***\npings = 2.5\n*** Targets ***\n", `config:2: pings must be a positive integer, got "2.5"`},
		{"pings empty", "*** Database ***\npings =\n*** Targets ***\n", `config:2: pings must be a positive integer, got ""`},
		{"probe pings invalid", "*** Probes ***\n+ DNS\npings = x\n*** Targets ***\n", `config:3: pings must be a positive integer, got "x"`},
		{"probe step invalid", "*** Probes ***\n+ DNS\n++ Sub\nstep = 0\n*** Targets ***\n", `config:4: step must be a positive integer, got "0"`},
		{"duplicate probe name", "*** Probes ***\n+ DNS\n++ X\n+ FPing\n++ X\n*** Targets ***\n", `config:5: probe X already defined at config:3`},
		{"derived probe named like a type", "*** Probes ***\n+ DNS\n+ FPing\n++ DNS\n*** Targets ***\n", `config:4: probe DNS already defined at config:2`},
		{"no Targets section", "*** General ***\n", "no Targets section"},
		{"host without probe", targets("+ a\nhost = x\n"), `@1: target "a" has a host but no probe`},
		{"host without probe elsewhere in the tree", targets("+ ok\nprobe = FPing\nhost = x\n+ g\nprobe = FPing\n++ a\nhost = x\n+ bad\n++ b\nhost = y\n"), `@9: target "bad/b" has a host but no probe`},
		{"unknown probe", targets("probe = Nope\n+ a\nhost = x\n"), `@1: probe "Nope" is not defined in the Probes section`},
		{"unknown probe on a group without hosts", targets("+ g\nprobe = Nope\n"), `@2: probe "Nope" is not defined in the Probes section`},
		{"probe names are case sensitive", targets("probe = fping\n"), `@1: probe "fping" is not defined in the Probes section`},
		{"target pings invalid", targets("probe = FPing\n+ a\nhost = x\npings = many\n"), `@4: pings must be a positive integer, got "many"`},
		{"trace names no probe", targets("probe = FPing\ntrace = Nope\n"), `@2: trace "Nope": no such probe, want none or an MTR probe`},
		{"trace names a non-MTR probe", targets("probe = FPing\ntrace = DNS\n"), `@2: trace "DNS": probe is of type DNS, want MTR`},
		{"trace names a derived non-MTR probe", targets("probe = FPing\ntrace = DNSBig\n"), `@2: trace "DNSBig": probe is of type DNS, want MTR`},
		{"trace is case sensitive", targets("probe = FPing\ntrace = None\n"), `@2: trace "None": no such probe, want none or an MTR probe`},
		{"every error is reported", "*** Database ***\nstep = x\npings = y\n*** Targets ***\n", "config:2: step must be a positive integer, got \"x\"\nconfig:3: pings must be a positive integer, got \"y\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadText(tt.text)
			if want := atLines(tt.want); err == nil || err.Error() != want {
				t.Errorf("error = %v, want %q", err, want)
			}
			if cfg != nil {
				t.Error("Config returned together with an error")
			}
		})
	}
}

func TestTrace(t *testing.T) {
	cfg := mustLoad(t, targets(`probe = FPing
+ unset
host = a
+ on
trace = MTR
++ inherited
host = b
++ off
trace = none
host = c
+++ again
trace = MTR
host = d
+ group
trace = MTR
`))
	tests := []struct {
		path  string
		trace string
		probe string
	}{
		{"unset", "", ""},
		{"on", "MTR", "MTR"},
		{"on/inherited", "MTR", "MTR"},
		{"on/off", "none", ""},
		{"on/off/again", "MTR", "MTR"},
		{"group", "MTR", "MTR"},
	}
	for _, tt := range tests {
		tg := mustTarget(t, cfg, tt.path)
		got := ""
		if tg.TraceProbe != nil {
			got = tg.TraceProbe.Name
		}
		if tg.Trace != tt.trace || got != tt.probe {
			t.Errorf("%s: trace %q probe %q, want %q %q", tt.path, tg.Trace, got, tt.trace, tt.probe)
		}
	}
}

func TestTraceOnDerivedMTRProbe(t *testing.T) {
	cfg := mustLoad(t, "*** Probes ***\n+ FPing\n+ MTR\n++ MTRQuick\ncycles = 3\n*** Targets ***\nprobe = FPing\ntrace = MTRQuick\n+ a\nhost = x\n")
	if tg := mustTarget(t, cfg, "a"); tg.TraceProbe == nil || tg.TraceProbe.Vars["cycles"] != "3" {
		t.Errorf("TraceProbe = %+v", tg.TraceProbe)
	}
}

func TestWarnings(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{"none", targets("probe = FPing\n+ a\nhost = x\n"), nil},
		{
			"unknown probe type",
			"*** Probes ***\n+ FPing\n+ EchoPingHttp\n++ Sub\n*** Targets ***\n",
			[]string{"config:3: warning: unknown probe type EchoPingHttp, targets using it are unsupported"},
		},
		{
			"unknown target key",
			targets("probe = FPing\ncolour = red\n+ a\nhost = x\nfrobnicate = 1\n"),
			[]string{"@2: warning: unknown target variable colour", "@5: warning: unknown target variable frobnicate"},
		},
		{
			"target step is unknown",
			targets("probe = FPing\n+ a\nhost = x\nstep = 10\n"),
			[]string{"@4: warning: unknown target variable step"},
		},
		{
			"every known key is accepted",
			targets(strings.Join(slices.Collect(func(yield func(string) bool) {
				for _, k := range targetKeys {
					v := "1"
					switch k {
					case "probe":
						v = "FPing"
					case "trace":
						v = "none"
					}
					if !yield(k + " = " + v) {
						return
					}
				}
			}), "\n") + "\n"),
			nil,
		},
		{
			"unknown section",
			"*** Mystery ***\nx = 1\n*** Targets ***\n",
			[]string{"config:1: warning: unknown section Mystery ignored"},
		},
		{
			"variable outside a probe",
			"*** Probes ***\nbinary = /x\n+ FPing\n*** Targets ***\n",
			[]string{"config:2: warning: variable binary outside a probe ignored"},
		},
		{
			"table row outside Database and Presentation",
			"*** Targets ***\nAVERAGE 1 2 3\n",
			[]string{`config:2: warning: table row in section Targets ignored: "AVERAGE 1 2 3"`},
		},
		{
			"content of Presentation, Alerts and Slaves is not checked",
			"*** Presentation ***\nwhatever = 1\n+ x\nfoo = bar\n*** Alerts ***\n+ a\nbaz = 1\n*** Slaves ***\nsecrets=/x\n+ s\nq = 1\n*** Targets ***\n",
			nil,
		},
		{
			"multi-host references",
			targets("probe = FPing\n+ a\nhost = x\n+ b\nhost = y\n+ all\nhost = /a /b /missing /g /all\n+ g\n"),
			[]string{
				"@7: warning: multi-host reference /missing: no such target",
				"@7: warning: multi-host reference /g: not a measured target",
				"@7: warning: multi-host reference /all: not a measured target",
			},
		},
		{
			"warnings of the parser come first",
			"*** General ***\nx = 1\nx = 2\n*** Targets ***\nfoo = 1\n",
			[]string{"config:3: warning: x set again, the last value wins (first set at config:2)", "config:5: warning: unknown target variable foo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := mustLoad(t, tt.text)
			var want []string
			for _, w := range tt.want {
				want = append(want, atLines(w))
			}
			if got := warningTexts(cfg.Warnings); !slices.Equal(got, want) {
				t.Errorf("warnings:\n%q\nwant:\n%q", got, want)
			}
		})
	}
}

func TestUnsupportedProbe(t *testing.T) {
	cfg := mustLoad(t, targetsWithUnknownProbe("probe = EchoPingHttp\n+ web\nhost = example.org\n+ pinger\nprobe = FPing6\nhost = ::1\n+ mtr\nprobe = MTR\nhost = x\n"))
	web := mustTarget(t, cfg, "web")
	if !web.Unsupported || !web.Measured() || web.Probe.Name != "EchoPingHttp" || web.Pings != 20 || web.Step != 300 {
		t.Errorf("web = %+v", web)
	}
	if mustTarget(t, cfg, "pinger").Unsupported {
		t.Error("FPing6 is supported")
	}
	if !mustTarget(t, cfg, "mtr").Unsupported {
		t.Error("MTR is not a ping probe")
	}
	if mustTarget(t, cfg, "pinger").Probe.Type != "FPing6" {
		t.Error("probe type")
	}
}

func TestKnownUnimplementedProbes(t *testing.T) {
	for _, typ := range []string{"DNS", "TCPPing"} {
		t.Run(typ, func(t *testing.T) {
			cfg := mustLoad(t, "*** Probes ***\n+ "+typ+"\n++ derived\n*** Targets ***\nprobe = derived\n+ t\nhost = example.org\n")
			tg := mustTarget(t, cfg, "t")
			if !tg.Probe.Known() || tg.Probe.CanPing() || !tg.Unsupported || len(cfg.Warnings) != 0 {
				t.Fatalf("%s: known=%v, can ping=%v, unsupported=%v, warnings=%v", typ,
					tg.Probe.Known(), tg.Probe.CanPing(), tg.Unsupported, cfg.Warnings)
			}
		})
	}
}

func TestCurl(t *testing.T) {
	cfg := mustLoad(t, `*** Probes ***
+ Curl
++ Secure
urlformat = https://%host%/status
timeout = 3
agent = probe.example
++ Six
extraargs = -6
*** Targets ***
probe = Curl
+ plain
host = www.example.org
+ secure
probe = Secure
host = www.example.org
+ own
probe = Secure
host = www.example.org
urlformat = http://%host%:8080/
timeout = 4
agent = other
extraargs = --ipv6
+ six
probe = Six
host = 2001:db8::1
+ four
probe = Six
host = www.example.org
extraargs = --ipv4
`)
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings: %v", cfg.Warnings)
	}
	for _, tc := range []struct {
		path, url, agent string
		timeout          time.Duration
		v6               bool
	}{
		{"plain", "http://www.example.org/", "", 10 * time.Second, false},
		{"secure", "https://www.example.org/status", "probe.example", 3 * time.Second, false},
		{"own", "http://www.example.org:8080/", "other", 4 * time.Second, true},
		{"six", "http://[2001:db8::1]/", "", 10 * time.Second, true},
		{"four", "http://www.example.org/", "", 10 * time.Second, false},
	} {
		tg := mustTarget(t, cfg, tc.path)
		if !tg.HTTP() || tg.Unsupported || tg.URL != tc.url || tg.Agent != tc.agent || tg.Timeout != tc.timeout || tg.IPv6 != tc.v6 {
			t.Errorf("%s: %+v", tc.path, tg)
		}
	}
	var out strings.Builder
	if err := cfg.WriteTree(&out); err != nil {
		t.Fatal(err)
	}
	if want := "  six  2001:db8::1  Six  pings 20  step 300  trace unset  url http://[2001:db8::1]/  ipv6\n"; !strings.Contains(out.String(), want) {
		t.Errorf("tree lacks %q:\n%s", want, out.String())
	}
}

// Bad Curl values warn once, where they are set, and leave the targets
// unsupported; unknown extraargs are only ignored.
func TestCurlBadValues(t *testing.T) {
	for _, tc := range []struct {
		name, vars, want string
		unsupported      bool
	}{
		{"scheme", "urlformat = ftp://%host%/", "not an http or https URL", true},
		{"no host", "urlformat = https:///x", "not an http or https URL", true},
		{"timeout text", "timeout = soon", "timeout \"soon\"", true},
		{"timeout zero", "timeout = 0", "timeout \"0\"", true},
		{"extraargs", "extraargs = -k -6 -s", "extraargs \"-k -s\" ignored", false},
	} {
		for where, text := range map[string]string{
			"probe":  "*** Probes ***\n+ Curl\n" + tc.vars + "\n*** Targets ***\nprobe = Curl\n+ a\nhost = a.example\n+ b\nhost = b.example\n",
			"target": "*** Probes ***\n+ Curl\n*** Targets ***\nprobe = Curl\n+ g\n" + tc.vars + "\n++ a\nhost = a.example\n++ b\nhost = b.example\n",
		} {
			cfg := mustLoad(t, text)
			if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0].Msg, tc.want) {
				t.Errorf("%s on the %s: warnings %v, want one with %q", tc.name, where, cfg.Warnings, tc.want)
			}
			for tg := range cfg.Measured() {
				if tg.Unsupported != tc.unsupported {
					t.Errorf("%s on the %s: %s unsupported = %v", tc.name, where, tg.Path, tg.Unsupported)
				}
			}
		}
	}
}

func TestMultiHost(t *testing.T) {
	cfg := mustLoad(t, targets("probe = FPing\n+ a\nhost = x\n+ b\nhost = y\n+ both\nhost = /a   /b\n"))
	both := mustTarget(t, cfg, "both")
	if both.Measured() || !slices.Equal(both.HostRefs, []string{"/a", "/b"}) || both.Host != "/a   /b" || both.Probe != nil {
		t.Errorf("both = %+v", both)
	}
	var measured []string
	for tg := range cfg.Measured() {
		measured = append(measured, tg.Path)
	}
	if !slices.Equal(measured, []string{"a", "b"}) {
		t.Errorf("measured = %v", measured)
	}
}

func TestMultiHostNeedsNoProbe(t *testing.T) {
	cfg := mustLoad(t, targets("+ a\nprobe = FPing\nhost = x\n+ all\nhost = /a\n"))
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings: %v", cfg.Warnings)
	}
}

func TestMultiHostHasNoTrace(t *testing.T) {
	cfg := mustLoad(t, "*** Probes ***\n+ FPing\n+ MTR\n*** Targets ***\nprobe = FPing\ntrace = MTR\n+ a\nhost = x\n+ all\nhost = /a\n")
	if tg := mustTarget(t, cfg, "all"); tg.Trace != "" || tg.TraceProbe != nil {
		t.Errorf("trace %q, probe %v", tg.Trace, tg.TraceProbe)
	}
}

func TestIterationOrder(t *testing.T) {
	cfg := mustLoad(t, targets("probe = FPing\n+ a\nhost = a\n++ a1\nhost = a1\n+++ a1x\nhost = a1x\n++ a2\nhost = a2\n+ b\n++ b1\nhost = b1\n+ c\nhost = c\n"))
	var all, measured []string
	for tg := range cfg.Targets.All() {
		all = append(all, tg.Path)
	}
	for tg := range cfg.Measured() {
		measured = append(measured, tg.Path)
	}
	if want := []string{"", "a", "a/a1", "a/a1/a1x", "a/a2", "b", "b/b1", "c"}; !slices.Equal(all, want) {
		t.Errorf("all = %q, want %q", all, want)
	}
	if want := []string{"a", "a/a1", "a/a1/a1x", "a/a2", "b/b1", "c"}; !slices.Equal(measured, want) {
		t.Errorf("measured = %q, want %q", measured, want)
	}
	for tg := range cfg.Measured() { // stopping early must work
		if tg.Path != "a" {
			t.Errorf("first measured = %q", tg.Path)
		}
		break
	}
	for range cfg.Targets.All() {
		break
	}
}

func TestSectionsAndGeneral(t *testing.T) {
	cfg := mustLoad(t, "*** General ***\nowner = me\n*** Alerts ***\nto = x\n+ loss\ntype = loss\n*** Targets ***\n")
	if cfg.General["owner"] != "me" || len(cfg.General) != 1 {
		t.Errorf("General = %v", cfg.General)
	}
	if a := cfg.Section("Alerts"); a == nil || a.Child("loss") == nil {
		t.Errorf("Alerts section: %+v", a)
	} else if v, ok := a.Child("loss").Get("type"); !ok || v != "loss" {
		t.Errorf("Get = %q, %v", v, ok)
	}
	if cfg.Section("Presentation") != nil || cfg.Section("Alerts").Child("nope") != nil {
		t.Error("missing section or child must be nil")
	}
}

func TestWriteTree(t *testing.T) {
	cfg := mustLoad(t, targetsWithUnknownProbe(`probe = EchoPingHttp
menu = Top
+ g
menu = Group
trace = MTR
++ a
probe = FPing
host = 192.0.2.1
++ b
host = example.org
trace = none
+ all
host = /g/a /g/b
`))
	var sb strings.Builder
	if err := cfg.WriteTree(&sb); err != nil {
		t.Fatal(err)
	}
	want := `/  Top
  g  Group
    g/a  192.0.2.1  FPing  pings 20  step 300  trace MTR
    g/b  example.org  EchoPingHttp  pings 20  step 300  trace none  unsupported
  all  multi-host /g/a /g/b
`
	if sb.String() != want {
		t.Errorf("tree:\n%s\nwant:\n%s", sb.String(), want)
	}
}
