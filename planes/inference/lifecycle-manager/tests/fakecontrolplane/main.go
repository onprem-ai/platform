// Command fakecontrolplane is a development fake control-plane management
// service. It speaks the real gRPC management contract over the real
// transport (TLS 1.3, the inference node certificate required) so a
// lifecycle manager can be developed and diagnosed without a real control
// plane. It prints its root certificate's fingerprint and its enrollment
// address; --join-token makes one join token valid, so a node joins it the
// way it joins a control plane:
//
//	go run ./tests/fakecontrolplane --port 18443 --join-token ___probe___token
//	sudo onprem-ai-node connect --control-plane-gateway-address 127.0.0.1:18443 \
//	  --join-token ___probe___token --control-plane-root-certificate-sha256 HEX
//
// Like a control-plane machine's inference port, the one port serves every
// connection a node opens -- joining, the management stream, file
// transfers, leaving -- through an edge proxy that terminates TLS and routes
// each call by its path.
//
// With --node-id and --remote-write it also delivers one desired state right
// after the confirmation, so vmagent supervision and desired-state handling
// can be exercised end to end against a real VictoriaMetrics.
//
// It is test infrastructure, never a deployment mode.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
)

func main() {
	port := flag.Int("port", 18443, "loopback port the fake control plane's edge listens on (its inference port)")
	nodeID := flag.String("node-id", "", "the inference node id the scripted desired state names")
	metricsForwarding := flag.Bool("metrics-forwarding", false, "script a desired state that switches the node's metrics forwarding on")
	desiredRevision := flag.Uint64("desired-state-revision", 1, "the scripted desired state's revision")
	joinToken := flag.String("join-token", "", "a join token the fake accepts once")
	flag.Parse()

	var options []fakecontrolplane.Option
	if *metricsForwarding {
		if *nodeID == "" {
			fmt.Fprintln(os.Stderr, "Error: --metrics-forwarding requires --node-id so the desired state names the node it is for.")
			os.Exit(2)
		}
		desiredState := &platformv1.ControlPlaneMessage{Payload: &platformv1.ControlPlaneMessage_DesiredState{
			DesiredState: &platformv1.DesiredState{
				InferenceNodeId:      *nodeID,
				DesiredStateRevision: *desiredRevision,
				Connections: &platformv1.ConnectionSpec{
					MetricsForwardingEnabled: true,
				},
			},
		}}
		options = append(options, fakecontrolplane.WithMessagesAfterConfirmation(desiredState))
	}

	fake, err := fakecontrolplane.Start(fmt.Sprintf("127.0.0.1:%d", *port), options...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: could not start the fake control plane on 127.0.0.1:%d: %v\n", *port, err)
		os.Exit(1)
	}
	fmt.Printf("fake control plane listening on %s (control plane version %s)\n", fake.Address(), fakecontrolplane.ControlPlaneVersion)
	fmt.Printf("root certificate SHA-256 %s\n", fake.Authority().Fingerprint())
	if *joinToken != "" {
		fake.AddJoinToken(*joinToken)
		fmt.Println("one join token is valid")
	}
	if *metricsForwarding {
		fmt.Printf("scripted desired state: node %s, metrics forwarding on\n", *nodeID)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	<-signals
	fake.Stop()
}
