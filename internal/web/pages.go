package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lucron/smokemtr/internal/config"
	"github.com/lucron/smokemtr/internal/route"
)

// Pages, each rendered with templates/base.html. index.html is shown while
// the server has no config (only in tests; serve always loads one).
var pageNames = []string{"index.html", "group.html", "target.html", "notfound.html", "status.html"}

// graphRanges are the ranges of a target page, in order.
var graphRanges = []struct{ ID, Label string }{
	{"3h", "Last 3 hours"},
	{"30h", "Last 30 hours"},
	{"10d", "Last 10 days"},
	{"360d", "Last 360 days"},
}

// pageData is passed to every page template.
type pageData struct {
	Version string
	Demo    bool
	Title   string    // document title before " – SmokeMTR": menu name, or "<host> latency" for a measured target; empty for the root
	Kind    string    // "group" or "target", for the script
	Crumbs  []navItem // ancestors below the root, then the current node
	Nav     []*navItem
	Node    *nodeView
	Status  *statusView
	Ranges  []struct{ ID, Label string }
}

// navItem is an entry of the navigation tree. Children are set only on the
// path to the current node, as in SmokePing's menu.
type navItem struct {
	Menu, URL string
	Cur       bool
	Children  []*navItem
}

// nodeView is the current node of a group or target page.
type nodeView struct {
	Key, Title, Remark string
	// Targets only.
	Host, Probe, Every, Trace string
	Pings                     int
	IsMulti                   bool         // a multi-host graph
	Multi                     int          // targets of a multi-host graph
	Metric                    string       // what it shows of HTTP targets
	Metrics                   []metricView // to choose from; empty without HTTP targets
	URL, Family               string       // HTTP targets: the URL and "IPv4" or "IPv6"
	HTTP                      bool         // an HTTP target, or a group with one
	Unsupported               bool
	Changes                   *changeTable // traced targets
	// Groups only.
	Children []childView
}

// changeTable is the route-change table of a target page: the changes of
// the route history's 10 days, newest first, at most maxChangeRows.
type changeTable struct {
	Rows  []changeRow
	Total int
	Err   bool // the history could not be read
}

type changeRow struct {
	TS       time.Time
	From, To routeRef
	AS       bool // an AS path change, else IP only
	Hops     string
}

// routeRef is an AS path as shown in the table: its letter and swatch class.
type routeRef struct {
	Letter, Class string
}

const maxChangeRows = 50

func newRouteRef(i int) routeRef {
	switch {
	case i < 0:
		return routeRef{}
	case i < 6:
		return routeRef{route.Letter(i), "r" + strconv.Itoa(i)}
	default:
		return routeRef{route.Letter(i), "rx"}
	}
}

func (s *Server) changeRows(r *http.Request, t *config.Target) *changeTable {
	h, err := s.routeHistory(r.Context(), t, s.opts.Now())
	if err != nil {
		s.opts.Logger.Error("route history", "target", t.Path, "err", err)
		return &changeTable{Err: true}
	}
	ct := &changeTable{Total: len(h.Changes)}
	for i := len(h.Changes) - 1; i >= 0 && len(ct.Rows) < maxChangeRows; i-- {
		c := h.Changes[i]
		ct.Rows = append(ct.Rows, changeRow{
			TS: c.TS, From: newRouteRef(c.From), To: newRouteRef(c.To),
			AS: c.Kind == route.KindAS, Hops: hopList(c.Hops),
		})
	}
	return ct
}

// currentRoute is the latest AS path of a traced target, with the letter of
// its route history (as the ribbon has it); empty if none is known.
func (s *Server) currentRoute(r *http.Request, t *config.Target) (routeRef, string) {
	h, err := s.routeHistory(r.Context(), t, s.opts.Now())
	if err != nil {
		s.opts.Logger.Error("route history", "target", t.Path, "err", err)
		return routeRef{}, ""
	}
	return h.current()
}

// current is the latest AS path of the history and its text, empty if none.
func (h routeHistory) current() (routeRef, string) {
	for i := len(h.Steps) - 1; i >= 0; i-- {
		if p := h.Steps[i]; p >= 0 {
			return newRouteRef(p), asPathText(h.ASPaths[p])
		}
	}
	return routeRef{}, ""
}

// hopList describes a change's new hops: "hop 9 name (AS1299)", by name and
// AS like the tooltip, the first three.
func hopList(hs []route.Hop) string {
	var b strings.Builder
	for i, h := range hs {
		if i == 3 {
			fmt.Fprintf(&b, ", +%d more", len(hs)-3)
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		name := h.Name
		if name == "" {
			name = h.Addr.String()
		}
		fmt.Fprintf(&b, "hop %d %s", h.TTL, name)
		if h.ASN != 0 {
			fmt.Fprintf(&b, " (AS%d)", h.ASN)
		}
	}
	return b.String()
}

// metricView is a link of the metric choice of a multi-host graph.
type metricView struct {
	Label, URL string
	Cur        bool
}

type childView struct {
	Key, Menu, URL, Host string
	Group, Multi         bool
	Traced               bool
	Route                routeRef // current AS path of a traced target
	ASPath               string
	Count                int // measured targets below a group
}

// nodeURL is the page of a tree node: "/" for the root, otherwise
// /target/<path> with each name escaped.
func nodeURL(path string) string {
	if path == "" {
		return "/"
	}
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/target/" + strings.Join(parts, "/")
}

func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if s.opts.Config == nil {
		s.render(w, http.StatusOK, "index.html", s.newPageData())
		return
	}
	s.status(w, r)
}

func (s *Server) target(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.PathValue("path"), "/")
	var t *config.Target
	if s.opts.Config != nil && path != "" {
		t = s.opts.Config.Target(path)
	}
	if t == nil {
		d := s.newPageData()
		d.Title = "Not found"
		s.render(w, http.StatusNotFound, "notfound.html", d)
		return
	}
	s.node(w, r, t)
}

func (s *Server) newPageData() pageData {
	return pageData{Version: s.opts.Version, Demo: s.opts.Demo, Ranges: graphRanges}
}

func (s *Server) node(w http.ResponseWriter, r *http.Request, t *config.Target) {
	d := s.newPageData()
	if t.Parent != nil {
		d.Title = t.Menu
		if t.Children == nil && t.Measured() {
			d.Title = t.Host + " latency" // the host, not the menu name, which may be a brand
		}
	}
	for a := t; a != nil && a.Parent != nil; a = a.Parent {
		d.Crumbs = append([]navItem{{Menu: a.Menu, URL: nodeURL(a.Path), Cur: a == t}}, d.Crumbs...)
	}
	d.Nav = navTree(s.opts.Config.Targets, t)
	v := &nodeView{Key: t.Path, Title: t.Title, Remark: t.Remark}
	d.Node = v
	if t.Children == nil {
		d.Kind = "target"
		v.Host, v.Pings, v.Every = t.Host, t.Pings, every(t.Step)
		v.Unsupported = t.Unsupported && !s.opts.Demo
		if v.IsMulti = t.HostRefs != nil; v.IsMulti {
			s.multiView(v, t, r.URL.Query().Get("metric"))
		}
		if t.HTTP() {
			v.HTTP, v.URL, v.Family = true, t.URL, "IPv4"
			if t.IPv6 {
				v.Family = "IPv6"
			}
		}
		if t.Probe != nil {
			v.Probe = t.Probe.Type
		}
		v.Trace = "none"
		if t.TraceProbe != nil {
			v.Trace = t.TraceProbe.Name
			v.Changes = s.changeRows(r, t)
		}
		s.render(w, http.StatusOK, "target.html", d)
		return
	}
	d.Kind = "group"
	for _, c := range t.Children {
		if c.Hide {
			continue
		}
		cv := childView{Key: c.Path, Menu: c.Menu, URL: nodeURL(c.Path), Host: c.Host, Group: c.Children != nil, Traced: c.TraceProbe != nil && c.Children == nil}
		if cv.Group {
			for x := range c.All() {
				if x.Measured() {
					cv.Count++
				}
			}
		} else if c.HostRefs != nil {
			cv.Multi, cv.Host = true, ""
		} else if !c.Measured() {
			continue
		}
		v.HTTP = v.HTTP || c.Children == nil && c.HTTP()
		if cv.Traced {
			cv.Route, cv.ASPath = s.currentRoute(r, c)
		}
		v.Children = append(v.Children, cv)
	}
	s.render(w, http.StatusOK, "group.html", d)
}

// navTree lists the root's children, opening the branches down to cur.
func navTree(root, cur *config.Target) []*navItem {
	open := map[*config.Target]bool{}
	for a := cur; a != nil; a = a.Parent {
		open[a] = true
	}
	var list func(t *config.Target) []*navItem
	list = func(t *config.Target) []*navItem {
		var items []*navItem
		for _, c := range t.Children {
			if c.Hide {
				continue
			}
			it := &navItem{Menu: c.Menu, URL: nodeURL(c.Path), Cur: c == cur}
			if c.Children != nil && open[c] {
				it.Children = list(c)
			}
			items = append(items, it)
		}
		return items
	}
	return list(root)
}

// every formats a step in seconds for "20 pings every 5 min".
func every(step int) string {
	switch {
	case step%3600 == 0:
		return fmt.Sprintf("%d h", step/3600)
	case step%60 == 0:
		return fmt.Sprintf("%d min", step/60)
	default:
		return fmt.Sprintf("%d s", step)
	}
}
