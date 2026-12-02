package systemtrees

import "testing"

func TestFindMatchesWholeComponents(t *testing.T) {
	cases := map[string]string{
		"/":                         "/",
		"/etc":                      "/etc",
		"/etc/ssh":                  "/etc",
		"/var/lib/docker/volumes":   "/var/lib/docker",
		"/opt/onprem-ai/libexec/x":  "/opt/onprem-ai/libexec",
		"/etcetera":                 "",
		"/data/onprem.ai/weights":   "",
		"/var/lib/onprem-ai/models": "",
	}
	for path, want := range cases {
		tree, found := Find(Linux, path)
		if found != (want != "") || tree != want {
			t.Errorf("Find(%q) = %q, %v; want %q", path, tree, found, want)
		}
	}
}
