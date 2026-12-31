package rawui

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zw-ou/xserial/internal/logging"
	session "github.com/zw-ou/xserial/internal/middleware"
)

type fakeTerminal struct {
	raw, restored bool
}

func (t *fakeTerminal) MakeRaw() error { t.raw = true; return nil }
func (t *fakeTerminal) Restore() error { t.restored = true; return nil }

type signalWriter struct {
	bytes.Buffer
	match []byte
	done  chan struct{}
	once  sync.Once
}

func (w *signalWriter) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	if bytes.Contains(w.Bytes(), w.match) {
		w.once.Do(func() { close(w.done) })
	}
	return n, err
}

type fakeEndpoint struct {
	events         chan session.Event
	cancel         context.CancelFunc
	mu             sync.Mutex
	sent           bytes.Buffer
	ymodemUpload   string
	ymodemDownload string
	activeTransfer string
	autoFinish     bool
	canceled       int
	sendErr        error
}

func (e *fakeEndpoint) Events() <-chan session.Event { return e.events }
func (e *fakeEndpoint) Send(_ context.Context, data []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sendErr != nil {
		return e.sendErr
	}
	_, _ = e.sent.Write(data)
	return nil
}
func (e *fakeEndpoint) StartYMODEMUpload(_ context.Context, path string) error {
	e.ymodemUpload = path
	e.activeTransfer = "ymodem"
	if e.autoFinish {
		e.events <- session.YMODEMFinished{Direction: "upload", Path: path}
	}
	return nil
}
func (e *fakeEndpoint) StartYMODEMDownload(_ context.Context, dir string) error {
	e.ymodemDownload = dir
	e.activeTransfer = "ymodem-download"
	if e.autoFinish {
		e.events <- session.YMODEMFinished{Direction: "download", Path: "received.bin"}
	}
	return nil
}
func (e *fakeEndpoint) CancelTransfer() {
	e.canceled++
	switch e.activeTransfer {
	case "ymodem":
		e.events <- session.YMODEMFinished{Direction: "upload", Err: context.Canceled}
	case "ymodem-download":
		e.events <- session.YMODEMFinished{Direction: "download", Err: context.Canceled}
	}
	e.activeTransfer = ""
}
func (e *fakeEndpoint) Quit() { e.cancel() }

func (e *fakeEndpoint) sentBytes() []byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]byte(nil), e.sent.Bytes()...)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForCondition(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func TestRawFrontendUsesCtrlPAndRestoresTerminal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event), cancel: cancel}
	terminal := &fakeTerminal{}
	var local bytes.Buffer
	frontend := New(Config{
		Terminal: terminal,
		Input:    bytes.NewReader([]byte{'v', DefaultPrefixKey, DefaultPrefixKey, DefaultPrefixKey, 'h', DefaultPrefixKey, 'q'}),
		Output:   &bytes.Buffer{},
		Local:    &local,
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !terminal.raw || !terminal.restored {
		t.Fatalf("terminal raw=%v restored=%v", terminal.raw, terminal.restored)
	}
	endpoint.mu.Lock()
	got := endpoint.sent.String()
	endpoint.mu.Unlock()
	if got != string([]byte{'v', DefaultPrefixKey}) {
		t.Fatalf("serial output = %v", []byte(got))
	}
	if !bytes.Contains(local.Bytes(), []byte("<C-p> h")) || !bytes.Contains(local.Bytes(), []byte("<C-p> i")) || !bytes.Contains(local.Bytes(), []byte("<C-p> l")) {
		t.Fatalf("help = %q", local.String())
	}
}

func TestRawFrontendShowsConfigurationOnRequest(t *testing.T) {
	for _, input := range []string{"x", "\x10ix", "\x10Ix"} {
		t.Run(input, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			endpoint := &fakeEndpoint{events: make(chan session.Event), cancel: cancel}
			var local, output bytes.Buffer
			frontend := New(Config{
				Terminal:   &fakeTerminal{},
				Input:      bytes.NewBufferString(input),
				Output:     &output,
				Local:      &local,
				Connection: session.ConnectionConfig{PortName: "/dev/test", BaudRate: 57600, DataBits: 7, Parity: "even", StopBits: "2"},
			})
			if err := frontend.Run(ctx, endpoint); err != nil {
				t.Fatal(err)
			}
			want := ""
			if input != "x" {
				want = "\r\nPort: /dev/test  Baud: 57600  Data bits: 7  Parity: even  Stop bits: 2\r\n"
			}
			if local.String() != want {
				t.Fatalf("local output = %q, want %q", local.String(), want)
			}
			if output.Len() != 0 || endpoint.sent.String() != "x" {
				t.Fatalf("device output = %q, serial input = %q", output.String(), endpoint.sent.String())
			}
		})
	}
}

func TestRawFrontendCanQuitWhileSerialPortIsDisconnected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{
		events:  make(chan session.Event),
		cancel:  cancel,
		sendErr: session.ErrDisconnected,
	}
	terminal := &fakeTerminal{}
	frontend := New(Config{
		Terminal: terminal,
		Input:    bytes.NewReader([]byte{'x', DefaultPrefixKey, 'q'}),
		Output:   &bytes.Buffer{},
		Local:    &bytes.Buffer{},
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !terminal.restored {
		t.Fatal("terminal was not restored")
	}
}

func TestRawFrontendWritesReceivedBytesTransparently(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 1), cancel: cancel}
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()
	want := []byte{'a', 0, 'b', '\n'}
	endpoint.events <- session.Received{Data: want}
	close(endpoint.events)
	terminal := &fakeTerminal{}
	var output bytes.Buffer
	frontend := New(Config{Terminal: terminal, Input: input, Output: &output, Local: &bytes.Buffer{}})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !bytes.Equal(output.Bytes(), want) {
		t.Fatalf("output = %v, want %v", output.Bytes(), want)
	}
}

func TestRawFrontendPrefixesReceivedLinesWhenTimeIsEnabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel}
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()
	endpoint.events <- session.Received{Data: []byte("first\r")}
	endpoint.events <- session.Received{Data: []byte("\nsecond")}
	close(endpoint.events)

	var output bytes.Buffer
	frontend := New(Config{
		Terminal:   &fakeTerminal{},
		Input:      input,
		Output:     &output,
		Local:      &bytes.Buffer{},
		TimeFormat: "stamp",
	})
	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if want := "[stamp] first\r\n[stamp] second"; output.String() != want {
		t.Fatalf("output = %q, want %q", output.String(), want)
	}
}

func TestRawFrontendStartsYMODEMTransfersWithControlShortcuts(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("firmware.bin", []byte("firmware"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel, autoFinish: true}
	frontend := New(Config{
		Terminal: &fakeTerminal{},
		Input: bytes.NewReader([]byte{
			DefaultPrefixKey, 0x15,
			'f', 'i', 'r', 'm', 'w', 'a', 'r', 'e', '.', 'b', 'i', 'n', '\r',
			DefaultPrefixKey, 0x04,
			DefaultPrefixKey, 'q',
		}),
		Output: &bytes.Buffer{},
		Local:  &bytes.Buffer{},
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if endpoint.ymodemUpload != "firmware.bin" {
		t.Fatalf("YMODEM upload path = %q", endpoint.ymodemUpload)
	}
	if endpoint.ymodemDownload != "." {
		t.Fatalf("YMODEM download directory = %q", endpoint.ymodemDownload)
	}
}

func TestRawFrontendEscapesFilePathPrompts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel}
	frontend := New(Config{
		Terminal: &fakeTerminal{},
		Input: bytes.NewReader([]byte{
			DefaultPrefixKey, 0x15, 0x1b, 'y',
			DefaultPrefixKey, 'q',
		}),
		Output: &bytes.Buffer{},
		Local:  &bytes.Buffer{},
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if endpoint.ymodemUpload != "" {
		t.Fatalf("upload started: YMODEM=%q", endpoint.ymodemUpload)
	}
	if got := endpoint.sent.String(); got != "y" {
		t.Fatalf("serial output = %q, want %q", got, "y")
	}
}

func TestRawFrontendEscCancelsActiveTransfers(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("fw.bin", []byte("firmware"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel}
	frontend := New(Config{
		Terminal: &fakeTerminal{},
		Input: bytes.NewReader([]byte{
			DefaultPrefixKey, 0x15, 'f', 'w', '.', 'b', 'i', 'n', '\r', 0x1b,
			DefaultPrefixKey, 0x04, 0x1b,
			DefaultPrefixKey, 'q',
		}),
		Output: &bytes.Buffer{},
		Local:  &bytes.Buffer{},
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if endpoint.canceled != 2 {
		t.Fatalf("CancelTransfer() calls = %d, want 2", endpoint.canceled)
	}
}

func TestRawFrontendHidesDeviceBytesDuringYMODEMFileSelection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event), cancel: cancel}
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()
	prompt := &signalWriter{match: []byte("xserial: upload file"), done: make(chan struct{})}
	var output bytes.Buffer
	frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &output, Local: prompt})
	result := make(chan error, 1)
	go func() { result <- frontend.Run(ctx, endpoint) }()

	if _, err := inputWriter.Write([]byte{DefaultPrefixKey, 0x15}); err != nil {
		t.Fatal(err)
	}
	<-prompt.done
	endpoint.events <- session.Received{Data: []byte("CCC")}
	if _, err := inputWriter.Write([]byte{0x1b, DefaultPrefixKey, 'q'}); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := output.String(); got != "" {
		t.Fatalf("device output during YMODEM file selection = %q", got)
	}
}

func TestRawFrontendDisplaysConciseYMODEMResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 1), cancel: cancel}
	endpoint.events <- session.YMODEMFinished{
		Direction: "upload", Path: "README.md", Bytes: 6913, CRC32: 0x1234abcd,
		FailedFrames: 2, RetriedFrames: 2,
	}
	close(endpoint.events)
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()
	var local bytes.Buffer
	frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &bytes.Buffer{}, Local: &local})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := "xserial: sent README.md: 6913 bytes, crc32 1234abcd, 2 retries\r\n"
	if got := local.String(); got != want {
		t.Fatalf("local output = %q, want %q", got, want)
	}
}

func TestRawFrontendLogsYMODEMFrameRetryWithoutBlocking(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel}
	endpoint.events <- session.YMODEMFrameRetry{
		Direction: "upload",
		Path:      "fw.bin",
		Block:     1,
		Attempt:   2,
		Reason:    "NAK",
	}
	endpoint.events <- session.YMODEMBaudRate{Path: "fw.bin", BaudRate: 460800, Configured: 115200}
	close(endpoint.events)
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()
	var local bytes.Buffer
	frontend := New(Config{
		Terminal: &fakeTerminal{},
		Input:    input,
		Output:   &bytes.Buffer{},
		Local:    &local,
		Logger:   logging.New(&local),
	})

	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(local.String(), "xserial: warning: block 1: NAK, attempt 2\n") {
		t.Fatalf("expected retry log, got %q", local.String())
	}
	// A detected rate is information, not a warning.
	if !strings.Contains(local.String(), "xserial: receiver at 460800 baud (configured 115200)\r\n") || strings.Count(local.String(), "warning") != 1 {
		t.Fatalf("expected baud note, got %q", local.String())
	}
}

func TestRawFrontendLiveSearchHighlightAndCancel(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint := &fakeEndpoint{events: make(chan session.Event, 16), cancel: cancel}
	input, inputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer inputWriter.Close()

	var output lockedBuffer
	var local lockedBuffer
	frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &output, Local: &local})
	done := make(chan error, 1)
	go func() { done <- frontend.Run(ctx, endpoint) }()
	finished := false
	defer func() {
		if !finished {
			cancel()
			<-done
		}
	}()

	// Enter search mode (`Ctrl-p /`), type "err"; output before Enter is NOT highlighted yet.
	if _, err := inputWriter.Write([]byte{DefaultPrefixKey, '/', 'e', 'r', 'r'}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool {
		return strings.Contains(local.String(), "Search (/): err")
	})

	endpoint.events <- session.Received{Data: []byte("BEFORE ERROR\n")}
	waitForCondition(t, func() bool {
		return strings.Contains(output.String(), "BEFORE ERROR\n")
	})
	if strings.Contains(output.String(), highlightSeq) {
		t.Fatalf("unexpected highlight before Enter: %q", output.String())
	}

	// Lock keyword with Enter; highlighting starts for subsequent output and normal serial input resumes.
	if _, err := inputWriter.Write([]byte{'\r', 'x'}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool {
		return len(endpoint.sentBytes()) == 1 && endpoint.sentBytes()[0] == 'x'
	})
	endpoint.events <- session.Received{Data: []byte("AFTER ERROR\n")}
	waitForCondition(t, func() bool {
		return strings.Contains(output.String(), "AFTER "+highlightSeq+"ERR"+resetSGRSeq+"OR\n")
	})

	// Cross-chunk match and partial prefix flush timer work end-to-end.
	endpoint.events <- session.Received{Data: []byte("er")}
	endpoint.events <- session.Received{Data: []byte("r!")}
	waitForCondition(t, func() bool {
		return strings.Count(output.String(), highlightSeq) == 2
	})
	endpoint.events <- session.Received{Data: []byte("er")}
	waitForCondition(t, func() bool {
		return strings.HasSuffix(output.String(), "er")
	})

	// Re-open search, edit to "warn", then bare Esc + 'y' restores "err" and sends 'y'.
	if _, err := inputWriter.Write([]byte{DefaultPrefixKey, '/', 'w', 'a', 'r', 'n', 0x1b, 'y'}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool {
		return string(endpoint.sentBytes()) == "xy"
	})
	endpoint.events <- session.Received{Data: []byte("WARN err")}
	waitForCondition(t, func() bool {
		return strings.Contains(output.String(), "WARN "+highlightSeq+"err"+resetSGRSeq)
	})

	// Re-open search (starts empty) and hit Enter immediately to clear highlighting cleanly.
	if _, err := inputWriter.Write([]byte{DefaultPrefixKey, '/', '\r'}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool {
		return strings.Contains(local.String(), "Highlight cleared")
	})
	endpoint.events <- session.Received{Data: []byte("ERR")}
	waitForCondition(t, func() bool {
		return strings.HasSuffix(output.String(), "ERR")
	})

	cancel()
	finished = true
	if err := <-done; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

func TestRawFrontendClearScreenShortcutsAndOnClear(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  byte
	}{
		{name: "lowercase l", key: 'l'},
		{name: "uppercase L", key: 'L'},
		{name: "ctrl-l", key: 0x0c},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("NO_COLOR", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			endpoint := &fakeEndpoint{events: make(chan session.Event, 8), cancel: cancel}
			inputReader, inputWriter, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer inputReader.Close()
			defer inputWriter.Close()

			local := &lockedBuffer{}
			output := &lockedBuffer{}
			var onClearCount atomic.Int32
			frontend := New(Config{
				Terminal: &fakeTerminal{},
				Input:    inputReader,
				Output:   output,
				Local:    local,
				OnClear:  func() { onClearCount.Add(1) },
			})

			done := make(chan error, 1)
			go func() { done <- frontend.Run(ctx, endpoint) }()
			finished := false
			defer func() {
				if !finished {
					cancel()
					<-done
				}
			}()

			// Enable highlight query and emit a partial prefix before clearing.
			if _, err := inputWriter.Write([]byte{DefaultPrefixKey, '/', 'e', 'r', 'r', '\r'}); err != nil {
				t.Fatal(err)
			}
			waitForCondition(t, func() bool {
				return strings.Contains(local.String(), "Highlight: err")
			})
			endpoint.events <- session.Received{Data: []byte("ok\r\ner")}
			waitForCondition(t, func() bool {
				return strings.Contains(output.String(), "ok\r\n")
			})

			// Trigger clear shortcut.
			if _, err := inputWriter.Write([]byte{DefaultPrefixKey, tc.key}); err != nil {
				t.Fatal(err)
			}
			waitForCondition(t, func() bool {
				return strings.Contains(local.String(), "\x1b[0m\x1b[2J\x1b[3J\x1b[H") && onClearCount.Load() == 1
			})

			// Pending partial prefix was dropped, while active search query remains active.
			time.Sleep(highlightFlushDelay + 15*time.Millisecond)
			if strings.Contains(output.String(), "er") {
				t.Fatalf("pending partial prefix flushed after clear: %q", output.String())
			}
			endpoint.events <- session.Received{Data: []byte("ERR")}
			waitForCondition(t, func() bool {
				return strings.Contains(output.String(), highlightSeq+"ERR"+resetSGRSeq)
			})
			if len(endpoint.sentBytes()) != 0 {
				t.Fatalf("clear shortcut leaked bytes to serial port: %v", endpoint.sentBytes())
			}

			cancel()
			finished = true
			if err := <-done; err != nil {
				t.Fatalf("Run() error = %v", err)
			}
		})
	}
}
