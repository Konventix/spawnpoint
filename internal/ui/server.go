/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ui

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// ContentSecurityPolicy allows nothing but the page's own origin: no inline scripts or styles, no
// external fonts or CDNs (the page must work in the LAN without internet), no framing.
const ContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// Server serves the status pages.
type Server struct {
	// Reader reads from the informer cache of the ui role. Secrets are refused (secretGuard).
	Reader client.Reader
	Config Config
	// Ready reports whether the caches have synced (readiness). Nil means always ready.
	Ready func() bool
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	Log logr.Logger
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// pages are the HTML pages: path, template file, nav title.
var pages = []struct{ Path, Name, Title string }{
	{"/", "overview", "Overview"},
	{"/servers", "servers", "Servers"},
	{"/leases", "leases", "Leases"},
	{"/builds", "builds", "Builds"},
	{"/steam", "steam", "Steam pool"},
}

// Handler returns the HTTP handler: the pages, /api/ui/summary, /static/, /healthz and /readyz.
// Only GET and HEAD are served.
func (s *Server) Handler() (http.Handler, error) {
	if err := s.Config.Validate(); err != nil {
		return nil, err
	}
	if s.Reader == nil {
		return nil, errors.New("ui: no reader")
	}
	reader := secretGuard{s.Reader}
	tpls := map[string]*template.Template{}
	for _, p := range pages {
		t, err := template.New("layout.html").Funcs(s.funcs()).ParseFS(templateFS, "templates/layout.html", "templates/"+p.Name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p.Name, err)
		}
		tpls[p.Name] = t
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	for _, p := range pages {
		pattern := "GET " + p.Path
		if p.Path == "/" {
			pattern = "GET /{$}"
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s.page(w, r, reader, tpls[p.Name], p.Name, p.Title)
		})
	}
	mux.HandleFunc("GET /api/ui/summary", func(w http.ResponseWriter, r *http.Request) { s.summary(w, r, reader) })
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { text(w, http.StatusOK, "ok") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.Ready != nil && !s.Ready() {
			text(w, http.StatusServiceUnavailable, "cache not synced")
			return
		}
		text(w, http.StatusOK, "ok")
	})
	return securityHeaders(readOnly(mux)), nil
}

func text(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintln(w, msg)
}

// readOnly answers everything but GET and HEAD with 405: the page never changes anything.
func readOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			text(w, http.StatusMethodNotAllowed, "read-only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", ContentSecurityPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// secretGuard refuses Secrets even if a caller asked for one. The ui role's RBAC has no Secrets
// either; this keeps a programming mistake from turning into a cache of credentials.
type secretGuard struct{ client.Reader }

var errSecret = errors.New("ui: Secrets are never read")

func (g secretGuard) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return errSecret
	}
	return g.Reader.Get(ctx, key, obj, opts...)
}

func (g secretGuard) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.SecretList); ok {
		return errSecret
	}
	return g.Reader.List(ctx, list, opts...)
}

type navItem struct {
	Path, Title string
	Active      bool
}

type pageData struct {
	Title     string
	Name      string
	Nav       []navItem
	Namespace string
	Refresh   int
	TimeZone  string
	S         *snapshot
	Err       string

	// Leases page.
	Filter       string
	FilterCounts []filterChip
	Leases       []leaseView
}

type filterChip struct {
	Value, Label string
	Count        int
	Active       bool
}

const filterActive = "active"

func (s *Server) page(w http.ResponseWriter, r *http.Request, reader client.Reader, t *template.Template, name, title string) {
	data := pageData{
		Title: title, Name: name, Namespace: s.Config.Namespace, Refresh: int(s.Config.Refresh / time.Second),
		TimeZone: s.Config.Location.String(),
	}
	for _, p := range pages {
		data.Nav = append(data.Nav, navItem{Path: p.Path, Title: p.Title, Active: p.Name == name})
	}
	code := http.StatusOK
	snap, err := collect(r.Context(), reader, s.Config, s.now())
	if err != nil {
		s.Log.Error(err, "Failed to read the cluster state")
		code = http.StatusServiceUnavailable
		data.Err = "The cluster state could not be read. The page retries on its own."
		snap = &snapshot{Now: s.now(), Health: health{Status: StatusCrit}}
	}
	data.S = snap
	if name == "leases" {
		data.Filter, data.FilterCounts, data.Leases = filterLeases(snap, r.URL.Query().Get("phase"))
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		s.Log.Error(err, "Failed to render", "page", name)
		text(w, http.StatusInternalServerError, "render failed")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

// filterLeases applies ?phase=: a lease phase, "active" (Pending, Allocating, Ready) or empty (all).
// Unknown values show all leases.
func filterLeases(snap *snapshot, phase string) (string, []filterChip, []leaseView) {
	valid := phase == filterActive
	for _, p := range leasePhaseOrder {
		if string(p) == phase {
			valid = true
		}
	}
	if !valid {
		phase = ""
	}
	active := 0
	for _, l := range snap.Leases {
		if !l.Terminal {
			active++
		}
	}
	chips := make([]filterChip, 0, 2+len(snap.LeasePhases))
	chips = append(chips,
		filterChip{Value: "", Label: "All", Count: len(snap.Leases), Active: phase == ""},
		filterChip{Value: filterActive, Label: "Active", Count: active, Active: phase == filterActive})
	for _, pc := range snap.LeasePhases {
		chips = append(chips, filterChip{Value: pc.Phase, Label: pc.Phase, Count: pc.Count, Active: phase == pc.Phase})
	}
	out := slices.DeleteFunc(slices.Clone(snap.Leases), func(l leaseView) bool {
		switch phase {
		case "":
			return false
		case filterActive:
			return l.Terminal
		default:
			return l.Phase != phase
		}
	})
	return phase, chips, out
}

// summaryJSON is /api/ui/summary: the overview as JSON for the refresh script and LAN status
// screens. Internal, not part of the REST API contract (spec §7).
type summaryJSON struct {
	GeneratedAt    time.Time      `json:"generatedAt"`
	Namespace      string         `json:"namespace"`
	Health         health         `json:"health"`
	Leader         leaderView     `json:"leader"`
	API            apiView        `json:"api"`
	Templates      []templateView `json:"templates"`
	ServersByState []phaseCount   `json:"serversByState"`
	LeasesByPhase  []phaseCount   `json:"leasesByPhase"`
	Builds         buildsJSON     `json:"builds"`
	SteamPool      []phaseCount   `json:"steamPoolByPhase"`
	Addresses      addressUsage   `json:"addresses"`
	WebhookGiveUps []gaveUpView   `json:"webhookGiveUps"`
	VersionWatcher watcherView    `json:"versionWatcher"`
	// Banners are the warnings on top of every page (version watcher, outdated builds).
	Banners []string `json:"banners"`
}

type buildsJSON struct {
	Total      int         `json:"total"`
	Latest     *buildView  `json:"latest"`
	InProgress []buildView `json:"inProgress"`
}

func (s *Server) summary(w http.ResponseWriter, r *http.Request, reader client.Reader) {
	snap, err := collect(r.Context(), reader, s.Config, s.now())
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		s.Log.Error(err, "Failed to read the cluster state")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "cluster state unavailable"})
		return
	}
	out := summaryJSON{
		GeneratedAt: snap.Now.UTC().Truncate(time.Second), Namespace: s.Config.Namespace, Health: snap.Health,
		Leader: snap.Leader, API: snap.API, Templates: snap.Templates, ServersByState: snap.ServerStates,
		LeasesByPhase: snap.LeasePhases, SteamPool: snap.AccountPhases, Addresses: snap.Addresses,
		Builds:         buildsJSON{Total: len(snap.Builds), Latest: snap.LatestBuild, InProgress: snap.BuildsRunning},
		WebhookGiveUps: snap.GaveUp, VersionWatcher: snap.Watcher, Banners: snap.Banners,
	}
	if out.Banners == nil {
		out.Banners = []string{}
	}
	if out.Templates == nil {
		out.Templates = []templateView{}
	}
	if out.WebhookGiveUps == nil {
		out.WebhookGiveUps = []gaveUpView{}
	}
	if out.Builds.InProgress == nil {
		out.Builds.InProgress = []buildView{}
	}
	if out.ServersByState == nil {
		out.ServersByState = []phaseCount{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// funcs are the template helpers. Times are shown in Config.Location (Europe/Berlin by default),
// relative times are rendered here and kept current by static/app.js from data-ts.
func (s *Server) funcs() template.FuncMap {
	loc := s.Config.Location
	return template.FuncMap{
		"ts": func(v any) string {
			t, ok := asTime(v)
			if !ok {
				return "–"
			}
			return t.In(loc).Format("02.01. 15:04:05")
		},
		"iso": func(v any) string {
			t, ok := asTime(v)
			if !ok {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		},
		"unix": func(v any) int64 {
			t, ok := asTime(v)
			if !ok {
				return 0
			}
			return t.Unix()
		},
		"rel": func(now time.Time, v any) string {
			t, ok := asTime(v)
			if !ok {
				return ""
			}
			return relative(t.Sub(now))
		},
		"dur": func(d time.Duration) string {
			if d <= 0 {
				return "–"
			}
			return humanDuration(d)
		},
		"buildDur": func(b buildView, now time.Time) time.Duration { return b.Duration(now) },
		"pct": func(a, b int) int {
			if b <= 0 {
				return 0
			}
			return min(100, a*100/b)
		},
		"phaseClass": phaseClass,
	}
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, !t.IsZero()
	case *time.Time:
		if t == nil || t.IsZero() {
			return time.Time{}, false
		}
		return *t, true
	}
	return time.Time{}, false
}

// relative renders d (target minus now) as "in 1h 20m" or "5m ago".
func relative(d time.Duration) string {
	if d >= 0 {
		return "in " + humanDuration(d)
	}
	return humanDuration(-d) + " ago"
}

func humanDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// phaseClass maps phases and states to the color classes of style.css.
func phaseClass(phase string) string {
	switch phase {
	case "Ready", "Verified", "Free", "ok":
		return "good"
	case "Allocated", "Assigned":
		return "busy"
	case "Failed", "Error", "Unhealthy", "crit":
		return "bad"
	case "Expired", "Released", "Shutdown":
		return "muted"
	case "warn":
		return "warn"
	default:
		return "progress"
	}
}
