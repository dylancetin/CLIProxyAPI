package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigV8APIKeyNames(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\nserver: {port: 8317}\n# Client keys.\naccess:\n  api-keys: [key-a, key-b]\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		router.Handle(method, "/v8/management/config/*path", h.ConfigV8)
	}
	const base = "/v8/management/config/access/api-key-names"
	hashA, hashB := config.HashAPIKey("key-a"), config.HashAPIKey("key-b")

	do := func(method, url, body, ifMatch string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		router.ServeHTTP(recorder, req)
		return recorder
	}
	want := func(recorder *httptest.ResponseRecorder, status int) {
		t.Helper()
		if recorder.Code != status {
			t.Fatalf("status=%d want %d body=%s", recorder.Code, status, recorder.Body.String())
		}
	}
	fileBytes := func() []byte {
		t.Helper()
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatal(errRead)
		}
		return data
	}
	fileETag := func() string { return `"` + config.ComputeSourceHash(fileBytes()) + `"` }
	names := func() map[string]any {
		t.Helper()
		recorder := do(http.MethodGet, base, "", "")
		want(recorder, http.StatusOK)
		var out map[string]any
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &out); errDecode != nil {
			t.Fatalf("decode %s: %v", recorder.Body.String(), errDecode)
		}
		return out
	}

	// Unset: 404 not_found without an ETag, like every missing v8 path. The
	// document ETag for a conditional create comes from a parent GET.
	missing := do(http.MethodGet, base, "", "")
	want(missing, http.StatusNotFound)
	if !strings.Contains(missing.Body.String(), `"not_found"`) || missing.Header().Get("ETag") != "" {
		t.Fatalf("unset: body=%s ETag=%q", missing.Body.String(), missing.Header().Get("ETag"))
	}
	parent := do(http.MethodGet, "/v8/management/config/access", "", "")
	want(parent, http.StatusOK)
	if got := parent.Header().Get("ETag"); got != fileETag() {
		t.Fatalf("parent ETag=%q want %q", got, fileETag())
	}

	// Stale If-Match is rejected without touching the file.
	before := string(fileBytes())
	want(do(http.MethodPut, base, `{"`+hashA+`":"Laptop"}`, `"stale"`), http.StatusPreconditionFailed)
	if string(fileBytes()) != before {
		t.Fatal("stale PUT changed the file")
	}

	// Whole-map PUT with the current ETag.
	put := do(http.MethodPut, base, `{"`+hashA+`":"Laptop"}`, parent.Header().Get("ETag"))
	want(put, http.StatusOK)
	if got := put.Header().Get("ETag"); got != fileETag() {
		t.Fatalf("PUT ETag=%q want %q", got, fileETag())
	}
	if got := names(); !reflect.DeepEqual(got, map[string]any{hashA: "Laptop"}) {
		t.Fatalf("names after PUT = %v", got)
	}
	if h.cfg.APIKeyNames[hashA] != "Laptop" {
		t.Fatalf("runtime config not updated: %v", h.cfg.APIKeyNames)
	}
	if text := string(fileBytes()); !strings.Contains(text, "# Client keys.") || !strings.Contains(text, "api-key-names:") {
		t.Fatalf("saved file:\n%s", text)
	}

	// Single-entry PUT, PATCH merge, single-entry GET and DELETE.
	want(do(http.MethodPut, base+"/"+hashB, `"Phone"`, fileETag()), http.StatusOK)
	want(do(http.MethodPatch, base, `{"`+hashB+`":"Work phone"}`, fileETag()), http.StatusOK)
	if got := names(); !reflect.DeepEqual(got, map[string]any{hashA: "Laptop", hashB: "Work phone"}) {
		t.Fatalf("names after entry PUT and PATCH = %v", got)
	}
	entry := do(http.MethodGet, base+"/"+hashB, "", "")
	want(entry, http.StatusOK)
	if strings.TrimSpace(entry.Body.String()) != `"Work phone"` {
		t.Fatalf("entry GET = %s", entry.Body.String())
	}
	want(do(http.MethodDelete, base+"/"+hashB, "", fileETag()), http.StatusOK)
	want(do(http.MethodDelete, base+"/"+hashB, "", ""), http.StatusNotFound)
	if got := names(); !reflect.DeepEqual(got, map[string]any{hashA: "Laptop"}) {
		t.Fatalf("names after entry DELETE = %v", got)
	}

	// Invalid writes are rejected with 400 and leave the file alone.
	before = string(fileBytes())
	for _, bad := range []struct{ method, url, body string }{
		{http.MethodPut, base, `{"key-b":"Phone"}`},
		{http.MethodPut, base, `{"` + strings.ToUpper(hashB) + `":"Phone"}`},
		{http.MethodPut, base, `{"` + hashB + `":5}`},
		{http.MethodPut, base, `{"` + hashB + `":{"nested":"x"}}`},
		{http.MethodPut, base, `{"` + hashB + `":""}`},
		{http.MethodPut, base, `["Phone"]`},
		{http.MethodPatch, base, `{"` + hashB + `":null}`},
		{http.MethodPut, base + "/not-a-hash", `"Phone"`},
		{http.MethodPut, base + "/" + hashB, `true`},
	} {
		recorder := do(bad.method, bad.url, bad.body, "")
		want(recorder, http.StatusBadRequest)
		if !strings.Contains(recorder.Body.String(), `"invalid_config"`) {
			t.Fatalf("%s %s %s: body=%s", bad.method, bad.url, bad.body, recorder.Body.String())
		}
	}
	if string(fileBytes()) != before {
		t.Fatal("rejected write changed the file")
	}

	// Deleting the whole map returns the field to unset.
	want(do(http.MethodDelete, base, "", fileETag()), http.StatusOK)
	want(do(http.MethodGet, base, "", ""), http.StatusNotFound)
	if len(h.cfg.APIKeyNames) != 0 {
		t.Fatalf("runtime names after DELETE = %v", h.cfg.APIKeyNames)
	}
	keys := do(http.MethodGet, "/v8/management/config/access/api-keys", "", "")
	want(keys, http.StatusOK)
	if strings.TrimSpace(keys.Body.String()) != `["key-a","key-b"]` {
		t.Fatalf("api-keys changed: %s", keys.Body.String())
	}
}

func TestConfigV8APIKeyNamesPrunedWithRemovedKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("config-version: 8\nserver: {port: 8317}\naccess:\n  api-keys: [key-a, key-b]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		router.Handle(method, "/v8/management/config/*path", h.ConfigV8)
	}
	do := func(method, url, body string, status int) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, url, strings.NewReader(body)))
		if recorder.Code != status {
			t.Fatalf("%s %s: status=%d want %d body=%s", method, url, recorder.Code, status, recorder.Body.String())
		}
		return strings.TrimSpace(recorder.Body.String())
	}
	const names, keys = "/v8/management/config/access/api-key-names", "/v8/management/config/access/api-keys"
	hashA, hashB, hashC := config.HashAPIKey("key-a"), config.HashAPIKey("key-b"), config.HashAPIKey("key-c")

	// A name for a key that is not configured yet survives writes that leave
	// the key list alone.
	do(http.MethodPut, names, `{"`+hashA+`":"A","`+hashB+`":"B","`+hashC+`":"C"}`, http.StatusOK)
	do(http.MethodPut, "/v8/management/config/server/port", `8318`, http.StatusOK)
	if got := len(h.cfg.APIKeyNames); got != 3 {
		t.Fatalf("names after unrelated write = %v", h.cfg.APIKeyNames)
	}

	// Removing key-b drops its name and the orphan for key-c.
	do(http.MethodPut, keys, `["key-a"]`, http.StatusOK)
	if got := do(http.MethodGet, names, "", http.StatusOK); got != `{"`+hashA+`":"A"}` {
		t.Fatalf("names after removing key-b = %s", got)
	}

	// Removing the last named key removes the map entirely.
	do(http.MethodPut, keys, `["key-d"]`, http.StatusOK)
	do(http.MethodGet, names, "", http.StatusNotFound)
	if len(h.cfg.APIKeyNames) != 0 {
		t.Fatalf("runtime names = %v", h.cfg.APIKeyNames)
	}
	if got := do(http.MethodGet, keys, "", http.StatusOK); got != `["key-d"]` {
		t.Fatalf("api-keys = %s", got)
	}
}
