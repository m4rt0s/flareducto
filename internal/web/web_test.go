package web

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m4rt0s/flareducto/internal/cloudflare"
	"github.com/m4rt0s/flareducto/internal/logbuf"
	"github.com/m4rt0s/flareducto/internal/store"
)

type liveFake struct {
	reads, tunnelReads, protectionReads, recordReads, policyReads atomic.Int32
}

func (l *liveFake) Rules(context.Context) ([]cloudflare.Rule, error) {
	l.reads.Add(1)
	return []cloudflare.Rule{{Hostname: "manual.example.com", Service: "http://manual:80"}}, nil
}

func (l *liveFake) Tunnels(context.Context) ([]cloudflare.Tunnel, error) {
	l.tunnelReads.Add(1)
	return []cloudflare.Tunnel{
		{ID: "t1", Name: "casa", Status: "healthy", ConfigSrc: "cloudflare", Current: true, Rules: []cloudflare.Rule{
			{Hostname: "app.example.com", Service: "http://app:80"},
			{Hostname: "manual.example.com", Service: "http://manual:80"},
		}},
		{ID: "t2", Name: "oficina", Status: "down", ConfigSrc: "cloudflare", Rules: []cloudflare.Rule{
			{Hostname: "otro.example.com", Service: "http://otro:80"},
		}},
		{ID: "t3", Name: "portatil", Status: "inactive", ConfigSrc: "local", Rules: []cloudflare.Rule{}},
	}, nil
}

func (l *liveFake) Protection(context.Context) (map[string]cloudflare.Protection, error) {
	l.protectionReads.Add(1)
	return map[string]cloudflare.Protection{}, nil
}

func (l *liveFake) Policies(context.Context) ([]cloudflare.Policy, error) {
	l.policyReads.Add(1)
	return []cloudflare.Policy{}, nil
}

func (l *liveFake) Records(context.Context) ([]cloudflare.Record, error) {
	l.recordReads.Add(1)
	return []cloudflare.Record{}, nil
}

func TestDashboardAndLegacyEndpoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := store.New(time.Now())
	stamp := state.Timestamp
	state.Tunnels["app.example.com"] = store.Tunnel{
		Hostname: "app.example.com", Service: "http://app:80", LastSync: stamp, StaleSince: &stamp,
	}
	if err := store.Save(path, state); err != nil {
		t.Fatal(err)
	}
	live := &liveFake{}
	healthy := true
	deleted := ""
	server := &Server{
		Context: t.Context(), Path: path, Logs: &logbuf.Buffer{}, Live: live,
		Probe: func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 2*time.Second {
				t.Error("probe has no independent timeout")
			}
			if !healthy {
				return errors.New("offline")
			}
			return nil
		},
		Delete: func(_ context.Context, host string) error { deleted = host; return nil },
	}
	h := server.Handler()
	call := func(method, path, body, origin string) (int, string) {
		r := httptest.NewRequest(method, "http://dock.local"+path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for route, expected := range map[string]string{
		"/": "data-since", "/partials/routes": "app.example.com", "/partials/summary": "Rutas activas",
		"/partials/logs": "No hay registros", "/api/state": `"tunnels":`, "/api/logs": "[]",
	} {
		status, body := call(http.MethodGet, route, "", "")
		if status != 200 || !strings.Contains(body, expected) {
			t.Errorf("%s: %d %s", route, status, body)
		}
	}
	_, page := call(http.MethodGet, "/", "", "")
	if !strings.Contains(page, `hx-get="/partials/unmanaged" hx-trigger="load, sse:routes"`) {
		t.Error("live fragment must refresh when managed routes change")
	}
	if live.reads.Load() != 0 {
		t.Fatal("local endpoints read Cloudflare")
	}
	status, body := call(http.MethodGet, "/api/state?live&fresh", "", "")
	if status != 200 || !strings.Contains(body, `"unmanagedRoutes":[{"hostname":"manual.example.com"`) {
		t.Fatalf("legacy live response: %d %s", status, body)
	}
	status, body = call(http.MethodGet, "/partials/live", "", "")
	if status != 200 || !strings.Contains(body, "manual.example.com") || live.reads.Load() != 1 {
		t.Fatalf("live fragment: %d %s; reads %d", status, body, live.reads.Load())
	}
	for _, want := range []string{"oficina", "otro.example.com", "portatil", "Se configura en local", "Gestionado por Flareducto"} {
		if !strings.Contains(body, want) {
			t.Errorf("live fragment misses %q", want)
		}
	}
	if strings.Contains(body, "app.example.com") {
		t.Error("a route managed by Flareducto was listed as unmanaged")
	}
	if strings.Count(body, "data-delete=") != 1 {
		t.Errorf("only the current tunnel's routes can be deleted; found %d delete buttons", strings.Count(body, "data-delete="))
	}
	for _, route := range []string{"/api/routes/delete", "/routes/app.example.com/delete"} {
		status, _ = call(http.MethodPost, route, `{"hostname":"app.example.com"}`, "http://elsewhere.local")
		if status != 403 || deleted != "" {
			t.Errorf("foreign origin accepted by %s", route)
		}
	}
	status, body = call(http.MethodPost, "/api/routes/delete", `{"hostname":"app.example.com"}`, "")
	if status != 200 || !strings.Contains(body, `"success":true`) || deleted != "app.example.com" {
		t.Errorf("delete response: %d %s, %q", status, body, deleted)
	}
	for _, want := range []int{200, 503, 200} {
		healthy = want == 200
		if status, _ := call(http.MethodGet, "/healthz", "", ""); status != want {
			t.Errorf("healthz: got %d want %d", status, want)
		}
	}
}

func TestEventStreamDoesNotReadCloudflare(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	live := &liveFake{}
	panel := &Server{Context: ctx, Live: live}
	httpServer := httptest.NewServer(panel.Handler())
	defer httpServer.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := httpServer.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	nextEvent := func() string {
		t.Helper()
		for scanner.Scan() {
			if text := scanner.Text(); strings.HasPrefix(text, "event: ") {
				return text
			}
		}
		t.Fatalf("no SSE event: %v", scanner.Err())
		return ""
	}
	if nextEvent() != "event: routes" || nextEvent() != "event: logs" {
		t.Fatal("initial event set differs")
	}
	panel.Updates.RoutesChanged()
	if nextEvent() != "event: routes" {
		t.Fatal("route event missing")
	}
	panel.Updates.LogsChanged()
	if nextEvent() != "event: logs" {
		t.Fatal("log event missing")
	}
	if live.reads.Load() != 0 {
		t.Fatal("SSE read Cloudflare")
	}
}

func TestCloudflareSectionsLoadIndependently(t *testing.T) {
	live := &liveFake{}
	panel := &Server{Context: t.Context(), Live: live, Logs: &logbuf.Buffer{}, Path: filepath.Join(t.TempDir(), "state.json")}
	h := panel.Handler()
	for _, name := range []string{"dns", "dns", "dns?fresh", "unmanaged"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/partials/"+name, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	if live.recordReads.Load() != 2 || live.reads.Load() != 0 || live.tunnelReads.Load() != 1 || live.policyReads.Load() != 0 || live.protectionReads.Load() != 0 {
		t.Fatalf("unexpected fetch counts: DNS %d, routes %d, policies %d, protection %d", live.recordReads.Load(), live.reads.Load(), live.policyReads.Load(), live.protectionReads.Load())
	}
}

func TestStartupBlocksUnmanagedAndDelete(t *testing.T) {
	live := &liveFake{}
	phase, deleted := "syncing", false
	panel := &Server{
		Context: t.Context(), Live: live, Logs: &logbuf.Buffer{}, Path: filepath.Join(t.TempDir(), "state.json"),
		Startup: func() string { return phase },
		Delete:  func(context.Context, string) error { deleted = true; return nil },
	}
	h := panel.Handler()
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	if w := call("GET", "/partials/unmanaged"); !strings.Contains(w.Body.String(), "Sincronizando rutas") ||
		strings.Contains(w.Body.String(), "manual.example.com") || live.tunnelReads.Load() != 0 {
		t.Fatalf("premature unmanaged list: %s", w.Body)
	}
	for phase, expected := range map[string]string{
		"docker": "No se pudo leer Docker", "cloudflare": "Cloudflare. Reintentando", "storage": "estado local",
	} {
		panel.Startup = func() string { return phase }
		w := call("GET", "/partials/summary")
		if !strings.Contains(w.Body.String(), expected) {
			t.Fatalf("missing diagnostic for %s: %s", phase, w.Body)
		}
	}
	panel.Startup = func() string { return phase }
	if w := call("POST", "/routes/manual.example.com/delete"); w.Code != http.StatusServiceUnavailable || deleted {
		t.Fatalf("premature delete returned %d, deleted=%v", w.Code, deleted)
	}
	phase = "ready"
	if w := call("GET", "/partials/unmanaged"); !strings.Contains(w.Body.String(), "manual.example.com") || live.tunnelReads.Load() != 1 {
		t.Fatalf("missing unmanaged route after startup: %s", w.Body)
	}
}

func TestFavicon(t *testing.T) {
	panel := &Server{Context: t.Context(), Logs: &logbuf.Buffer{}, Path: filepath.Join(t.TempDir(), "state.json")}
	h := panel.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	if w := get("/"); !strings.Contains(w.Body.String(), `rel="icon"`) {
		t.Error("page does not link a favicon")
	}
	if w := get("/static/favicon.svg"); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "image/svg+xml") {
		t.Errorf("favicon: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if w := get("/favicon.ico"); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/static/favicon.svg" {
		t.Errorf("/favicon.ico: %d %s", w.Code, w.Header().Get("Location"))
	}
}
