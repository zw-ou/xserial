package debugsession

import "context"

type identityKey struct{}

// Identity identifies the MCP client and request across IPC boundaries.
type Identity struct {
	ClientID  string
	RequestID string
}

// RejectedTool describes a tool call rejected before its typed handler ran.
type RejectedTool struct {
	Operation  string
	SessionID  string
	DurationMS int64
}

// Service defines strongly-typed device debugging operations.
type Service interface {
	Status(ctx context.Context) (StatusResult, error)
	Read(ctx context.Context, in ReadInput) (ReadResult, error)
	Send(ctx context.Context, in SendInput) (SendResult, error)
	Search(ctx context.Context, in SearchInput) (SearchResult, error)
	YMODEM(ctx context.Context, in YMODEMInput) (YMODEMResult, error)
	Clear(ctx context.Context, in ClearInput) (ClearResult, error)
}

// ClientObserver receives optional lifecycle and validation telemetry from an MCP server.
type ClientObserver interface {
	ClientConnected(ctx context.Context) error
	ToolRejected(ctx context.Context, rejected RejectedTool) error
}

// WithIdentity attaches client and request identifiers to ctx.
func WithIdentity(ctx context.Context, clientID, requestID string) context.Context {
	return context.WithValue(ctx, identityKey{}, Identity{ClientID: clientID, RequestID: requestID})
}

// RequestIdentity returns the client and request identifiers attached to ctx.
func RequestIdentity(ctx context.Context) Identity {
	id, _ := ctx.Value(identityKey{}).(Identity)
	return id
}
