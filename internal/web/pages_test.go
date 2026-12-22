package web

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestNodeURL(t *testing.T) {
	for path, want := range map[string]string{
		"":                     "/",
		"DNS":                  "/target/DNS",
		"Europe/Germany/Heise": "/target/Europe/Germany/Heise",
		"a b/c?d":              "/target/a%20b/c%3Fd",
	} {
		if got := nodeURL(path); got != want {
			t.Errorf("nodeURL(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestEvery(t *testing.T) {
	for step, want := range map[int]string{300: "5 min", 60: "1 min", 3600: "1 h", 45: "45 s"} {
		if got := every(step); got != want {
			t.Errorf("every(%d) = %q, want %q", step, got, want)
		}
	}
}

func TestPages(t *testing.T) {
	s, _, _ := demoServer(t)
	s.opts.Demo = true
	s.opts.Version = "v9.9.9-test"

	res, body := get(t, s, "/")
	if res.StatusCode != 200 {
		t.Fatalf("/: status %d", res.StatusCode)
	}
	for _, want := range []string{
		`<title>SmokeMTR</title>`,
		`data-page="status"`,
		`<h1>Network Latency Grapher</h1>`,
		`<tr class="grp"><td colspan="6"><a href="/target/Europe/Germany">Europe › Germany</a></td></tr>`,
		`<td class="l"><a href="/target/Europe/Germany/Heise">Heise</a></td>`,
		`<svg class="spark" viewBox="0 0 72 20"`,
		`class="demo"`, "v9.9.9-test",
		`<script src="/static/graph.js" defer></script>`,
		`<script src="/static/theme.js"></script>`,
		`<button type="button" class="theme" hidden></button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/: missing %q", want)
		}
	}
	if strings.Contains(body, `data-target=`) {
		t.Error("/: the status page has sparklines, no graphs")
	}

	_, body = get(t, s, "/target/Europe/Germany")
	for _, want := range []string{
		`<title>Germany – SmokeMTR</title>`,
		`<a href="/target/Europe">Europe</a>`, // crumb and nav
		`<a href="/target/Europe/Germany" class="cur">Germany</a>`,
		`<div class="tgt"><a href="/target/Europe/Germany/Heise">Heise</a> <span class="muted">heise.de</span> <span class="muted">· route</span> <span class="sw r0"></span><b>A</b> <span class="muted">AS64500 › AS64501 › AS64518</span></div>`,
		`<div class="g" data-target="Europe/Germany/Heise" data-range="30h" data-h="120" data-trace></div>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("group page: missing %q", want)
		}
	}
	// The nav opens only the branch to the current node.
	if strings.Contains(body, `href="/target/DNS/Quad9"`) {
		t.Error("group page: closed branch DNS is open in the nav")
	}

	res, body = get(t, s, "/target/DNSProbes/Quad9")
	if res.StatusCode != 200 {
		t.Fatalf("target page: status %d", res.StatusCode)
	}
	for _, want := range []string{
		`<title>9.9.9.9 latency – SmokeMTR</title>`,
		`data-page="target"`,
		`<h1>Quad9 (9.9.9.9)</h1>`,
		`9.9.9.9 · probe <b>DNS</b>, 20 pings every 5 min · trace <b>none</b>`,
		`<div class="g" data-target="DNSProbes/Quad9" data-range="3h" data-h="190"></div>`,
		`<div class="g" data-target="DNSProbes/Quad9" data-range="30h" data-h="190"></div>`,
		`<span class="muted">›</span> <a href="/target/DNSProbes">DNS Probes</a> <span class="muted">›</span> <span>Quad9</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("target page: missing %q", want)
		}
	}
	if _, body := get(t, s, "/target/ISP/decix"); !strings.Contains(body, "trace <b>MTR</b>") {
		t.Error("ISP/decix: trace MTR missing")
	}

	for _, p := range []string{"/target/nope", "/target/", "/target/DNS/Quad9/x"} {
		res, body := get(t, s, p)
		if res.StatusCode != 404 || !strings.Contains(body, "<h1>Not found</h1>") {
			t.Errorf("%s: status %d", p, res.StatusCode)
		}
	}
	// A trailing slash is the same page.
	if res, _ := get(t, s, "/target/DNS/"); res.StatusCode != 200 {
		t.Errorf("/target/DNS/: status %d", res.StatusCode)
	}
}

// No inline scripts, styles or event handlers: the CSP would block them.
func TestPagesCSPClean(t *testing.T) {
	s, _, _ := demoServer(t)
	s.opts.Now = func() time.Time { return apiNow }
	bad := regexp.MustCompile(`(?i)<script>|<script [^>]*>[^<]|\sstyle=|\son[a-z]+=|<style`)
	for _, p := range []string{"/", "/target/Europe", "/target/Europe/Germany/Heise", "/target/nope"} {
		_, body := get(t, s, p)
		if m := bad.FindString(body); m != "" {
			t.Errorf("%s: inline %q", p, m)
		}
	}
}

func TestNoDataIndex(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res, body := get(t, s, "/"); res.StatusCode != 200 || !strings.Contains(body, "No targets") || strings.Contains(body, `class="demo"`) {
		t.Errorf("/ without data: %d %q", res.StatusCode, body)
	}
	if res, _ := get(t, s, "/target/DNS"); res.StatusCode != 404 {
		t.Errorf("/target/DNS without data: %d", res.StatusCode)
	}
}

func TestLiveUnsupportedProbe(t *testing.T) {
	s, _, _ := demoServer(t)
	s.opts.Demo = false
	const target = "DNSProbes/Quad9"
	for _, path := range []string{"/", "/target/" + target} {
		res, body := get(t, s, path)
		if res.StatusCode != 200 || !strings.Contains(body, "probe type ") || !strings.Contains(body, "not measured yet") {
			t.Fatalf("%s does not explain the unsupported probe", path)
		}
	}
	if n := newTreeNode(s.opts.Config.Target(target), false); !n.Unsupported {
		t.Fatal("live API reports an unimplemented probe as supported")
	}
	if n := newTreeNode(s.opts.Config.Target(target), true); n.Unsupported {
		t.Fatal("demo API marks generated measurements as unsupported")
	}
}
