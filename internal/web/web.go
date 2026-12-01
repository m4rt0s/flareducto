package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/m4rt0s/flareducto/internal/cloudflare"
	"github.com/m4rt0s/flareducto/internal/logbuf"
	"github.com/m4rt0s/flareducto/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

type Live interface {
	Rules(context.Context) ([]cloudflare.Rule, error)
	Tunnels(context.Context) ([]cloudflare.Tunnel, error)
	Protection(context.Context) (map[string]cloudflare.Protection, error)
	Policies(context.Context) ([]cloudflare.Policy, error)
	Records(context.Context) ([]cloudflare.Record, error)
}

type Server struct {
	Context       context.Context
	Status        cloudflare.Status
	Path, Started string
	Grace         time.Duration
	Live          Live
	Logs          *logbuf.Buffer
	Probe         func(context.Context) error
	Delete        func(context.Context, string) error
	Startup       func() string
	Updates       Hub
	rules         resource[[]cloudflare.Rule]
	tunnels       resource[[]cloudflare.Tunnel]
	protection    resource[map[string]cloudflare.Protection]
	policies      resource[[]cloudflare.Policy]
	records       resource[[]cloudflare.Record]
}

type snapshot struct {
	Rules      []cloudflare.Rule
	Tunnels    []cloudflare.Tunnel
	Protection map[string]cloudflare.Protection
	Policies   []cloudflare.Policy
	Records    []cloudflare.Record
	err        error
}

type resource[T any] struct {
	mu      sync.Mutex
	at      time.Time
	cached  T
	pending *flight[T]
}

type flight[T any] struct {
	done  chan struct{}
	value T
	err   error
}

func (c *resource[T]) get(ctx, app context.Context, fresh bool, load func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	cached, at := c.cached, c.at
	if !fresh && time.Since(at) < 20*time.Second {
		c.mu.Unlock()
		return cached, nil
	}
	current := c.pending
	if current == nil {
		current = &flight[T]{done: make(chan struct{})}
		c.pending = current
		go c.refresh(app, current, load)
	}
	c.mu.Unlock()
	if !fresh && !at.IsZero() {
		return cached, nil
	}
	select {
	case <-current.done:
		return current.value, current.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (c *resource[T]) refresh(app context.Context, current *flight[T], load func(context.Context) (T, error)) {
	ctx, cancel := context.WithTimeout(app, 25*time.Second)
	defer cancel()
	current.value, current.err = load(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == current {
		c.pending = nil
		if current.err == nil {
			c.cached, c.at = current.value, time.Now()
		} else if !c.at.IsZero() {
			// Back off after a failed background refresh while retaining the last good data.
			c.at = time.Now()
		}
	}
	close(current.done)
}

func (c *resource[T]) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero T
	c.cached, c.at, c.pending = zero, time.Time{}, nil
}

func (s *Server) cloud(ctx context.Context, fresh bool) *snapshot {
	out := &snapshot{}
	var wg sync.WaitGroup
	wg.Add(5)
	go func() { defer wg.Done(); out.Rules, out.err = s.rules.get(ctx, s.Context, fresh, s.Live.Rules) }()
	go func() {
		defer wg.Done()
		out.Tunnels, _ = s.tunnels.get(ctx, s.Context, fresh, s.Live.Tunnels)
	}()
	go func() {
		defer wg.Done()
		out.Protection, _ = s.protection.get(ctx, s.Context, fresh, s.Live.Protection)
		if out.Protection == nil {
			out.Protection = map[string]cloudflare.Protection{}
		}
	}()
	go func() {
		defer wg.Done()
		out.Policies, _ = s.policies.get(ctx, s.Context, fresh, s.Live.Policies)
		if out.Policies == nil {
			out.Policies = []cloudflare.Policy{}
		}
	}()
	go func() {
		defer wg.Done()
		out.Records, _ = s.records.get(ctx, s.Context, fresh, s.Live.Records)
		if out.Records == nil {
			out.Records = []cloudflare.Record{}
		}
	}()
	wg.Wait()
	return out
}

type subscriber struct {
	routes, logs chan struct{}
}

type Hub struct {
	mu        sync.Mutex
	listeners map[subscriber]struct{}
}

func (h *Hub) RoutesChanged() { h.notify(true) }
func (h *Hub) LogsChanged()   { h.notify(false) }

func (h *Hub) notify(routes bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for listener := range h.listeners {
		queue := listener.logs
		if routes {
			queue = listener.routes
		}
		select {
		case queue <- struct{}{}:
		default:
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/static/favicon.svg", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /index.html", s.page)
	mux.HandleFunc("GET /partials/{name}", s.partial)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.Probe(ctx); err != nil {
			http.Error(w, "Docker unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /api/state", s.state)
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.Logs.Recent()) })
	mux.HandleFunc("POST /api/routes/delete", s.remove)
	mux.HandleFunc("POST /routes/{hostname}/delete", s.remove)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	state, err := store.Load(s.Path)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	body := map[string]any{"timestamp": state.Timestamp, "startedAt": s.Started, "deleteGracePeriodMs": s.Grace.Milliseconds(), "status": s.Status, "tunnels": state.Tunnels}
	query := r.URL.Query()
	if query.Has("live") && s.startup() == "ready" {
		live := s.cloud(r.Context(), query.Has("fresh"))
		if live.err == nil {
			body["unmanagedRoutes"] = unmanaged(live, state)
			body["accessProtection"] = live.Protection
			body["reusablePolicies"] = live.Policies
			body["dnsRecords"] = live.Records
		}
	}
	writeJSON(w, 200, body)
}

// group is one tunnel with the routes Flareducto does not manage. Only the
// tunnel Flareducto itself manages (Current) can have its routes deleted.
type group struct {
	cloudflare.Tunnel
}

// unmanagedGroups lists every tunnel with its unmanaged routes. For the
// current tunnel those are the ingress rules missing from Flareducto's state;
// for any other tunnel, all of them.
func unmanagedGroups(tunnels []cloudflare.Tunnel, state store.State) ([]group, int) {
	groups := make([]group, 0, len(tunnels))
	count := 0
	for _, tunnel := range tunnels {
		g := group{tunnel}
		g.Rules = []cloudflare.Rule{}
		for _, rule := range tunnel.Rules {
			if _, managed := state.Tunnels[rule.Hostname]; tunnel.Current && managed {
				continue
			}
			g.Rules = append(g.Rules, rule)
		}
		count += len(g.Rules)
		groups = append(groups, g)
	}
	return groups, count
}

func unmanaged(live *snapshot, state store.State) []cloudflare.Rule {
	rules := []cloudflare.Rule{}
	for _, rule := range live.Rules {
		if _, ok := state.Tunnels[rule.Hostname]; !ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func (s *Server) startup() string {
	if s.Startup == nil {
		return "ready"
	}
	return s.Startup()
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "cross-origin request"})
		return
	}
	host := r.PathValue("hostname")
	if r.URL.Path == "/api/routes/delete" {
		var body struct{ Hostname string }
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		host = body.Hostname
	}
	if host == "" {
		writeJSON(w, 400, map[string]string{"error": "hostname required"})
		return
	}
	if s.startup() != "ready" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "initial synchronization is not complete"})
		return
	}
	if err := s.Delete(r.Context(), host); err != nil {
		slog.Error("Manual route deletion failed", "hostname", host, "error", err)
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	s.rules.clear()
	s.tunnels.clear()
	s.records.clear()
	s.protection.clear()
	s.policies.clear()
	slog.Info("Route deleted manually", "hostname", host)
	writeJSON(w, 200, map[string]bool{"success": true})
}

func sameOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	raw := r.Header.Get("Origin")
	if raw == "" {
		return true
	}
	origin, err := url.Parse(raw)
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return err == nil && origin.Scheme == scheme && strings.EqualFold(origin.Host, r.Host) &&
		origin.Path == "" && origin.RawQuery == "" && origin.Fragment == "" && origin.User == nil
}

type view struct {
	Status                     cloudflare.Status
	Tunnels                    map[string]store.Tunnel
	Grace                      int64
	Active, Pending, Protected int
	Logs                       []logbuf.Entry
	Unmanaged                  []cloudflare.Rule
	Groups                     []group
	UnmanagedCount             int
	Live                       *snapshot
	Startup                    string
}

var pages = template.Must(template.New("pages").Funcs(template.FuncMap{
	"logtime": func(value any) string {
		ms, _ := value.(int64)
		return time.UnixMilli(ms).Format("15:04:05")
	},
	// Splits "app.example.com" into "app" and ".example.com" so the
	// subdomain can carry the weight and the zone can recede.
	"hostparts": func(hostname string) [2]string {
		if name, zone, ok := strings.Cut(hostname, "."); ok {
			return [2]string{name, "." + zone}
		}
		return [2]string{hostname, ""}
	},
}).ParseFS(assets, "templates/*.html"))

func (s *Server) local() (view, store.State, error) {
	startup := s.startup()
	state, err := store.Load(s.Path)
	v := view{Status: s.Status, Tunnels: state.Tunnels, Grace: s.Grace.Milliseconds(), Logs: s.Logs.Recent(), Startup: startup}
	if err != nil && startup != "ready" {
		return v, state, nil
	}
	for _, route := range state.Tunnels {
		if route.StaleSince != nil {
			v.Pending++
		} else {
			v.Active++
		}
		if route.AccessAppID != nil {
			v.Protected++
		}
	}
	return v, state, err
}

func render(w http.ResponseWriter, name string, v view) {
	var body bytes.Buffer
	if err := pages.ExecuteTemplate(&body, name, v); err != nil {
		slog.Error("Template rendering failed", "error", err)
		http.Error(w, "Error al cargar el panel", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = body.WriteTo(w)
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	v, _, err := s.local()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	render(w, "page", v)
}

func (s *Server) partial(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ctx, fresh := r.Context(), r.URL.Query().Has("fresh")
	var v view
	var state store.State
	var err error
	switch name {
	case "logs":
		v.Logs = s.Logs.Recent()
	case "routes", "summary", "unmanaged", "live":
		v, state, err = s.local()
	case "dns", "access", "protection":
		v.Status = s.Status
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	v.Live = &snapshot{}
	if v.Startup != "ready" && (name == "unmanaged" || name == "live") {
		render(w, "unmanaged", v)
		return
	}
	switch name {
	case "live":
		v.Live = s.cloud(ctx, fresh)
		err = v.Live.err
		v.Unmanaged = unmanaged(v.Live, state)
		v.Groups, v.UnmanagedCount = unmanagedGroups(v.Live.Tunnels, state)
	case "unmanaged":
		v.Live.Tunnels, err = s.tunnels.get(ctx, s.Context, fresh, s.Live.Tunnels)
		v.Groups, v.UnmanagedCount = unmanagedGroups(v.Live.Tunnels, state)
	case "dns":
		v.Live.Records, err = s.records.get(ctx, s.Context, fresh, s.Live.Records)
	case "access":
		v.Live.Policies, err = s.policies.get(ctx, s.Context, fresh, s.Live.Policies)
	case "protection":
		v.Live.Protection, err = s.protection.get(ctx, s.Context, fresh, s.Live.Protection)
	}
	if err != nil {
		slog.Warn("Cloudflare dashboard read failed", "section", name, "error", err)
		http.Error(w, "No se pudo cargar Cloudflare", 502)
		return
	}
	render(w, name, v)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	updates := subscriber{routes: make(chan struct{}, 1), logs: make(chan struct{}, 1)}
	s.Updates.mu.Lock()
	if s.Updates.listeners == nil {
		s.Updates.listeners = make(map[subscriber]struct{})
	}
	s.Updates.listeners[updates] = struct{}{}
	s.Updates.mu.Unlock()
	defer func() {
		s.Updates.mu.Lock()
		delete(s.Updates.listeners, updates)
		s.Updates.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	const routeEvent = "event: routes\ndata: local\n\n"
	const logEvent = "event: logs\ndata: local\n\n"
	message := routeEvent + logEvent
	for {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprint(w, message); err != nil {
			return
		}
		if err := controller.Flush(); err != nil {
			return
		}
		select {
		case <-s.Context.Done():
			return
		case <-r.Context().Done():
			return
		case <-updates.routes:
			message = routeEvent
		case <-updates.logs:
			message = logEvent
		case <-tick.C:
			message = ": keepalive\n\n"
		}
	}
}
