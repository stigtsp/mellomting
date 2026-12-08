// Package connector implements self-registering backends (PLAN §104).
//
// A connector (serve with an attach section) runs next to an inference
// server that the edge cannot reach, for example on a cloud GPU instance
// without inbound access. It dials the edge's ingress listener,
// authenticates with a connector key and asks to upgrade the connection:
//
//	GET /v1/agent/attach HTTP/1.1
//	Authorization: Bearer sk-...
//	Connection: Upgrade
//	Upgrade: mellomting-connector/1
//
// After "101 Switching Protocols" the roles reverse: the edge is the
// HTTP/2 client and the connector the HTTP/2 server, speaking prior-knowledge
// HTTP/2 over the connection the connector opened. Each request the edge
// forwards is one HTTP/2 stream, so streaming, cancellation and flow
// control come from the protocol. The connector relays every stream to its
// local inference server.
//
// On attach the edge asks the connector for GET /v1/models and registers
// each advertised model as "<namespace>/<id>", where the namespace comes
// from the connector key, never from the connector. The connector answers from its
// own probe of the local server, adding what the server's own API
// reports where its cards carry none (modelinfo.go). The models leave the
// routing table when the connection ends, and when the connector key is
// revoked, disabled or expires. When the edge registers none of them, or
// discovery fails, it says why with POST /v1/agent/refused before
// closing, which the connector logs and never relays.
//
// The edge makes no outbound connection for a connector: the sandbox's
// connect rules are unchanged.
package connector

// The wire names keep "agent", the feature's former name: an edge and a
// connector of different versions must still agree on them.
const (
	// AttachPath is the ingress path connectors attach on.
	AttachPath = "/v1/agent/attach"
	// UpgradeProtocol is the Upgrade token of the attach handshake.
	UpgradeProtocol = "mellomting-agent/1"
)
