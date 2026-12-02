// The engine registry: every direct-process engine the node can run, in
// one place. Adding an engine is a subpackage plus one line here.

package engines

import (
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/llamacpp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/mlxlm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/ollama"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/omlx"
)

func init() {
	register(llamacpp.New())
	register(mlxlm.New())
	register(omlx.New())
	register(ollama.New())
}
