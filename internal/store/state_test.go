package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPersistedStateRoundTrip(t *testing.T) {
	fixture := "testdata/persisted-state.json"
	state, err := Load(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "data", "flareducto.json")
	if err := Save(path, state); err != nil {
		t.Fatal(err)
	}

	read := func(path string) any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var result any
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if !reflect.DeepEqual(read(fixture), read(path)) {
		t.Fatal("the persisted state changed after a round trip")
	}
}

func TestEmptyAndInvalidState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flareducto.json")
	state, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, state); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		`{"containers":[],"tunnels":{}}`,
		`{"timestamp":"2026-12-01T10:00:00Z","containers":[],"domains":{},"tunnels":{"app":{"lastSync":"2026-12-01T10:00:00Z"}}}`,
	} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatalf("invalid existing state accepted: %s", invalid)
		}
	}
}
