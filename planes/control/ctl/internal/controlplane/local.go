package controlplane

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// JoinToken makes a join token for this machine's own inference node: the
// control plane's control_plane.join_token_local, run in the backend container.
// It answers the two lines `onprem-ai-node install --join-token-file` reads,
// join_token=... and ca_sha256=..., and nothing else: the token is a credential,
// written only where the caller sends it.
func JoinToken(ctx context.Context, stack engine.Stack) (string, error) {
	answer, err := stack.Exec(ctx, "backend", []string{"python", "-m", "control_plane.join_token_local"})
	if err != nil {
		return "", Expected("join-token-not-created", fmt.Sprintf(
			"Creating a join token for this machine's inference node failed (%v). Check the control plane runs (onprem-ai-ctl doctor), "+
				"or add the inference node from the control plane instead: Servers, Add Inference Node.", err))
	}
	var lines []string
	for line := range strings.Lines(answer) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "join_token=") || strings.HasPrefix(line, "ca_sha256=") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 2 {
		return "", Unexpected("join-token-unreadable",
			"The control plane answered without a join token and a root certificate fingerprint. Add the inference node from the control plane instead (Servers, Add Inference Node), and report this message.")
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// WriteJoinToken writes a join token to output.
func WriteJoinToken(output io.Writer, token string) error {
	_, err := io.WriteString(output, token)
	return err
}
