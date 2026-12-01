package config

import (
	"testing"
	"time"
)

func TestLoadCredentialsAndDefaults(t *testing.T) {
	env := map[string]string{
		"CF_ACCOUNT_ID": "account", "CF_TUNNEL_ID": "tunnel", "CF_ZONE_ID": "zone",
		"CF_API_TOKEN": "token", "CF_API_KEY": "key", "CF_API_EMAIL": "test@example.com",
	}
	getenv := func(key string) string { return env[key] }
	cfg, err := Load(getenv)
	if err != nil || cfg.APIToken != "token" || cfg.APIKey != "" || cfg.WebPort != 9091 ||
		cfg.WatchInterval != time.Second || cfg.DeleteGracePeriod != 5*time.Minute {
		t.Fatal("token precedence or defaults differ")
	}
	delete(env, "CF_API_TOKEN")
	env["FLAREDUCTO_DELETE_GRACE_PERIOD_MS"] = "0"
	cfg, err = Load(getenv)
	if err != nil || cfg.APIKey != "key" || cfg.APIEmail != "test@example.com" || cfg.DeleteGracePeriod != 0 {
		t.Fatal("legacy auth or zero grace period rejected")
	}
	delete(env, "CF_API_EMAIL")
	if _, err := Load(getenv); err == nil {
		t.Fatal("incomplete legacy authentication accepted")
	}
	env["CF_API_TOKEN"] = "token"
	env["FLAREDUCTO_WATCH_INTERVAL"] = "0"
	if _, err := Load(getenv); err == nil {
		t.Fatal("zero ticker interval accepted")
	}
}
