package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/m4rt0s/flareducto/internal/labels"
	"github.com/m4rt0s/flareducto/internal/store"
)

type fakeDocker struct {
	containers []store.Container
	err        error
}

func (d *fakeDocker) List(context.Context) ([]store.Container, error) { return d.containers, d.err }

type fakeCloud struct {
	calls   []string
	block   chan struct{}
	reached chan struct{}
}

func (c *fakeCloud) Sync(_ context.Context, route labels.Route, old store.Tunnel, protect bool) (store.Tunnel, bool, error) {
	c.calls = append(c.calls, "sync "+route.Hostname+" "+route.Access)
	if c.block != nil {
		close(c.reached)
		<-c.block
	}
	old.Hostname, old.Service = route.Hostname, route.Service
	if route.Access == "" && old.AccessAppID != nil {
		if protect {
			return old, true, nil
		}
		c.calls = append(c.calls, "remove access "+*old.AccessAppID)
		old.AccessAppID = nil
	}
	return old, false, nil
}

func (c *fakeCloud) Delete(_ context.Context, host string, _ *string) error {
	c.calls = append(c.calls, "delete "+host)
	return nil
}

func TestStartupProtection(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(map[bool]string{true: "restore label", false: "apply deferred deletion"}[restore], func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			path := filepath.Join(t.TempDir(), "state.json")
			state := store.New(now)
			expired, app := store.Timestamp(now.Add(-time.Hour)), "existing-app"
			state.Tunnels["inactive.example.com"] = store.Tunnel{Hostname: "inactive.example.com", LastSync: state.Timestamp, StaleSince: &expired}
			state.Tunnels["app.example.com"] = store.Tunnel{Hostname: "app.example.com", LastSync: state.Timestamp, AccessAppID: &app}
			if err := store.Save(path, state); err != nil {
				t.Fatal(err)
			}
			d := &fakeDocker{containers: []store.Container{{
				ID: "stable-id", Names: []string{"/app"}, State: "running", Created: state.Timestamp,
				Labels: map[string]string{"flareducto.enable": "true"},
			}}, err: errors.New("Docker offline")}
			c := &fakeCloud{}
			r := &Reconciler{Docker: d, Cloudflare: c, Path: path, Domain: "example.com", Grace: time.Minute, Now: func() time.Time { return now }}
			if err := r.Pass(t.Context()); err == nil || len(c.calls) != 0 {
				t.Fatalf("invalid inventory processed: %v %v", err, c.calls)
			}
			d.err = nil
			if err := r.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			state, err := store.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := state.Tunnels["app.example.com"].AccessAppID; got == nil || *got != app {
				t.Fatalf("Access ID lost: %v", got)
			}
			if stale := state.Tunnels["inactive.example.com"].StaleSince; stale == nil || *stale != expired {
				t.Fatalf("expiry changed")
			}
			if !reflect.DeepEqual(c.calls, []string{"sync app.example.com "}) {
				t.Fatalf("first pass calls: %v", c.calls)
			}
			if err := r.pass(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(c.calls, []string{"sync app.example.com "}) {
				t.Fatalf("Docker event bypassed startup protection: %v", c.calls)
			}
			want := []string{"sync app.example.com ", "sync app.example.com ", "remove access existing-app", "delete inactive.example.com"}
			if restore {
				d.containers[0].Labels["flareducto.access"] = "Family"
				d.containers = append(d.containers, store.Container{ID: "reactivated", Names: []string{"/inactive"}, State: "running", Created: state.Timestamp, Labels: map[string]string{"flareducto.enable": "true"}})
				want = []string{"sync app.example.com ", "sync app.example.com Family", "sync inactive.example.com "}
			}
			if err := r.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(c.calls, want) {
				t.Fatalf("later pass calls: %v, want %v", c.calls, want)
			}
		})
	}
}

func TestSerializesExplicitDelete(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "state.json")
	state := store.New(now)
	state.Tunnels["remove.example.com"] = store.Tunnel{Hostname: "remove.example.com", LastSync: state.Timestamp}
	if err := store.Save(path, state); err != nil {
		t.Fatal(err)
	}
	d := &fakeDocker{containers: []store.Container{{
		ID: "id", Names: []string{"/add"}, State: "running", Created: state.Timestamp,
		Labels: map[string]string{"flareducto.enable": "true"},
	}}}
	c := &fakeCloud{block: make(chan struct{}), reached: make(chan struct{})}
	r := &Reconciler{Docker: d, Cloudflare: c, Path: path, Domain: "example.com", Now: func() time.Time { return now }}
	pass, remove := make(chan error, 1), make(chan error, 1)
	go func() { pass <- r.Pass(t.Context()) }()
	<-c.reached
	go func() { remove <- r.Delete(t.Context(), "remove.example.com") }()
	close(c.block)
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	if err := <-remove; err != nil {
		t.Fatal(err)
	}
	final, err := store.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.Tunnels) != 1 || final.Tunnels["add.example.com"].Hostname == "" {
		t.Fatalf("unexpected final state: %v", final.Tunnels)
	}
}

type countingDocker struct {
	listed  chan struct{}
	release chan struct{}
}

func (d countingDocker) List(ctx context.Context) ([]store.Container, error) {
	select {
	case d.listed <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-d.release:
		return []store.Container{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRequestsDuringPassCoalesce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	d := countingDocker{listed: make(chan struct{}), release: make(chan struct{})}
	r := &Reconciler{Docker: d, Cloudflare: &fakeCloud{}, Path: filepath.Join(t.TempDir(), "state.json"), Now: time.Now}
	requests := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx, time.Hour, requests) }()
	defer func() { cancel(); <-done }()
	waitPass := func() {
		t.Helper()
		select {
		case <-d.listed:
		case <-ctx.Done():
			t.Fatal("expected pass")
		}
	}
	waitPass()
	for range 10 {
		select {
		case requests <- struct{}{}:
		default:
		}
	}
	d.release <- struct{}{}
	waitPass()
	d.release <- struct{}{}
	select {
	case <-d.listed:
		t.Fatal("burst caused a third pass")
	case <-time.After(500 * time.Millisecond):
	}
}

func TestUnchangedDockerSnapshotDoesNotEmitStoreUpdate(t *testing.T) {
	now := time.Now()
	d := &fakeDocker{containers: []store.Container{{
		ID: "id", Names: []string{"/app"}, State: "running", Created: store.Timestamp(now),
		NetworkSettings: json.RawMessage(`{"Networks":{"bridge":{"IPAddress":"192.0.2.1"}}}`),
		Mounts:          []json.RawMessage{json.RawMessage(`{"Destination":"/app"}`)},
	}}}
	updates := 0
	r := &Reconciler{
		Docker: d, Cloudflare: &fakeCloud{}, Path: filepath.Join(t.TempDir(), "state.json"),
		Now: time.Now, Changed: func() { updates++ },
	}
	for range 2 {
		if err := r.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if updates != 1 {
		t.Fatalf("unchanged snapshot emitted %d updates, want one", updates)
	}
}

func TestInvalidLabelsDoNotBlockOtherRoutes(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "state.json")
	state := store.New(now)
	expired := store.Timestamp(now.Add(-time.Hour))
	const host = "broken.example.com"
	state.Tunnels[host] = store.Tunnel{Hostname: host, LastSync: state.Timestamp, StaleSince: &expired}
	if err := store.Save(path, state); err != nil {
		t.Fatal(err)
	}
	d := &fakeDocker{containers: []store.Container{
		{ID: "healthy", Names: []string{"/healthy"}, State: "running", Created: state.Timestamp, Labels: map[string]string{"flareducto.enable": "true"}},
		{ID: "broken", Names: []string{"/broken"}, State: "running", Created: state.Timestamp, Labels: map[string]string{"flareducto.enable": "true", "flareducto.port": "oops"}},
	}}
	c := &fakeCloud{}
	r := &Reconciler{Docker: d, Cloudflare: c, Path: path, Domain: "example.com", Now: func() time.Time { return now }}
	for i := 0; i < 2; i++ {
		if err := r.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := store.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Tunnels["healthy.example.com"].Hostname == "" || saved.Tunnels[host].Hostname == "" ||
		!reflect.DeepEqual(c.calls, []string{"sync healthy.example.com "}) {
		t.Fatalf("unexpected state or calls: %+v %v", saved.Tunnels, c.calls)
	}
	d.containers[1].Labels["flareducto.port"] = "8080"
	if err := r.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.calls, []string{"sync healthy.example.com ", "sync broken.example.com "}) {
		t.Fatalf("fixed route was not retried: %v", c.calls)
	}
}
