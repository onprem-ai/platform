package version

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ReleaseVersion is one release identity in the two-shape vocabulary every
// release string speaks — the stable shape X.Y.Z and the candidate shape
// X.Y.Z-rc.N — parsed once at the boundary where a version enters this
// process (a CLI flag, a desired-state pin, a manifest field) and then
// carried as a type, so no comparison can grab the wrong field or accept a
// malformed string silently. The exact spelling is what a pin names, what a
// manifest's release field carries, and what a version directory under the
// install root is called; the stable base is the clean number underneath a
// candidate. The vocabulary is the release process's (VERSION.toml at the
// repository root; bare vX.Y.Z[-rc.N] tags, nothing else), and every layer
// that touches a version parses through this type or its sibling in the
// control plane — the version-management bugs this type exists to make
// impossible were all string comparisons against the wrong field or the
// wrong shape. The zero value is the absent version; IsZero says so.
type ReleaseVersion struct {
	exact string
}

// ParseReleaseVersion parses one release string in the two-shape vocabulary.
// Anything else is refused with the vocabulary itself in the reason — the
// refusal is the input's, never a silent zero.
func ParseReleaseVersion(value string) (ReleaseVersion, error) {
	base := value
	if dash := strings.Index(value, "-"); dash >= 0 {
		base = value[:dash]
		suffix := value[dash+1:]
		if !strings.HasPrefix(suffix, "rc.") {
			return ReleaseVersion{}, notAReleaseVersion(value)
		}
		if _, err := strconv.ParseUint(suffix[len("rc."):], 10, 32); err != nil {
			return ReleaseVersion{}, notAReleaseVersion(value)
		}
	}
	parts := strings.Split(base, ".")
	if len(parts) != 3 {
		return ReleaseVersion{}, notAReleaseVersion(value)
	}
	for _, part := range parts {
		if part == "" {
			return ReleaseVersion{}, notAReleaseVersion(value)
		}
		if _, err := strconv.ParseUint(part, 10, 32); err != nil {
			return ReleaseVersion{}, notAReleaseVersion(value)
		}
	}
	return ReleaseVersion{exact: value}, nil
}

// Exact is the exact spelling: "3.1.0" or "3.1.0-rc.3". It is what a pin
// names, what a manifest's release field carries, and what a version
// directory under the install root is called.
func (v ReleaseVersion) Exact() string {
	return v.exact
}

// StableBase is the clean X.Y.Z underneath: "3.1.0" for both "3.1.0" and
// "3.1.0-rc.3". It is what the supported-version range compares.
func (v ReleaseVersion) StableBase() string {
	if dash := strings.Index(v.exact, "-"); dash >= 0 {
		return v.exact[:dash]
	}
	return v.exact
}

// Newer says whether v is a later release than other: the stable bases
// compare number by number, and every candidate of a release comes before
// the release itself (3.1.0-rc.1 < 3.1.0-rc.2 < 3.1.0 < 3.1.1-rc.1). The
// same order the control plane uses to tell whether an offered release is an
// update.
func (v ReleaseVersion) Newer(other ReleaseVersion) bool {
	left, right := v.order(), other.order()
	for index := range left {
		if left[index] != right[index] {
			return left[index] > right[index]
		}
	}
	return false
}

// order is the release's position: major, minor, patch, then 0 for a
// candidate and 1 for the release itself, then the candidate number.
func (v ReleaseVersion) order() [5]uint64 {
	var order [5]uint64
	base, _, _ := strings.Cut(v.exact, "-")
	parts := strings.Split(base, ".")
	for index := 0; index < 3 && index < len(parts); index++ {
		order[index], _ = strconv.ParseUint(parts[index], 10, 32)
	}
	if dash := strings.Index(v.exact, "-rc."); dash >= 0 {
		order[4], _ = strconv.ParseUint(v.exact[dash+len("-rc."):], 10, 32)
		return order
	}
	order[3] = 1
	return order
}

// Major is the major version: the number that decides whether an inference
// node and the control plane work together
// (docs/architecture/inference-mesh-connectivity.md, Version compatibility).
func (v ReleaseVersion) Major() uint64 {
	return v.order()[0]
}

// IsZero says whether this is the absent version.
func (v ReleaseVersion) IsZero() bool {
	return v.exact == ""
}

func notAReleaseVersion(value string) error {
	return fmt.Errorf(
		"%q is not a release version: the vocabulary is X.Y.Z (a stable release, for example 3.1.0) or X.Y.Z-rc.N (a release candidate, for example 3.1.0-rc.3); anything else is refused",
		value,
	)
}

// MarshalJSON is the exact string, quoted — the wire form everywhere a
// release travels as JSON (a release manifest, the pending-switch marker),
// so the type is transparent to every reader of those records.
func (v ReleaseVersion) MarshalJSON() ([]byte, error) {
	if v.IsZero() {
		return []byte(`""`), nil
	}
	return json.Marshal(v.exact)
}

// UnmarshalJSON parses the exact string through the vocabulary, so a record
// carrying a malformed release identity is refused where it is read, never
// silently zero.
func (v *ReleaseVersion) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == "" {
		*v = ReleaseVersion{}
		return nil
	}
	parsed, err := ParseReleaseVersion(raw)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}
