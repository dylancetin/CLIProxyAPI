package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestQuotaRouteRequiresClientKeyAndFlag(t *testing.T) {
	const key = "quota-client-key"
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{key}}}
	server := newTestServerWithConfig(t, cfg)
	server.accessManager.SetProviders([]sdkaccess.Provider{keyListProvider{keys: map[string]bool{key: true}}})

	get := func(bearer string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/v1/quota", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	if code, _ := get(""); code != http.StatusUnauthorized {
		t.Fatalf("no key = %d, want 401", code)
	}
	if code, _ := get("wrong-key"); code != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d, want 401", code)
	}
	if code, _ := get(key); code != http.StatusNotFound {
		t.Fatalf("disabled = %d, want 404", code)
	}

	// Enabling the flag through a config reload takes effect without a restart.
	enabled := cfg.CloneForRuntime()
	enabled.QuotaEndpoint.Enabled = true
	server.UpdateClients(enabled)
	server.accessManager.SetProviders([]sdkaccess.Provider{keyListProvider{keys: map[string]bool{key: true}}})
	if code, _ := get(""); code != http.StatusUnauthorized {
		t.Fatalf("enabled, no key = %d, want 401", code)
	}
	code, body := get(key)
	if code != http.StatusOK || body != `{"version":1,"accounts":[]}` {
		t.Fatalf("enabled = %d %s", code, body)
	}
}

func TestQuotaRouteRejectsWhenNoClientKeysConfigured(t *testing.T) {
	cfg := &proxyconfig.Config{}
	cfg.QuotaEndpoint.Enabled = true
	server := newTestServerWithConfig(t, cfg)
	// With no access providers the auth middleware lets every request through.
	server.accessManager.SetProviders(nil)

	req := httptest.NewRequest(http.MethodGet, "/v1/quota", nil)
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no providers = %d %s, want 401", rec.Code, rec.Body.String())
	}
}
