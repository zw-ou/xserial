package sessionmcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/iox"
	"github.com/ZhiWei-Ou/xserial/internal/middleware"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
)

type fakePort struct {
	read       *bytes.Buffer
	written    bytes.Buffer
	blockRead  bool
	readDone   chan struct{}
	closeOnce  sync.Once
	mu         sync.Mutex
	shortWrite int
}

func newBlockingPort() *fakePort {
	return &fakePort{read: bytes.NewBuffer(nil), blockRead: true, readDone: make(chan struct{})}
}

func (p *fakePort) Read(data []byte) (int, error) {
	if p.blockRead {
		<-p.readDone
		return 0, io.EOF
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.read.Read(data)
}

func (p *fakePort) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(data)
	if p.shortWrite > 0 && n > p.shortWrite {
		n = p.shortWrite
	}
	return p.written.Write(data[:n])
}

func (p *fakePort) Close() error {
	p.closeOnce.Do(func() {
		if p.blockRead {
			close(p.readDone)
		}
	})
	return nil
}

func (p *fakePort) Written() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.written.String()
}

type frontendFunc func(context.Context, middleware.Endpoint) error

func (f frontendFunc) Run(ctx context.Context, e middleware.Endpoint) error { return f(ctx, e) }

type ymodemTestPort struct{ net.Conn }

func (p ymodemTestPort) Read(data []byte) (int, error) {
	n, err := p.Conn.Read(data)
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		err = io.EOF
	}
	return n, err
}

func assertDebugFault(t *testing.T, err error, code string) {
	t.Helper()
	var fault *debugsession.Fault
	if !errors.As(err, &fault) || fault.Code != code {
		t.Fatalf("err = %v, want fault %q", err, code)
	}
}

func TestConnectionTranslation(t *testing.T) {
	got := Connection(middleware.ConnectionConfig{
		PortName: "/dev/ttyUSB0",
		BaudRate: 9600,
		DataBits: 7,
		Parity:   "even",
		StopBits: "1.5",
	})
	want := debugsession.Connection{
		Port:     "/dev/ttyUSB0",
		Baud:     9600,
		DataBits: 7,
		Parity:   "E",
		StopBits: "1.5",
	}
	if got != want {
		t.Fatalf("Connection() = %+v, want %+v", got, want)
	}
}

func TestConfigurationReplacementRejectsOldIdentityAndWakesRead(t *testing.T) {
	first, second := newBlockingPort(), newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	want := middleware.ConnectionConfig{PortName: "new", BaudRate: 9600, DataBits: 7, Parity: "even", StopBits: "2"}
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		old := debug.Status()
		wait := 30000
		done := make(chan debugsession.ReadResult, 1)
		errCh := make(chan error, 1)
		go func() {
			result, err := debug.Read(ctx, debugsession.ReadInput{SessionID: old.SessionID, Cursor: old.Cursor, WaitMS: &wait})
			done <- result
			errCh <- err
		}()
		time.Sleep(10 * time.Millisecond)
		configurable := e.(middleware.ConfigurableEndpoint)
		if err := configurable.Configure(ctx, want); err != nil {
			return err
		}
		select {
		case result := <-done:
			if err := <-errCh; err != nil {
				return err
			}
			if result.Reason != "detached" {
				return errors.New("read did not detach")
			}
		case <-time.After(time.Second):
			return errors.New("read remained blocked")
		}
		current := debug.Status()
		if current.SessionID == old.SessionID || current.Connection.Port != "new" || current.Connection.Baud != 9600 || current.Connection.Parity != "E" {
			return fmt.Errorf("wrong new identity/config: %+v", current)
		}
		if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: old.SessionID, Data: "stale"}); err == nil {
			return errors.New("stale send accepted")
		}
		if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: current.SessionID, Data: "new data"}); err != nil {
			return err
		}
		e.Quit()
		return nil
	})
	cfg := middleware.Config{Port: first, OpenConnection: func(middleware.ConnectionConfig) (middleware.SerialPort, error) { return second, nil }, Frontend: frontend}
	Wire(&cfg, debug)
	if err := middleware.New(cfg).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Written() != "" || second.Written() != "new data" {
		t.Fatalf("old=%q new=%q", first.Written(), second.Written())
	}
}

func TestReconnectPublishesNewIdentity(t *testing.T) {
	first, second := newBlockingPort(), newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		old := debug.Status().SessionID
		_ = first.Close()
		for event := range e.Events() {
			if _, ok := event.(middleware.Reconnected); ok {
				current := debug.Status().SessionID
				if current == "" || current == old {
					return errors.New("reconnect reused identity")
				}
				if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: old, Data: "stale"}); err == nil {
					return errors.New("stale request accepted")
				}
				if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: current, Data: "new"}); err != nil {
					return err
				}
				e.Quit()
				return nil
			}
		}
		return nil
	})
	cfg := middleware.Config{Port: first, Reconnect: func() (middleware.SerialPort, error) { return second, nil }, ReconnectInterval: time.Nanosecond, Frontend: frontend}
	Wire(&cfg, debug)
	if err := middleware.New(cfg).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if second.Written() != "new" {
		t.Fatal(second.Written())
	}
}

type partialFailurePort struct{ *fakePort }

func (p partialFailurePort) Write(data []byte) (int, error) {
	n, _ := p.fakePort.Write(data[:min(len(data), 2)])
	return n, io.ErrUnexpectedEOF
}

func TestFailedRemoteWriteKeepsCursorAndNeverRetriesPartialData(t *testing.T) {
	port := partialFailurePort{newBlockingPort()}
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		result, err := debug.Send(ctx, debugsession.SendInput{SessionID: debug.Status().SessionID, Data: "command"})
		if err == nil || result.Delivery != "unknown" || result.Cursor == "" || result.Bytes != 0 {
			return errors.New("partial failure lost unknown delivery")
		}
		e.Quit()
		return nil
	})
	cfg := middleware.Config{Port: port, Frontend: frontend}
	Wire(&cfg, debug)
	err := middleware.New(cfg).Run(context.Background())
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if port.Written() != "co" {
		t.Fatalf("partial write was retried: %q", port.Written())
	}
}

func TestYMODEMFailureTailOutputAndUTF8Cap(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()
	prefix := strings.Repeat("中", 900)
	tail := "ERR: abort\r\nprompt> "
	deviceMsg := prefix + tail
	allowDeviceMsg := make(chan struct{})
	deviceErr := make(chan error, 1)
	go func() {
		<-allowDeviceMsg
		deviceErr <- iox.WriteFull(deviceConn, []byte(deviceMsg))
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range e.Events() {
			}
		}()
		defer func() { e.Quit(); <-drained }()

		sid := debug.Status().SessionID
		zero := 0
		started, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file, WaitMS: &zero})
		if err != nil {
			return err
		}
		close(allowDeviceMsg)
		wait := 5000
		res, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: started.TransferID, WaitMS: &wait})
		if err != nil {
			return err
		}
		if res.State != "failed" || res.Error == "" {
			return fmt.Errorf("failed status = %+v", res)
		}
		if len(res.TailOutput) > maxTransferTailOutputBytes || !utf8.ValidString(res.TailOutput) {
			return fmt.Errorf("tail_output invalid or oversized: len=%d valid=%v", len(res.TailOutput), utf8.ValidString(res.TailOutput))
		}
		if !strings.HasSuffix(res.TailOutput, "ERR: abort\nprompt> ") {
			return fmt.Errorf("tail_output lost suffix: %q", res.TailOutput)
		}
		readRes, err := debug.Read(ctx, debugsession.ReadInput{SessionID: sid, Cursor: res.PostCursor, WaitMS: &zero})
		if err != nil {
			return err
		}
		if !strings.HasSuffix(readRes.Output, "ERR: abort\nprompt> ") {
			return fmt.Errorf("read from post_cursor = %q", readRes.Output)
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := middleware.Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}
	Wire(&cfg, debug)
	if err := middleware.New(cfg).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatal(err)
	}
}

func TestYMODEMUIAndMCPUnity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ui.bin")
	if err := os.WriteFile(file, []byte("ui-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		sid := debug.Status().SessionID

		if err := e.StartYMODEMUpload(ctx, file); err != nil {
			return err
		}
		st := debug.Status()
		if st.Transfer == nil || st.Transfer.Direction != "upload" || st.Transfer.State != "running" || st.Transfer.Path != file || st.Transfer.TotalBytes != 7 {
			return fmt.Errorf("UI transfer not visible in debug.Status(): %+v", st.Transfer)
		}
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file}); err == nil {
			return errors.New("MCP upload allowed while UI transfer active")
		} else {
			assertDebugFault(t, err, "busy")
		}
		cancelRes, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "cancel"})
		if err != nil {
			return err
		}
		if cancelRes.State != "canceled" {
			return fmt.Errorf("MCP cancel state = %+v", cancelRes)
		}
		var uiFinished middleware.YMODEMFinished
		for event := range e.Events() {
			if fin, ok := event.(middleware.YMODEMFinished); ok {
				uiFinished = fin
				break
			}
		}
		if !errors.Is(uiFinished.Err, context.Canceled) {
			return fmt.Errorf("UI finished err = %v, want context.Canceled", uiFinished.Err)
		}

		zero := 0
		mcpStarted, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file, WaitMS: &zero})
		if err != nil {
			return err
		}
		if err := e.StartYMODEMUpload(ctx, file); !errors.Is(err, middleware.ErrTransferActive) {
			return fmt.Errorf("UI StartYMODEMUpload during MCP transfer err = %v", err)
		}
		waitDone := make(chan debugsession.YMODEMResult, 1)
		waitErr := make(chan error, 1)
		go func() {
			long := 5000
			res, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: mcpStarted.TransferID, WaitMS: &long})
			waitDone <- res
			waitErr <- err
		}()
		e.CancelTransfer()
		if err := <-waitErr; err != nil {
			return err
		}
		if res := <-waitDone; res.State != "canceled" {
			return fmt.Errorf("MCP wait after UI CancelTransfer = %+v", res)
		}
		for event := range e.Events() {
			if fin, ok := event.(middleware.YMODEMFinished); ok {
				if !errors.Is(fin.Err, context.Canceled) {
					return fmt.Errorf("second finished err = %v", fin.Err)
				}
				break
			}
		}
		e.Quit()
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := middleware.Config{Port: port, Frontend: frontend}
	Wire(&cfg, debug)
	if err := middleware.New(cfg).Run(ctx); err != nil {
		t.Fatal(err)
	}
}

type pauseAfterBlockConn struct {
	net.Conn
	ackCount int
	onBlock1 func()
}

func (c *pauseAfterBlockConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err == nil && len(p) == 1 && p[0] == 0x06 {
		c.ackCount++
		if c.ackCount == 1 && c.onBlock1 != nil {
			c.onBlock1()
		}
	}
	return n, err
}

func TestYMODEMUIDownloadAndTransferringPhase(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	downSrc := filepath.Join(srcDir, "down.bin")
	downData := bytes.Repeat([]byte("D"), 2048)
	if err := os.WriteFile(downSrc, downData, 0o600); err != nil {
		t.Fatal(err)
	}
	upSrc := filepath.Join(srcDir, "up.bin")
	upData := bytes.Repeat([]byte("U"), 2048)
	if err := os.WriteFile(upSrc, upData, 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()

	startUpload := make(chan struct{})
	block1Written := make(chan struct{})
	releaseBlock2 := make(chan struct{})
	deviceErr := make(chan error, 1)
	go func() {
		if _, err := transfer.SendYMODEMFile(context.Background(), downSrc, deviceConn, nil, nil); err != nil {
			deviceErr <- err
			return
		}
		<-startUpload
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &pauseAfterBlockConn{
			Conn: deviceConn,
			onBlock1: func() {
				close(block1Written)
				<-releaseBlock2
			},
		}, nil, nil)
		deviceErr <- err
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e middleware.Endpoint) error {
		sid := debug.Status().SessionID
		if err := e.StartYMODEMDownload(ctx, dstDir); err != nil {
			return err
		}
		for event := range e.Events() {
			if fin, ok := event.(middleware.YMODEMFinished); ok {
				if fin.Err != nil {
					return fin.Err
				}
				break
			}
		}
		st := debug.Status()
		if st.Transfer == nil || st.Transfer.Direction != "download" || st.Transfer.State != "succeeded" {
			return fmt.Errorf("download status = %+v", st.Transfer)
		}
		if st.Transfer.Path != filepath.Join(dstDir, "down.bin") || st.Transfer.WrittenBytes != 2048 || st.Transfer.CRC32 != fmt.Sprintf("%08x", crc32.ChecksumIEEE(downData)) {
			return fmt.Errorf("download metadata = %+v", st.Transfer)
		}

		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range e.Events() {
			}
		}()
		defer func() { e.Quit(); <-drained }()

		zero := 0
		upStarted, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: upSrc, WaitMS: &zero})
		if err != nil {
			close(startUpload)
			return err
		}
		close(startUpload)
		select {
		case <-block1Written:
		case <-ctx.Done():
			close(releaseBlock2)
			return ctx.Err()
		}
		deadline := time.Now().Add(time.Second)
		var mid debugsession.YMODEMResult
		for time.Now().Before(deadline) {
			mid, err = debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: upStarted.TransferID, WaitMS: &zero})
			if err != nil {
				return err
			}
			if mid.Phase == "transferring" {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if mid.State != "running" || mid.Phase != "transferring" || mid.WrittenBytes != 1024 || mid.TotalBytes != 2048 || mid.Percent != 50 {
			close(releaseBlock2)
			return fmt.Errorf("mid-transfer status = %+v", mid)
		}
		close(releaseBlock2)
		wait := 5000
		doneRes, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: upStarted.TransferID, WaitMS: &wait})
		if err != nil {
			return err
		}
		if doneRes.State != "succeeded" || doneRes.WrittenBytes != 2048 {
			return fmt.Errorf("final upload status = %+v", doneRes)
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := middleware.Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}
	Wire(&cfg, debug)
	if err := middleware.New(cfg).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
	}
}
