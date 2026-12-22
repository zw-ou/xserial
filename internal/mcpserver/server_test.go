package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type testService struct {
	mu        sync.Mutex
	connected []debugsession.Identity
	rejected  []debugsession.RejectedTool
}

func (s *testService) Status(_ context.Context) (debugsession.StatusResult, error) {
	return debugsession.StatusResult{}, nil
}

func (s *testService) Send(_ context.Context, in debugsession.SendInput) (debugsession.SendResult, error) {
	if in.Data == "lost" {
		return debugsession.SendResult{}, io.EOF
	}
	return debugsession.SendResult{SessionID: "s", Cursor: "s:0", Delivery: "unknown"}, &debugsession.Fault{Code: "device_error", Message: "partial write"}
}

func (s *testService) Read(_ context.Context, _ debugsession.ReadInput) (debugsession.ReadResult, error) {
	return debugsession.ReadResult{SessionID: "s", Output: "root@board:~# ", Bytes: 14, NextCursor: "s:14", Reason: "idle", State: "connected"}, nil
}

func (s *testService) Search(_ context.Context, in debugsession.SearchInput) (debugsession.SearchResult, error) {
	return debugsession.SearchResult{
		SessionID:    in.SessionID,
		Matches:      []debugsession.SearchMatch{{Cursor: "s:4", Line: "panic: oops"}},
		TotalMatches: 1,
		ScannedBytes: 64,
		StartCursor:  "s:0",
		EndCursor:    "s:64",
		State:        "connected",
	}, nil
}

func (s *testService) YMODEM(_ context.Context, in debugsession.YMODEMInput) (debugsession.YMODEMResult, error) {
	if in.Action == "cancel" && in.TransferID == "missing" {
		return debugsession.YMODEMResult{}, &debugsession.Fault{Code: "not_found", Message: "transfer not found"}
	}
	return debugsession.YMODEMResult{
		SessionID: in.SessionID,
		TransferStatus: debugsession.TransferStatus{
			TransferID:   "tx-1",
			Direction:    "upload",
			State:        "succeeded",
			Path:         in.Path,
			WrittenBytes: 256,
			TotalBytes:   256,
			Percent:      100,
			CRC32:        "01020304",
			PostCursor:   "s:64",
		},
	}, nil
}

func (s *testService) Clear(_ context.Context, in debugsession.ClearInput) (debugsession.ClearResult, error) {
	return debugsession.ClearResult{
		SessionID:    in.SessionID,
		Cursor:       in.SessionID + ":64",
		ClearedBytes: 64,
		State:        "connected",
	}, nil
}

func (s *testService) ClientConnected(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = append(s.connected, debugsession.RequestIdentity(ctx))
	return nil
}

func (s *testService) ToolRejected(_ context.Context, rejected debugsession.RejectedTool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejected = append(s.rejected, rejected)
	return nil
}

type serviceWithoutObserver struct {
	testService
}

// Restrict serviceWithoutObserver to debugsession.Service only.
type serviceOnly struct {
	inner debugsession.Service
}

func (s serviceOnly) Status(ctx context.Context) (debugsession.StatusResult, error) {
	return s.inner.Status(ctx)
}
func (s serviceOnly) Read(ctx context.Context, in debugsession.ReadInput) (debugsession.ReadResult, error) {
	return s.inner.Read(ctx, in)
}
func (s serviceOnly) Send(ctx context.Context, in debugsession.SendInput) (debugsession.SendResult, error) {
	return s.inner.Send(ctx, in)
}
func (s serviceOnly) Search(ctx context.Context, in debugsession.SearchInput) (debugsession.SearchResult, error) {
	return s.inner.Search(ctx, in)
}
func (s serviceOnly) YMODEM(ctx context.Context, in debugsession.YMODEMInput) (debugsession.YMODEMResult, error) {
	return s.inner.YMODEM(ctx, in)
}
func (s serviceOnly) Clear(ctx context.Context, in debugsession.ClearInput) (debugsession.ClearResult, error) {
	return s.inner.Clear(ctx, in)
}

func TestMCPToolsSchemasResultsAndWriteFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	svc := &testService{}
	server := New("test", svc)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "coding-agent", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	svc.mu.Lock()
	connectedCount := len(svc.connected)
	var connectedID debugsession.Identity
	if connectedCount > 0 {
		connectedID = svc.connected[0]
	}
	svc.mu.Unlock()
	if connectedCount != 1 || connectedID.ClientID == "" || connectedID.RequestID == "" {
		t.Fatalf("connected = %d (%+v), want 1 with identity", connectedCount, connectedID)
	}

	tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	wantReadOnly := map[string]bool{
		"serial_status": true,
		"serial_read":   true,
		"serial_send":   false,
		"serial_search": true,
		"serial_ymodem": false,
		"serial_clear":  false,
	}
	if len(tools.Tools) != len(wantReadOnly) {
		t.Fatalf("tools = %d, want %d", len(tools.Tools), len(wantReadOnly))
	}
	for _, tool := range tools.Tools {
		wantRO, ok := wantReadOnly[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool: %s", tool.Name)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != wantRO {
			t.Fatalf("tool %s ReadOnlyHint = %+v, want %v", tool.Name, tool.Annotations, wantRO)
		}
		delete(wantReadOnly, tool.Name)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{"session_id": "s", "wait_ms": 0}})
	if err != nil || result.IsError {
		t.Fatalf("read result = %+v, %v", result, err)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var rawRead map[string]any
	if err := json.Unmarshal(data, &rawRead); err != nil {
		t.Fatal(err)
	}
	if _, hasBase64 := rawRead["data_base64"]; hasBase64 {
		t.Fatalf("default text read unexpectedly included data_base64: %s", data)
	}
	if _, hasHex := rawRead["data_hex"]; hasHex {
		t.Fatalf("default text read unexpectedly included data_hex: %s", data)
	}
	var read debugsession.ReadResult
	if err := json.Unmarshal(data, &read); err != nil {
		t.Fatal(err)
	}
	if read.Output != "root@board:~# " || read.NextCursor != "s:14" {
		t.Fatalf("read = %+v", read)
	}

	searchRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_search", Arguments: map[string]any{"session_id": "s", "pattern": "panic"}})
	if err != nil || searchRes.IsError {
		t.Fatalf("search result = %+v, %v", searchRes, err)
	}
	data, _ = json.Marshal(searchRes.StructuredContent)
	var search debugsession.SearchResult
	if err := json.Unmarshal(data, &search); err != nil {
		t.Fatal(err)
	}
	if search.TotalMatches != 1 || len(search.Matches) != 1 || search.Matches[0].Cursor != "s:4" {
		t.Fatalf("search = %+v", search)
	}

	ymodemRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_ymodem", Arguments: map[string]any{"session_id": "s", "action": "upload", "path": "/tmp/app.bin"}})
	if err != nil || ymodemRes.IsError {
		t.Fatalf("ymodem result = %+v, %v", ymodemRes, err)
	}
	data, _ = json.Marshal(ymodemRes.StructuredContent)
	var ym debugsession.YMODEMResult
	if err := json.Unmarshal(data, &ym); err != nil {
		t.Fatal(err)
	}
	if ym.TransferID != "tx-1" || ym.State != "succeeded" || ym.PostCursor != "s:64" {
		t.Fatalf("ymodem = %+v", ym)
	}

	ymodemFail, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_ymodem", Arguments: map[string]any{"session_id": "s", "action": "cancel", "transfer_id": "missing"}})
	if err != nil || !ymodemFail.IsError {
		t.Fatalf("ymodem failure = %+v, %v", ymodemFail, err)
	}

	clearRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_clear", Arguments: map[string]any{"session_id": "s"}})
	if err != nil || clearRes.IsError {
		t.Fatalf("clear result = %+v, %v", clearRes, err)
	}
	data, _ = json.Marshal(clearRes.StructuredContent)
	var cleared debugsession.ClearResult
	if err := json.Unmarshal(data, &cleared); err != nil {
		t.Fatal(err)
	}
	if cleared.SessionID != "s" || cleared.ClearedBytes != 64 || cleared.Cursor != "s:64" {
		t.Fatalf("clear = %+v", cleared)
	}

	failed, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_send", Arguments: map[string]any{"session_id": "s", "data": "command\n"}})
	if err != nil || !failed.IsError {
		t.Fatalf("send failure = %+v, %v", failed, err)
	}
	data, _ = json.Marshal(failed.StructuredContent)
	var sent debugsession.SendResult
	if err := json.Unmarshal(data, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Cursor != "s:0" || sent.Delivery != "unknown" {
		t.Fatalf("send failure lost checkpoint: %+v", sent)
	}
	lost, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_send", Arguments: map[string]any{"session_id": "s", "data": "lost"}})
	if err != nil || !lost.IsError {
		t.Fatalf("lost response = %+v, %v", lost, err)
	}
	data, _ = json.Marshal(lost.StructuredContent)
	if err := json.Unmarshal(data, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.SessionID != "s" || sent.Delivery != "unknown" {
		t.Fatalf("lost IPC confirmation = %+v", sent)
	}
	invalid, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{}})
	if err == nil && !invalid.IsError {
		t.Fatal("missing session_id accepted")
	}
	invalidSearch, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_search", Arguments: map[string]any{"session_id": "s"}})
	if err == nil && !invalidSearch.IsError {
		t.Fatal("missing pattern accepted for serial_search")
	}
	invalidYMODEM, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_ymodem", Arguments: map[string]any{"session_id": "s"}})
	if err == nil && !invalidYMODEM.IsError {
		t.Fatal("missing action accepted for serial_ymodem")
	}
	invalidClear, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_clear", Arguments: map[string]any{}})
	if err == nil && !invalidClear.IsError {
		t.Fatal("missing session_id accepted for serial_clear")
	}

	svc.mu.Lock()
	rejected := append([]debugsession.RejectedTool(nil), svc.rejected...)
	svc.mu.Unlock()
	if len(rejected) != 4 || rejected[0].Operation != "read" || rejected[1].Operation != "search" || rejected[1].SessionID != "s" || rejected[2].Operation != "ymodem" || rejected[3].Operation != "clear" {
		t.Fatalf("rejected = %+v", rejected)
	}
}

func TestMCPServerWithoutObserver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	server := New("test", serviceOnly{&testService{}})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "coding-agent", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{"session_id": "s"}})
	if err != nil || res.IsError {
		t.Fatalf("read without observer = %+v, %v", res, err)
	}
	invalid, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{}})
	if err == nil && !invalid.IsError {
		t.Fatal("missing session_id accepted")
	}
}
