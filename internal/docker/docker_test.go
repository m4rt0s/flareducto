package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestrictedProxy(t *testing.T) {
	var streams atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected method", r.Method)
		}
		switch r.URL.Path {
		case "/v1.44/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("missing all filter")
			}
			fmt.Fprintln(w, `[{"Id":"id","Names":["/app"],"Image":"app","State":"running","Status":"Up","Created":0,"Ports":[{"PrivatePort":80,"PublicPort":8081,"Type":"tcp"}]}]`)
		case "/v1.44/events":
			streams.Add(1)
			if filter := r.URL.Query().Get("filters"); !strings.Contains(filter, "start") || !strings.Contains(filter, "container") {
				t.Error("bad event filters", filter)
			}
			fmt.Fprintln(w, `{"Type":"container","Action":"start"}`)
		default:
			t.Error("unexpected Docker endpoint", r.URL.Path)
			w.WriteHeader(403)
		}
	}))
	defer api.Close()
	c, err := New(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	containers, err := c.List(t.Context())
	if err != nil || len(containers) != 1 || containers[0].Created != "1970-01-01T00:00:00.000Z" || *containers[0].Ports[0].PublicPort != 8081 {
		t.Fatalf("list: %+v %v", containers, err)
	}
	ctx, cancel := contextWithTimeout(t)
	defer cancel()
	events := make(chan struct{}, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Watch(ctx, func() {
			select {
			case events <- struct{}{}:
			default:
			}
		})
	}()
	for range 2 {
		select {
		case <-events:
		case <-ctx.Done():
			t.Fatal("did not get both events")
		}
	}
	cancel()
	<-done
	if streams.Load() < 2 {
		t.Fatal("stream did not reconnect")
	}
}

func contextWithTimeout(t *testing.T) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), 3*time.Second)
}
