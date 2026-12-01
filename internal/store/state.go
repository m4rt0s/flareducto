package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type State struct {
	Timestamp  string            `json:"timestamp"`
	Containers []Container       `json:"containers"`
	Tunnels    map[string]Tunnel `json:"tunnels"`
	Domains    map[string]Domain `json:"domains"`
}

type Container struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	Image           string            `json:"Image"`
	State           string            `json:"State"`
	Status          string            `json:"Status"`
	NetworkSettings json.RawMessage   `json:"NetworkSettings,omitempty"`
	Ports           []Port            `json:"Ports,omitempty"`
	Labels          map[string]string `json:"Labels,omitempty"`
	Mounts          []json.RawMessage `json:"Mounts,omitempty"`
	Created         string            `json:"created"`
}

type Port struct {
	IP          *string `json:"IP,omitempty"`
	PrivatePort int     `json:"PrivatePort"`
	PublicPort  *int    `json:"PublicPort,omitempty"`
	Type        string  `json:"Type"`
}

type Tunnel struct {
	Hostname     string  `json:"hostname"`
	Service      string  `json:"service"`
	LastSync     string  `json:"lastSync"`
	TunnelID     string  `json:"tunnelId"`
	ConfigStatus string  `json:"configStatus"`
	DNSStatus    *string `json:"dnsStatus,omitempty"`
	StaleSince   *string `json:"staleSince,omitempty"`
	AccessAppID  *string `json:"accessAppId,omitempty"`
}

type Domain struct {
	Hostname string `json:"hostname"`
	Target   string `json:"target"`
	LastSync string `json:"lastSync"`
	Status   string `json:"status"`
}

func Timestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func New(now time.Time) State {
	return State{
		Timestamp: Timestamp(now), Containers: []Container{},
		Tunnels: map[string]Tunnel{}, Domains: map[string]Domain{},
	}
}

func Load(path string) (State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		// A dangling symlink or an inaccessible parent is not an empty store.
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				return New(time.Now()), nil
			}
		}
		return State{}, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, fmt.Errorf("decode state: %w", err)
	}
	if err := state.validate(); err != nil {
		return State{}, err
	}
	if err := validateRequiredFields(data); err != nil {
		return State{}, err
	}
	return state, nil
}

// Go's JSON decoder accepts absent or null scalar fields as zero values.
// Check their presence before treating an existing file as usable.
func validateRequiredFields(data []byte) error {
	type object = map[string]json.RawMessage
	var records struct {
		Containers []object
		Tunnels    map[string]object
		Domains    map[string]object
	}
	if err := json.Unmarshal(data, &records); err != nil {
		return err
	}
	for i, container := range records.Containers {
		if err := require(container, "Id", "Names", "Image", "State", "Status", "created"); err != nil {
			return fmt.Errorf("container %d: %w", i, err)
		}
		if raw, ok := container["Ports"]; ok {
			var ports []object
			if err := json.Unmarshal(raw, &ports); err != nil || ports == nil {
				return fmt.Errorf("container %d: invalid Ports", i)
			}
			for _, port := range ports {
				if err := require(port, "PrivatePort", "Type"); err != nil {
					return fmt.Errorf("container %d port: %w", i, err)
				}
			}
		}
	}
	for name, tunnel := range records.Tunnels {
		if err := require(tunnel, "hostname", "service", "lastSync", "tunnelId", "configStatus"); err != nil {
			return fmt.Errorf("tunnel %q: %w", name, err)
		}
	}
	for name, domain := range records.Domains {
		if err := require(domain, "hostname", "target", "lastSync", "status"); err != nil {
			return fmt.Errorf("domain %q: %w", name, err)
		}
	}
	return nil
}

func require(record map[string]json.RawMessage, fields ...string) error {
	for _, field := range fields {
		raw, ok := record[field]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("missing required field %s", field)
		}
	}
	return nil
}

func (s State) validate() error {
	if s.Containers == nil || s.Tunnels == nil || s.Domains == nil {
		return errors.New("state requires containers, tunnels and domains")
	}
	if !validTimestamp(s.Timestamp) {
		return errors.New("invalid state timestamp")
	}
	for i, container := range s.Containers {
		if container.Names == nil || !validTimestamp(container.Created) {
			return fmt.Errorf("invalid container at index %d", i)
		}
	}
	for hostname, tunnel := range s.Tunnels {
		if !validTimestamp(tunnel.LastSync) {
			return fmt.Errorf("invalid lastSync for tunnel %q", hostname)
		}
	}
	for hostname, domain := range s.Domains {
		if !validTimestamp(domain.LastSync) {
			return fmt.Errorf("invalid lastSync for domain %q", hostname)
		}
	}
	return nil
}

func validTimestamp(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && strings.HasSuffix(value, "Z") && !strings.Contains(value, ",")
}

// Save atomically replaces the file. Callers must serialize read-modify-write
// transactions with any related Cloudflare mutations.
func Save(path string, state State) error {
	if err := state.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".flareducto-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
