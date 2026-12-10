// Package stdio serves one Wakil conversation to a parent process over a pair
// of pipes: JSON-RPC 2.0, one JSON object per line. The parent (a desktop GUI)
// writes requests to the reader and reads responses and notifications from the
// writer. Reference: docs/stdio.md.
//
// The package talks to the conversation through sessionclient.Facade only, the
// same seam the terminal UI uses. It builds no executor and no agent; the
// caller passes a Bootstrap function that does.
package stdio

import (
	"encoding/json"
	"errors"

	"github.com/treeol/wakil/internal/core"
)

// ProtocolVersion is the version a client must name in initialize.
const ProtocolVersion = 1

// JSON-RPC 2.0 error codes. Application errors share codeApplication and carry
// a stable string in error.data.code.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
	codeApplication    = -32000
)

// Stable values of error.data.code.
const (
	errNotInitialized     = "not_initialized"
	errAlreadyInitialized = "already_initialized"
	errStartupFailed      = "startup_failed"
	errSessionClosed      = "session_closed"
	errSessionBusy        = "session_busy"
	errInvalidInput       = "invalid_input"
	errApprovalNotFound   = "approval_not_found"
	errApprovalResolved   = "approval_already_resolved"
	errApprovalNotOffered = "approval_outcome_not_offered"
	errTurnInProgress     = "turn_in_progress"
)

// Values of error.data.reason for startup_failed.
const (
	ReasonNoConfig              = "no_config"
	ReasonConfig                = "config"
	ReasonSandbox               = "sandbox"
	ReasonSandboxUnacknowledged = "sandbox_unacknowledged"
	ReasonExecutor              = "executor"
	ReasonResumeNotFound        = "resume_not_found"
	ReasonSession               = "session"
)

// StartupError is what a Bootstrap function returns when startup fails. Reason
// is one of the Reason constants; the client branches on it.
type StartupError struct {
	Reason string
	Err    error
}

func (e *StartupError) Error() string { return e.Err.Error() }

func (e *StartupError) Unwrap() error { return e.Err }

// request is one line from the client. ID is absent on a notification.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// response answers one request.
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// notification is a server-to-client message that expects no answer.
type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcError struct {
	Code    int        `json:"code"`
	Message string     `json:"message"`
	Data    *errorData `json:"data,omitempty"`
}

type errorData struct {
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

func protocolError(code int, message string) *rpcError {
	return &rpcError{Code: code, Message: message}
}

func appError(code, message string) *rpcError {
	return &rpcError{Code: codeApplication, Message: message, Data: &errorData{Code: code}}
}

// facadeError maps an error from the session host to its wire form. An error
// the protocol has no name for is an internal error with the Go text.
func facadeError(err error) *rpcError {
	switch {
	case errors.Is(err, core.ErrSessionClosed):
		return appError(errSessionClosed, err.Error())
	case errors.Is(err, core.ErrSessionBusy):
		return appError(errSessionBusy, err.Error())
	case errors.Is(err, core.ErrInvalidInput):
		return appError(errInvalidInput, err.Error())
	case errors.Is(err, core.ErrApprovalNotFound):
		return appError(errApprovalNotFound, err.Error())
	case errors.Is(err, core.ErrApprovalAlreadyResolved):
		return appError(errApprovalResolved, err.Error())
	default:
		return protocolError(codeInternalError, err.Error())
	}
}

// startupError maps a Bootstrap failure. An error that is not a StartupError
// is reported with the reason "session".
func startupError(err error) *rpcError {
	reason := ReasonSession
	var se *StartupError
	if errors.As(err, &se) && se.Reason != "" {
		reason = se.Reason
	}
	return &rpcError{
		Code:    codeApplication,
		Message: err.Error(),
		Data:    &errorData{Code: errStartupFailed, Reason: reason},
	}
}

// ---- Params ----

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeParams struct {
	ProtocolVersion int        `json:"protocol_version"`
	Client          clientInfo `json:"client"`
	ResumeID        string     `json:"resume_id"`
}

type submitParams struct {
	Text       string `json:"text"`
	ReadAction bool   `json:"read_action"`
	RequestID  string `json:"request_id"`
}

type approvalParams struct {
	ApprovalID string `json:"approval_id"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
}

type stateParams struct {
	Transcript *bool `json:"transcript"`
}

// ---- Results ----

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion int        `json:"protocol_version"`
	Server          serverInfo `json:"server"`
	State           stateDTO   `json:"state"`
}

type submitResult struct {
	TurnID string `json:"turn_id"`
}

// empty is the result of a method that returns nothing; it encodes as {}.
type empty struct{}
