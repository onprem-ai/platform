package hardware

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The values below are a Red Hat family machine's, read on one: the class
// number of anon_inode, the numbers of its permissions, and the two contexts.
const (
	testContainerProcess = "system_u:system_r:container_t:s0"
	testRingContext      = "system_u:object_r:io_uring_t:s0"
	testAnonInodeClass   = "14"
)

var testAnonInodePermissions = map[string]string{"create": "4", "getattr": "6", "map": "10", "read": "14", "write": "19"}

// writeSELinuxMachine is a machine's SELinux files under a test directory.
// An empty enforce leaves the machine without SELinux.
func writeSELinuxMachine(t *testing.T, enforce string) string {
	t.Helper()
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if enforce == "" {
		return root
	}
	write("sys/fs/selinux/enforce", enforce)
	write("sys/fs/selinux/class/anon_inode/index", testAnonInodeClass)
	for permission, number := range testAnonInodePermissions {
		write("sys/fs/selinux/class/anon_inode/perms/"+permission, number)
	}
	write("etc/selinux/config", "# This file controls the state of SELinux on the system.\nSELINUX=enforcing\nSELINUXTYPE=targeted\n")
	write("etc/selinux/targeted/contexts/lxc_contexts",
		"process = \""+testContainerProcess+"\"\ncontent = \"system_u:object_r:virt_var_lib_t:s0\"\nsandbox_lxc_process = \"system_u:system_r:container_t:s0\"\n")
	return root
}

// policyAnswering is the kernel's side of the two questions: the ring's
// context, and the access decision for the permissions named in allowed.
func policyAnswering(t *testing.T, allowed []string, flags string) selinuxTransaction {
	t.Helper()
	return func(path, request string) (string, error) {
		switch filepath.Base(path) {
		case "create":
			if want := testContainerProcess + " " + testContainerProcess + " " + testAnonInodeClass + " [io_uring]"; request != want {
				t.Errorf("the ring's context was asked with %q, want %q", request, want)
			}
			return testRingContext, nil
		case "access":
			if !strings.HasPrefix(request, testContainerProcess+" "+testRingContext+" "+testAnonInodeClass+" ") {
				t.Errorf("the access decision was asked with %q", request)
			}
			var mask uint32
			for _, permission := range allowed {
				var number int
				_, _ = fmt.Sscan(testAnonInodePermissions[permission], &number)
				mask |= 1 << (number - 1)
			}
			return fmt.Sprintf("%x ffffffff 0 ffffffff 7 %s", mask, flags), nil
		}
		return "", errors.New("___probe___ an unexpected question file: " + path)
	}
}

func TestSELinuxRefusesAConfinedContainerItsIOUringOnlyWhereThePolicySaysSo(t *testing.T) {
	everything := []string{"create", "read", "write", "getattr", "map"}
	for name, testCase := range map[string]struct {
		enforce string
		allowed []string
		flags   string
		refused []string
	}{
		"the policy allows nothing":                 {"1", nil, "0", everything},
		"the policy allows the ring but no mapping": {"1", []string{"create"}, "0", []string{"read", "write", "getattr", "map"}},
		"the policy allows all an engine needs":     {"1", everything, "0", nil},
		"the container type is permissive":          {"1", nil, "1", nil},
		"SELinux is permissive":                     {"0", nil, "0", nil},
		"a machine without SELinux":                 {"", nil, "0", nil},
	} {
		decision, err := readSELinuxIOUring(writeSELinuxMachine(t, testCase.enforce), policyAnswering(t, testCase.allowed, testCase.flags))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(decision.RefusedPermissions, testCase.refused) {
			t.Errorf("%s: refused %v, want %v", name, decision.RefusedPermissions, testCase.refused)
		}
		if decision.RefusesReplicas() != (len(testCase.refused) > 0) {
			t.Errorf("%s: RefusesReplicas() = %v", name, decision.RefusesReplicas())
		}
	}
}

// TestTheSELinuxRefusalGivesTheAdministratorTheRuleAndTheCommand: the rule
// is built from what the kernel answered, so it names this machine's types.
func TestTheSELinuxRefusalGivesTheAdministratorTheRuleAndTheCommand(t *testing.T) {
	decision, err := readSELinuxIOUring(writeSELinuxMachine(t, "1"), policyAnswering(t, nil, "0"))
	if err != nil {
		t.Fatal(err)
	}
	rule := "(allow container_t io_uring_t (anon_inode (create read write getattr map)))"
	if decision.PolicyRule() != rule {
		t.Fatalf("the rule is %q, want %q", decision.PolicyRule(), rule)
	}
	refusal := decision.Refusal()
	for _, want := range []string{"SELinux", rule, "sudo semodule -i /etc/onprem-ai/onprem-ai-container-io-uring.cil", "retry the replica", "security_opt", "container_t"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("the refusal does not say %q:\n%s", want, refusal)
		}
	}
}

// TestAPolicyThatCannotBeAskedIsAnErrorWithItsReason: the caller starts the
// replica then and logs why nothing was checked.
func TestAPolicyThatCannotBeAskedIsAnErrorWithItsReason(t *testing.T) {
	root := writeSELinuxMachine(t, "1")
	_, err := readSELinuxIOUring(root, func(path, _ string) (string, error) {
		return "", errors.New("___probe___ permission denied")
	})
	if err == nil || !strings.Contains(err.Error(), "___probe___ permission denied") || !strings.Contains(err.Error(), "/sys/fs/selinux/create") {
		t.Fatalf("got %v, want the question file and the kernel's reason", err)
	}
	if err := os.Remove(filepath.Join(root, "etc/selinux/targeted/contexts/lxc_contexts")); err != nil {
		t.Fatal(err)
	}
	if _, err := readSELinuxIOUring(root, policyAnswering(t, nil, "0")); err == nil || !strings.Contains(err.Error(), "lxc_contexts") {
		t.Fatalf("got %v, want the file that could not be read", err)
	}
}
