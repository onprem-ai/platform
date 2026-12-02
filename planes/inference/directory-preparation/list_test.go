package directorypreparation

import (
	"strings"
	"testing"
)

func TestParseListReadsEveryField(t *testing.T) {
	entries, err := ParseList([]byte(`
# the trusted certificate authorities
/prepared/trusted-certificate-authorities 1000:1000 0755 container_file_t

/prepared/volumes/object-storage-data 1000:1000 0700
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(entries), entries)
	}
	first := entries[0]
	if first.Path != "/prepared/trusted-certificate-authorities" || first.Owner != 1000 || first.Group != 1000 ||
		first.Mode != 0o755 || first.SELinuxType != "container_file_t" {
		t.Fatalf("first entry %+v", first)
	}
	if entries[1].SELinuxType != "" || entries[1].Mode != 0o700 {
		t.Fatalf("second entry %+v", entries[1])
	}
}

func TestParseListNamesEveryMistakeWithItsLine(t *testing.T) {
	_, err := ParseList([]byte(strings.Join([]string{
		"relative/path 1000:1000 0755",
		"/prepared/a 1000 0755",
		"/prepared/b alice:1000 0755",
		"/prepared/c 1000:1000 755",
		"/prepared/d 1000:1000 04755",
		"/prepared/e 1000:1000 0755 Container_File_T",
		"/prepared/../etc 1000:1000 0755",
		"/ 0:0 0755",
		"/prepared/f 1000:1000 0755",
		"/prepared/f 1000:1000 0700",
	}, "\n")))
	if err == nil {
		t.Fatal("a list full of mistakes was accepted")
	}
	message := err.Error()
	for _, want := range []string{
		"has 9 mistake(s), and nothing was changed",
		"line 1:", "line 2:", "line 3:", "line 4:", "line 5:", "line 6:", "line 7:", "line 8:",
		"line 10: /prepared/f is already on line 9",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, message)
		}
	}
}

func TestAreaContainsOnlyPathsStrictlyInside(t *testing.T) {
	area := Area{Root: "/prepared"}
	for path, want := range map[string]bool{
		"/prepared/x":       true,
		"/prepared/x/y":     true,
		"/prepared":         false,
		"/prepared-other/x": false,
		"/etc":              false,
	} {
		if got := area.Contains(path); got != want {
			t.Errorf("Contains(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestParseListReadsTheContentsOption(t *testing.T) {
	entries, err := ParseList([]byte("/prepared/a 1000:1000 0700 contents\n/prepared/b 1000:1000 0755 container_file_t contents\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !entries[0].OwnContents || entries[0].SELinuxType != "" {
		t.Fatalf("first %+v", entries[0])
	}
	if !entries[1].OwnContents || entries[1].SELinuxType != "container_file_t" {
		t.Fatalf("second %+v", entries[1])
	}
	for _, line := range []string{
		"/prepared/c 1000:1000 0700 contents container_file_t",
		"/prepared/c 1000:1000 0700 contents contents",
		"/prepared/c 1000:1000 0700 recursive",
	} {
		if _, err := ParseList([]byte(line)); err == nil {
			t.Errorf("%q was accepted", line)
		}
	}
}
