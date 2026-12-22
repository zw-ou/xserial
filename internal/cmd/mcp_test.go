package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/demo"
	"github.com/ZhiWei-Ou/xserial/internal/iox"
	"github.com/ZhiWei-Ou/xserial/internal/mcpdaemon"
	"github.com/ZhiWei-Ou/xserial/internal/middleware"
	"github.com/ZhiWei-Ou/xserial/internal/sessionmcp"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Exercise the real command/auto-start path using this test executable. Only
// explicitly created child processes inherit this marker; no hardware is used.
func TestMain(m *testing.M) {
	if os.Getenv("XSERIAL_MCP_TEST_PROCESS") == "1" && len(os.Args) > 2 && os.Args[1] == "test-terminal" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		debug := debugsession.New(debugsession.Connection{})
		publication, err := mcpdaemon.Publish(ctx, mcpdaemon.Options{StateDir: os.Args[2]}, debug)
		if err == nil {
			ready := make(chan middleware.Endpoint, 1)
			cfg := middleware.Config{Port: demo.NewPort(), Connection: middleware.ConnectionConfig{PortName: "child-terminal", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}, Frontend: mcpFrontend{ready}}
			sessionmcp.Wire(&cfg, debug)
			err = middleware.New(cfg).Run(ctx)
			err = errors.Join(err, publication.Close())
		}
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("XSERIAL_MCP_TEST_PROCESS") == "1" && len(os.Args) > 1 && os.Args[1] == "mcp" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		cmd := NewRootCommand()
		cmd.SetArgs(os.Args[1:])
		err := cmd.ExecuteContext(ctx)
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func connectBridge(ctx context.Context, dir string) (*mcp.ClientSession, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	command := exec.Command(executable, "mcp", "--state-dir", dir)
	command.Env = append(os.Environ(), "XSERIAL_MCP_TEST_PROCESS=1")
	stderr, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	command.Stderr = stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "coding-agent", Version: "test"}, nil)
	return client.Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: 2 * time.Second}, nil)
}

func callTool[T any](t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args any) T {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("%s failed: %+v", name, result.Content)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var output T
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	return output
}

type mcpFrontend struct{ ready chan middleware.Endpoint }

func (f mcpFrontend) Run(_ context.Context, e middleware.Endpoint) error {
	events := e.Events()
	f.ready <- e
	for range events {
	}
	return nil
}

func testTerminal(t *testing.T, dir string) (*debugsession.Session, middleware.Endpoint) {
	t.Helper()
	debug := debugsession.New(debugsession.Connection{})
	publication, err := mcpdaemon.Publish(context.Background(), mcpdaemon.Options{StateDir: dir}, debug)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan middleware.Endpoint, 1)
	done := make(chan error, 1)
	go func() {
		cfg := middleware.Config{Port: demo.NewPort(), Connection: middleware.ConnectionConfig{PortName: "demo", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}, Frontend: mcpFrontend{ready}}
		sessionmcp.Wire(&cfg, debug)
		done <- middleware.New(cfg).Run(ctx)
	}()
	e := <-ready
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if err := publication.Close(); err != nil {
			t.Error(err)
		}
	})
	return debug, e
}

func waitBridgeSession(t *testing.T, ctx context.Context, session *mcp.ClientSession) debugsession.Status {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := callTool[debugsession.StatusResult](t, ctx, session, "serial_status", struct{}{})
		if len(status.Sessions) == 1 {
			return status.Sessions[0]
		}
		select {
		case <-ctx.Done():
			t.Fatal("terminal not attached")
		case <-ticker.C:
		}
	}
}

func TestMCPConcurrentStdioStartupAndSharedTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")
	_, terminal := testTerminal(t, dir)
	opts := mcpdaemon.Options{StateDir: dir}
	var workers sync.WaitGroup
	sessions := make([]*mcp.ClientSession, 3)
	errs := make([]error, 3)
	for i := range sessions {
		workers.Go(func() { sessions[i], errs[i] = connectBridge(ctx, dir) })
	}
	workers.Wait()
	t.Cleanup(func() {
		for _, session := range sessions {
			if session != nil {
				_ = session.Close()
			}
		}
		if err := mcpdaemon.Stop(context.Background(), opts); err != nil {
			t.Error(err)
		}
	})
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	client, err := mcpdaemon.Connect(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	pid := client.Meta.PID
	_ = client.Close()
	status := waitBridgeSession(t, ctx, sessions[0])
	sent := callTool[debugsession.SendResult](t, ctx, sessions[0], "serial_send", map[string]any{"session_id": status.SessionID, "data": "01 03 00 00 00 02 C4 0B", "encoding": "hex"})
	defaultReadRes, err := sessions[0].CallTool(ctx, &mcp.CallToolParams{Name: "serial_read", Arguments: map[string]any{"session_id": status.SessionID, "cursor": sent.Cursor, "idle_ms": 0}})
	if err != nil || defaultReadRes.IsError {
		t.Fatalf("default read = %+v, %v", defaultReadRes, err)
	}
	defaultRaw, _ := json.Marshal(defaultReadRes.StructuredContent)
	var defaultMap map[string]any
	if err := json.Unmarshal(defaultRaw, &defaultMap); err != nil {
		t.Fatal(err)
	}
	if _, hasBase64 := defaultMap["data_base64"]; hasBase64 {
		t.Fatalf("default serial_read unexpectedly included data_base64: %s", defaultRaw)
	}
	if _, hasHex := defaultMap["data_hex"]; hasHex {
		t.Fatalf("default serial_read unexpectedly included data_hex: %s", defaultRaw)
	}
	read := callTool[debugsession.ReadResult](t, ctx, sessions[0], "serial_read", map[string]any{"session_id": status.SessionID, "cursor": sent.Cursor, "idle_ms": 0, "format": "base64"})
	data, err := base64.StdEncoding.DecodeString(read.DataBase64)
	if err != nil || len(data) != 9 || data[4] != 100 {
		t.Fatalf("response=%x, %v", data, err)
	}
	observed := callTool[debugsession.ReadResult](t, ctx, sessions[1], "serial_read", map[string]any{"session_id": status.SessionID, "cursor": sent.Cursor, "wait_ms": 0, "format": "base64"})
	if observed.DataBase64 != read.DataBase64 {
		t.Fatal("observer consumed data")
	}
	callTool[debugsession.SendResult](t, ctx, sessions[1], "serial_send", map[string]any{"session_id": status.SessionID, "data": "x"})
	_ = sessions[0].Close()
	sessions[0] = nil
	if resumed := waitBridgeSession(t, ctx, sessions[1]); resumed.SessionID != status.SessionID {
		t.Fatal("client close changed serial identity")
	}
	client, err = mcpdaemon.Connect(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if client.Meta.PID != pid {
		t.Fatal("multiple daemon processes")
	}
	_ = client.Close()
	for i, session := range sessions {
		if session != nil {
			_ = session.Close()
			sessions[i] = nil
		}
	}
	if err := mcpdaemon.Stop(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Send(ctx, []byte("human")); err != nil {
		t.Fatal("stop closed terminal:", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "daemon.log")); !os.IsNotExist(err) {
		t.Fatalf("audit file=%v", err)
	}
}

func TestMCPDaemonCrashRetainsTerminalIdentityAndCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")
	debug, terminal := testTerminal(t, dir)
	opts := mcpdaemon.Options{StateDir: dir}
	session, err := connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if session != nil {
			_ = session.Close()
		}
		if err := mcpdaemon.Stop(context.Background(), opts); err != nil {
			t.Error(err)
		}
	})
	status := waitBridgeSession(t, ctx, session)
	sent := callTool[debugsession.SendResult](t, ctx, session, "serial_send", map[string]any{"session_id": status.SessionID, "data": "01 03 00 00 00 02 C4 0B", "encoding": "hex"})
	before := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{"session_id": status.SessionID, "cursor": sent.Cursor, "idle_ms": 0, "format": "base64"})
	client, err := mcpdaemon.Connect(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(client.Meta.PID)
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = process.Release()
	if err := mcpdaemon.Stop(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Send(ctx, []byte("human")); err != nil {
		t.Fatal(err)
	}
	if debug.Status().SessionID != status.SessionID {
		t.Fatal("daemon crash changed identity")
	}
	_ = session.Close()
	session = nil
	session, err = connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	afterStatus := waitBridgeSession(t, ctx, session)
	if afterStatus.SessionID != status.SessionID {
		t.Fatal("restart did not reattach same session")
	}
	after := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{"session_id": status.SessionID, "cursor": sent.Cursor, "wait_ms": 0, "format": "base64"})
	beforeData, _ := base64.StdEncoding.DecodeString(before.DataBase64)
	afterData, _ := base64.StdEncoding.DecodeString(after.DataBase64)
	if !bytes.HasPrefix(afterData, beforeData) {
		t.Fatalf("history changed: %+v, %+v", before, after)
	}
}

func TestMCPCommandRejectsRemovedTransportAndURLFlags(t *testing.T) {
	for _, args := range [][]string{{"mcp", "--transport", "http"}, {"mcp", "--transport", "stdio"}, {"mcp", "--url", "http://example.com/mcp"}} {
		cmd := NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(context.Background()); err == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestAbnormalTerminalExitDetachesWithoutTrustingStalePID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	process := exec.Command(executable, "test-terminal", dir)
	process.Env = append(os.Environ(), "XSERIAL_MCP_TEST_PROCESS=1")
	stderr, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	process.Stderr = stderr
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() { once.Do(func() { _ = process.Process.Kill(); _ = process.Wait() }) }
	t.Cleanup(stop)
	bridge, err := connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	opts := mcpdaemon.Options{StateDir: dir}
	t.Cleanup(func() {
		if err := mcpdaemon.Stop(context.Background(), opts); err != nil {
			t.Error(err)
		}
	})
	status := waitBridgeSession(t, ctx, bridge)
	stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		current := callTool[debugsession.StatusResult](t, ctx, bridge, "serial_status", struct{}{})
		if len(current.Sessions) == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("crashed terminal stayed attached")
		case <-ticker.C:
		}
	}
	paths, err := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected stale descriptor, %v %v", paths, err)
	}
	result, err := bridge.CallTool(ctx, &mcp.CallToolParams{Name: "serial_send", Arguments: map[string]any{"session_id": status.SessionID, "data": "old"}})
	if err != nil || !result.IsError {
		t.Fatalf("stale request=%+v, %v", result, err)
	}
}

func TestReusedStdioBridgePrintsAuditOnlyToStderr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")
	_, _ = testTerminal(t, dir)
	starter, err := connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer starter.Close()
	t.Cleanup(func() {
		if err := mcpdaemon.Stop(context.Background(), mcpdaemon.Options{StateDir: dir}); err != nil {
			t.Error(err)
		}
	})
	status := waitBridgeSession(t, ctx, starter)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	command := exec.Command(executable, "mcp", "--state-dir", dir)
	command.Env = append(os.Environ(), "XSERIAL_MCP_TEST_PROCESS=1")
	command.Stderr = capture
	session, err := mcp.NewClient(&mcp.Implementation{Name: "audit-observer", Version: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	callTool[debugsession.SendResult](t, ctx, session, "serial_send", map[string]any{"session_id": status.SessionID, "data": "audit-probe\n"})
	// The subscription is asynchronous. Wait for its observable stderr record,
	// not a guessed scheduling delay; successful MCP decoding protects stdout.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(capture.Name())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("audit-probe")) && bytes.Contains(data, []byte("INFO  mcp.send")) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("stdio audit missing: %s", data)
		case <-ticker.C:
		}
	}
}

type pipePort struct {
	net.Conn
}

func (p pipePort) Read(data []byte) (int, error) {
	n, err := p.Conn.Read(data)
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		err = io.EOF
	}
	return n, err
}

type trailingWriteConn struct {
	net.Conn
	trailingMsg []byte
	ackC        int
}

func (c *trailingWriteConn) Write(p []byte) (int, error) {
	if len(p) == 2 && p[0] == 0x06 && p[1] == 'C' {
		c.ackC++
	}
	if c.ackC == 2 && len(p) == 1 && p[0] == 0x06 && len(c.trailingMsg) > 0 {
		combined := append([]byte{p[0]}, c.trailingMsg...)
		if err := iox.WriteFull(c.Conn, combined); err != nil {
			return 0, err
		}
		c.trailingMsg = nil
		return 1, nil
	}
	return c.Conn.Write(p)
}

func TestMCPEndToEndReadFiltersAndSearch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")
	debug, _ := testTerminal(t, dir)
	session, err := connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		if err := mcpdaemon.Stop(context.Background(), mcpdaemon.Options{StateDir: dir}); err != nil {
			t.Error(err)
		}
	})
	status := waitBridgeSession(t, ctx, session)
	sid := status.SessionID

	// Seed history with standalone \r progress collapse, noisy lines, long line, and marker.
	startCheckpoint := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid, "cursor": "now", "wait_ms": 0,
	})
	rawBytes := []byte("progress: 10%\rprogress: 50%\rprogress: 100%\n")
	debug.Received(1, rawBytes)

	// Verify format="hex" and format="base64" return exact raw bytes.
	hexRead := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid, "cursor": startCheckpoint.NextCursor, "wait_ms": 0, "format": "hex",
	})
	if hexRead.DataHex != hex.EncodeToString(rawBytes) || hexRead.Output != "" || hexRead.DataBase64 != "" {
		t.Fatalf("hexRead = %+v", hexRead)
	}
	b64Read := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid, "cursor": startCheckpoint.NextCursor, "wait_ms": 0, "format": "base64",
	})
	if b64Read.DataBase64 != base64.StdEncoding.EncodeToString(rawBytes) || b64Read.Output != "" || b64Read.DataHex != "" {
		t.Fatalf("b64Read = %+v", b64Read)
	}
	// Verify default text format collapses standalone \r progress bar and omits raw fields.
	textReadRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "serial_read",
		Arguments: map[string]any{"session_id": sid, "cursor": startCheckpoint.NextCursor, "wait_ms": 0},
	})
	if err != nil || textReadRes.IsError {
		t.Fatalf("textRead = %+v, %v", textReadRes, err)
	}
	textRaw, _ := json.Marshal(textReadRes.StructuredContent)
	var textMap map[string]any
	if err := json.Unmarshal(textRaw, &textMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := textMap["data_base64"]; ok {
		t.Fatalf("default serial_read included data_base64: %s", textRaw)
	}
	if _, ok := textMap["data_hex"]; ok {
		t.Fatalf("default serial_read included data_hex: %s", textRaw)
	}
	var textRead debugsession.ReadResult
	if err := json.Unmarshal(textRaw, &textRead); err != nil {
		t.Fatal(err)
	}
	if textRead.Output != "progress: 100%\n" {
		t.Fatalf("collapsed progress output = %q, want %q", textRead.Output, "progress: 100%\n")
	}

	// Append >512 bytes of noisy lines, a long line, and a completion marker.
	var payload bytes.Buffer
	for i := range 25 {
		fmt.Fprintf(&payload, "INFO heartbeat tick %02d\n", i)
	}
	payload.WriteString("WARN sensor-A: " + strings.Repeat("Z", 120) + "\n")
	payload.WriteString("ERR: fault code 42\n")
	payload.WriteString("INFO trailing noise\n")
	payload.WriteString("__XSERIAL_DONE_99:0\n")
	debug.Received(1, payload.Bytes())

	// until skips large noisy prefix and returns match_cursor + skipped_bytes.
	untilRead := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid,
		"cursor":     textRead.NextCursor,
		"until":      "__XSERIAL_DONE_99:",
		"until_mode": "literal",
		"max_bytes":  96,
		"wait_ms":    2000,
	})
	if untilRead.Reason != "match" || untilRead.MatchCursor == "" || untilRead.SkippedBytes == 0 {
		t.Fatalf("untilRead = %+v", untilRead)
	}
	if !strings.Contains(untilRead.Output, "__XSERIAL_DONE_99:") {
		t.Fatalf("untilRead missing marker: %q", untilRead.Output)
	}

	// exclude + tail_lines filter noisy lines and trim output.
	filteredRead := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid,
		"cursor":     textRead.NextCursor,
		"exclude":    "^INFO ",
		"tail_lines": 2,
		"max_bytes":  4096,
		"wait_ms":    0,
	})
	if filteredRead.FilteredLines != 26 || filteredRead.OmittedLines != 1 {
		t.Fatalf("filteredRead counts = %+v", filteredRead)
	}
	if filteredRead.Output != "ERR: fault code 42\n__XSERIAL_DONE_99:0\n" {
		t.Fatalf("filteredRead.Output = %q", filteredRead.Output)
	}

	// serial_search: literal, regex, case_insensitive, tail/head, since_cursor, context_lines, max_line_bytes.
	searchRegex := callTool[debugsession.SearchResult](t, ctx, session, "serial_search", map[string]any{
		"session_id":       sid,
		"pattern":          "err: fault|warn sensor",
		"mode":             "regex",
		"case_insensitive": true,
		"since_cursor":     textRead.NextCursor,
		"direction":        "tail",
		"context_lines":    1,
		"max_line_bytes":   64,
	})
	if searchRegex.TotalMatches != 2 || len(searchRegex.Matches) != 2 {
		t.Fatalf("searchRegex = %+v", searchRegex)
	}
	// tail order returns newest match ("ERR: fault code 42") first, then WARN line (truncated).
	if !strings.Contains(searchRegex.Matches[0].Line, "ERR: fault code 42") || len(searchRegex.Matches[0].Before) != 1 || len(searchRegex.Matches[0].After) != 1 {
		t.Fatalf("first tail match = %+v", searchRegex.Matches[0])
	}
	if !searchRegex.Matches[1].Truncated || len(searchRegex.Matches[1].Line) > 64 {
		t.Fatalf("second match expected truncation <=64 bytes: %+v", searchRegex.Matches[1])
	}

	searchHead := callTool[debugsession.SearchResult](t, ctx, session, "serial_search", map[string]any{
		"session_id":   sid,
		"pattern":      "heartbeat",
		"mode":         "literal",
		"since_cursor": textRead.NextCursor,
		"direction":    "head",
		"max_matches":  3,
	})
	if searchHead.TotalMatches != 25 || !searchHead.Truncated || len(searchHead.Matches) != 3 {
		t.Fatalf("searchHead = %+v", searchHead)
	}
	if !strings.Contains(searchHead.Matches[0].Line, "tick 00") {
		t.Fatalf("head first match = %+v", searchHead.Matches[0])
	}

	// Jump to match cursor with serial_read.
	zoomRead := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid,
		"cursor":     searchRegex.Matches[0].Cursor,
		"wait_ms":    0,
		"tail_lines": 1,
	})
	if !strings.HasPrefix(zoomRead.Output, "ERR: fault code 42") && !strings.Contains(zoomRead.Output, "__XSERIAL_DONE_99:0") {
		t.Fatalf("zoomRead = %+v", zoomRead)
	}
	zoomExact := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid,
		"cursor":     searchRegex.Matches[0].Cursor,
		"wait_ms":    0,
	})
	if !strings.HasPrefix(zoomExact.Output, "ERR: fault code 42\n") {
		t.Fatalf("zoomExact = %q", zoomExact.Output)
	}
}

func TestMCPEndToEndYMODEMClosedLoopAndDetach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "state")

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "firmware.bin")
	payload := bytes.Repeat([]byte("fw-image-block-"), 150)
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	wantCRC := fmt.Sprintf("%08x", crc32.ChecksumIEEE(payload))

	sessionConn1, deviceConn1 := net.Pipe()
	defer deviceConn1.Close()
	sessionConn2, deviceConn2 := net.Pipe()
	defer deviceConn2.Close()

	var reconnectMu sync.Mutex
	reconnected := false
	debug := debugsession.New(debugsession.Connection{})
	publication, err := mcpdaemon.Publish(context.Background(), mcpdaemon.Options{StateDir: dir}, debug)
	if err != nil {
		t.Fatal(err)
	}
	termCtx, termCancel := context.WithCancel(context.Background())
	ready := make(chan middleware.Endpoint, 1)
	termDone := make(chan error, 1)
	go func() {
		cfg := middleware.Config{
			Port: pipePort{Conn: sessionConn1},
			Reconnect: func() (middleware.SerialPort, error) {
				reconnectMu.Lock()
				defer reconnectMu.Unlock()
				if reconnected {
					return nil, errors.New("no more reconnects")
				}
				reconnected = true
				return pipePort{Conn: sessionConn2}, nil
			},
			ReconnectInterval: 10 * time.Millisecond,
			Connection:        middleware.ConnectionConfig{PortName: "pipe-ymodem", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"},
			Frontend:          mcpFrontend{ready},
		}
		sessionmcp.Wire(&cfg, debug)
		termDone <- middleware.New(cfg).Run(termCtx)
	}()
	<-ready
	t.Cleanup(func() {
		termCancel()
		_ = sessionConn1.Close()
		_ = sessionConn2.Close()
		_ = <-termDone
		_ = publication.Close()
	})

	session, err := connectBridge(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		if err := mcpdaemon.Stop(context.Background(), mcpdaemon.Options{StateDir: dir}); err != nil {
			t.Error(err)
		}
	})
	status := waitBridgeSession(t, ctx, session)
	sid := status.SessionID

	// Phase 1: YMODEM upload -> wait timeout (running) -> receiver runs -> wait completes -> read post_cursor.
	allowC := make(chan struct{})
	deviceDone := make(chan error, 1)
	go func() {
		<-allowC
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &trailingWriteConn{
			Conn:        deviceConn1,
			trailingMsg: []byte("Flash OK\r\napp> "),
		}, nil, nil)
		deviceDone <- err
	}()

	running := callTool[debugsession.YMODEMResult](t, ctx, session, "serial_ymodem", map[string]any{
		"session_id": sid,
		"action":     "upload",
		"path":       srcPath,
		"wait_ms":    20,
	})
	if running.State != "running" || running.Phase != "waiting_for_receiver" || running.TransferID == "" {
		t.Fatalf("running upload = %+v", running)
	}
	curStatus := waitBridgeSession(t, ctx, session)
	if curStatus.Transfer == nil || curStatus.Transfer.State != "running" {
		t.Fatalf("serial_status missing running transfer: %+v", curStatus)
	}

	close(allowC)
	completed := callTool[debugsession.YMODEMResult](t, ctx, session, "serial_ymodem", map[string]any{
		"session_id":  sid,
		"action":      "wait",
		"transfer_id": running.TransferID,
		"wait_ms":     5000,
	})
	if err := <-deviceDone; err != nil {
		t.Fatalf("simulated receiver error: %v", err)
	}
	if completed.State != "succeeded" || completed.CRC32 != wantCRC || completed.WrittenBytes != int64(len(payload)) || completed.PostCursor == "" {
		t.Fatalf("completed upload = %+v", completed)
	}
	if completed.TailOutput != "Flash OK\napp> " {
		t.Fatalf("tail_output = %q, want %q", completed.TailOutput, "Flash OK\napp> ")
	}
	postRead := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": sid,
		"cursor":     completed.PostCursor,
		"wait_ms":    0,
	})
	if postRead.Output != "Flash OK\napp> " {
		t.Fatalf("post_cursor read = %q, want %q", postRead.Output, "Flash OK\napp> ")
	}
	receivedFile, err := os.ReadFile(filepath.Join(dstDir, "firmware.bin"))
	if err != nil || !bytes.Equal(receivedFile, payload) {
		t.Fatalf("received firmware mismatch: err=%v len=%d", err, len(receivedFile))
	}

	// Phase 2: serial_ymodem(cancel) aborts a stalled receiver.
	stalled := callTool[debugsession.YMODEMResult](t, ctx, session, "serial_ymodem", map[string]any{
		"session_id": sid,
		"action":     "upload",
		"path":       srcPath,
		"wait_ms":    20,
	})
	if stalled.State != "running" || stalled.Phase != "waiting_for_receiver" {
		t.Fatalf("stalled upload = %+v", stalled)
	}
	canceled := callTool[debugsession.YMODEMResult](t, ctx, session, "serial_ymodem", map[string]any{
		"session_id":  sid,
		"action":      "cancel",
		"transfer_id": stalled.TransferID,
	})
	if canceled.State != "canceled" {
		t.Fatalf("canceled = %+v", canceled)
	}

	// Phase 3: disconnect + reconnect creates a new session_id and rejects the stale one.
	_ = deviceConn1.Close()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var newSID string
	for {
		st := callTool[debugsession.StatusResult](t, ctx, session, "serial_status", struct{}{})
		if len(st.Sessions) == 1 && st.Sessions[0].SessionID != "" && st.Sessions[0].SessionID != sid {
			newSID = st.Sessions[0].SessionID
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("did not reconnect with new session_id (last=%+v)", st)
		case <-ticker.C:
		}
	}
	if newSID == sid {
		t.Fatal("reconnect did not rotate session_id")
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"serial_read", map[string]any{"session_id": sid, "wait_ms": 0}},
		{"serial_search", map[string]any{"session_id": sid, "pattern": "Flash"}},
		{"serial_send", map[string]any{"session_id": sid, "data": "x"}},
		{"serial_ymodem", map[string]any{"session_id": sid, "action": "wait"}},
		{"serial_clear", map[string]any{"session_id": sid}},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Fatalf("%s with stale session_id = %+v, %v; want error", tc.name, res, err)
		}
	}

	// Phase 4: serial_clear and local ClearHistory discard prior RX output without detaching.
	sendBytes := func(p string) {
		if _, err := deviceConn2.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	sendBytes("stale-before-mcp-clear\n")
	waitUntil := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": newSID,
		"until":      "stale-before-mcp-clear",
		"wait_ms":    2000,
	})
	if waitUntil.Reason != "match" {
		t.Fatalf("wait before clear = %+v", waitUntil)
	}
	cleared := callTool[debugsession.ClearResult](t, ctx, session, "serial_clear", map[string]any{"session_id": newSID})
	if cleared.SessionID != newSID || cleared.ClearedBytes == 0 || cleared.State != "connected" {
		t.Fatalf("serial_clear = %+v", cleared)
	}
	afterMCPClear := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": newSID,
		"wait_ms":    0,
	})
	if afterMCPClear.Bytes != 0 || afterMCPClear.Reason != "snapshot" {
		t.Fatalf("read after serial_clear = %+v", afterMCPClear)
	}
	searchAfterMCPClear := callTool[debugsession.SearchResult](t, ctx, session, "serial_search", map[string]any{
		"session_id": newSID,
		"pattern":    "stale-before-mcp-clear",
	})
	if searchAfterMCPClear.TotalMatches != 0 || searchAfterMCPClear.ScannedBytes != 0 {
		t.Fatalf("search after serial_clear = %+v", searchAfterMCPClear)
	}

	// Local clear (as triggered by RawUI / Workbench) has the same effect for MCP clients.
	sendBytes("stale-before-local-clear\n")
	waitLocal := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": newSID,
		"until":      "stale-before-local-clear",
		"wait_ms":    2000,
	})
	if waitLocal.Reason != "match" {
		t.Fatalf("wait before local clear = %+v", waitLocal)
	}
	if n := debug.ClearHistory(); n == 0 {
		t.Fatal("debug.ClearHistory() = 0, want > 0")
	}
	sendBytes("fresh-after-local-clear\n")
	waitFresh := callTool[debugsession.ReadResult](t, ctx, session, "serial_read", map[string]any{
		"session_id": newSID,
		"until":      "fresh-after-local-clear",
		"wait_ms":    2000,
	})
	if waitFresh.Reason != "match" {
		t.Fatalf("wait fresh after local clear = %+v", waitFresh)
	}
	searchOld := callTool[debugsession.SearchResult](t, ctx, session, "serial_search", map[string]any{
		"session_id": newSID,
		"pattern":    "stale-before-local-clear",
	})
	if searchOld.TotalMatches != 0 {
		t.Fatalf("stale data still searchable after local clear: %+v", searchOld)
	}
}
