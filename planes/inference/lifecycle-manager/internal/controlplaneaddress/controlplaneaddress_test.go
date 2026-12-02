package controlplaneaddress

import (
	"strings"
	"testing"
)

func TestParseDefaultsThePortAndBracketsIPv6(t *testing.T) {
	cases := map[string]string{
		"192.168.0.250":            "192.168.0.250:443",
		"\t192.168.0.250\n":        "192.168.0.250:443",
		"192.168.0.250:443":        "192.168.0.250:443",
		"192.168.0.250:18443":      "192.168.0.250:18443",
		"127.0.0.1":                "127.0.0.1:443",
		"control-plane.example":    "control-plane.example:443",
		"control-plane.example:80": "control-plane.example:80",
		"fd00::250":                "[fd00::250]:443",
		"::1":                      "[::1]:443",
		"[fd00::250]":              "[fd00::250]:443",
		"[fd00::250]:443":          "[fd00::250]:443",
		"[::1]:18443":              "[::1]:18443",
		"[2001:db8::1]:0443":       "[2001:db8::1]:443",
	}
	for text, want := range cases {
		got, err := parse(text)
		if err != nil {
			t.Errorf("parse(%q) error = %v, want %q", text, err, want)
			continue
		}
		if got != want {
			t.Errorf("parse(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestParseRefusesWhatIsNotAMachineAndAPort(t *testing.T) {
	cases := map[string]string{
		"":                           "it is empty",
		"https://192.168.0.250":      "without a scheme",
		"192.168.0.250/api":          "without a scheme, a path",
		"user@192.168.0.250":         "a login",
		"192.168.0.250:0":            "is not a TCP port",
		"192.168.0.250:65536":        "is not a TCP port",
		"192.168.0.250:https":        "is not a TCP port",
		":443":                       "names no machine",
		"fd00::250:443x":             "written in brackets",
		"[fd00::250":                 "is not [IPv6 address]:port",
		"[192.168.0.250]:443":        "is not an IPv6 address",
		"[not-an-address]":           "is not an IPv6 address",
		"control-plane.example:a:b":  "written in brackets",
		"control-plane.example:-443": "is not a TCP port",
	}
	for text, reason := range cases {
		_, err := parse(text)
		if err == nil {
			t.Errorf("parse(%q) = nil error, want a refusal containing %q", text, reason)
			continue
		}
		if !strings.Contains(err.Error(), reason) {
			t.Errorf("parse(%q) error = %q, want it to contain %q", text, err, reason)
		}
		if !strings.Contains(err.Error(), "Copy the complete command from Servers, Add Inference Node") {
			t.Errorf("parse(%q) error = %q, want the next step", text, err)
		}
	}
}

func TestParseAllRefusesTheFirstUnusableAddress(t *testing.T) {
	addresses, err := parseAll([]string{"10.0.0.1", "[fd00::1]"})
	if err != nil || strings.Join(addresses, ",") != "10.0.0.1:443,[fd00::1]:443" {
		t.Fatalf("parseAll = %v, %v", addresses, err)
	}
	if _, err := parseAll([]string{"10.0.0.1", "https://10.0.0.2"}); err == nil || !strings.Contains(err.Error(), "https://10.0.0.2") {
		t.Fatalf("parseAll error = %v, want the refusal naming the unusable address", err)
	}
}

func TestParseListReadsTheCommaSeparatedSpelling(t *testing.T) {
	cases := map[string]string{
		"":                                      "",
		" , ":                                   "",
		"10.0.0.5":                              "10.0.0.5:443",
		"10.0.0.6:8443,10.0.0.5":                "10.0.0.6:8443,10.0.0.5:443",
		" 10.0.0.5 , [fd00::10] ,fd00::11, ":    "10.0.0.5:443,[fd00::10]:443,[fd00::11]:443",
		"10.0.0.5,10.0.0.5:443,cp.example:8443": "10.0.0.5:443,cp.example:8443",
	}
	for text, want := range cases {
		addresses, err := ParseList(text)
		if err != nil || strings.Join(addresses, ",") != want {
			t.Errorf("ParseList(%q) = %q, %v; want %q", text, addresses, err, want)
		}
	}
	if _, err := ParseList("10.0.0.5,cp.example:a:b"); err == nil || !strings.Contains(err.Error(), `"cp.example:a:b"`) {
		t.Fatalf("ParseList error = %v, want the refusal naming the unusable entry", err)
	}
}
