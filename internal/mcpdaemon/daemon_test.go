package mcpdaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/demo"
	"github.com/ZhiWei-Ou/xserial/internal/mcpserver"
	"github.com/ZhiWei-Ou/xserial/internal/middleware"
	"github.com/ZhiWei-Ou/xserial/internal/sessionmcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var _ mcpserver.Service = (*Client)(nil)

type safeBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *safeBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(data)
}
func (b *safeBuffer) text() string { b.mu.Lock(); defer b.mu.Unlock(); return b.Buffer.String() }

type testFrontend struct{ ready chan middleware.Endpoint }

func (f testFrontend) Run(ctx context.Context, e middleware.Endpoint) error {
	events := e.Events()
	f.ready <- e
	for range events {
	}
	return nil
}

type terminalFixture struct {
	session     *debugsession.Session
	endpoint    middleware.Endpoint
	publication *Publication
	stop        func()
}

func startTerminal(t *testing.T, opts Options, name string) terminalFixture {
	t.Helper()
	debug := debugsession.New(debugsession.Connection{})
	publication, err := Publish(context.Background(), opts, debug)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan middleware.Endpoint, 1)
	done := make(chan error, 1)
	go func() {
		cfg := middleware.Config{Port: demo.NewPort(), Connection: middleware.ConnectionConfig{PortName: name, BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}, Frontend: testFrontend{ready}}
		sessionmcp.Wire(&cfg, debug)
		done <- middleware.New(cfg).Run(ctx)
	}()
	endpoint := <-ready
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
			if err := publication.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(stop)
	return terminalFixture{debug, endpoint, publication, stop}
}

func connectWhenReady(t *testing.T, opts Options) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		client, err := Connect(ctx, opts)
		if err == nil {
			t.Cleanup(func() { _ = client.Close() })
			return client
		}
		select {
		case <-ctx.Done():
			t.Fatalf("daemon did not become ready: %v", err)
		case <-ticker.C:
		}
	}
}

func startTestDaemon(t *testing.T, opts Options) (*Client, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Error("daemon did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return connectWhenReady(t, opts), stop
}

func attached(t *testing.T, c *Client, count int) []debugsession.Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		result, err := c.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Sessions) == count {
			return result.Sessions
		}
		select {
		case <-ctx.Done():
			t.Fatalf("attached = %+v, want %d", result, count)
		case <-ticker.C:
		}
	}
}

type fakeTransferController struct {
	mu       sync.Mutex
	statuses map[string]debugsession.TransferStatus
	latest   string
}

func newFakeTransferController() *fakeTransferController {
	return &fakeTransferController{statuses: make(map[string]debugsession.TransferStatus)}
}

func (f *fakeTransferController) StartYMODEMUpload(_ context.Context, _ uint64, path string, preCursor func() string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "tx-1"
	state := "succeeded"
	phase := ""
	written := int64(128)
	crc := "deadbeef"
	post := preCursor()
	if strings.Contains(path, "slow") {
		id = "tx-slow"
		state = "running"
		phase = "waiting_for_receiver"
		written = 0
		crc = ""
		post = ""
	}
	f.latest = id
	f.statuses[id] = debugsession.TransferStatus{
		TransferID:   id,
		Direction:    "upload",
		State:        state,
		Phase:        phase,
		Path:         path,
		WrittenBytes: written,
		TotalBytes:   128,
		Percent:      float64(written) * 100 / 128,
		CRC32:        crc,
		DurationMS:   5,
		PreCursor:    preCursor(),
		PostCursor:   post,
	}
	return id, nil
}

func (f *fakeTransferController) WaitYMODEM(_ context.Context, _ uint64, transferID string, _ time.Duration) (debugsession.TransferStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if transferID == "" {
		transferID = f.latest
	}
	st, ok := f.statuses[transferID]
	if !ok {
		return debugsession.TransferStatus{}, &debugsession.Fault{Code: "not_found", Message: "no transfer"}
	}
	return st, nil
}

func (f *fakeTransferController) CancelYMODEM(_ context.Context, _ uint64, transferID string) (debugsession.TransferStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if transferID == "" {
		transferID = f.latest
	}
	st, ok := f.statuses[transferID]
	if !ok {
		return debugsession.TransferStatus{}, &debugsession.Fault{Code: "not_found", Message: "no transfer"}
	}
	st.State = "canceled"
	st.Phase = ""
	st.Error = "canceled"
	f.statuses[transferID] = st
	return st, nil
}

func (f *fakeTransferController) TransferStatus(_ uint64) *debugsession.TransferStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.latest == "" {
		return nil
	}
	st := f.statuses[f.latest]
	return &st
}

func testOptions(t *testing.T) Options {
	return Options{StateDir: filepath.Join(t.TempDir(), "state"), Version: "test", Stderr: io.Discard}
}

func TestDiscoveryBothStartupOrdersMultipleTerminalsAndRestart(t *testing.T) {
	for _, terminalFirst := range []bool{true, false} {
		t.Run(fmtBool(terminalFirst), func(t *testing.T) {
			opts := testOptions(t)
			var terminal terminalFixture
			if terminalFirst {
				terminal = startTerminal(t, opts, "one")
			}
			client, stop := startTestDaemon(t, opts)
			if !terminalFirst {
				attached(t, client, 0)
				if _, err := client.Send(context.Background(), debugsession.SendInput{SessionID: "missing", Data: "x"}); err == nil {
					t.Fatal("missing session accepted")
				}
				var fault *debugsession.Fault
				if _, err := client.Search(context.Background(), debugsession.SearchInput{SessionID: "missing", Pattern: "x"}); !errors.As(err, &fault) || fault.Code != "no_session" {
					t.Fatalf("search with no session = %v", err)
				}
				if _, err := client.YMODEM(context.Background(), debugsession.YMODEMInput{SessionID: "missing", Action: "wait"}); !errors.As(err, &fault) || fault.Code != "no_session" {
					t.Fatalf("ymodem with no session = %v", err)
				}
				terminal = startTerminal(t, opts, "one")
			}
			startTerminal(t, opts, "two")
			status := attached(t, client, 2)
			if status[0].Connection.Port == status[1].Connection.Port {
				t.Fatal("multiple ports not exposed")
			}
			if err := Run(context.Background(), opts); !errors.Is(err, ErrRunning) {
				t.Fatalf("duplicate = %v", err)
			}
			id := terminal.session.Status().SessionID
			in := debugsession.SendInput{SessionID: id, Data: "01 03 00 00 00 02 C4 0B", Encoding: "hex"}
			sent, err := client.Send(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			zero := 0
			readIn := debugsession.ReadInput{SessionID: id, Cursor: sent.Cursor, IdleMS: &zero}
			first, err := client.Read(context.Background(), readIn)
			if err != nil || first.Bytes != 9 {
				t.Fatalf("read = %+v, %v", first, err)
			}
			if first.DataBase64 != "" || first.DataHex != "" {
				t.Fatalf("default text read populated raw fields: %+v", first)
			}
			observer := connectWhenReady(t, opts)
			second, err := observer.Read(context.Background(), readIn)
			if err != nil || first != second {
				t.Fatalf("observer = %+v, %v", second, err)
			}
			if _, err := observer.Send(context.Background(), in); err != nil {
				t.Fatal("second client cannot send:", err)
			}
			stop()
			if err := terminal.endpoint.Send(context.Background(), []byte("human")); err != nil {
				t.Fatal("daemon stop affected terminal:", err)
			}
			client, _ = startTestDaemon(t, opts)
			attached(t, client, 2)
			if terminal.session.Status().SessionID != id {
				t.Fatal("daemon restart changed terminal identity")
			}
			readIn.WaitMS = &zero
			second, err = client.Read(context.Background(), readIn)
			if err != nil || second.Bytes < first.Bytes {
				t.Fatalf("history lost: %+v, %v", second, err)
			}
			terminal.stop()
			attached(t, client, 1)
		})
	}
}
func fmtBool(value bool) string {
	if value {
		return "terminal_first"
	}
	return "daemon_first"
}

func TestMCPClientsAuditAndStopPreserveTerminal(t *testing.T) {
	opts := testOptions(t)
	logs := &safeBuffer{}
	opts.Stderr = logs
	terminal := startTerminal(t, opts, "demo")
	terminal.session.SetTransferController(newFakeTransferController())
	client, stop := startTestDaemon(t, opts)
	attached(t, client, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect := func() *mcp.ClientSession {
		serverTransport, clientTransport := mcp.NewInMemoryTransports()
		server, err := mcpserver.New(opts.Version, client).Connect(ctx, serverTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	first, second := connect(), connect()
	tools, err := first.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(tools.Tools) != 6 {
		t.Fatalf("tools=%+v, %v", tools, err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "serial_status", "serial_read", "serial_send", "serial_search", "serial_ymodem", "serial_clear":
		default:
			t.Fatal(tool.Name)
		}
	}
	id := terminal.session.Status().SessionID
	result, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_send", Arguments: map[string]any{"session_id": id, "data": strings.Repeat("x", 256) + "UNLOGGED_SUFFIX\x1b\n"}})
	if err != nil || result.IsError {
		t.Fatalf("send=%+v, %v", result, err)
	}
	terminal.session.Received(1, []byte("DEVICE_SECRET_OUTPUT\n"))
	readRes, err := second.CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{"session_id": id, "wait_ms": 0}})
	if err != nil || readRes.IsError {
		t.Fatalf("read=%+v, %v", readRes, err)
	}
	readRaw, _ := json.Marshal(readRes.StructuredContent)
	var readMap map[string]any
	if err := json.Unmarshal(readRaw, &readMap); err != nil {
		t.Fatal(err)
	}
	if _, hasBase64 := readMap["data_base64"]; hasBase64 {
		t.Fatalf("default serial_read included data_base64: %s", readRaw)
	}

	searchRes, err := second.CallTool(ctx, &mcp.CallToolParams{Name: "serial_search", Arguments: map[string]any{"session_id": id, "pattern": "DEVICE_SECRET_OUTPUT"}})
	if err != nil || searchRes.IsError {
		t.Fatalf("search=%+v, %v", searchRes, err)
	}
	searchData, _ := json.Marshal(searchRes.StructuredContent)
	var searchOut debugsession.SearchResult
	if err := json.Unmarshal(searchData, &searchOut); err != nil {
		t.Fatal(err)
	}
	if searchOut.TotalMatches != 1 || len(searchOut.Matches) != 1 {
		t.Fatalf("searchOut=%+v", searchOut)
	}

	ymodemRes, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_ymodem", Arguments: map[string]any{"session_id": id, "action": "upload", "path": "/tmp/fw.bin"}})
	if err != nil || ymodemRes.IsError {
		t.Fatalf("ymodem=%+v, %v", ymodemRes, err)
	}
	ymodemData, _ := json.Marshal(ymodemRes.StructuredContent)
	var ymodemOut debugsession.YMODEMResult
	if err := json.Unmarshal(ymodemData, &ymodemOut); err != nil {
		t.Fatal(err)
	}
	if ymodemOut.TransferID != "tx-1" || ymodemOut.State != "succeeded" || ymodemOut.CRC32 != "deadbeef" || ymodemOut.PostCursor == "" {
		t.Fatalf("ymodemOut=%+v", ymodemOut)
	}

	beforeClear := terminal.session.Status()
	clearRes, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_clear", Arguments: map[string]any{"session_id": id}})
	if err != nil || clearRes.IsError {
		t.Fatalf("clear=%+v, %v", clearRes, err)
	}
	clearData, _ := json.Marshal(clearRes.StructuredContent)
	var clearOut debugsession.ClearResult
	if err := json.Unmarshal(clearData, &clearOut); err != nil {
		t.Fatal(err)
	}
	if clearOut.SessionID != id || clearOut.ClearedBytes != beforeClear.RXBytes || clearOut.Cursor != beforeClear.Cursor {
		t.Fatalf("clearOut=%+v, before=%+v", clearOut, beforeClear)
	}
	if r, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_clear", Arguments: map[string]any{}}); err == nil && !r.IsError {
		t.Fatal("schema validation accepted missing session_id on serial_clear")
	}

	rejected, rejectErr := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_send", Arguments: map[string]any{"session_id": id}})
	if rejectErr == nil && !rejected.IsError {
		t.Fatal("schema validation accepted missing data")
	}
	if r, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_search", Arguments: map[string]any{"session_id": id}}); err == nil && !r.IsError {
		t.Fatal("schema validation accepted missing pattern")
	}
	if r, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "serial_ymodem", Arguments: map[string]any{"session_id": id}}); err == nil && !r.IsError {
		t.Fatal("schema validation accepted missing action")
	}
	text := logs.text()
	if !strings.Contains(text, "invalid tool arguments or unknown tool") {
		t.Fatalf("schema rejection was not audited: %s", text)
	}
	for _, want := range []string{
		"INFO  mcp.started",
		"mcp.client_connected",
		"mcp.attach",
		"mcp.send",
		"mcp.read",
		"skipped_bytes=",
		"mcp.search",
		"mode=literal",
		"matches=1",
		"total_matches=1",
		"scanned_bytes=",
		"mcp.ymodem",
		"action=upload",
		"path=/tmp/fw.bin",
		"transfer_id=tx-1",
		"state=succeeded",
		"written_bytes=128",
		"total_bytes=128",
		"crc32=deadbeef",
		"post_cursor=",
		"mcp.clear",
		"cleared_bytes=" + strconv.FormatUint(beforeClear.RXBytes, 10),
		"cursor=",
		"truncated=true",
		"client_id=",
		"request_id=",
		"session_id=",
		"duration_ms=",
		"result=completed",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s in %s", want, text)
		}
	}
	for _, secret := range []string{client.Meta.Token, "DEVICE_SECRET_OUTPUT", "UNLOGGED_SUFFIX"} {
		if strings.Contains(text, secret) {
			t.Fatal("audit leaked", secret)
		}
	}
	if err := Stop(ctx, opts); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := terminal.endpoint.Send(ctx, []byte("human")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(opts.StateDir, "daemon.log")); !os.IsNotExist(err) {
		t.Fatalf("audit file created: %v", err)
	}
}

func TestSearchAndYMODEMRoutingDetachedAndWaitCancel(t *testing.T) {
	opts := testOptions(t)
	terminal := startTerminal(t, opts, "demo")
	terminal.session.SetTransferController(newFakeTransferController())
	client, _ := startTestDaemon(t, opts)
	attached(t, client, 1)
	id := terminal.session.Status().SessionID

	var fault *debugsession.Fault
	if _, err := client.Search(context.Background(), debugsession.SearchInput{SessionID: "other", Pattern: "x"}); !errors.As(err, &fault) || fault.Code != "detached" {
		t.Fatalf("search wrong session = %v", err)
	}
	if _, err := client.YMODEM(context.Background(), debugsession.YMODEMInput{SessionID: "other", Action: "wait"}); !errors.As(err, &fault) || fault.Code != "detached" {
		t.Fatalf("ymodem wrong session = %v", err)
	}

	up, err := client.YMODEM(context.Background(), debugsession.YMODEMInput{SessionID: id, Action: "upload", Path: "/tmp/slow.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if up.State != "running" || up.TransferID != "tx-slow" {
		t.Fatalf("upload slow = %+v", up)
	}
	waited, err := client.YMODEM(context.Background(), debugsession.YMODEMInput{SessionID: id, Action: "wait", TransferID: "tx-slow"})
	if err != nil {
		t.Fatal(err)
	}
	if waited.State != "running" || waited.TransferID != "tx-slow" {
		t.Fatalf("wait = %+v", waited)
	}
	canceled, err := client.YMODEM(context.Background(), debugsession.YMODEMInput{SessionID: id, Action: "cancel", TransferID: "tx-slow"})
	if err != nil {
		t.Fatal(err)
	}
	if canceled.State != "canceled" || canceled.TransferID != "tx-slow" {
		t.Fatalf("cancel = %+v", canceled)
	}

	if err := terminal.publication.Close(); err != nil {
		t.Fatal(err)
	}
	attached(t, client, 0)
	if _, err := client.Search(context.Background(), debugsession.SearchInput{SessionID: id, Pattern: "x"}); !errors.As(err, &fault) || fault.Code != "no_session" {
		t.Fatalf("search after close = %v", err)
	}
}

func TestCanceledReadAndClosedPublicationKeepTerminalAlive(t *testing.T) {
	opts := testOptions(t)
	terminal := startTerminal(t, opts, "demo")
	client, _ := startTestDaemon(t, opts)
	attached(t, client, 1)
	status := terminal.session.Status()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Read(ctx, debugsession.ReadInput{SessionID: status.SessionID, Cursor: "now"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := client.Send(context.Background(), debugsession.SendInput{SessionID: status.SessionID, Data: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := terminal.publication.Close(); err != nil {
		t.Fatal(err)
	}
	attached(t, client, 0)
	if err := terminal.endpoint.Send(context.Background(), []byte("human")); err != nil {
		t.Fatal(err)
	}
}

func TestCancelArrivingBeforeDispatchIsNotLost(t *testing.T) {
	p := &peer{ctx: context.Background(), active: map[uint64]context.CancelFunc{}, canceled: map[uint64]bool{}, finished: map[uint64]bool{}}
	var canceled bool
	if err := p.Cancel(1, &canceled); err != nil || !canceled {
		t.Fatal("early cancel failed")
	}
	var reply Reply
	if err := p.Call(Request{ID: 1, Operation: "status"}, &reply); err != nil || reply.Fault == nil || reply.Fault.Code != "canceled" {
		t.Fatalf("reply=%+v, %v", reply, err)
	}
	_ = p.Cancel(1, &canceled)
	if len(p.canceled) != 0 || len(p.finished) != 0 {
		t.Fatal("retained cancellation")
	}
}

func TestAuthenticationProtocolCompatibilityAndStaleMetadata(t *testing.T) {
	opts := testOptions(t)
	dir, err := StateDirectory(opts.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := json.Marshal(metadata{Protocol: 1, Address: "127.0.0.1:1", Token: randomToken(), PID: os.Getpid()})
	if err := os.WriteFile(filepath.Join(dir, "endpoint.json"), stale, 0600); err != nil {
		t.Fatal(err)
	}
	client, _ := startTestDaemon(t, opts)
	conn, err := net.Dial("tcp", client.Meta.Address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(conn, strings.Repeat("0", 64))
	var ack [1]byte
	if _, err := conn.Read(ack[:]); err == nil {
		t.Fatal("unauthenticated peer accepted")
	}
	meta := client.Meta
	meta.Demo = true
	if _, err := connectEndpoint(context.Background(), meta); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("accepted simulated session descriptor: %v", err)
	}
	meta.Demo = false
	meta.Protocol--
	if err := writeMetadata(dir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := Connect(context.Background(), opts); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("compatibility=%v", err)
	}
	if _, err := Ensure(context.Background(), opts); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("autostart replaced old daemon: %v", err)
	}
}

func TestLockConcurrentAcquisitionAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	var acquired int
	var mu sync.Mutex
	var workers sync.WaitGroup
	files := make(chan *os.File, 8)
	for range 8 {
		workers.Go(func() {
			file, err := acquire(path)
			if err == nil {
				mu.Lock()
				acquired++
				mu.Unlock()
				files <- file
			} else if !errors.Is(err, ErrRunning) {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	close(files)
	if acquired != 1 {
		t.Fatalf("lock owners = %d", acquired)
	}
	for file := range files {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	file, err := acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("lock inode was removed")
	}
}

func TestSendPreservesCursorAndUnknownDeliveryOnTerminalIPCLoss(t *testing.T) {
	opts := testOptions(t)
	terminal := startTerminal(t, opts, "demo")
	client, _ := startTestDaemon(t, opts)
	attached(t, client, 1)

	terminal.session.Received(1, []byte("hello"))
	statuses, err := client.Status(context.Background())
	if err != nil || len(statuses.Sessions) != 1 {
		t.Fatalf("status = %+v, %v", statuses, err)
	}
	st := statuses.Sessions[0]
	if st.Cursor == "" {
		t.Fatal("expected non-empty cursor")
	}

	terminal.session.SetSender(func(ctx context.Context, _ uint64, _ []byte, _ func()) error {
		terminal.publication.cancel()
		<-ctx.Done()
		return ctx.Err()
	})

	sent, err := client.Send(context.Background(), debugsession.SendInput{SessionID: st.SessionID, Data: "cmd\n"})
	if err == nil {
		t.Fatal("expected send error when terminal IPC drops")
	}
	if sent.SessionID != st.SessionID || sent.Cursor != st.Cursor || sent.Delivery != "unknown" {
		t.Fatalf("sent = %+v, want session=%s cursor=%s delivery=unknown", sent, st.SessionID, st.Cursor)
	}
}
