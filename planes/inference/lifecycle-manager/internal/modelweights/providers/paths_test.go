package providers

import (
	"strings"
	"testing"
)

func TestValidatePathComponentRefusesEveryEscape(t *testing.T) {
	cases := map[string]string{
		"":            "must not be empty",
		" padded ":    "must not start or end with whitespace",
		"or/g/ slash": "must be a single path component",
		"back\\slash": "must be a single path component",
		".":           "must not be '.', '..', or start with '.'",
		"..":          "must not be '.', '..', or start with '.'",
		".hidden":     "must not be '.', '..', or start with '.'",
		"nul\x00byte": "must not contain control characters or NUL",
		"del\x7fchar": "must not contain control characters or NUL",
	}
	for value, wantFragment := range cases {
		err := ValidatePathComponent(value, "model_weights_cache_key")
		if err == nil || !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("ValidatePathComponent(%q) = %v, want a refusal containing %q", value, err, wantFragment)
		}
	}
	if err := ValidatePathComponent("___probe___org--repo--commit-0123456", "model_weights_cache_key"); err != nil {
		t.Fatalf("a clean id was refused: %v", err)
	}
}

func TestValidateRelativePathRules(t *testing.T) {
	if err := validateRelativePath("sub/file.safetensors", "test"); err != nil {
		t.Fatalf("a clean relative path was refused: %v", err)
	}
	cases := map[string]string{
		"":             "must not be empty",
		"/absolute":    "must be a relative path using '/' separators",
		"back\\slash":  "must be a relative path using '/' separators",
		"a//b":         "must not contain empty, '.', '..', or hidden path components",
		"a/../b":       "must not contain empty, '.', '..', or hidden path components",
		"a/.hidden/b":  "must not contain empty, '.', '..', or hidden path components",
		"ctrl\x01char": "must not contain control characters or NUL",
	}
	for value, wantFragment := range cases {
		err := validateRelativePath(value, "test")
		if err == nil || !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("validateRelativePath(%q) = %v, want a refusal containing %q", value, err, wantFragment)
		}
	}
}
