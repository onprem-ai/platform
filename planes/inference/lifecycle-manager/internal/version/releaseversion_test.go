package version

import "testing"

func TestParseReleaseVersionAcceptsBothShapesAndRefusesEverythingElse(t *testing.T) {
	stable, err := ParseReleaseVersion("3.1.0")
	if err != nil {
		t.Fatalf("the stable shape must parse: %v", err)
	}
	if stable.Exact() != "3.1.0" || stable.StableBase() != "3.1.0" {
		t.Fatalf("stable = %+v, want exact and base 3.1.0", stable)
	}
	candidate, err := ParseReleaseVersion("3.1.0-rc.3")
	if err != nil {
		t.Fatalf("the candidate shape must parse: %v", err)
	}
	if candidate.Exact() != "3.1.0-rc.3" || candidate.StableBase() != "3.1.0" {
		t.Fatalf("candidate = %+v, want exact 3.1.0-rc.3 on base 3.1.0", candidate)
	}

	// Every malformed spelling the bug family actually produced, plus the
	// near misses: the refusal must name the vocabulary, and the zero value
	// must never leak out as a successful parse.
	for _, malformed := range []string{
		"3.1",             // too few numbers
		"3.1.0.0",         // too many numbers
		"3.1.0-rc",        // no candidate number
		"3.1.0-rc.x",      // candidate not a number
		"3.1.0-beta.1",    // a suffix outside the vocabulary
		"v3.1.0",          // the tag spelling, not the release spelling
		"3.1.0-dirty",     // the dev-tree stamp
		"3.1.x",           // a component not a number
		"",                // empty
		"latest",          // a pointer name, not a release
		"3.1.0-rc.3-rc.4", // two suffixes
	} {
		parsed, err := ParseReleaseVersion(malformed)
		if err == nil {
			t.Fatalf("%q must be refused, parsed as %+v", malformed, parsed)
		}
		if !parsed.IsZero() {
			t.Fatalf("%q refused but left a non-zero value %+v", malformed, parsed)
		}
	}
}
