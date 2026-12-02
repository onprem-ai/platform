package main

import (
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
)

func TestTheDoctorNamesTheControlPlaneAddressInUseAndWhy(t *testing.T) {
	address := "192.168.0.10:443"
	unanswered := "the inference node service did not answer on /var/lib/onprem-ai/inference-node/diagnostics.sock: connection refused"
	cases := []struct {
		name string
		row  doctorMembershipRow
		want string
	}{
		{
			name: "announced",
			row:  doctorMembershipRow{ManagementConnected: true, ControlPlaneAddress: &address},
			want: "Control plane address in use: 192.168.0.10:443, an address the control plane announces.",
		},
		{
			name: "recovery",
			row: doctorMembershipRow{
				ManagementConnected: true, ControlPlaneAddress: &address,
				RecoveryFallback: &diagnostics.RecoveryFallback{
					UnreachableAnnouncedAddresses: []string{"203.0.113.7:443"},
					UnreachableSince:              "2026-10-08T09:30:00Z",
				},
			},
			want: "Control plane address in use: 192.168.0.10:443, an address this node used before, because the " +
				"announced control-plane address 203.0.113.7:443 has not been reachable since 2026-10-08T09:30:00Z. " +
				"The node keeps trying it and switches back on its own once it is reachable. Check the " +
				"control-plane address for inference nodes under Configuration.",
		},
		{
			name: "down",
			row:  doctorMembershipRow{ControlPlaneAddress: &address},
			want: "Control plane address in use: none, the connection is down; it last ran through 192.168.0.10:443.",
		},
		{
			name: "never connected",
			row:  doctorMembershipRow{},
			want: "Control plane address in use: none, the inference node has not connected to the control plane since it started.",
		},
		{
			name: "service not answering",
			row:  doctorMembershipRow{ServiceReadinessError: &unanswered},
			want: "Control plane address in use: unknown, the inference node service did not answer (" + unanswered + ").",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := doctorControlPlaneAddressLine(testCase.row); got != testCase.want {
				t.Fatalf("line = %q\nwant  %q", got, testCase.want)
			}
			lines := doctorMembershipLines(testCase.row)
			if lines[len(lines)-1] != testCase.want {
				t.Fatalf("membership lines = %v, want the address line last", lines)
			}
			if strings.Contains(testCase.want, "management stream") || strings.Contains(testCase.want, "lifecycle manager") {
				t.Fatalf("the line names an internal component: %q", testCase.want)
			}
		})
	}
}
