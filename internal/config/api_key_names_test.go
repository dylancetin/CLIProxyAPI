package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	testNameHashA = HashAPIKey("key-a")
	testNameHashB = HashAPIKey("key-b")
)

func TestHashAPIKeyMatchesUsageStore(t *testing.T) {
	// sha256("key-a"), hashed verbatim like usagestore.hashAPIKey.
	if got := HashAPIKey("key-a"); got != "f10f781241e2246678b6b45c857069208152a53863e47fac33f607ab405006f4" {
		t.Fatalf("HashAPIKey = %q", got)
	}
	if HashAPIKey(" key-a ") == HashAPIKey("key-a") {
		t.Fatal("HashAPIKey must not trim, matching the usage store")
	}
	if HashAPIKey("") != "" {
		t.Fatal("empty key must have no hash")
	}
	if !IsAPIKeyNameHash(HashAPIKey("x")) {
		t.Fatal("HashAPIKey output must be a valid name hash")
	}
}

func TestNormalizeAPIKeyNames(t *testing.T) {
	long := strings.Repeat("é", MaxAPIKeyNameRunes+10)
	in := map[string]string{
		testNameHashA:                    "  Laptop  ",
		strings.ToUpper(testNameHashB):   "Phone",
		"not-a-hash":                     "dropped",
		testNameHashA[:63]:               "too short",
		strings.Repeat("g", 64):          "not hex",
		HashAPIKey("blank"):              "   ",
		HashAPIKey("long"):               long,
		strings.ToUpper(testNameHashA):   "loses to lowercase spelling",
		" " + HashAPIKey("padded") + " ": "Padded",
	}
	got := NormalizeAPIKeyNames(in)
	want := map[string]string{
		testNameHashA:        "Laptop",
		testNameHashB:        "Phone",
		HashAPIKey("long"):   strings.Repeat("é", MaxAPIKeyNameRunes),
		HashAPIKey("padded"): "Padded",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeAPIKeyNames = %#v\nwant %#v", got, want)
	}
	if NormalizeAPIKeyNames(map[string]string{"bad": "x"}) != nil {
		t.Fatal("all-invalid map must normalize to nil")
	}
}

func TestAPIKeyNamesV8Projection(t *testing.T) {
	v8 := "config-version: 8\naccess:\n  api-keys: [key-a]\n  api-key-names:\n    " + testNameHashA + ": Laptop\n    " + strings.ToUpper(testNameHashB) + ": \" Phone \"\n"
	legacy := "api-keys: [key-a]\napi-key-names:\n  " + testNameHashA + ": Laptop\n  " + testNameHashB + ": Phone\n"
	want := map[string]string{testNameHashA: "Laptop", testNameHashB: "Phone"}
	for name, raw := range map[string]string{"v8": v8, "legacy": legacy} {
		cfg, err := ParseConfigBytes([]byte(raw))
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		if !reflect.DeepEqual(cfg.APIKeyNames, want) {
			t.Fatalf("%s: APIKeyNames = %#v", name, cfg.APIKeyNames)
		}
	}

	// Migrating the flat layout moves the map under access.
	migrated, _, _, err := NormalizeConfigLayoutSilent([]byte(legacy), true)
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err = yaml.Unmarshal(migrated, &root); err != nil {
		t.Fatal(err)
	}
	if yamlPath(root.Content[0], "api-key-names") != nil {
		t.Fatalf("legacy key survived migration:\n%s", migrated)
	}
	names := yamlPath(root.Content[0], APIKeyNamesV8Path)
	if names == nil || names.Kind != yaml.MappingNode || len(names.Content) != 4 {
		t.Fatalf("access.api-key-names missing after migration:\n%s", migrated)
	}
	if errValidate := ValidateV8Config(migrated); errValidate != nil {
		t.Fatalf("migrated config rejected by v8 validation: %v\n%s", errValidate, migrated)
	}
	if ValidateV8Config([]byte("config-version: 8\napi-key-names: {}\n")) == nil {
		t.Fatal("v8 validation must reject the legacy api-key-names field")
	}

	// Projecting a legacy file for the v8 API exposes access.api-key-names.
	projected, _, err := ProjectV8ConfigLayout([]byte(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(projected), "api-key-names:") || yamlPathString(t, projected, APIKeyNamesV8Path+"."+testNameHashA) != "Laptop" {
		t.Fatalf("projection lacks access.api-key-names:\n%s", projected)
	}
}

func yamlPathString(t *testing.T, data []byte, path string) string {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	node := yamlPath(root.Content[0], path)
	if node == nil {
		return ""
	}
	return node.Value
}

func TestSaveConfigPreserveCommentsAPIKeyNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\naccess:\n  api-keys: [key-a, key-b]\n  # Names shown in the panel.\n  api-key-names:\n    " + testNameHashA + ": Laptop # work machine\n    " + testNameHashB + ": Phone\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.APIKeyNames, testNameHashB)
	cfg.APIKeyNames[HashAPIKey("key-c")] = "Tablet"
	if err = SaveConfigPreserveComments(path, cfg, true); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(saved)
	if !strings.Contains(text, "# Names shown in the panel.") || !strings.Contains(text, "# work machine") {
		t.Fatalf("comments lost:\n%s", text)
	}
	if strings.Contains(text, testNameHashB) {
		t.Fatalf("removed name survived save:\n%s", text)
	}
	if got := yamlPathString(t, saved, APIKeyNamesV8Path+"."+HashAPIKey("key-c")); got != "Tablet" {
		t.Fatalf("added name = %q:\n%s", got, text)
	}
	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{testNameHashA: "Laptop", HashAPIKey("key-c"): "Tablet"}
	if !reflect.DeepEqual(reloaded.APIKeyNames, want) {
		t.Fatalf("reloaded names = %#v", reloaded.APIKeyNames)
	}

	// Removing the last name removes the field.
	reloaded.APIKeyNames = nil
	if err = SaveConfigPreserveComments(path, reloaded, true); err != nil {
		t.Fatal(err)
	}
	saved, _ = os.ReadFile(path)
	if strings.Contains(string(saved), "api-key-names") {
		t.Fatalf("empty names map was kept:\n%s", saved)
	}
}

func TestValidateAPIKeyNamesUpdate(t *testing.T) {
	parse := func(raw string) *yaml.Node {
		t.Helper()
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Content[0]
	}
	previous := parse("access:\n  api-key-names:\n    not-a-hash: legacy entry\n    " + testNameHashA + ": 42\n")
	cases := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"unset", "access: {api-keys: [a]}", true},
		{"null", "access: {api-key-names: null}", true},
		{"empty", "access: {api-key-names: {}}", true},
		{"valid", `{"access":{"api-key-names":{"` + testNameHashB + `":"Phone"}}}`, true},
		{"unchanged invalid entries", "access:\n  api-key-names:\n    not-a-hash: legacy entry\n    " + testNameHashA + ": 42\n", true},
		{"not a map", `{"access":{"api-key-names":["x"]}}`, false},
		{"bad hash", `{"access":{"api-key-names":{"key-b":"Phone"}}}`, false},
		{"uppercase hash", `{"access":{"api-key-names":{"` + strings.ToUpper(testNameHashB) + `":"Phone"}}}`, false},
		{"number name", `{"access":{"api-key-names":{"` + testNameHashB + `":7}}}`, false},
		{"changed number name", "access:\n  api-key-names:\n    " + testNameHashA + ": 43\n", false},
		{"null name", `{"access":{"api-key-names":{"` + testNameHashB + `":null}}}`, false},
		{"object name", `{"access":{"api-key-names":{"` + testNameHashB + `":{"a":"b"}}}}`, false},
		{"blank name", `{"access":{"api-key-names":{"` + testNameHashB + `":"  "}}}`, false},
		{"long name", `{"access":{"api-key-names":{"` + testNameHashB + `":"` + strings.Repeat("x", MaxAPIKeyNameRunes+1) + `"}}}`, false},
	}
	for _, tc := range cases {
		err := ValidateAPIKeyNamesUpdate(parse(tc.raw), previous)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && strings.Contains(err.Error(), "key-b") {
			t.Fatalf("%s: error echoes a map key: %v", tc.name, err)
		}
	}
}
