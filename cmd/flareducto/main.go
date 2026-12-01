package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/m4rt0s/flareducto/internal/cloudflare"
	"github.com/m4rt0s/flareducto/internal/config"
	"github.com/m4rt0s/flareducto/internal/docker"
	"github.com/m4rt0s/flareducto/internal/logbuf"
	"github.com/m4rt0s/flareducto/internal/reconcile"
	"github.com/m4rt0s/flareducto/internal/store"
	"github.com/m4rt0s/flareducto/internal/web"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch {
		case len(args) == 1 && args[0] == "healthcheck":
			return healthcheck()
		case len(args) == 1 && args[0] == "version":
			fmt.Println(version)
			return nil
		default:
			return errors.New("usage: flareducto [healthcheck|version]")
		}
	}
	started := store.Timestamp(time.Now())
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	const path = "data/flareducto.json"
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dockerClient, err := docker.New(cfg.DockerHost)
	if err != nil {
		return err
	}
	defer dockerClient.Close()
	cf := cloudflare.New(cfg)
	initCtx, cancelInit := context.WithTimeout(ctx, 30*time.Second)
	err = cf.Init(initCtx)
	cancelInit()
	if err != nil {
		return fmt.Errorf("initialize Cloudflare: %w", err)
	}
	panel := &web.Server{
		Context: ctx, Status: cf.Status, Path: path, Started: started,
		Grace: cfg.DeleteGracePeriod, Live: cf,
		Probe: func(ctx context.Context) error {
			_, err := dockerClient.List(ctx)
			return err
		},
	}
	panel.Logs = &logbuf.Buffer{Notify: panel.Updates.LogsChanged}
	slog.SetDefault(slog.New(logbuf.Handler{
		Handler: slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}),
		Buffer:  panel.Logs,
	}))
	reconciler := &reconcile.Reconciler{
		Docker: dockerClient, Cloudflare: cf, Path: path, Domain: cf.Status.ZoneName,
		Grace: cfg.DeleteGracePeriod, Now: time.Now, Changed: panel.Updates.RoutesChanged,
		StartupChanged: panel.Updates.RoutesChanged,
	}
	panel.Delete = reconciler.Delete
	panel.Startup = reconciler.Startup
	httpServer := &http.Server{
		Addr: ":" + strconv.Itoa(cfg.WebPort), Handler: panel.Handler(),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	listener, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		return err
	}
	requests := make(chan struct{}, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		dockerClient.Watch(ctx, func() {
			select {
			case requests <- struct{}{}:
			default:
			}
		})
	}()
	go func() {
		defer workers.Done()
		reconciler.Run(ctx, cfg.WatchInterval, requests)
	}()
	httpErr := make(chan error, 1)
	go func() { httpErr <- httpServer.Serve(listener) }()
	slog.Info("Dashboard listening", "address", listener.Addr().String(), "version", version)
	select {
	case <-ctx.Done():
	case err = <-httpErr:
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := httpServer.Shutdown(shutdown)
	workers.Wait()
	return errors.Join(err, shutdownErr)
}

func healthcheck() error {
	port := os.Getenv("WEB_UI_PORT")
	if port == "" {
		port = "9091"
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("invalid WEB_UI_PORT")
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck returned %s", resp.Status)
	}
	return nil
}
