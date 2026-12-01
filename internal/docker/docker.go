package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/m4rt0s/flareducto/internal/store"
	"github.com/moby/moby/client"
)

type Client struct{ *client.Client }

func New(host string) (*Client, error) {
	// Pin the API so the socket proxy need only expose containers and events.
	opts := []client.Opt{client.WithAPIVersion("1.44")}
	if host != "" {
		opts = append(opts, client.WithHost(host))
	}
	sdk, err := client.New(opts...)
	if err != nil {
		return nil, err
	}
	return &Client{sdk}, nil
}

func (c *Client) List(ctx context.Context) ([]store.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := c.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	containers := make([]store.Container, 0, len(result.Items))
	for _, item := range result.Items {
		container := store.Container{
			ID: item.ID, Names: append([]string{}, item.Names...), Image: item.Image,
			State: string(item.State), Status: item.Status, Labels: item.Labels,
			Created: store.Timestamp(time.Unix(item.Created, 0)),
		}
		container.NetworkSettings, err = json.Marshal(item.NetworkSettings)
		if err != nil {
			return nil, err
		}
		for _, mount := range item.Mounts {
			raw, err := json.Marshal(mount)
			if err != nil {
				return nil, err
			}
			container.Mounts = append(container.Mounts, raw)
		}
		for _, port := range item.Ports {
			p := store.Port{PrivatePort: int(port.PrivatePort), Type: port.Type}
			if port.PublicPort != 0 {
				value := int(port.PublicPort)
				p.PublicPort = &value
			}
			if port.IP.IsValid() {
				value := port.IP.String()
				p.IP = &value
			}
			container.Ports = append(container.Ports, p)
		}
		containers = append(containers, container)
	}
	return containers, nil
}

func (c *Client) Watch(ctx context.Context, request func()) {
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		err := c.watch(ctx, request)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("Docker event stream ended", "error", err)
		if time.Since(started) >= 30*time.Second {
			delay = 250 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, 10*time.Second)
	}
}

func (c *Client) watch(ctx context.Context, request func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := c.Events(ctx, client.EventsListOptions{Filters: makeFilters()})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-stream.Err:
			return err
		case <-stream.Messages:
			request()
		}
	}
}

func makeFilters() client.Filters {
	filters := make(client.Filters)
	filters = filters.Add("type", "container")
	for _, action := range []string{"start", "die", "stop", "destroy"} {
		filters = filters.Add("event", action)
	}
	return filters
}
