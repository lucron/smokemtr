package demo

import (
	"fmt"
	"strings"
	"testing/fstest"

	"github.com/lucron/smokemtr/internal/config"
)

// group is a node of the demo target tree; targets are its leaves.
type group struct {
	id, menu, title string
	vars            []string // extra "key = value" lines
	targets         []target
	multi           []multiHost // graphs of several targets, after the targets
	children        []group
}

// multiHost is a graph of measured targets; hosts are their paths.
type multiHost struct{ id, menu, hosts string }

// target is a demo target with the median RTT the generator centres on.
type target struct {
	id, menu, host string
	baseMS         float64
}

// httpsGroup is the group of HTTP targets, which is not in the mock.
const httpsGroup = "HTTPS"

// targetVars are the variables of targets that differ from their group's.
var targetVars = map[string]string{
	"HTTPS/Shop6": "probe = Curl6", "HTTPS/Video6": "probe = Curl6", "HTTPS/News6": "probe = Curl6",
}

// tree is the mock's target tree (mock/index.html), plus HTTP targets and
// edge cases.
var tree = []group{
	{id: "ISP", menu: "ISP routers", targets: []target{
		{"gateway", "gateway", "198.51.100.10", 2}, {"core1", "core1.isp.example", "198.51.100.82", 3},
		{"core2", "core2.isp.example", "198.51.100.95", 3.4}, {"decix", "DE-CIX router", "198.51.100.105", 8.5},
		{"pop1", "pop1", "198.51.100.177", 4}, {"voip", "voip", "198.51.100.30", 3.6}}},
	{id: "InternetSites", menu: "Internet Sites", targets: []target{
		{"Facebook", "Facebook", "facebook.com", 14}, {"Youtube", "YouTube", "youtube.com", 11},
		{"Google", "Google", "google.de", 10}, {"Twitter", "Twitter", "twitter.com", 18},
		{"Reddit", "Reddit", "reddit.com", 15}, {"twitch", "twitch.tv", "twitch.tv", 16}},
		multi: []multiHost{{"Compare", "Social media", "/InternetSites/Facebook /InternetSites/Twitter /InternetSites/Reddit"}}},
	{id: "AWS", menu: "AWS", targets: []target{
		{"us-east-1", "us-east-1", "s3-external-1.amazonaws.com", 96}, {"us-west-2", "us-west-2", "s3-us-west-2.amazonaws.com", 165},
		{"us-west-1", "us-west-1", "s3-us-west-1.amazonaws.com", 158}, {"eu-west-1", "eu-west-1", "s3-eu-west-1.amazonaws.com", 28},
		{"eu-central-1", "eu-central-1", "s3-eu-central-1.amazonaws.com", 9}, {"ap-southeast-1", "ap-southeast-1", "s3-ap-southeast-1.amazonaws.com", 168},
		{"ap-northeast-1", "ap-northeast-1", "s3-ap-northeast-1.amazonaws.com", 235}, {"ap-southeast-2", "ap-southeast-2", "s3-ap-southeast-2.amazonaws.com", 292},
		{"ap-northeast-2", "ap-northeast-2", "s3-ap-northeast-2.amazonaws.com", 262}, {"sa-east-1", "sa-east-1", "s3-sa-east-1.amazonaws.com", 205}}},
	{id: "Europe", menu: "Europe", title: "European Connectivity", children: []group{
		{id: "Germany", menu: "Germany", targets: []target{
			{"Heise", "Heise", "heise.de", 12}, {"Hetzner", "Hetzner", "hetzner.de", 11}, {"Golem", "Golem", "golem.de", 13}}}}},
	{id: "CDN", menu: "CDNs", targets: []target{
		{"Cloudflare", "Cloudflare", "www.cloudflare.com", 8}, {"Akamai", "Akamai", "www.akamai.com", 9},
		{"Fastly", "Fastly", "www.fastly.com", 9}, {"CloudFront", "Amazon CloudFront", "d1.awsstatic.com", 10},
		{"GoogleCDN", "Google", "www.gstatic.com", 8}, {"AzureCDN", "Azure CDN", "ajax.aspnetcdn.com", 11},
		{"Bunny", "Bunny CDN", "bunny.net", 10}, {"Gcore", "Gcore", "gcore.com", 12}}},
	{id: "Content", menu: "Content providers", targets: []target{
		{"Netflix", "Netflix", "www.netflix.com", 10}, {"Spotify", "Spotify", "www.spotify.com", 12},
		{"Wikipedia", "Wikipedia", "wikipedia.org", 22}, {"Apple", "Apple", "www.apple.com", 10},
		{"Microsoft", "Microsoft", "www.microsoft.com", 11}, {"GitHub", "GitHub", "github.com", 13},
		{"Steam", "Steam", "store.steampowered.com", 14}, {"Amazon", "Amazon.de", "www.amazon.de", 10},
		{"ARD", "ARD Mediathek", "www.ardmediathek.de", 12}, {"Telekom", "Telekom", "www.telekom.de", 9}}},
	{id: "Infrastructure", menu: "Internet infrastructure", targets: []target{
		{"RootA", "Root server A", "a.root-servers.net", 11}, {"RootF", "Root server F", "f.root-servers.net", 9},
		{"RootK", "Root server K", "k.root-servers.net", 10}, {"RootL", "Root server L", "l.root-servers.net", 10},
		{"DE-CIX", "DE-CIX", "de-cix.net", 9}, {"RIPE", "RIPE NCC", "www.ripe.net", 17},
		{"GoogleTime", "Google NTP", "time.google.com", 10}}},
	{id: "World", menu: "Around the world", targets: []target{
		{"Falkenstein", "Hetzner Falkenstein", "fsn1-speed.hetzner.com", 13}, {"Roubaix", "OVH Roubaix", "proof.ovh.net", 19},
		{"Stockholm", "Tele2 Sweden", "speedtest.tele2.net", 31}, {"Helsinki", "Hetzner Helsinki", "hel1-speed.hetzner.com", 37},
		{"Ashburn", "Hetzner Ashburn", "ash-speed.hetzner.com", 98}, {"InternetArchive", "Internet Archive", "archive.org", 162},
		{"Hillsboro", "Hetzner Hillsboro", "hil-speed.hetzner.com", 158}, {"Singapore", "Hetzner Singapore", "sin-speed.hetzner.com", 182},
		{"SouthAfrica", "South Africa", "www.gov.za", 188}}},
	{id: "DNS", menu: "DNS", targets: []target{
		{"GoogleDNS1", "Google DNS 1", "8.8.8.8", 9}, {"GoogleDNS2", "Google DNS 2", "8.8.4.4", 9},
		{"OpenDNS1", "OpenDNS1", "208.67.222.222", 10}, {"OpenDNS2", "OpenDNS2", "208.67.220.220", 10},
		{"CloudflareDNS1", "Cloudflare DNS 1", "1.1.1.1", 8}, {"CloudflareDNS2", "Cloudflare DNS 2", "1.0.0.1", 8},
		{"L3-1", "Level3 DNS 1", "4.2.2.1", 11}, {"L3-2", "Level3 DNS 2", "4.2.2.2", 11},
		{"Quad9", "Quad9", "9.9.9.9", 9}, {"ISP", "ISP", "198.51.100.53", 3}}},
	{id: "DNSProbes", menu: "DNS Probes", vars: []string{"probe = DNS", "trace = none"}, targets: []target{
		{"GoogleDNS1", "Google DNS 1", "8.8.8.8", 13}, {"CloudflareDNS1", "Cloudflare DNS 1", "1.1.1.1", 11},
		{"Quad9", "Quad9", "9.9.9.9", 14}, {"ISP", "ISP", "198.51.100.53", 6}}},
	// Not in the mock: load times over IPv4 and IPv6. For these, baseMS is the
	// RTT the phases are built from.
	{id: httpsGroup, menu: "Website load times", vars: []string{"probe = Curl", "trace = none"}, targets: []target{
		{"Shop4", "shop.example (IPv4)", "www.shop.example", 14}, {"Shop6", "shop.example (IPv6)", "www.shop.example", 15},
		{"Video4", "video.example (IPv4)", "video.example", 10}, {"Video6", "video.example (IPv6)", "video.example", 11},
		{"News4", "news.example (IPv4)", "www.news.example", 22}, {"News6", "news.example (IPv6)", "www.news.example", 21}},
		multi: []multiHost{
			{"AllHTTPS", "All, load time", "/HTTPS/Shop4 /HTTPS/Shop6 /HTTPS/Video4 /HTTPS/Video6 /HTTPS/News4 /HTTPS/News6"},
			{"VideoCompare", "Video: IPv4 and IPv6", "/HTTPS/Video4 /HTTPS/Video6"}}},
	// Not in the mock: edge cases for UI work, see the profiles in demo.go.
	// Hosts are documentation addresses (RFC 5737).
	{id: "EdgeCases", menu: "Edge cases", title: "Generated edge cases", targets: []target{
		{"dead", "Always down", "192.0.2.10", 20}, {"outage", "Daily outage", "192.0.2.11", 20},
		{"lossy", "Heavy loss", "192.0.2.12", 25}, {"flap", "Flapping route", "192.0.2.13", 15},
		{"slow", "Slow and jittery", "192.0.2.14", 350}}},
}

// bases maps target paths to their base RTT in ms.
var bases = func() map[string]float64 {
	m := map[string]float64{}
	var walk func(prefix string, gs []group)
	walk = func(prefix string, gs []group) {
		for _, g := range gs {
			p := prefix + g.id
			for _, t := range g.targets {
				m[p+"/"+t.id] = t.baseMS
			}
			walk(p+"/", g.children)
		}
	}
	walk("", tree)
	return m
}()

// indexes numbers the demo targets in tree order. The generator gives each
// target its own destination and edge address from it, because addrs keeps
// one name per address: shared addresses would show one target's name in
// another's trace. The HTTP targets have no traces and no number: the others
// keep theirs.
var indexes = func() map[string]int {
	m := map[string]int{}
	var walk func(prefix string, gs []group)
	walk = func(prefix string, gs []group) {
		for _, g := range gs {
			p := prefix + g.id
			for _, t := range g.targets {
				if g.id != httpsGroup {
					m[p+"/"+t.id] = len(m)
				}
			}
			walk(p+"/", g.children)
		}
	}
	walk("", tree)
	if len(m) > 95 { // 192.0.2.100 and 203.0.113.160 + index stay within their /24 (the edge cases use 192.0.2.10-14)
		panic("demo: too many targets for the edge addresses")
	}
	return m
}()

// shorts is the set of target paths with a short route, which the mock
// sets on the ISP group (the destination is inside the ISP).
var shorts = func() map[string]bool {
	m := map[string]bool{}
	var walk func(prefix string, gs []group)
	walk = func(prefix string, gs []group) {
		for _, g := range gs {
			p := prefix + g.id
			for _, t := range g.targets {
				m[p+"/"+t.id] = g.id == "ISP"
			}
			walk(p+"/", g.children)
		}
	}
	walk("", tree)
	return m
}()

// configText renders the demo tree as a SmokePing config.
func configText() string {
	var b strings.Builder
	b.WriteString(`*** General ***
owner = SmokeMTR demo

*** Database ***
step  = 300
pings = 20

*** Probes ***
+ FPing
+ DNS
lookup = google.com
pings = 20
+ Curl
urlformat = https://%host%/
pings = 5
++ Curl6
extraargs = -6
+ MTR
cycles = 10

*** Targets ***
probe = FPing
trace = MTR
menu = Top
title = Network Latency Grapher
remark = Generated demo data: nothing here was measured.
`)
	var walk func(depth int, gs []group)
	walk = func(depth int, gs []group) {
		plus := strings.Repeat("+", depth)
		for _, g := range gs {
			fmt.Fprintf(&b, "\n%s %s\nmenu = %s\n", plus, g.id, g.menu)
			if g.title != "" {
				fmt.Fprintf(&b, "title = %s\n", g.title)
			}
			for _, v := range g.vars {
				b.WriteString(v + "\n")
			}
			for _, t := range g.targets {
				fmt.Fprintf(&b, "\n%s+ %s\nmenu = %s\ntitle = %s (%s)\nhost = %s\n", plus, t.id, t.menu, t.menu, t.host, t.host)
				if v := targetVars[g.id+"/"+t.id]; v != "" {
					b.WriteString(v + "\n")
				}
			}
			for _, m := range g.multi {
				fmt.Fprintf(&b, "\n%s+ %s\nmenu = %s\ntitle = %s\nhost = %s\n", plus, m.id, m.menu, m.menu, m.hosts)
			}
			walk(depth+1, g.children)
		}
	}
	walk(1, tree)
	return b.String()
}

// Config returns the demo target tree, parsed from its SmokePing config by
// the real parser.
func Config() (*config.Config, error) {
	fsys := fstest.MapFS{"demo": {Data: []byte(configText())}}
	return config.Load(fsys, "demo")
}
