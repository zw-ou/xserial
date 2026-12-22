package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/iox"
	"github.com/ZhiWei-Ou/xserial/internal/logging"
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

type frontendFunc func(context.Context, Endpoint) error

func (f frontendFunc) Run(ctx context.Context, endpoint Endpoint) error { return f(ctx, endpoint) }

func TestSessionRoutesFrontendWritesThroughFullWriter(t *testing.T) {
	port := newBlockingPort()
	port.shortWrite = 2
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.Send(ctx, []byte("abcdef")); err != nil {
			return err
		}
		endpoint.Quit()
		return nil
	})

	err := New(Config{Port: port, Frontend: frontend}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := port.Written(); got != "abcdef" {
		t.Fatalf("serial output = %q", got)
	}
}

func TestSessionRecordsAndDeliversRawReceivedBytes(t *testing.T) {
	want := []byte{'a', 0, 'b', '\n'}
	port := &fakePort{read: bytes.NewBuffer(want)}
	var log bytes.Buffer
	var received []byte
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		for event := range endpoint.Events() {
			if event, ok := event.(Received); ok {
				received = append(received, event.Data...)
			}
		}
		return nil
	})

	err := New(Config{Port: port, Frontend: frontend, ReceiveLog: &log}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !bytes.Equal(received, want) || !bytes.Equal(log.Bytes(), want) {
		t.Fatalf("received=%v log=%v want=%v", received, log.Bytes(), want)
	}
}

func TestSessionReturnsSerialErrorAfterFrontendStops(t *testing.T) {
	want := errors.New("serial disconnected")
	port := &errorPort{err: want}
	frontendStopped := make(chan struct{})
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		_ = endpoint.Events()
		<-ctx.Done()
		close(frontendStopped)
		return nil
	})

	err := New(Config{Port: port, Frontend: frontend}).Run(context.Background())
	if !errors.Is(err, want) {
		t.Fatalf("Run() error = %v, want %v", err, want)
	}
	select {
	case <-frontendStopped:
	default:
		t.Fatal("frontend was not stopped before Run returned")
	}
}

func TestSessionReconnectsAfterSuccessfulInitialConnection(t *testing.T) {
	disconnectErr := errors.New("device unplugged")
	first := &errorPort{err: disconnectErr}
	second := newBlockingPort()
	var attempts atomic.Int32
	open := func() (SerialPort, error) {
		if attempts.Add(1) <= 10 {
			return nil, errors.New("device is still missing")
		}
		return second, nil
	}
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		for event := range endpoint.Events() {
			if _, ok := event.(Reconnected); ok {
				if err := endpoint.Send(ctx, []byte("connected again")); err != nil {
					return err
				}
				endpoint.Quit()
				return nil
			}
		}
		return nil
	})

	var logs bytes.Buffer
	err := New(Config{
		Logger: logging.New(&logs),
		Port:   first, Reconnect: open, ReconnectInterval: time.Nanosecond,
		Frontend: frontend,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if logs.Len() != 0 {
		t.Fatalf("reconnect output = %q, want silence", logs.String())
	}
	if attempts.Load() != 11 {
		t.Fatalf("reconnect attempts = %d, want 11", attempts.Load())
	}
	if got := second.Written(); got != "connected again" {
		t.Fatalf("reconnected serial output = %q", got)
	}
}

func TestSessionAppliesRuntimeConnectionConfiguration(t *testing.T) {
	sessionConn, devicePort := net.Pipe()
	first := ymodemTestPort{Conn: sessionConn}
	deviceDone := make(chan struct{})
	go func() {
		defer close(deviceDone)
		for {
			if err := iox.WriteFull(devicePort, []byte("device output")); err != nil {
				return
			}
		}
	}()
	defer func() { _ = devicePort.Close(); <-deviceDone }()
	second := newBlockingPort()
	want := ConnectionConfig{PortName: "/dev/test1", BaudRate: 921600, DataBits: 8, Parity: "none", StopBits: "1"}
	var got ConnectionConfig
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		configurable, ok := endpoint.(interface {
			Configure(context.Context, ConnectionConfig) error
		})
		if !ok {
			return errors.New("endpoint is not configurable")
		}
		events := endpoint.Events()
		select {
		case <-events:
		case <-ctx.Done():
			return ctx.Err()
		}
		// Keep consuming device traffic while applying the configuration, as an
		// interactive frontend does while its configuration command is pending.
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range events {
			}
		}()
		defer func() { endpoint.Quit(); <-drained }()
		if err := configurable.Configure(ctx, want); err != nil {
			return err
		}
		if err := endpoint.Send(ctx, []byte("configured")); err != nil {
			return err
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := New(Config{
		Port: first,
		Reconnect: func() (SerialPort, error) {
			return newBlockingPort(), nil
		},
		OpenConnection: func(cfg ConnectionConfig) (SerialPort, error) {
			got = cfg
			return second, nil
		},
		Frontend: frontend,
	}).Run(ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got != want {
		t.Fatalf("configuration = %#v, want %#v", got, want)
	}
	if output := second.Written(); output != "configured" {
		t.Fatalf("replacement output = %q", output)
	}
}

func TestSessionQuitCancelsReconnectWait(t *testing.T) {
	var attempts atomic.Int32
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		for event := range endpoint.Events() {
			if _, ok := event.(Disconnected); ok {
				endpoint.Quit()
				return nil
			}
		}
		return nil
	})

	err := New(Config{
		Port: &errorPort{err: errors.New("device unplugged")},
		Reconnect: func() (SerialPort, error) {
			attempts.Add(1)
			return nil, errors.New("device missing")
		},
		ReconnectInterval: time.Hour,
		Frontend:          frontend,
	}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if attempts.Load() != 0 {
		t.Fatalf("reconnect attempts = %d, want 0", attempts.Load())
	}
}

func TestYMODEMUploadExcludesNormalWritesAndCancelsBeforeRunReturns(t *testing.T) {
	file := t.TempDir() + "/firmware.bin"
	if err := os.WriteFile(file, bytes.Repeat([]byte{0xaa}, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	port := newBlockingPort()
	var finished YMODEMFinished
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMUpload(ctx, file); err != nil {
			return err
		}
		if err := endpoint.Send(ctx, []byte("user input")); !errors.Is(err, ErrTransferActive) {
			return errors.New("normal write was not rejected during upload")
		}
		endpoint.CancelTransfer()
		for event := range endpoint.Events() {
			if event, ok := event.(YMODEMFinished); ok {
				finished = event
				if err := endpoint.Send(ctx, []byte("after transfer")); err != nil {
					return err
				}
				endpoint.Quit()
				return nil
			}
		}
		return nil
	})

	if err := New(Config{Port: port, Frontend: frontend}).Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !errors.Is(finished.Err, context.Canceled) {
		t.Fatalf("upload finished = %#v", finished)
	}
	if !strings.HasSuffix(port.Written(), "after transfer") {
		t.Fatalf("normal writes did not resume: %q", port.Written())
	}
}

func TestSessionRunsYMODEMUploadThroughSharedSerialReaderAndWriter(t *testing.T) {
	sourceDir := t.TempDir()
	destinationDir := t.TempDir()
	source := filepath.Join(sourceDir, "firmware.bin")
	want := bytes.Repeat([]byte("firmware-"), 200)
	if err := os.WriteFile(source, want, 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, devicePort := net.Pipe()
	sessionPort := ymodemTestPort{Conn: sessionConn}
	defer devicePort.Close()
	receiveErr := make(chan error, 1)
	consoleInput := []byte("console input")
	consoleOutput := []byte("console output")
	go func() {
		if _, _, err := transfer.ReceiveYMODEMFile(context.Background(), destinationDir, devicePort, nil, nil); err != nil {
			receiveErr <- err
			return
		}
		got := make([]byte, len(consoleInput))
		if _, err := io.ReadFull(devicePort, got); err != nil {
			receiveErr <- err
			return
		}
		if !bytes.Equal(got, consoleInput) {
			receiveErr <- fmt.Errorf("console input = %q", got)
			return
		}
		receiveErr <- iox.WriteFull(devicePort, consoleOutput)
	}()
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMUpload(ctx, source); err != nil {
			return err
		}
		var received []byte
		for event := range endpoint.Events() {
			switch event := event.(type) {
			case YMODEMFinished:
				if event.Err != nil {
					return event.Err
				}
				if err := endpoint.Send(ctx, consoleInput); err != nil {
					return err
				}
			case Received:
				received = append(received, event.Data...)
				if bytes.Equal(received, consoleOutput) {
					endpoint.Quit()
					return nil
				}
			}
		}
		return fmt.Errorf("console output = %q", received)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: sessionPort, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := <-receiveErr; err != nil {
		t.Fatalf("device receive error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(destinationDir, "firmware.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("device received bytes do not match source")
	}
}

func TestYMODEMDownloadShowsDeviceTextThatEndedTheTransfer(t *testing.T) {
	sessionConn, devicePort := net.Pipe()
	defer devicePort.Close()
	deviceText := "sb: failed, 0 files: timeout\r\n"
	prompt := "esp32c6:/$ "
	deviceErr := make(chan error, 1)
	go func() {
		request := make([]byte, 1)
		if _, err := io.ReadFull(devicePort, request); err != nil {
			deviceErr <- err
			return
		}
		if request[0] != 'C' {
			deviceErr <- fmt.Errorf("receiver request = %q", request)
			return
		}
		if err := iox.WriteFull(devicePort, []byte(deviceText)); err != nil {
			deviceErr <- err
			return
		}
		deviceErr <- iox.WriteFull(devicePort, []byte(prompt))
	}()

	var finished YMODEMFinished
	var shown []byte
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMDownload(ctx, t.TempDir()); err != nil {
			return err
		}
		for event := range endpoint.Events() {
			switch event := event.(type) {
			case YMODEMFinished:
				finished = event
			case Received:
				if finished.Direction == "" {
					return fmt.Errorf("output %q shown before the transfer finished", event.Data)
				}
				shown = append(shown, event.Data...)
				if len(shown) >= len(deviceText+prompt) {
					endpoint.Quit()
					return nil
				}
			}
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}).Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
	}
	if !errors.Is(finished.Err, transfer.ErrYMODEMProtocol) {
		t.Fatalf("download finished = %#v", finished)
	}
	if string(shown) != deviceText+prompt {
		t.Fatalf("shown output = %q, want %q", shown, deviceText+prompt)
	}
}

type nakOnceConn struct {
	net.Conn
	mu        sync.Mutex
	corrupt   bool
	corrupted bool
	skipped   int
}

func (c *nakOnceConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if len(p) == 2 && p[0] == 0x06 && p[1] == 'C' && !c.corrupted {
		c.corrupt = true
		c.skipped = 0
	}
	c.mu.Unlock()
	return c.Conn.Write(p)
}

func (c *nakOnceConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		if c.corrupt && !c.corrupted {
			if c.skipped+n > 3 {
				idx := max(0, 3-c.skipped)
				p[idx] ^= 0xff
				c.corrupt = false
				c.corrupted = true
			} else {
				c.skipped += n
			}
		}
		c.mu.Unlock()
	}
	return n, err
}

func TestYMODEMUploadWithFrameRetriesCompletesWhenFrontendIgnoresRetry(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	source := filepath.Join(srcDir, "firmware.bin")
	want := bytes.Repeat([]byte("retry-frame-"), 100)
	if err := os.WriteFile(source, want, 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, devicePort := net.Pipe()
	defer devicePort.Close()
	receiveErr := make(chan error, 1)
	go func() {
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &nakOnceConn{Conn: devicePort}, nil, nil)
		receiveErr <- err
	}()

	var seenRetry atomic.Bool
	var finished YMODEMFinished
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMUpload(ctx, source); err != nil {
			return err
		}
		for event := range endpoint.Events() {
			switch event := event.(type) {
			case YMODEMFrameRetry:
				// Intentionally ignore YMODEMFrameRetry (no Acknowledge method).
				seenRetry.Store(true)
			case YMODEMFinished:
				finished = event
				endpoint.Quit()
				return nil
			}
		}
		return errors.New("events closed before YMODEMFinished")
	})

	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := New(Config{
		Port:     ymodemTestPort{Conn: sessionConn},
		Frontend: frontend,
		Logger:   logging.New(&logs),
	}).Run(ctx); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := <-receiveErr; err != nil {
		t.Fatalf("device receive error = %v", err)
	}
	if !seenRetry.Load() || finished.Err != nil || finished.RetriedFrames != 1 {
		t.Fatalf("seenRetry=%v finished=%+v", seenRetry.Load(), finished)
	}
	if !strings.Contains(logs.String(), "transfer.ymodem_frame_retry") {
		t.Fatalf("expected retry log when Logger is set, got %q", logs.String())
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "firmware.bin"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("received file mismatch: err=%v len=%d", err, len(got))
	}
}

func TestConcurrentQuitDuringActiveTransferWithIncomingTraffic(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(file, bytes.Repeat([]byte("A"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		sessionConn, deviceConn := net.Pipe()
		stopDevice := make(chan struct{})
		go func() {
			defer close(stopDevice)
			for {
				if err := iox.WriteFull(deviceConn, []byte("noise-chunk\r\n")); err != nil {
					return
				}
			}
		}()

		frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
			if err := e.StartYMODEMUpload(ctx, file); err != nil {
				return err
			}
			// Quit immediately while backend is flooding RX chunks into the router.
			e.Quit()
			return nil
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := New(Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}).Run(ctx)
		cancel()
		_ = deviceConn.Close()
		<-stopDevice
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	}
}

type ymodemTestPort struct {
	net.Conn
}

func (p ymodemTestPort) Read(data []byte) (int, error) {
	n, err := p.Conn.Read(data)
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		err = io.EOF
	}
	return n, err
}

type errorPort struct{ err error }

func (p *errorPort) Read([]byte) (int, error)       { return 0, p.err }
func (p *errorPort) Write(data []byte) (int, error) { return len(data), nil }
func (p *errorPort) Close() error                   { return nil }
