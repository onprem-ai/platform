module github.com/onprem-ai/platform/planes/control/inference-node-transport-endpoint

go 1.27.5

require (
	github.com/onprem-ai/platform/contracts/transport/go v0.0.0
	google.golang.org/grpc v1.83.2
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

replace github.com/onprem-ai/platform/contracts/transport/go => ../../../contracts/transport/go
