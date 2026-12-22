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

	"github.com/ZhiWei-Ou/xserial/internal/iox"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
)

type fakeRemoteState struct {
	mu         sync.Mutex
	generation uint64
	connected  bool
	cfg        ConnectionConfig
	history    map[uint64][]byte
	txBytes    uint64
	rxBytes    uint64
}

func newFakeRemoteState() *fakeRemoteState {
	return &fakeRemoteState{history: make(map[uint64][]byte)}
}

func (s *fakeRemoteState) ConnectionChanged(generation uint64, connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation = generation
	s.connected = connected
}

func (s *fakeRemoteState) Received(generation uint64, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history[generation] = append(s.history[generation], data...)
	s.rxBytes += uint64(len(data))
}

func (s *fakeRemoteState) Written(_ uint64, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txBytes += uint64(n)
}

func (s *fakeRemoteState) CursorBack(generation uint64, back uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation {
		return ""
	}
	total := uint64(len(s.history[generation]))
	var pos uint64
	if total > back {
		pos = total - back
	}
	return fmt.Sprintf("%d:%d", generation, pos)
}

func (s *fakeRemoteState) generationAndHead() (uint64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation, fmt.Sprintf("%d:%d", s.generation, len(s.history[s.generation]))
}

func (s *fakeRemoteState) readFrom(cursor string) []byte {
	var gen uint64
	var offset uint64
	if _, err := fmt.Sscanf(cursor, "%d:%d", &gen, &offset); err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := s.history[gen]
	if offset >= uint64(len(buf)) {
		return nil
	}
	return append([]byte(nil), buf[offset:]...)
}

func (s *fakeRemoteState) attach(cfg *Config) (<-chan RemoteControl, func()) {
	rcCh := make(chan RemoteControl, 1)
	cfg.Observers = append(cfg.Observers, s)
	cfg.CursorProvider = s
	cfg.OnConfigChanged = func(c ConnectionConfig) {
		s.mu.Lock()
		s.cfg = c
		s.mu.Unlock()
	}
	cfg.BindRemote = func(rc RemoteControl) func() {
		rcCh <- rc
		return func() {}
	}
	return rcCh, func() {}
}

func TestRemoteWritesShareKeyboardSerializationJournalAndMeter(t *testing.T) {
	port := newBlockingPort()
	port.shortWrite = 1
	state := newFakeRemoteState()
	meter := &TrafficMeter{}
	journal := &memoryJournal{}
	var rc RemoteControl

	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		gen, _ := state.generationAndHead()
		var workers sync.WaitGroup
		results := make(chan error, 2)
		workers.Go(func() { results <- e.Send(ctx, []byte("keyboard")) })
		workers.Go(func() { results <- rc.SendGeneration(ctx, gen, []byte("agent"), nil) })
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
		tx, rx := meter.Traffic()
		if tx != 13 || rx != 0 {
			return fmt.Errorf("meter = (%d, %d), want (13, 0)", tx, rx)
		}
		e.Quit()
		return nil
	})

	cfg := Config{
		Port:      port,
		Frontend:  frontend,
		Observers: []PortObserver{meter},
		Journal:   journal,
	}
	state.attach(&cfg)
	cfg.BindRemote = func(r RemoteControl) func() { rc = r; return nil }
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	mcpRequest := false
	for _, entry := range journal.entries {
		if entry.kind == "tx_request" && entry.note == "mcp" {
			mcpRequest = true
		}
	}
	if !mcpRequest {
		t.Fatalf("journal missing remote tx_request: %+v", journal.entries)
	}
}

func TestRemoteGenerationChangesRejectStaleRequests(t *testing.T) {
	first, second := newBlockingPort(), newBlockingPort()
	state := newFakeRemoteState()
	var rc RemoteControl
	want := ConnectionConfig{PortName: "new", BaudRate: 9600, DataBits: 7, Parity: "even", StopBits: "2"}

	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		oldGen, _ := state.generationAndHead()
		configurable := e.(ConfigurableEndpoint)
		if err := configurable.Configure(ctx, want); err != nil {
			return err
		}
		newGen, _ := state.generationAndHead()
		if newGen == oldGen || state.cfg != want {
			return fmt.Errorf("unexpected generation=%d cfg=%+v", newGen, state.cfg)
		}
		if err := rc.SendGeneration(ctx, oldGen, []byte("stale"), nil); !errors.Is(err, ErrDetached) {
			return fmt.Errorf("stale send err = %v, want ErrDetached", err)
		}
		if err := rc.SendGeneration(ctx, newGen, []byte("new data"), nil); err != nil {
			return err
		}
		e.Quit()
		return nil
	})

	cfg := Config{
		Port:           first,
		OpenConnection: func(ConnectionConfig) (SerialPort, error) { return second, nil },
		Frontend:       frontend,
	}
	state.attach(&cfg)
	cfg.BindRemote = func(r RemoteControl) func() { rc = r; return nil }
	if err := New(cfg).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first.Written() != "" || second.Written() != "new data" {
		t.Fatalf("old=%q new=%q", first.Written(), second.Written())
	}
}

func TestRemoteYMODEMValidationBusyCancelAndPostCursor(t *testing.T) {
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
	deviceErr := make(chan error, 1)
	go func() {
		<-allowC
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), dstDir, &trailingWriteConn{
			Conn:        deviceConn,
			trailingMsg: []byte(postTransferText),
		}, nil, nil)
		deviceErr <- err
	}()

	state := newFakeRemoteState()
	var rc RemoteControl
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range e.Events() {
			}
		}()
		defer func() { e.Quit(); <-drained }()

		gen, _ := state.generationAndHead()
		if got := rc.TransferStatus(gen); got != nil {
			return fmt.Errorf("TransferStatus = %+v, want nil", got)
		}
		if _, err := rc.WaitYMODEM(ctx, gen, "", 0); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("WaitYMODEM without transfer = %v, want ErrNotFound", err)
		}
		if _, err := rc.StartYMODEMUploadRemote(ctx, gen, filepath.Join(srcDir, "missing.bin"), nil); !errors.Is(err, ErrInvalidArgument) {
			return fmt.Errorf("missing file err = %v, want ErrInvalidArgument", err)
		}
		if _, err := rc.StartYMODEMUploadRemote(ctx, gen+1, srcPath, nil); !errors.Is(err, ErrDetached) {
			return fmt.Errorf("stale generation err = %v, want ErrDetached", err)
		}

		_, preExpected := state.generationAndHead()
		id, err := rc.StartYMODEMUploadRemote(ctx, gen, srcPath, func() string { return preExpected })
		if err != nil {
			return err
		}
		if err := rc.SendGeneration(ctx, gen, []byte("x"), nil); !errors.Is(err, ErrBusy) {
			return fmt.Errorf("remote send during transfer = %v, want ErrBusy", err)
		}
		if _, err := rc.StartYMODEMUploadRemote(ctx, gen, srcPath, nil); !errors.Is(err, ErrBusy) {
			return fmt.Errorf("concurrent upload = %v, want ErrBusy", err)
		}

		running, err := rc.WaitYMODEM(ctx, gen, id, 20*time.Millisecond)
		if err != nil || running.State != "running" || running.Phase != "waiting_for_receiver" || running.PreCursor != preExpected {
			return fmt.Errorf("running = %+v, %v", running, err)
		}

		close(allowC)
		doneSnap, err := rc.WaitYMODEM(ctx, gen, id, 5*time.Second)
		if err != nil {
			return err
		}
		if doneSnap.State != "succeeded" || doneSnap.CRC32 != wantCRC || doneSnap.WrittenBytes != int64(len(payload)) {
			return fmt.Errorf("done = %+v", doneSnap)
		}
		if string(doneSnap.Leftover) != postTransferText {
			return fmt.Errorf("leftover = %q, want %q", doneSnap.Leftover, postTransferText)
		}
		if got := string(state.readFrom(doneSnap.PostCursor)); got != postTransferText {
			return fmt.Errorf("readFrom(postCursor) = %q, want %q", got, postTransferText)
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}
	state.attach(&cfg)
	cfg.BindRemote = func(r RemoteControl) func() { rc = r; return nil }
	if err := New(cfg).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
	}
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
			time.Sleep(time.Millisecond)
		}
		close(chunksSent)
		deviceErr <- nil
	}()

	state := newFakeRemoteState()
	var rc RemoteControl
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		ep := e.(*endpoint)
		tr, startErr := ep.startTransfer(ctx, transferRequest{
			generation: 1,
			requireGen: true,
			direction:  "upload",
			path:       file,
			total:      4,
			preCursor:  func() string { _, head := state.generationAndHead(); return head },
			run: func(tCtx context.Context, active *activeTransferState, _ *trackedTransfer, stream *transferStream) {
				<-tCtx.Done()
				ep.finishTransfer(active, stream, YMODEMFinished{Direction: "upload", Path: file, Err: context.Canceled})
			},
		})
		if startErr != nil {
			close(allowDevice)
			return startErr
		}
		close(allowDevice)
		select {
		case <-chunksSent:
		case <-ctx.Done():
			return ctx.Err()
		}

		canceled, err := rc.CancelYMODEM(ctx, 1, tr.transferID)
		if err != nil {
			return err
		}
		if canceled.State != "canceled" {
			return fmt.Errorf("canceled state = %+v", canceled)
		}
		postData := string(state.readFrom(canceled.PostCursor))
		for i := range totalChunks {
			want := fmt.Sprintf("chunk-%02d\r\n", i)
			if !strings.Contains(postData, want) {
				return fmt.Errorf("missing %q from post_cursor read (%d bytes)", want, len(postData))
			}
		}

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
	cfg := Config{Port: ymodemTestPort{Conn: sessionConn}, Frontend: frontend}
	state.attach(&cfg)
	cfg.BindRemote = func(r RemoteControl) func() { rc = r; return nil }
	if err := New(cfg).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deviceErr; err != nil {
		t.Fatalf("device error = %v", err)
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

func TestBlockedRemoteWriteTimeoutAndShutdown(t *testing.T) {
	port := &blockedWritePort{fakePort: newBlockingPort(), started: make(chan struct{})}
	state := newFakeRemoteState()
	var rc RemoteControl
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		err := rc.SendGeneration(writeCtx, 1, []byte("command"), nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("err = %v, want DeadlineExceeded", err)
		}
		select {
		case <-port.started:
		default:
			return errors.New("driver write never started")
		}
		e.Quit()
		return nil
	})
	cfg := Config{Port: port, Frontend: frontend}
	state.attach(&cfg)
	cfg.BindRemote = func(r RemoteControl) func() { rc = r; return nil }
	if err := New(cfg).Run(context.Background()); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
}
