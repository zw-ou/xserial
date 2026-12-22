package mcpdaemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
)

type attachment struct {
	client *Client
	status debugsession.Status
}
type router struct {
	ctx       context.Context
	dir       string
	audit     *auditLog
	scanMu    sync.Mutex
	mu        sync.Mutex
	terminals map[string]*attachment // discovery path -> authenticated live IPC
}

func newRouter(dir string, audit *auditLog) *router {
	return &router{dir: dir, audit: audit, terminals: make(map[string]*attachment)}
}

func (r *router) run(ctx context.Context) {
	defer r.close()
	r.scan(ctx)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.scan(ctx)
		}
	}
}

func (r *router) scan(ctx context.Context) {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	paths, _ := filepath.Glob(filepath.Join(r.dir, "sessions", "*.json"))
	seen := make(map[string]bool)
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var meta metadata
		if json.Unmarshal(data, &meta) != nil {
			continue
		}
		r.mu.Lock()
		current := r.terminals[path]
		r.mu.Unlock()
		if current != nil && current.client.Meta.Token != meta.Token {
			r.remove(path)
			current = nil
		}
		probeCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		wasNew := current == nil
		if current == nil {
			client, connectErr := connectEndpoint(probeCtx, meta)
			if connectErr != nil {
				cancel()
				if errors.Is(connectErr, ErrIncompatible) {
					r.audit.event("mcp.session_incompatible", "endpoint", filepath.Base(path), "result", "restart_terminal")
				}
				continue
			}
			current = &attachment{client: client}
		}
		status, err := current.client.terminalStatus(probeCtx)
		cancel()
		if ctx.Err() != nil {
			if wasNew {
				_ = current.client.Close()
			}
			return
		}
		if err != nil {
			_ = current.client.Close()
			r.remove(path)
			continue
		}
		seen[path] = true
		r.mu.Lock()
		old := current.status
		current.status = status
		r.terminals[path] = current
		r.mu.Unlock()
		if old.SessionID != status.SessionID {
			r.transition("mcp.detach", old)
			r.transition("mcp.attach", status)
		}
	}
	r.mu.Lock()
	var missing []string
	for path := range r.terminals {
		if !seen[path] {
			missing = append(missing, path)
		}
	}
	r.mu.Unlock()
	for _, path := range missing {
		r.remove(path)
	}
}

func (r *router) transition(event string, status debugsession.Status) {
	if status.SessionID == "" {
		return
	}
	port := ""
	if status.Connection != nil {
		port = status.Connection.Port
	}
	r.audit.event(event, "session_id", status.SessionID, "port", port, "result", "completed")
}

func (r *router) remove(path string) {
	r.mu.Lock()
	current := r.terminals[path]
	delete(r.terminals, path)
	r.mu.Unlock()
	if current != nil {
		_ = current.client.Close()
		r.transition("mcp.detach", current.status)
	}
}
func (r *router) close() {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	r.mu.Lock()
	var paths []string
	for path := range r.terminals {
		paths = append(paths, path)
	}
	r.mu.Unlock()
	for _, path := range paths {
		r.remove(path)
	}
}

func (r *router) handle(ctx context.Context, op string, rawInput json.RawMessage) (any, error) {
	if r.ctx != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(r.ctx, cancel)
		defer stop()
		defer cancel()
	}
	switch op {
	case "audit":
		return r.handleAudit(ctx, rawInput)
	case "tool_rejected":
		return nil, r.handleToolRejected(ctx, rawInput)
	}
	return r.audited(ctx, op, func(fields *[]any) (any, error) {
		switch op {
		case "client_connected":
			return nil, nil
		case "status":
			return r.handleStatus(ctx, fields)
		case "send":
			return r.handleSend(ctx, rawInput, fields)
		case "read":
			return r.handleRead(ctx, rawInput, fields)
		case "search":
			return r.handleSearch(ctx, rawInput, fields)
		case "ymodem":
			return r.handleYMODEM(ctx, rawInput, fields)
		case "clear":
			return r.handleClear(ctx, rawInput, fields)
		default:
			return nil, &debugsession.Fault{Code: "invalid_argument", Message: "unsupported MCP operation"}
		}
	})
}

func (r *router) audited(ctx context.Context, op string, fn func(fields *[]any) (any, error)) (out any, err error) {
	identity := debugsession.RequestIdentity(ctx)
	fields := []any{"client_id", identity.ClientID, "request_id", identity.RequestID}
	started := time.Now()
	defer func() {
		result := "completed"
		if err != nil {
			result = "failed"
			if ctx.Err() != nil {
				result = "canceled"
			}
			fields = append(fields, "error", err.Error())
		}
		fields = append(fields, "duration_ms", time.Since(started).Milliseconds(), "result", result)
		r.audit.event("mcp."+op, fields...)
	}()
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return fn(&fields)
}

func (r *router) handleAudit(ctx context.Context, rawInput json.RawMessage) (AuditResult, error) {
	in, err := decode[AuditInput](rawInput)
	if err != nil {
		return AuditResult{}, err
	}
	return r.audit.read(ctx, in)
}

func (r *router) handleToolRejected(ctx context.Context, rawInput json.RawMessage) error {
	in, err := decode[debugsession.RejectedTool](rawInput)
	if err != nil {
		return err
	}
	identity := debugsession.RequestIdentity(ctx)
	event := "mcp.tool_rejected"
	switch in.Operation {
	case "status", "read", "send", "search", "ymodem", "clear":
		event = "mcp." + in.Operation
	}
	r.audit.event(event, "client_id", identity.ClientID, "request_id", identity.RequestID, "session_id", in.SessionID, "duration_ms", in.DurationMS, "result", "failed", "error", "invalid tool arguments or unknown tool")
	return nil
}

func (r *router) handleStatus(ctx context.Context, fields *[]any) (debugsession.StatusResult, error) {
	r.scan(ctx)
	result := debugsession.StatusResult{Sessions: []debugsession.Status{}}
	r.mu.Lock()
	for _, terminal := range r.terminals {
		if terminal.status.SessionID != "" {
			result.Sessions = append(result.Sessions, terminal.status)
		}
	}
	r.mu.Unlock()
	sort.Slice(result.Sessions, func(i, j int) bool { return result.Sessions[i].SessionID < result.Sessions[j].SessionID })
	*fields = append(*fields, "sessions", len(result.Sessions))
	return result, nil
}

func (r *router) handleSend(ctx context.Context, rawInput json.RawMessage, fields *[]any) (debugsession.SendResult, error) {
	in, err := decode[debugsession.SendInput](rawInput)
	if err != nil {
		return debugsession.SendResult{}, err
	}
	data, _, err := debugsession.DecodeSend(in)
	if err != nil {
		return debugsession.SendResult{}, err
	}
	*fields = append(*fields, "bytes", len(data), "preview", data[:min(len(data), 256)], "truncated", len(data) > 256, "session_id", in.SessionID)
	client, cursor, err := r.requireTerminal(in.SessionID, fields)
	if err != nil {
		return debugsession.SendResult{}, err
	}
	result, err := client.Send(ctx, in)
	if result.SessionID == "" {
		result.SessionID = in.SessionID
	}
	if result.Cursor == "" {
		result.Cursor = cursor
	}
	if result.Delivery == "" {
		result.Delivery = "unknown"
	}
	*fields = append(*fields, "cursor", result.Cursor, "delivery", result.Delivery)
	return result, err
}

func (r *router) handleRead(ctx context.Context, rawInput json.RawMessage, fields *[]any) (debugsession.ReadResult, error) {
	in, err := decode[debugsession.ReadInput](rawInput)
	if err != nil {
		return debugsession.ReadResult{}, err
	}
	*fields = append(*fields, "cursor", in.Cursor, "session_id", in.SessionID)
	client, _, err := r.requireTerminal(in.SessionID, fields)
	if err != nil {
		return debugsession.ReadResult{}, err
	}
	result, err := client.Read(ctx, in)
	*fields = append(*fields, "bytes", result.Bytes, "next_cursor", result.NextCursor, "reason", result.Reason, "skipped_bytes", result.SkippedBytes)
	return result, mapDisconnectedFault(ctx, err)
}

func (r *router) handleSearch(ctx context.Context, rawInput json.RawMessage, fields *[]any) (debugsession.SearchResult, error) {
	in, err := decode[debugsession.SearchInput](rawInput)
	if err != nil {
		return debugsession.SearchResult{}, err
	}
	mode := in.Mode
	if mode == "" {
		mode = "literal"
	}
	*fields = append(*fields, "mode", mode, "session_id", in.SessionID)
	client, _, err := r.requireTerminal(in.SessionID, fields)
	if err != nil {
		return debugsession.SearchResult{}, err
	}
	result, err := client.Search(ctx, in)
	*fields = append(*fields, "matches", len(result.Matches), "total_matches", result.TotalMatches, "scanned_bytes", result.ScannedBytes)
	return result, mapDisconnectedFault(ctx, err)
}

func (r *router) handleYMODEM(ctx context.Context, rawInput json.RawMessage, fields *[]any) (debugsession.YMODEMResult, error) {
	in, err := decode[debugsession.YMODEMInput](rawInput)
	if err != nil {
		return debugsession.YMODEMResult{}, err
	}
	*fields = append(*fields, "action", in.Action, "session_id", in.SessionID)
	client, _, err := r.requireTerminal(in.SessionID, fields)
	if err != nil {
		*fields = append(*fields, "path", in.Path, "transfer_id", in.TransferID)
		return debugsession.YMODEMResult{}, err
	}
	result, err := client.YMODEM(ctx, in)
	if result.SessionID == "" {
		result.SessionID = in.SessionID
	}
	path := result.Path
	if path == "" {
		path = in.Path
	}
	transferID := result.TransferID
	if transferID == "" {
		transferID = in.TransferID
	}
	*fields = append(*fields,
		"path", path,
		"transfer_id", transferID,
		"state", result.State,
		"written_bytes", result.WrittenBytes,
		"total_bytes", result.TotalBytes,
		"crc32", result.CRC32,
		"post_cursor", result.PostCursor,
	)
	return result, err
}

func (r *router) handleClear(ctx context.Context, rawInput json.RawMessage, fields *[]any) (debugsession.ClearResult, error) {
	in, err := decode[debugsession.ClearInput](rawInput)
	if err != nil {
		return debugsession.ClearResult{}, err
	}
	*fields = append(*fields, "session_id", in.SessionID)
	client, _, err := r.requireTerminal(in.SessionID, fields)
	if err != nil {
		return debugsession.ClearResult{}, err
	}
	result, err := client.Clear(ctx, in)
	*fields = append(*fields, "cleared_bytes", result.ClearedBytes, "cursor", result.Cursor)
	return result, mapDisconnectedFault(ctx, err)
}

func (r *router) requireTerminal(sessionID string, fields *[]any) (*Client, string, error) {
	client, port, cursor, empty := r.lookupTerminal(sessionID)
	*fields = append(*fields, "port", port)
	if client != nil {
		return client, cursor, nil
	}
	if empty {
		return nil, "", &debugsession.Fault{Code: "no_session", Message: "no attached terminal sessions; connect with xserial <port> [cfg]"}
	}
	return nil, "", &debugsession.Fault{Code: "detached", Message: "serial session is detached; refresh serial_status"}
}

func mapDisconnectedFault(ctx context.Context, err error) error {
	var fault *debugsession.Fault
	if err != nil && ctx.Err() == nil && !errors.As(err, &fault) {
		return &debugsession.Fault{Code: "detached", Message: "terminal IPC disconnected"}
	}
	return err
}

func (r *router) lookupTerminal(sessionID string) (client *Client, port, cursor string, empty bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	attachedCount := 0
	for _, terminal := range r.terminals {
		if terminal.status.SessionID != "" {
			attachedCount++
		}
		if terminal.status.SessionID == sessionID && sessionID != "" {
			cursor = terminal.status.Cursor
			client = terminal.client
			if terminal.status.Connection != nil {
				port = terminal.status.Connection.Port
			}
		}
	}
	return client, port, cursor, attachedCount == 0
}
