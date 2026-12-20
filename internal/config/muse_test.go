package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMuseSettings(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "admin")
	for _, key := range []string{"MUSE_ENABLED", "MUSE_BASE_URL", "MUSE_API_KEY"} {
		t.Setenv(key, "")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg, err := Load(path)
	if err != nil || cfg.Muse.Enabled || cfg.Muse.BaseURL != "http://127.0.0.1:18610" {
		t.Fatal(err)
	}
	for _, fields := range []map[string]any{{"enabled": true, "api_key": "stored-secret", "base_url": "https://example.test/"}, {"api_key": ""}, {}} {
		result, err := cfg.Update(map[string]any{"muse": fields})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Image.RetentionDays != 30 {
			t.Fatal("lost task retention setting")
		}
		data, _ := json.Marshal(result)
		if strings.Contains(string(data), "stored-secret") || result["muse"].(map[string]any)["api_key_set"] != true {
			t.Fatal("incorrect masking")
		}
	}
	if _, err = cfg.Update(map[string]any{"muse": map[string]any{"base_url": "file:///bad"}}); err == nil {
		t.Fatal("accepted invalid URL")
	}
	cfg, err = Load(path)
	if err != nil || cfg.Muse.APIKey != "stored-secret" || !cfg.Muse.Enabled {
		t.Fatal("persistence", err)
	}
	t.Setenv("MUSE_API_KEY", "env-secret")
	t.Setenv("MUSE_ENABLED", "false")
	t.Setenv("MUSE_BASE_URL", "http://localhost:9000")
	cfg, err = Load(path)
	if err != nil || cfg.Muse.APIKey != "env-secret" || cfg.Muse.Enabled || cfg.Muse.BaseURL != "http://localhost:9000" {
		t.Fatal("overrides", err)
	}
	if _, err = cfg.Update(map[string]any{"muse": map[string]any{"api_key": ""}}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "env-secret") {
		t.Fatal("persisted environment key")
	}
}
