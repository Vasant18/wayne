package mcp

import (
	"context"
	"encoding/json"
	"errors"
)

// transport carries JSON-RPC messages to one server. It knows nothing of
// protocol eras; the Client builds the bodies and the headers.
type transport interface {
	// call sends a request and waits for its response. A JSON-RPC error
	// comes back as *RPCError.
	call(ctx context.Context, id int64, body []byte, h headers) (json.RawMessage, error)
	notify(ctx context.Context, body []byte, h headers) error
	close() error
}

// headers is the request metadata Streamable HTTP mirrors into HTTP
// headers. stdio carries it all in the body and ignores this.
type headers struct {
	version string            // MCP-Protocol-Version; empty for a legacy initialize
	method  string            // Mcp-Method
	name    string            // Mcp-Name: the tool name of tools/call
	params  map[string]string // Mcp-Param-*: values of x-mcp-header properties
	legacy  bool              // the server speaks a handshake-based revision
}

// ErrUnknownOutcome means the connection broke while a call was in flight:
// the server may or may not have done what it was asked.
var ErrUnknownOutcome = errors.New("the connection to the server broke during the call, so it is not known whether the call took effect")

// errSessionExpired is a legacy HTTP server forgetting our session.
var errSessionExpired = errors.New("mcp: the server ended the session")
