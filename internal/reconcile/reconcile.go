package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/m4rt0s/flareducto/internal/labels"
	"github.com/m4rt0s/flareducto/internal/store"
)

type Docker interface {
	List(context.Context) ([]store.Container, error)
}

type Cloudflare interface {
	Sync(context.Context, labels.Route, store.Tunnel, bool) (store.Tunnel, bool, error)
	Delete(context.Context, string, *string) error
}

type Reconciler struct {
	Docker         Docker
	Cloudflare     Cloudflare
	Path, Domain   string
	Grace          time.Duration
	Now            func() time.Time
	Changed        func()
	StartupChanged func()

	mu       sync.Mutex
	previous map[string]string
	pending  map[string]bool
	ready    bool
	startup  atomic.Pointer[string]
}

func (r *Reconciler) Startup() string {
	if status := r.startup.Load(); status != nil {
		return *status
	}
	return "syncing"
}

func (r *Reconciler) reportStartup(status string) {
	old := r.Startup()
	if old == "ready" || old == status {
		return
	}
	r.startup.Store(&status)
	if r.StartupChanged != nil {
		r.StartupChanged()
	}
}

func (r *Reconciler) Pass(ctx context.Context) error {
	return r.pass(ctx, true)
}

func (r *Reconciler) pass(ctx context.Context, fallback bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	started := time.Now()
	phase := started
	state, err := store.Load(r.Path)
	if err != nil {
		r.reportStartup("storage")
		return fmt.Errorf("read route state: %w", err)
	}
	storageElapsed := time.Since(phase)
	phase = time.Now()
	containers, err := r.Docker.List(ctx)
	if err != nil {
		r.reportStartup("docker")
		return fmt.Errorf("list Docker containers: %w", err)
	}
	dockerElapsed := time.Since(phase)
	phase = time.Now()
	cloudFailed := false
	first := r.previous == nil
	protect := first || (!r.ready && !fallback)
	next := make(map[string]string, len(containers))
	pending := make(map[string]bool)
	active := make(map[string]bool)
	canCleanUp := true
	now := r.Now()
	changed := !slices.EqualFunc(state.Containers, containers, equalContainer)
	state.Containers = containers
	for _, container := range containers {
		route, enabled, err := labels.Parse(container, r.Domain)
		if err != nil {
			slog.Warn("Invalid container labels", "container", container.ID, "error", err)
			if route.Hostname == "" {
				// Without a hostname, we cannot tell which inactive route belongs to this container.
				canCleanUp = false
				continue
			}
		} else {
			next[container.ID] = container.State
		}
		if !enabled && err == nil {
			continue
		}
		active[route.Hostname] = true
		record, managed := state.Tunnels[route.Hostname]
		if record.StaleSince != nil {
			record.StaleSince = nil
			state.Tunnels[route.Hostname] = record
			changed = true
		}
		if err != nil {
			continue
		}
		if r.previous[container.ID] == "running" {
			if !r.pending[container.ID] {
				continue
			}
			if !fallback {
				pending[container.ID] = true
				continue
			}
		}
		updated, deferred, err := r.Cloudflare.Sync(ctx, route, record, protect && managed)
		if err != nil {
			cloudFailed = true
			slog.Error("Route synchronization failed", "hostname", route.Hostname, "error", err)
		}
		if deferred || err != nil {
			pending[container.ID] = true
		}
		if updated.Hostname != "" {
			updated.LastSync = store.Timestamp(now)
			state.Tunnels[route.Hostname] = updated
			changed = true
		}
	}
	for hostname, record := range state.Tunnels {
		if !canCleanUp || active[hostname] {
			continue
		}
		if record.StaleSince == nil {
			stamp := store.Timestamp(now)
			record.StaleSince = &stamp
			state.Tunnels[hostname] = record
			changed = true
			continue
		}
		stale, err := time.Parse(time.RFC3339Nano, *record.StaleSince)
		if protect || err != nil || now.Sub(stale) < r.Grace {
			continue
		}
		if err := r.Cloudflare.Delete(ctx, hostname, record.AccessAppID); err != nil {
			cloudFailed = true
			slog.Error("Route cleanup failed", "hostname", hostname, "error", err)
			continue
		}
		delete(state.Tunnels, hostname)
		delete(state.Domains, hostname)
		changed = true
	}
	cloudElapsed := time.Since(phase)
	phase = time.Now()
	if changed || first {
		if err := r.save(state, now); err != nil {
			r.reportStartup("storage")
			return fmt.Errorf("save route state: %w", err)
		}
	}
	storageElapsed += time.Since(phase)
	r.previous, r.pending = next, pending
	r.ready = r.ready || (!first && fallback)
	level := slog.LevelDebug
	if cloudFailed || len(pending) > 0 {
		if cloudFailed {
			r.reportStartup("cloudflare")
		}
	} else if r.Startup() != "ready" {
		r.reportStartup("ready")
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "Reconciliation pass", "containers", len(containers), "managed", len(state.Tunnels),
		"docker_ms", dockerElapsed.Milliseconds(), "sync_ms", cloudElapsed.Milliseconds(),
		"storage_ms", storageElapsed.Milliseconds(), "total_ms", time.Since(started).Milliseconds())
	return nil
}

func equalContainer(a, b store.Container) bool {
	return a.ID == b.ID && a.State == b.State && a.Status == b.Status &&
		a.Image == b.Image && a.Created == b.Created && slices.Equal(a.Names, b.Names) &&
		maps.Equal(a.Labels, b.Labels) && equalJSON(a.NetworkSettings, b.NetworkSettings) &&
		slices.EqualFunc(a.Ports, b.Ports, func(a, b store.Port) bool {
			return a.PrivatePort == b.PrivatePort && a.Type == b.Type &&
				equalPointer(a.IP, b.IP) && equalPointer(a.PublicPort, b.PublicPort)
		}) && slices.EqualFunc(a.Mounts, b.Mounts, equalJSON)
}

// Save indents nested JSON while Docker returns compact JSON.
func equalJSON(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func equalPointer[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (r *Reconciler) Delete(ctx context.Context, hostname string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := store.Load(r.Path)
	if err != nil {
		return err
	}
	if err := r.Cloudflare.Delete(ctx, hostname, state.Tunnels[hostname].AccessAppID); err != nil {
		return err
	}
	delete(state.Tunnels, hostname)
	delete(state.Domains, hostname)
	if err := r.save(state, r.Now()); err != nil {
		return err
	}
	for _, container := range state.Containers {
		route, enabled, _ := labels.Parse(container, r.Domain)
		if enabled && route.Hostname == hostname {
			delete(r.pending, container.ID)
		}
	}
	return nil
}

func (r *Reconciler) save(state store.State, now time.Time) error {
	state.Timestamp = store.Timestamp(now)
	if err := store.Save(r.Path, state); err != nil {
		return err
	}
	if r.Changed != nil {
		r.Changed()
	}
	return nil
}

func (r *Reconciler) Run(ctx context.Context, interval time.Duration, requests <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	run := func(fallback bool) {
		if err := r.pass(ctx, fallback); err != nil && ctx.Err() == nil {
			slog.Error("Reconciliation failed", "error", err)
		}
	}
	run(true)
	for ctx.Err() == nil {
		fallback := false
		select {
		case <-ctx.Done():
			return
		case <-requests:
		case <-ticker.C:
			fallback = true
		}
		timer := time.NewTimer(250 * time.Millisecond)
	debounce:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-requests:
			case <-ticker.C:
				fallback = true
			case <-timer.C:
				break debounce
			}
		}
		run(fallback)
	}
}
