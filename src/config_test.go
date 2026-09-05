package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lights.toml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigValid(t *testing.T) {
	path := writeTempConfig(t, `
[rooms.living.couch]
address = "192.168.1.10"
[rooms.living.lamp]
address = "192.168.1.11"
[rooms.kitchen.ceiling]
address = "kitchen.local"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Rooms) != 2 {
		t.Fatalf("want 2 rooms, got %d", len(cfg.Rooms))
	}
	if cfg.Rooms["living"]["couch"].Address != "192.168.1.10" {
		t.Fatalf("wrong address: %+v", cfg.Rooms["living"]["couch"])
	}
	if cfg.Rooms["kitchen"]["ceiling"].Address != "kitchen.local" {
		t.Fatalf("hostname address not preserved")
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "does-not-exist.toml")); err == nil {
		t.Fatal("want error for missing file, got nil")
	}
}

func TestLoadConfigBadTOML(t *testing.T) {
	path := writeTempConfig(t, `this is [[[ not toml`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("want error for malformed TOML, got nil")
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name:    "no rooms",
			cfg:     Config{},
			wantErr: true,
		},
		{
			name: "room with no lights",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"living": {},
			}},
			wantErr: true,
		},
		{
			name: "reserved light name all",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"living": {"all": {Address: "1.2.3.4"}},
			}},
			wantErr: true,
		},
		{
			name: "empty address",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"living": {"couch": {Address: "  "}},
			}},
			wantErr: true,
		},
		{
			name: "slash in room name",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"liv/ing": {"couch": {Address: "1.2.3.4"}},
			}},
			wantErr: true,
		},
		{
			name: "slash in light name",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"living": {"cou/ch": {Address: "1.2.3.4"}},
			}},
			wantErr: true,
		},
		{
			name: "dotdot room",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"..": {"couch": {Address: "1.2.3.4"}},
			}},
			wantErr: true,
		},
		{
			name: "valid minimal",
			cfg: Config{Rooms: map[string]map[string]LightConfig{
				"living": {"couch": {Address: "1.2.3.4"}},
			}},
			wantErr: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoadConfigRejectsReservedName(t *testing.T) {
	path := writeTempConfig(t, `
[rooms.living.all]
address = "192.168.1.10"
`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("want error for light named 'all', got nil")
	}
}

func TestExampleConfigLoads(t *testing.T) {
	// Guards the shipped example against schema drift.
	if _, err := os.Stat("../../lights.toml.example"); err != nil {
		t.Skip("example file not found relative to src/")
	}
	cfg, err := LoadConfig("../../lights.toml.example")
	if err != nil {
		t.Fatalf("example config must load: %v", err)
	}
	if len(cfg.Rooms) == 0 {
		t.Fatal("example config has no rooms")
	}
}
