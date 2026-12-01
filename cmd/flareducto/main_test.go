package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunRejectsUnknownArguments(t *testing.T) {
	for _, args := range [][]string{{"nope"}, {"healthcheck", "extra"}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Fatalf("run(%v) = %v, want usage error", args, err)
		}
	}
}

func TestRunVersion(t *testing.T) {
	if err := run([]string{"version"}); err != nil {
		t.Fatal(err)
	}
}

func serveHealth(t *testing.T, status int) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("path = %s, want /healthz", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func TestHealthcheck(t *testing.T) {
	t.Setenv("WEB_UI_PORT", serveHealth(t, http.StatusOK))
	if err := healthcheck(); err != nil {
		t.Fatalf("healthy server: %v", err)
	}
	t.Setenv("WEB_UI_PORT", serveHealth(t, http.StatusServiceUnavailable))
	if err := healthcheck(); err == nil {
		t.Fatal("503 should fail the healthcheck")
	}
	t.Setenv("WEB_UI_PORT", "not-a-port")
	if err := healthcheck(); err == nil {
		t.Fatal("invalid port should fail")
	}
}
