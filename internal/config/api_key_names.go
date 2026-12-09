package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// MaxAPIKeyNameRunes caps the length of an API key display name.
const MaxAPIKeyNameRunes = 64

// APIKeyNamesV8Path is the v8 location of the API key display-name map.
const APIKeyNamesV8Path = "access.api-key-names"

// HashAPIKey returns the lowercase hex SHA-256 of key, the identifier used by
// APIKeyNames. It matches the usage store's api_key_hash: the key is hashed
// verbatim (no trimming) and an empty key has no hash.
func HashAPIKey(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// IsAPIKeyNameHash reports whether hash is a 64-character lowercase hex digest.
func IsAPIKeyNameHash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// normalizeAPIKeyName trims a display name and caps its length.
func normalizeAPIKeyName(name string) string {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > MaxAPIKeyNameRunes {
		name = strings.TrimSpace(string([]rune(name)[:MaxAPIKeyNameRunes]))
	}
	return name
}

// NormalizeAPIKeyNames lowercases hash keys, drops entries whose key is not a
// SHA-256 hex digest, trims names, drops empty names, and caps name length.
// Names for keys that are not currently configured are kept. When an
// uppercase spelling collides with a lowercase one, the lowercase entry wins.
func NormalizeAPIKeyNames(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(in))
	for _, exact := range []bool{true, false} {
		for _, rawKey := range keys {
			hash := strings.ToLower(strings.TrimSpace(rawKey))
			if (hash == rawKey) != exact || !IsAPIKeyNameHash(hash) {
				continue
			}
			if _, exists := out[hash]; exists {
				continue
			}
			if name := normalizeAPIKeyName(in[rawKey]); name != "" {
				out[hash] = name
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateAPIKeyNamesUpdate checks the access.api-key-names map of a v8
// management write. Only entries that the write adds or changes compared with
// previous are checked, so an invalid hand-edited entry (which loading drops)
// cannot block unrelated saves. Error messages never echo map keys because a
// client may have sent a raw API key by mistake.
func ValidateAPIKeyNamesUpdate(next, previous *yaml.Node) error {
	names := yamlPath(next, APIKeyNamesV8Path)
	if names == nil || names.ShortTag() == "!!null" {
		return nil
	}
	if names.Kind != yaml.MappingNode {
		return fmt.Errorf("%s must be a mapping of API key SHA-256 hashes to names", APIKeyNamesV8Path)
	}
	var old *yaml.Node
	if previous != nil {
		if node := yamlPath(previous, APIKeyNamesV8Path); node != nil && node.Kind == yaml.MappingNode {
			old = node
		}
	}
	for i := 0; i+1 < len(names.Content); i += 2 {
		key, value := names.Content[i], names.Content[i+1]
		if key.Kind == yaml.ScalarNode && value.Kind == yaml.ScalarNode && old != nil {
			if idx := findMapKeyIndex(old, key.Value); idx >= 0 {
				prev := old.Content[idx+1]
				if prev.Kind == yaml.ScalarNode && prev.ShortTag() == value.ShortTag() && prev.Value == value.Value {
					continue
				}
			}
		}
		if key.Kind != yaml.ScalarNode || !IsAPIKeyNameHash(key.Value) {
			return fmt.Errorf("%s keys must be lowercase hex SHA-256 hashes of API keys", APIKeyNamesV8Path)
		}
		if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" {
			return fmt.Errorf("%s.%s must be a string", APIKeyNamesV8Path, key.Value)
		}
		name := strings.TrimSpace(value.Value)
		if name == "" {
			return fmt.Errorf("%s.%s must not be empty; delete the entry to remove a name", APIKeyNamesV8Path, key.Value)
		}
		if utf8.RuneCountInString(name) > MaxAPIKeyNameRunes {
			return fmt.Errorf("%s.%s must be at most %d characters", APIKeyNamesV8Path, key.Value, MaxAPIKeyNameRunes)
		}
	}
	return nil
}

// PruneAPIKeyNamesForChangedKeys drops access.api-key-names entries whose key
// is no longer in access.api-keys when a v8 management write changes the key
// list. Writes that leave the key list alone keep every name, so a name saved
// just before its key is added survives. It returns how many names were
// dropped.
func PruneAPIKeyNamesForChangedKeys(next, previous *yaml.Node) int {
	keys := apiKeyHashes(yamlPath(next, "access.api-keys"))
	if sameStringSet(keys, apiKeyHashes(yamlPath(previous, "access.api-keys"))) {
		return 0
	}
	names := yamlPath(next, APIKeyNamesV8Path)
	if names == nil || names.Kind != yaml.MappingNode {
		return 0
	}
	kept := names.Content[:0]
	removed := 0
	for i := 0; i+1 < len(names.Content); i += 2 {
		key := names.Content[i]
		if key.Kind == yaml.ScalarNode && !keys[strings.ToLower(strings.TrimSpace(key.Value))] {
			removed++
			continue
		}
		kept = append(kept, key, names.Content[i+1])
	}
	names.Content = kept
	if len(kept) == 0 {
		deleteYAMLPath(next, APIKeyNamesV8Path)
	}
	return removed
}

// apiKeyHashes returns the HashAPIKey set of a YAML sequence of API keys.
func apiKeyHashes(list *yaml.Node) map[string]bool {
	out := map[string]bool{}
	if list == nil || list.Kind != yaml.SequenceNode {
		return out
	}
	for _, item := range list.Content {
		if item.Kind == yaml.ScalarNode {
			if hash := HashAPIKey(item.Value); hash != "" {
				out[hash] = true
			}
		}
	}
	return out
}

func sameStringSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if !b[key] {
			return false
		}
	}
	return true
}
