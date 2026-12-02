// Package engines holds the direct-process inference-engine adapters.
//
// WHY THIS PATH EXISTS, AND WHAT NEVER BELONGS HERE. Direct-process
// execution is the NATIVE path for hosts without GPU containers — chiefly
// macOS, where Docker runs a Linux VM with no Apple-Metal passthrough, so
// no GPU container can exist and the MLX-family engines must run on the
// host. vLLM and SGLang are Linux datacenter engines: nobody runs them as
// native macOS processes for serving, and this node will never launch them
// directly. They run through the CONTAINER execution path (their model
// images) on Linux inference nodes. ProviderForEngine refuses them here
// with that reason; do not add container-path engines to this package.
//
// THE ONE RULE EVERY ADAPTER SHARES: an engine never downloads anything.
// The model weights an engine serves are the directories the node's
// model-weight loop already placed on disk; every adapter maps that
// directory into the engine's own launch arguments (a --model/-m path, a
// --model-dir parent, or an import-from-path API call). No adapter may
// point an engine at a remote repository, a hub id, or a cache-synchroning
// flag.
//
// MODULAR AND VERSION-AWARE. Each engine is its own subpackage implementing
// EngineProvider, registered once in register.go; a new engine is a new
// package plus one registration line. Discovery reports the installed
// engine's version alongside its command, and every adapter consults a
// per-version argument layout (with a documented default) so a new engine
// release is a new table row, not a rewrite. The delegated host runtime
// (Ollama) adapts its local-API request shape by capability probing and
// remembers which shape the installed version speaks.
package engines
