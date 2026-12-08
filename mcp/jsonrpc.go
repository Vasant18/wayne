package mcp

import (
	"encoding/json"
	"fmt"
)

// message is any JSON-RPC 2.0 message: a request has ID and Method, a
// notification only Method, a response ID and Result or Error.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (m *message) isRequest() bool      { return m.Method != "" && len(m.ID) > 0 }
func (m *message) isNotification() bool { return m.Method != "" && len(m.ID) == 0 }
func (m *message) isResponse() bool     { return m.Method == "" && len(m.ID) > 0 }

// JSON-RPC and MCP error codes WAYNE reacts to.
const (
	codeMethodNotFound             = -32601
	codeInvalidParams              = -32602
	codeHeaderMismatch             = -32020
	codeMissingRequiredCapability  = -32021
	codeUnsupportedProtocolVersion = -32022
	maxErrorMessage                = 2000
)

// RPCError is a JSON-RPC error returned by the server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	msg := e.Message
	if len(msg) > maxErrorMessage {
		msg = msg[:maxErrorMessage] + "…"
	}
	return fmt.Sprintf("%s (code %d)", msg, e.Code)
}

// modern reports whether the error can only come from a server that speaks
// a per-request-metadata revision. Any other error, even "method not
// found", is what a legacy server says before its initialize handshake.
func (e *RPCError) modern() bool {
	switch e.Code {
	case codeHeaderMismatch, codeMissingRequiredCapability, codeUnsupportedProtocolVersion:
		return true
	}
	return false
}

// supportedVersions reads data.supported of an UnsupportedProtocolVersion error.
func (e *RPCError) supportedVersions() []string {
	var d struct {
		Supported []string `json:"supported"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Supported
}

func request(id int64, method string, params any) ([]byte, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return json.Marshal(message{JSONRPC: "2.0", ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: raw})
}

func notification(method string, params any) ([]byte, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return json.Marshal(message{JSONRPC: "2.0", Method: method, Params: raw})
}

// reply answers a request the server sent, which only legacy servers do:
// ping gets an empty result, anything else "method not found", because
// WAYNE declares no client capabilities.
func reply(req *message) []byte {
	resp := message{JSONRPC: "2.0", ID: req.ID}
	if req.Method == "ping" {
		resp.Result = json.RawMessage("{}")
	} else {
		resp.Error = &RPCError{Code: codeMethodNotFound, Message: "method not supported by this client: " + req.Method}
	}
	raw, _ := json.Marshal(resp)
	return raw
}
