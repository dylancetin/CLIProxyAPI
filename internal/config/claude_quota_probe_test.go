package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseConfigBytesClaudeQuotaProbeInterval(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want time.Duration
	}{
		{name: "defaults to 300 seconds", yaml: "port: 8317\n", want: 300 * time.Second},
		{name: "legacy layout", yaml: "claude:\n  quota-probe-interval-seconds: 60\n", want: time.Minute},
		{name: "v8 layout", yaml: "config-version: 8\nupstream:\n  claude:\n    quota-probe-interval-seconds: 120\n", want: 2 * time.Minute},
		{name: "explicit zero disables", yaml: "config-version: 8\nupstream:\n  claude:\n    quota-probe-interval-seconds: 0\n", want: 0},
		{name: "negative disables", yaml: "claude:\n  quota-probe-interval-seconds: -5\n", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.yaml))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if got := cfg.Claude.QuotaProbeInterval(); got != tt.want {
				t.Fatalf("QuotaProbeInterval() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaudeQuotaProbeIntervalClampsOverflow(t *testing.T) {
	seconds := 1 << 62
	if got := (ClaudeConfig{QuotaProbeIntervalSeconds: &seconds}).QuotaProbeInterval(); got <= 0 {
		t.Fatalf("QuotaProbeInterval() = %v, want positive clamped duration", got)
	}
}

func TestSaveConfigPreserveComments_ClaudeQuotaProbeIntervalExplicitZero(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	zero := 0
	cfg := &Config{Claude: ClaudeConfig{QuotaProbeIntervalSeconds: &zero}}
	if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	savedBytes, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}
	if !strings.Contains(string(savedBytes), "quota-probe-interval-seconds: 0") {
		t.Fatalf("saved YAML missing explicit 'quota-probe-interval-seconds: 0':\n%s", savedBytes)
	}
	loaded, errLoad := LoadConfigOptional(configPath, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	if got := loaded.Claude.QuotaProbeInterval(); got != 0 {
		t.Fatalf("loaded QuotaProbeInterval() = %v, want 0 (disabled)", got)
	}
}

func TestSaveConfigPreserveComments_ClaudeQuotaProbeIntervalUnsetNotPersisted(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}
	cfg, errLoad := LoadConfigOptional(configPath, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	savedBytes, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}
	if strings.Contains(string(savedBytes), "quota-probe-interval-seconds") {
		t.Fatalf("saved YAML must not contain an unset quota-probe-interval-seconds:\n%s", savedBytes)
	}
}
