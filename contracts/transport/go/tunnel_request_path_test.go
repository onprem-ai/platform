package transport

import "testing"

// The tunnel request path names a replica, then one of its containers and a
// port, one path segment each, then the engine path. The split is on the
// escaped path, so an encoded "/" cannot forge a segment.
func TestTunnelRequestOfPathSplitsReplicaContainerPortAndEnginePath(t *testing.T) {
	cases := map[string]struct {
		path string
		want TunnelRequest
	}{
		"an OpenAI request": {
			path: "/inference-node/v1/tunnel/replicas/r1/engine/8080/v1/chat/completions",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "engine", Port: 8080, EnginePath: "/v1/chat/completions"},
		},
		"a passthrough request with an upstream path prefix": {
			path: "/inference-node/v1/tunnel/replicas/r1/parser/9000/api/v2/parse",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "parser", Port: 9000, EnginePath: "/api/v2/parse"},
		},
		"the engine's root": {
			path: "/inference-node/v1/tunnel/replicas/r1/parser/9000/",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "parser", Port: 9000, EnginePath: "/"},
		},
		"nothing after the port is the engine's root": {
			path: "/inference-node/v1/tunnel/replicas/r1/parser/9000",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "parser", Port: 9000, EnginePath: "/"},
		},
		"an engine path that looks like a container and port": {
			path: "/inference-node/v1/tunnel/replicas/r1/parser/9000/engine/8080/x",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "parser", Port: 9000, EnginePath: "/engine/8080/x"},
		},
		"an encoded slash stays in the container segment, which the node then refuses": {
			path: "/inference-node/v1/tunnel/replicas/r1/par%2Fser/9000/v1",
			want: TunnelRequest{InferenceServiceReplicaID: "r1", Container: "par%2Fser", Port: 9000, EnginePath: "/v1"},
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok := TunnelRequestOfPath(testCase.path)
			if !ok {
				t.Fatalf("TunnelRequestOfPath(%q) refused the path", testCase.path)
			}
			if got != testCase.want {
				t.Fatalf("TunnelRequestOfPath(%q) = %+v, want %+v", testCase.path, got, testCase.want)
			}
			rebuilt := TunnelRequestPath(got.InferenceServiceReplicaID, got.Container, got.Port, got.EnginePath)
			if rebuilt != testCase.path && rebuilt != testCase.path+"/" {
				t.Fatalf("TunnelRequestPath rebuilt %q from %q", rebuilt, testCase.path)
			}
		})
	}
}

func TestTunnelRequestOfPathRefusesAPathWithoutContainerAndPort(t *testing.T) {
	for name, path := range map[string]string{
		"no container and port":   "/inference-node/v1/tunnel/replicas/r1",
		"no port":                 "/inference-node/v1/tunnel/replicas/r1/engine",
		"a port that is a word":   "/inference-node/v1/tunnel/replicas/r1/v1/chat/completions",
		"a port above 65535":      "/inference-node/v1/tunnel/replicas/r1/engine/70000/v1",
		"port zero":               "/inference-node/v1/tunnel/replicas/r1/engine/0/v1",
		"a port with a leading 0": "/inference-node/v1/tunnel/replicas/r1/engine/08080/v1",
		"an empty container":      "/inference-node/v1/tunnel/replicas/r1//8080/v1",
		"no replica id":           "/inference-node/v1/tunnel/replicas//engine/8080/v1",
		"not a replica request":   "/inference-node/v1/tunnel/control",
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := TunnelRequestOfPath(path); ok {
				t.Fatalf("TunnelRequestOfPath(%q) = %+v, want it refused", path, got)
			}
		})
	}
}
