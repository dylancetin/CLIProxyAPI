package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaEndpointV8Projection(t *testing.T) {
	for name, raw := range map[string]string{
		"v8":      "config-version: 8\naccess:\n  api-keys: [key-a]\n  quota-endpoint:\n    enabled: true\n",
		"legacy":  "api-keys: [key-a]\nquota-endpoint:\n  enabled: true\n",
		"default": "config-version: 8\naccess:\n  api-keys: [key-a]\n",
	} {
		cfg, err := ParseConfigBytes([]byte(raw))
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		if want := name != "default"; cfg.QuotaEndpoint.Enabled != want {
			t.Fatalf("%s: QuotaEndpoint.Enabled = %v, want %v", name, cfg.QuotaEndpoint.Enabled, want)
		}
	}
}

func TestQuotaEndpointSurvivesV8Save(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [key-a]\n  quota-endpoint:\n    enabled: true # share quota\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.QuotaEndpoint.Enabled {
		t.Fatal("loaded flag is false")
	}
	if err = SaveConfigPreserveComments(path, cfg, true); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "\nquota-endpoint:") || !strings.Contains(string(saved), "# share quota") {
		t.Fatalf("flag not kept under access:\n%s", saved)
	}
	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.QuotaEndpoint.Enabled {
		t.Fatalf("reloaded flag is false:\n%s", saved)
	}
}
