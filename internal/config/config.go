package config

import (
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

type Config struct {
	AccountID, TunnelID, ZoneID string
	APIToken, APIKey, APIEmail  string
	DockerHost                  string
	WatchInterval               time.Duration
	DeleteGracePeriod           time.Duration
	WebPort                     int
	LogLevel                    slog.Level
}

func Load(env func(string) string) (Config, error) {
	for _, key := range []string{"CF_ACCOUNT_ID", "CF_TUNNEL_ID", "CF_ZONE_ID"} {
		if env(key) == "" {
			return Config{}, fmt.Errorf("%s is required", key)
		}
	}
	cfg := Config{
		AccountID: env("CF_ACCOUNT_ID"), TunnelID: env("CF_TUNNEL_ID"), ZoneID: env("CF_ZONE_ID"),
		APIToken: env("CF_API_TOKEN"), DockerHost: env("DOCKER_HOST"),
	}
	if cfg.APIToken == "" {
		cfg.APIKey, cfg.APIEmail = env("CF_API_KEY"), env("CF_API_EMAIL")
		if cfg.APIKey == "" || cfg.APIEmail == "" {
			return Config{}, fmt.Errorf("set CF_API_TOKEN or both CF_API_KEY and CF_API_EMAIL")
		}
	}

	watch, err := envInt(env, "FLAREDUCTO_WATCH_INTERVAL", 1000, 1, (1<<63-1)/int64(time.Millisecond)/2)
	if err != nil {
		return Config{}, err
	}
	grace, err := envInt(env, "FLAREDUCTO_DELETE_GRACE_PERIOD_MS", 300000, 0, (1<<63-1)/int64(time.Millisecond))
	if err != nil {
		return Config{}, err
	}
	port, err := envInt(env, "WEB_UI_PORT", 9091, 0, 65535)
	if err != nil {
		return Config{}, err
	}
	switch env("LOG_LEVEL") {
	case "trace":
		cfg.LogLevel = slog.Level(-8)
	case "fatal":
		cfg.LogLevel = slog.Level(12)
	case "silent":
		cfg.LogLevel = slog.Level(127)
	case "":
	default:
		if err := cfg.LogLevel.UnmarshalText([]byte(env("LOG_LEVEL"))); err != nil {
			return Config{}, fmt.Errorf("invalid LOG_LEVEL")
		}
	}
	cfg.WatchInterval = time.Duration(watch) * time.Millisecond
	cfg.DeleteGracePeriod = time.Duration(grace) * time.Millisecond
	cfg.WebPort = int(port)
	return cfg, nil
}

func envInt(env func(string) string, name string, fallback, min, max int64) (int64, error) {
	raw := env(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return value, nil
}
