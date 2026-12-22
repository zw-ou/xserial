package middleware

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

	"github.com/ZhiWei-Ou/xserial/internal/capture"
	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/iox"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
)

type observedContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *observedContext) Err() error { c.once.Do(func() { close(c.entered) }); return c.Context.Err() }

func TestRemoteWritesShareKeyboardSerializationAndRecording(t *testing.T) {
	port := newBlockingPort()
	port.shortWrite = 1
	debug := debugsession.New(debugsession.Connection{})
	var journal bytes.Buffer
	recorder, err := capture.NewWriter(&journal, capture.Header{})
	if err != nil {
		t.Fatal(err)
	}
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		id := debug.Status().SessionID
		var workers sync.WaitGroup
		results := make(chan error, 2)
		workers.Go(func() { results <- e.Send(ctx, []byte("keyboard")) })
		workers.Go(func() {
			_, err := debug.Send(ctx, debugsession.SendInput{SessionID: id, Data: "agent"})
			results <- err
		})
		workers.Wait()
		close(results)
		for err := range results {
			if err != nil {
				return err
			}
		}
		if got := port.Written(); got != "keyboardagent" && got != "agentkeyboard" {
			return errors.New("writes interleaved: " + got)
		}
		if debug.Status().TXBytes != 13 {
			return errors.New("TX counters omitted keyboard or short writes")
		}
		e.Quit()
		return nil
	})
	if err := New(Config{Port: port, Debug: debug, Frontend: frontend, Recorder: recorder}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	session, err := capture.Read(&journal)
	if err != nil {
		t.Fatal(err)
	}
	var actual []byte
	remote := false
	for _, record := range session.Records {
		if record.Kind == "tx" {
			actual = append(actual, record.Data...)
		}
		if record.Kind == "tx_request" && record.Note == "mcp" {
			remote = true
		}
	}
	if !remote || string(actual) != port.Written() {
		t.Fatalf("recording = %+v", session.Records)
	}
}

func TestConfigurationReplacementRejectsOldIdentityAndWakesRead(t *testing.T) {
	first, second := newBlockingPort(), newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	want := ConnectionConfig{PortName: "new", BaudRate: 9600, DataBits: 7, Parity: "even", StopBits: "2"}
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		old := debug.Status()
		readCtx := &observedContext{Context: ctx, entered: make(chan struct{})}
		done := make(chan debugsession.ReadResult, 1)
		errCh := make(chan error, 1)
		wait := 30000
		go func() {
			result, err := debug.Read(readCtx, debugsession.ReadInput{SessionID: old.SessionID, Cursor: old.Cursor, WaitMS: &wait})
			done <- result
			errCh <- err
		}()
		<-readCtx.entered
		configurable := e.(interface {
			Configure(context.Context, ConnectionConfig) error
		})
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
			return errors.New("wrong new identity/config")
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
	if err := New(Config{Port: first, Debug: debug, OpenConnection: func(ConnectionConfig) (SerialPort, error) { return second, nil }, Frontend: frontend}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Written() != "" || second.Written() != "new data" {
		t.Fatalf("old=%q new=%q", first.Written(), second.Written())
	}
}

func TestReconnectPublishesNewIdentity(t *testing.T) {
	first, second := newBlockingPort(), newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		old := debug.Status().SessionID
		first.Close()
		for event := range e.Events() {
			if _, ok := event.(Reconnected); ok {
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
	if err := New(Config{Port: first, Debug: debug, Reconnect: func() (SerialPort, error) { return second, nil }, ReconnectInterval: time.Nanosecond, Frontend: frontend}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if second.Written() != "new" {
		t.Fatal(second.Written())
	}
}

func TestYMODEMRejectsRemoteSendWithBusy(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file.bin")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	port := newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		if err := e.StartYMODEMUpload(ctx, file); err != nil {
			return err
		}
		_, err := debug.Send(ctx, debugsession.SendInput{SessionID: debug.Status().SessionID, Data: "agent"})
		var fault *debugsession.Fault
		if !errors.As(err, &fault) || fault.Code != "busy" {
			return errors.New("remote send did not return busy")
		}
		e.CancelTransfer()
		for event := range e.Events() {
			if _, ok := event.(YMODEMFinished); ok {
				e.Quit()
				return nil
			}
		}
		return nil
	})
	if err := New(Config{Port: port, Debug: debug, Frontend: frontend}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if port.Written() == "agent" {
		t.Fatal("remote data entered transfer")
	}
}

type blockedWritePort struct {
	*fakePort
	started chan struct{}
	once    sync.Once
}

func (p *blockedWritePort) Write([]byte) (int, error) {
	p.once.Do(func() { close(p.started) })
	<-p.readDone
	return 0, io.ErrClosedPipe
}

func TestBlockedRemoteWriteTimeoutRetainsUnknownDeliveryAndShutdown(t *testing.T) {
	port := &blockedWritePort{fakePort: newBlockingPort(), started: make(chan struct{})}
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		status := debug.Status()
		timeout := 10
		result, err := debug.Send(ctx, debugsession.SendInput{SessionID: status.SessionID, Data: "command", TimeoutMS: &timeout})
		if !errors.Is(err, context.DeadlineExceeded) || result.Delivery != "unknown" || result.Cursor == "" {
			return errors.New("write lost unknown delivery/checkpoint")
		}
		select {
		case <-port.started:
		default:
			return errors.New("driver write never started")
		}
		e.Quit()
		return nil
	})
	if err := New(Config{Port: port, Debug: debug, Frontend: frontend}).Run(context.Background()); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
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
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		result, err := debug.Send(ctx, debugsession.SendInput{SessionID: debug.Status().SessionID, Data: "command"})
		if err == nil || result.Delivery != "unknown" || result.Cursor == "" || result.Bytes != 0 {
			return errors.New("partial failure lost unknown delivery")
		}
		e.Quit()
		return nil
	})
	err := New(Config{Port: port, Debug: debug, Frontend: frontend}).Run(context.Background())
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if port.Written() != "co" {
		t.Fatalf("partial write was retried: %q", port.Written())
	}
}

func assertDebugFault(t *testing.T, err error, code string) {
	t.Helper()
	var fault *debugsession.Fault
	if !errors.As(err, &fault) || fault.Code != code {
		t.Fatalf("err = %v, want fault %q", err, code)
	}
}

func TestYMODEMControllerValidationAndGenerationMismatch(t *testing.T) {
	dir := t.TempDir()
	validFile := filepath.Join(dir, "fw.bin")
	if err := os.WriteFile(validFile, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	longFile := filepath.Join(dir, strings.Repeat("a", 125)+".bin")
	if err := os.WriteFile(longFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	first, second := newBlockingPort(), newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		ep := e.(*endpoint)
		ctrl := &transferController{e: ep}
		sid := debug.Status().SessionID

		// No transfer on generation 1 yet.
		if got := ctrl.TransferStatus(1); got != nil {
			return fmt.Errorf("TransferStatus(1) = %+v, want nil", got)
		}
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait"}); err == nil {
			return errors.New("wait without transfer succeeded")
		} else {
			assertDebugFault(t, err, "not_found")
		}
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "cancel"}); err == nil {
			return errors.New("cancel without transfer succeeded")
		} else {
			assertDebugFault(t, err, "not_found")
		}

		// File & header validation before launch.
		for _, badPath := range []string{filepath.Join(dir, "missing.bin"), dir, longFile} {
			if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: badPath}); err == nil {
				return fmt.Errorf("upload(%q) succeeded", badPath)
			} else {
				assertDebugFault(t, err, "invalid_argument")
			}
		}
		if got := debug.Status().Transfer; got != nil {
			return fmt.Errorf("invalid upload populated Transfer: %+v", got)
		}

		// Direct generation mismatch checks.
		if _, err := ctrl.StartYMODEMUpload(ctx, 99, validFile, nil); err == nil {
			return errors.New("stale generation start succeeded")
		} else {
			assertDebugFault(t, err, "detached")
		}
		if _, err := ctrl.WaitYMODEM(ctx, 99, "", 0); err == nil {
			return errors.New("stale generation wait succeeded")
		} else {
			assertDebugFault(t, err, "detached")
		}
		if _, err := ctrl.CancelYMODEM(ctx, 99, ""); err == nil {
			return errors.New("stale generation cancel succeeded")
		} else {
			assertDebugFault(t, err, "detached")
		}

		// Start and cancel a transfer on generation 1, then reconfigure to generation 2.
		zero := 0
		res, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: validFile, WaitMS: &zero})
		if err != nil {
			return err
		}
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "cancel", TransferID: res.TransferID}); err != nil {
			return err
		}
		configurable := e.(interface {
			Configure(context.Context, ConnectionConfig) error
		})
		if err := configurable.Configure(ctx, ConnectionConfig{PortName: "new", BaudRate: 115200}); err != nil {
			return err
		}

		// Generation 1 session is now detached and generation 2 has no transfer.
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait"}); err == nil {
			return errors.New("old session wait succeeded after reconfigure")
		} else {
			assertDebugFault(t, err, "detached")
		}
		if st := debug.Status(); st.Transfer != nil {
			return fmt.Errorf("generation 2 inherited generation 1 transfer: %+v", st.Transfer)
		}
		e.Quit()
		return nil
	})
	if err := New(Config{
		Port:           first,
		Debug:          debug,
		OpenConnection: func(ConnectionConfig) (SerialPort, error) { return second, nil },
		Frontend:       frontend,
	}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Written() != "" || second.Written() != "" {
		t.Fatalf("unexpected writes: first=%q second=%q", first.Written(), second.Written())
	}
}

func TestYMODEMControllerBusyAndCancelWhileWaitingForC(t *testing.T) {
	file := filepath.Join(t.TempDir(), "firmware.bin")
	if err := os.WriteFile(file, []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	port := newBlockingPort()
	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		sid := debug.Status().SessionID
		zero := 0
		res, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file, WaitMS: &zero})
		if err != nil {
			return err
		}
		if res.State != "running" || res.Phase != "waiting_for_receiver" || res.WrittenBytes != 0 || res.TotalBytes != 6 {
			return fmt.Errorf("initial status = %+v", res)
		}

		// Busy rejections for second upload, UI upload, and send.
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file, WaitMS: &zero}); err == nil {
			return errors.New("concurrent MCP upload succeeded")
		} else {
			assertDebugFault(t, err, "busy")
		}
		if err := e.StartYMODEMUpload(ctx, file); !errors.Is(err, ErrTransferActive) {
			return fmt.Errorf("UI StartYMODEMUpload err = %v, want ErrTransferActive", err)
		}
		if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: sid, Data: "x"}); err == nil {
			return errors.New("remote send succeeded during active transfer")
		} else {
			assertDebugFault(t, err, "busy")
		}

		// Unknown transfer_id is rejected with not_found.
		if _, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: "wrong-id", WaitMS: &zero}); err == nil {
			return errors.New("wrong transfer_id succeeded")
		} else {
			assertDebugFault(t, err, "not_found")
		}

		// Cancel while blocked waiting for 'C' settles promptly.
		canceled, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "cancel", TransferID: res.TransferID})
		if err != nil {
			return err
		}
		if canceled.State != "canceled" || canceled.Phase != "" || canceled.PostCursor == "" {
			return fmt.Errorf("canceled status = %+v", canceled)
		}

		// Normal writes resume once canceled.
		if _, err := debug.Send(ctx, debugsession.SendInput{SessionID: sid, Data: "after\n"}); err != nil {
			return err
		}
		e.Quit()
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: port, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if port.Written() != "after\n" {
		t.Fatalf("written = %q, want %q", port.Written(), "after\n")
	}
}

func TestYMODEMControllerWaitTimeoutWithoutCancelAndExactPostCursor(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "app.bin")
	payload := bytes.Repeat([]byte("ymodem-block-"), 200)
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	wantCRC := fmt.Sprintf("%08x", crc32.ChecksumIEEE(payload))

	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()
	allowC := make(chan struct{})
	postTransferText := "Flash OK\r\nesp32> "
	deviceDone := make(chan error, 1)
	go func() {
		<-allowC
		if _, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &trailingWriteConn{
			Conn:        deviceConn,
			trailingMsg: []byte(postTransferText),
		}, nil, nil); err != nil {
			deviceDone <- err
			return
		}
		deviceDone <- nil
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		// Drain frontend events asynchronously so YMODEMProgress never fills the channel.
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range e.Events() {
			}
		}()
		defer func() { e.Quit(); <-drained }()

		// Seed prior history so pre_cursor != post_cursor.
		debug.Received(1, []byte("boot> rz\r\n"))
		sid := debug.Status().SessionID
		preExpected := debug.Status().Cursor

		// Short wait expires while waiting for 'C' WITHOUT canceling the transfer.
		shortWait := 20
		running, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: srcPath, WaitMS: &shortWait})
		if err != nil {
			return err
		}
		if running.State != "running" || running.Phase != "waiting_for_receiver" || running.PreCursor != preExpected {
			return fmt.Errorf("running status = %+v (want pre_cursor=%q)", running, preExpected)
		}

		// Release receiver and wait for completion.
		close(allowC)
		longWait := 5000
		doneRes, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: running.TransferID, WaitMS: &longWait})
		if err != nil {
			return err
		}
		if doneRes.State != "succeeded" || doneRes.Phase != "" {
			return fmt.Errorf("final state = %+v", doneRes)
		}
		if doneRes.WrittenBytes != int64(len(payload)) || doneRes.TotalBytes != int64(len(payload)) || doneRes.Percent != 100 {
			return fmt.Errorf("progress = %+v", doneRes)
		}
		if doneRes.CRC32 != wantCRC || doneRes.PreCursor != preExpected {
			return fmt.Errorf("crc=%q want=%q pre=%q", doneRes.CRC32, wantCRC, doneRes.PreCursor)
		}
		if doneRes.TailOutput != "Flash OK\nesp32> " {
			return fmt.Errorf("tail_output = %q, want %q", doneRes.TailOutput, "Flash OK\nesp32> ")
		}

		// Reading from post_cursor returns exact post-transfer leftover bytes without YMODEM framing.
		zeroWait := 0
		readRes, err := debug.Read(ctx, debugsession.ReadInput{SessionID: sid, Cursor: doneRes.PostCursor, WaitMS: &zeroWait})
		if err != nil {
			return err
		}
		if readRes.Output != "Flash OK\nesp32> " {
			return fmt.Errorf("read from post_cursor = %q, want %q", readRes.Output, "Flash OK\nesp32> ")
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceDone; err != nil {
		t.Fatalf("device error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "app.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("uploaded payload mismatch: err=%v len=%d", err, len(got))
	}
}

// trailingWriteConn attaches trailingMsg to the final YMODEM batch ACK write so
// it lands in the same read buffer as the final ACK and exercises leftover draining.
type trailingWriteConn struct {
	net.Conn
	trailingMsg []byte
	ackC        int
}

func (c *trailingWriteConn) Write(p []byte) (int, error) {
	if len(p) == 2 && p[0] == 0x06 && p[1] == 'C' {
		c.ackC++
	}
	// After the second ACK+C (post-EOT2), the next 1-byte ACK is the batch-end ACK.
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

func TestYMODEMControllerFailureTailOutputAndUTF8Cap(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()
	// Build >2048 bytes of multi-byte UTF-8 text ending with a distinct tail.
	prefix := strings.Repeat("中", 900) // 2700 bytes
	tail := "ERR: abort\r\nprompt> "
	deviceMsg := prefix + tail
	allowDeviceMsg := make(chan struct{})
	deviceErr := make(chan error, 1)
	go func() {
		<-allowDeviceMsg
		deviceErr <- iox.WriteFull(deviceConn, []byte(deviceMsg))
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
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
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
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
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		sid := debug.Status().SessionID

		// 1. UI starts upload -> visible in debug.Status().Transfer, MCP upload returns busy, MCP cancel cancels UI transfer.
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
		var uiFinished YMODEMFinished
		for event := range e.Events() {
			if fin, ok := event.(YMODEMFinished); ok {
				uiFinished = fin
				break
			}
		}
		if !errors.Is(uiFinished.Err, context.Canceled) {
			return fmt.Errorf("UI finished err = %v, want context.Canceled", uiFinished.Err)
		}

		// 2. MCP starts upload -> UI sees StartYMODEMUpload ErrTransferActive, UI CancelTransfer settles MCP wait.
		zero := 0
		mcpStarted, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: file, WaitMS: &zero})
		if err != nil {
			return err
		}
		if err := e.StartYMODEMUpload(ctx, file); !errors.Is(err, ErrTransferActive) {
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
			if fin, ok := event.(YMODEMFinished); ok {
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
	if err := New(Config{Port: port, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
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
		// 1. Send down.bin to UI download.
		if _, err := transfer.SendYMODEMFile(context.Background(), downSrc, deviceConn, nil, nil); err != nil {
			deviceErr <- err
			return
		}
		<-startUpload
		// 2. Receive up.bin from MCP upload, pausing after block 1 ACK so phase=="transferring" is observable.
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
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		sid := debug.Status().SessionID
		if err := e.StartYMODEMDownload(ctx, dstDir); err != nil {
			return err
		}
		for event := range e.Events() {
			if fin, ok := event.(YMODEMFinished); ok {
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

		// Drain remaining UI events asynchronously during the MCP upload.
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
		// Wait briefly for progress callback to record block 1 before asserting phase=="transferring".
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
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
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

func TestYMODEMSeparatePostFlashWriteAndPercentRounding(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "three_blocks.bin")
	// 3072 bytes = 3 blocks so 1 block written = 33.3% (1-decimal rounding).
	payload := bytes.Repeat([]byte("P"), 3072)
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()
	startUpload := make(chan struct{})
	block1Written := make(chan struct{})
	releaseBlock2 := make(chan struct{})
	postFlash := "Separate write OK\r\nprompt> "
	deviceErr := make(chan error, 1)
	go func() {
		<-startUpload
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &pauseAfterBlockConn{
			Conn: deviceConn,
			onBlock1: func() {
				close(block1Written)
				<-releaseBlock2
			},
		}, nil, nil)
		if err != nil {
			deviceErr <- err
			return
		}
		// Separate Write immediately after final ACK returns from ReceiveYMODEMFile.
		deviceErr <- iox.WriteFull(deviceConn, []byte(postFlash))
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range e.Events() {
			}
		}()
		defer func() { e.Quit(); <-drained }()

		sid := debug.Status().SessionID
		zero := 0
		started, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "upload", Path: srcPath, WaitMS: &zero})
		if err != nil {
			close(startUpload)
			close(releaseBlock2)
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
			mid, err = debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: started.TransferID, WaitMS: &zero})
			if err != nil {
				close(releaseBlock2)
				return err
			}
			if mid.WrittenBytes == 1024 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if mid.Percent != 33.3 {
			close(releaseBlock2)
			return fmt.Errorf("Percent = %v, want 33.3", mid.Percent)
		}
		close(releaseBlock2)

		wait := 5000
		doneRes, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "wait", TransferID: started.TransferID, WaitMS: &wait})
		if err != nil {
			return err
		}
		if doneRes.State != "succeeded" || doneRes.PostCursor == "" {
			return fmt.Errorf("final status = %+v", doneRes)
		}

		readWait := 2000
		readRes, err := debug.Read(ctx, debugsession.ReadInput{
			SessionID: sid,
			Cursor:    doneRes.PostCursor,
			WaitMS:    &readWait,
			Until:     "prompt> ",
		})
		if err != nil {
			return err
		}
		if readRes.Output != "Separate write OK\nprompt> " {
			return fmt.Errorf("read from post_cursor = %q, want %q", readRes.Output, "Separate write OK\nprompt> ")
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
	}
}

func TestYMODEMCancelWithFullInputOverflowPreservesOrderAndPostCursor(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, deviceConn := net.Pipe()
	defer deviceConn.Close()
	const totalChunks = 33
	allowDevice := make(chan struct{})
	chunksSent := make(chan struct{})
	deviceErr := make(chan error, 1)
	go func() {
		<-allowDevice
		for i := range totalChunks {
			msg := fmt.Sprintf("chunk-%02d\r\n", i)
			if err := iox.WriteFull(deviceConn, []byte(msg)); err != nil {
				deviceErr <- err
				return
			}
			// Give backend.startReader + runBackendEvents a chance to process each read separately
			// so chunks queue individually into transferInput (cap 32) and the 33rd blocks deliverReceived.
			time.Sleep(time.Millisecond)
		}
		close(chunksSent)
		deviceErr <- nil
	}()

	debug := debugsession.New(debugsession.Connection{})
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		sid := debug.Status().SessionID
		ep := e.(*endpoint)
		var startErr error
		tr, startErr := ep.startTransfer(ctx, transferRequest{
			generation: 1,
			requireGen: true,
			direction:  "upload",
			path:       file,
			total:      4,
			preCursor:  func() string { return debug.Status().Cursor },
			run: func(tCtx context.Context, tr *trackedTransfer, stream *transferStream) {
				<-tCtx.Done()
				ep.finishTransfer(tr, stream, YMODEMFinished{Direction: "upload", Path: file, Err: context.Canceled})
			},
		})
		if startErr != nil {
			close(allowDevice)
			return startErr
		}
		close(allowDevice)
		// Wait until at least 32 chunks are queued and chunk 33 is sent (blocked on deliverReceived).
		select {
		case <-chunksSent:
		case <-ctx.Done():
			return ctx.Err()
		}

		canceled, err := debug.YMODEM(ctx, debugsession.YMODEMInput{SessionID: sid, Action: "cancel", TransferID: tr.transferID})
		if err != nil {
			return err
		}
		if canceled.State != "canceled" {
			return fmt.Errorf("canceled state = %+v", canceled)
		}

		zero := 0
		readRes, err := debug.Read(ctx, debugsession.ReadInput{SessionID: sid, Cursor: canceled.PostCursor, WaitMS: &zero})
		if err != nil {
			return err
		}
		for i := range totalChunks {
			want := fmt.Sprintf("chunk-%02d\n", i)
			if !strings.Contains(readRes.Output, want) {
				return fmt.Errorf("missing %q from post_cursor read (%d bytes)", want, len(readRes.Output))
			}
		}

		// Verify YMODEMFinished precedes Received on frontend Events().
		var seenFinished bool
		var gotReceived []byte
		e.Quit()
		for event := range e.Events() {
			switch ev := event.(type) {
			case YMODEMFinished:
				seenFinished = true
			case Received:
				if !seenFinished {
					return fmt.Errorf("Received %q emitted before YMODEMFinished", ev.Data)
				}
				gotReceived = append(gotReceived, ev.Data...)
			}
		}
		for i := range totalChunks {
			want := fmt.Sprintf("chunk-%02d\r\n", i)
			if !bytes.Contains(gotReceived, []byte(want)) {
				return fmt.Errorf("missing %q in frontend Received (%d bytes)", want, len(gotReceived))
			}
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Debug: debug, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
	}
}
