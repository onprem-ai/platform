package version

import "testing"

func TestNewerPutsEveryCandidateBeforeItsRelease(t *testing.T) {
	ordered := []string{"3.0.9", "3.1.0-rc.1", "3.1.0-rc.2", "3.1.0-rc.10", "3.1.0", "3.1.1-rc.1", "3.1.1", "3.10.0"}
	for index := 1; index < len(ordered); index++ {
		older, _ := ParseReleaseVersion(ordered[index-1])
		newer, _ := ParseReleaseVersion(ordered[index])
		if !newer.Newer(older) {
			t.Errorf("%s should be newer than %s", newer.Exact(), older.Exact())
		}
		if older.Newer(newer) {
			t.Errorf("%s should not be newer than %s", older.Exact(), newer.Exact())
		}
	}
	same, _ := ParseReleaseVersion("3.1.0")
	if same.Newer(same) {
		t.Error("a release is not newer than itself")
	}
}
