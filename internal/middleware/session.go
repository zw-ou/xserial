package middleware

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/backend"
	"github.com/ZhiWei-Ou/xserial/internal/capture"
	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/linetime"
	"github.com/ZhiWei-Ou/xserial/internal/logging"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
)

var (
	ErrDisconnected    = errors.New("serial port is disconnected")
	ErrTransferActive  = errors.New("transfer is active")
	ErrNotConfigurable = errors.New("serial session is not configurable")
)

type ConnectionConfig struct {
	PortName string
	BaudRate int
	DataBits int
	Parity   string
	StopBits string
}

type SerialPort interface {
	io.ReadWriteCloser
}

type Event interface {
	isSessionEvent()
}

type Received struct {
	Data []byte
	At   time.Time
}

func (Received) isSessionEvent() {}

type Disconnected struct {
	Err error
}

func (Disconnected) isSessionEvent() {}

type Reconnected struct{}

func (Reconnected) isSessionEvent() {}

type Reconnecting struct {
	Attempt int
	Err     error
}

func (Reconnecting) isSessionEvent() {}

type YMODEMProgress struct {
	Direction      string
	Path           string
	Written, Total int64
}

func (YMODEMProgress) isSessionEvent() {}

type YMODEMFrameRetry struct {
	Direction string
	Path      string
	Block     byte
	Attempt   int
	Reason    string

	acknowledged chan struct{}
}

func (YMODEMFrameRetry) isSessionEvent() {}

func (e YMODEMFrameRetry) Acknowledge() {
	select {
	case e.acknowledged <- struct{}{}:
	default:
	}
}

type YMODEMFinished struct {
	Direction     string
	Path          string
	Bytes         int64
	CRC32         uint32
	FailedFrames  int
	RetriedFrames int
	Err           error
}

func (YMODEMFinished) isSessionEvent() {}

type Endpoint interface {
	Events() <-chan Event
	Send(context.Context, []byte) error
	StartYMODEMUpload(context.Context, string) error
	StartYMODEMDownload(context.Context, string) error
	CancelTransfer()
	Quit()
}

type Frontend interface {
	Run(context.Context, Endpoint) error
}

type Config struct {
	Connection        ConnectionConfig
	Debug             *debugsession.Session
	Port              SerialPort
	Reconnect         func() (SerialPort, error)
	ReconnectInterval time.Duration
	OpenConnection    func(ConnectionConfig) (SerialPort, error)
	Frontend          Frontend
	ReceiveLog        io.Writer
	ReceiveTimeFormat string
	Logger            *logging.Logger
	Recorder          *capture.Writer
}

type Session struct {
	cfg Config
}

func New(cfg Config) *Session { return &Session{cfg: cfg} }

type endpoint struct {
	ctx            context.Context
	cancel         context.CancelFunc
	events         chan Event
	ready          chan struct{}
	readyOnce      sync.Once
	logger         *logging.Logger
	backend        *backend.Endpoint
	openConnection func(ConnectionConfig) (SerialPort, error)

	// A sender owns the gate for one whole request. Waiting senders can cancel;
	// configuration and transfer startup use the same gate. It is never closed.
	sendGate         chan struct{}
	debug            *debugsession.Session
	observer         *sessionObserver
	mu               sync.Mutex
	stopping         bool
	transferActive   bool
	transfer         *trackedTransfer
	transferCancel   context.CancelFunc
	transferInput    chan []byte
	transferDone     <-chan struct{}
	transferOverflow [][]byte
	// deliverMu orders received data around the end of a transfer, so bytes
	// the transfer did not consume reach the frontend before newer ones.
	deliverMu sync.Mutex
	workers   sync.WaitGroup
	recorder  *capture.Writer
}

type sessionObserver struct {
	debug *debugsession.Session

	mu             sync.RWMutex
	generation     uint64
	connected      bool
	rxBytes        uint64
	deliveredBytes uint64
}

func (o *sessionObserver) ConnectionChanged(generation uint64, connected bool) {
	o.mu.Lock()
	o.generation = generation
	o.connected = connected
	if o.debug != nil {
		o.debug.ConnectionChanged(generation, connected)
	}
	o.mu.Unlock()
}

func (o *sessionObserver) Received(generation uint64, data []byte) {
	o.mu.Lock()
	o.rxBytes += uint64(len(data))
	if o.debug != nil {
		o.debug.Received(generation, data)
	}
	o.mu.Unlock()
}

func (o *sessionObserver) Written(generation uint64, n int) {
	if o.debug != nil {
		o.debug.Written(generation, n)
	}
}

func (o *sessionObserver) state() (uint64, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.generation, o.connected
}

func (o *sessionObserver) recordDelivered(n int) {
	if n <= 0 {
		return
	}
	o.mu.Lock()
	o.deliveredBytes += uint64(n)
	o.mu.Unlock()
}

func (o *sessionObserver) cursorBackForLeftover(generation uint64, leftover uint64) string {
	if o.debug == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var inFlight uint64
	if o.rxBytes > o.deliveredBytes {
		inFlight = o.rxBytes - o.deliveredBytes
	}
	return o.debug.CursorBack(generation, leftover+inFlight)
}

type trackedTransfer struct {
	transferID    string
	generation    uint64
	direction     string
	path          string
	state         string
	written       int64
	total         int64
	crc32         string
	failedFrames  int
	retriedFrames int
	startedAt     time.Time
	finishedAt    time.Time
	preCursor     string
	postCursor    string
	tailOutput    string
	err           string
	done          chan struct{}
}

func (tr *trackedTransfer) snapshotLocked() debugsession.TransferStatus {
	phase := ""
	if tr.state == "running" {
		if tr.written == 0 {
			phase = "waiting_for_receiver"
		} else {
			phase = "transferring"
		}
	}
	var percent float64
	if tr.total > 0 {
		percent = math.Round(float64(tr.written)*1000/float64(tr.total)) / 10
		if percent < 0 {
			percent = 0
		} else if percent > 100 {
			percent = 100
		}
	} else if tr.state == "succeeded" {
		percent = 100
	}
	end := tr.finishedAt
	if end.IsZero() {
		end = time.Now()
	}
	durationMS := end.Sub(tr.startedAt).Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}
	return debugsession.TransferStatus{
		TransferID:    tr.transferID,
		Direction:     tr.direction,
		State:         tr.state,
		Phase:         phase,
		Path:          tr.path,
		WrittenBytes:  tr.written,
		TotalBytes:    tr.total,
		Percent:       percent,
		CRC32:         tr.crc32,
		FailedFrames:  tr.failedFrames,
		RetriedFrames: tr.retriedFrames,
		DurationMS:    durationMS,
		PreCursor:     tr.preCursor,
		PostCursor:    tr.postCursor,
		TailOutput:    tr.tailOutput,
		Error:         tr.err,
	}
}

func (e *endpoint) Events() <-chan Event {
	e.markReady()
	return e.events
}

func (e *endpoint) markReady() { e.readyOnce.Do(func() { close(e.ready) }) }

func (e *endpoint) Send(ctx context.Context, data []byte) error {
	return e.send(ctx, data, 0, nil, "frontend")
}

func (e *endpoint) acquireSend(ctx context.Context) error {
	select {
	case e.sendGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-e.ctx.Done():
		return context.Canceled
	}
}

func (e *endpoint) send(ctx context.Context, data []byte, generation uint64, checkpoint func(), source string) error {
	e.markReady()
	if err := e.acquireSend(ctx); err != nil {
		return err
	}
	defer func() { <-e.sendGate }()
	e.mu.Lock()
	stopping, busy := e.stopping, e.transferActive
	e.mu.Unlock()
	if stopping {
		return context.Canceled
	}
	if busy {
		return ErrTransferActive
	}
	return e.writeFromGeneration(ctx, source, data, generation, checkpoint)
}

func (e *endpoint) Configure(ctx context.Context, cfg ConnectionConfig) error {
	e.markReady()
	if err := e.acquireSend(ctx); err != nil {
		return err
	}
	defer func() { <-e.sendGate }()
	e.mu.Lock()
	stopping, busy := e.stopping, e.transferActive
	e.mu.Unlock()
	if stopping {
		return context.Canceled
	}
	if busy {
		return ErrTransferActive
	}
	if e.openConnection == nil {
		return ErrNotConfigurable
	}
	return e.backend.Reconfigure(ctx, func() (backend.Port, error) {
		port, err := e.openConnection(cfg)
		if err == nil && e.debug != nil {
			e.debug.SetConfig(debugConnection(cfg))
		}
		if err == nil && e.recorder != nil {
			return &capture.Port{ReadWriteCloser: port, Recorder: e.recorder}, nil
		}
		return port, err
	})
}

func (e *endpoint) writeTransfer(ctx context.Context, generation uint64, data []byte) error {
	return e.writeFromGeneration(ctx, "transfer.active", data, generation, nil)
}

func (e *endpoint) writeFromGeneration(ctx context.Context, source string, data []byte, generation uint64, checkpoint func()) error {
	request, err := e.recorder.Append(capture.Record{Kind: "tx_request", Data: data, Note: source})
	if err != nil {
		e.cancel()
		return err
	}
	var sendErr error
	if generation == 0 {
		sendErr = e.backend.Send(ctx, data)
	} else {
		sendErr = e.backend.SendGeneration(ctx, generation, data, checkpoint)
	}
	if errors.Is(sendErr, backend.ErrStaleConnection) {
		if source == "mcp" {
			sendErr = &debugsession.Fault{Code: "detached", Message: sendErr.Error()}
		} else {
			// Frontends already handle ErrDisconnected while waiting to reconnect.
			sendErr = fmt.Errorf("%w: %w", ErrDisconnected, sendErr)
		}
	}
	result := capture.Record{Kind: "tx_complete", Request: request}
	if sendErr != nil {
		result.Kind = "tx_failed"
		result.Error = sendErr.Error()
	}
	_, recordErr := e.recorder.Append(result)
	if recordErr != nil {
		e.cancel()
		return errors.Join(sendErr, recordErr)
	}
	if err := sendErr; errors.Is(err, backend.ErrDisconnected) {
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	} else {
		return err
	}
}

func (e *endpoint) connectionState() (uint64, bool) {
	if e.observer == nil {
		return 0, false
	}
	return e.observer.state()
}

func (e *endpoint) StartYMODEMUpload(ctx context.Context, path string) error {
	var total int64
	if info, err := os.Stat(path); err == nil {
		total = info.Size()
	}
	_, err := e.startTransfer(ctx, transferRequest{
		direction: "upload",
		path:      path,
		total:     total,
		run: func(transferCtx context.Context, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMUpload(transferCtx, tr, path, stream)
		},
	})
	return err
}

func (e *endpoint) StartYMODEMDownload(ctx context.Context, dir string) error {
	_, err := e.startTransfer(ctx, transferRequest{
		direction: "download",
		path:      dir,
		run: func(transferCtx context.Context, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMDownload(transferCtx, tr, dir, stream)
		},
	})
	return err
}

type transferRequest struct {
	generation uint64
	requireGen bool
	direction  string
	path       string
	total      int64
	preCursor  func() string
	run        func(context.Context, *trackedTransfer, *transferStream)
}

func (e *endpoint) startTransfer(ctx context.Context, req transferRequest) (*trackedTransfer, error) {
	if err := e.acquireSend(ctx); err != nil {
		return nil, err
	}
	defer func() { <-e.sendGate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	e.mu.Lock()
	gen, connected := e.connectionState()
	if err := e.checkStartPreconditionsLocked(req, gen, connected); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	e.mu.Unlock()

	var pre string
	if req.preCursor != nil {
		pre = req.preCursor()
	} else if e.debug != nil && connected {
		pre = e.debug.CursorBack(gen, 0)
	}

	e.mu.Lock()
	gen, connected = e.connectionState()
	if err := e.checkStartPreconditionsLocked(req, gen, connected); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	transferCtx, cancel := context.WithCancel(e.ctx)
	tr := &trackedTransfer{
		transferID: rand.Text(),
		generation: gen,
		direction:  req.direction,
		path:       req.path,
		state:      "running",
		total:      req.total,
		startedAt:  time.Now(),
		preCursor:  pre,
		done:       make(chan struct{}),
	}
	e.transferActive = true
	e.transfer = tr
	e.transferCancel = cancel
	// The dispatcher feeds the transfer worker with bounded backpressure. The
	// channel stays open; transfer cancellation releases a blocked dispatcher.
	e.transferInput = make(chan []byte, 32)
	e.transferDone = transferCtx.Done()
	stream := &transferStream{ctx: transferCtx, endpoint: e, generation: gen, input: e.transferInput}
	e.workers.Add(1)
	e.mu.Unlock()
	e.markReady()

	go func() {
		defer e.workers.Done()
		req.run(transferCtx, tr, stream)
	}()
	return tr, nil
}

func (e *endpoint) checkStartPreconditionsLocked(req transferRequest, gen uint64, connected bool) error {
	if req.requireGen {
		if e.stopping || !connected || gen != req.generation {
			return &debugsession.Fault{Code: "detached", Message: "serial session is detached"}
		}
		if e.transferActive {
			return &debugsession.Fault{Code: "busy", Message: "YMODEM transfer is already active"}
		}
		return nil
	}
	if e.stopping {
		return context.Canceled
	}
	if e.transferActive {
		return ErrTransferActive
	}
	return nil
}

func (e *endpoint) updateTransferProgress(tr *trackedTransfer, written, total int64) {
	e.mu.Lock()
	tr.written = written
	if total > 0 {
		tr.total = total
	}
	e.mu.Unlock()
}

func (e *endpoint) runYMODEMUpload(ctx context.Context, tr *trackedTransfer, path string, stream *transferStream) {
	stats, err := transfer.SendYMODEMFile(ctx, path, stream, func(written, total int64) {
		e.updateTransferProgress(tr, written, total)
		e.emit(YMODEMProgress{Direction: "upload", Path: path, Written: written, Total: total})
	}, func(retry transfer.YMODEMRetry) {
		e.reportYMODEMRetry(ctx, "upload", path, retry)
	})
	e.finishTransfer(tr, stream, newYMODEMFinished("upload", path, stats, err))
}

func (e *endpoint) runYMODEMDownload(ctx context.Context, tr *trackedTransfer, dir string, stream *transferStream) {
	path, stats, err := transfer.ReceiveYMODEMFile(ctx, dir, stream, func(written, total int64) {
		e.updateTransferProgress(tr, written, total)
		e.emit(YMODEMProgress{Direction: "download", Written: written, Total: total})
	}, func(retry transfer.YMODEMRetry) {
		e.reportYMODEMRetry(ctx, "download", retry.Path, retry)
	})
	e.finishTransfer(tr, stream, newYMODEMFinished("download", path, stats, err))
}

func newYMODEMFinished(direction, path string, stats transfer.YMODEMStats, err error) YMODEMFinished {
	return YMODEMFinished{
		Direction: direction, Path: path, Bytes: stats.Bytes, CRC32: stats.CRC32,
		FailedFrames: stats.FailedFrames, RetriedFrames: stats.RetriedFrames,
		Err: err,
	}
}

func (e *endpoint) reportYMODEMRetry(ctx context.Context, direction, path string, retry transfer.YMODEMRetry) {
	event := YMODEMFrameRetry{
		Direction: direction, Path: path, Block: retry.Block,
		Attempt: retry.Attempt, Reason: retry.Reason,
		acknowledged: make(chan struct{}, 1),
	}
	if e.emit(event) {
		e.waitForAcknowledgement(ctx, event.acknowledged)
	}
	e.logger.Warn(
		"transfer.ymodem_frame_retry",
		"direction", direction,
		"path", path,
		"block", retry.Block,
		"attempt", retry.Attempt,
		"reason", retry.Reason,
	)
}

func (e *endpoint) waitForAcknowledgement(ctx context.Context, acknowledged <-chan struct{}) {
	select {
	case <-acknowledged:
	case <-ctx.Done():
	case <-e.ctx.Done():
	}
}

// finishTransfer ends the active transfer, updates tracked status, emits
// @finished, and then hands unread bytes to the frontend as normal output.
func (e *endpoint) finishTransfer(tr *trackedTransfer, stream *transferStream, finished YMODEMFinished) {
	e.mu.Lock()
	e.transferCancel()
	e.mu.Unlock()
	// The cancel above releases a dispatcher blocked on the transfer input.
	e.deliverMu.Lock()
	defer e.deliverMu.Unlock()
	e.mu.Lock()
	e.transferActive = false
	e.transferCancel = nil
	e.transferInput = nil
	e.transferDone = nil
	overflow := e.transferOverflow
	e.transferOverflow = nil
	e.mu.Unlock()

	leftover := stream.pending
	for drained := false; !drained; {
		select {
		case chunk := <-stream.input:
			leftover = append(leftover, chunk...)
		default:
			drained = true
		}
	}
	for _, chunk := range overflow {
		leftover = append(leftover, chunk...)
	}

	var postCursor string
	if e.observer != nil {
		postCursor = e.observer.cursorBackForLeftover(tr.generation, uint64(len(leftover)))
	} else if e.debug != nil {
		postCursor = e.debug.CursorBack(tr.generation, uint64(len(leftover)))
	}
	tailOutput := capTailOutput(debugsession.Display(leftover), maxTransferTailOutputBytes)

	state := "succeeded"
	errText := ""
	if finished.Err != nil {
		errText = finished.Err.Error()
		if errors.Is(finished.Err, context.Canceled) {
			state = "canceled"
		} else {
			state = "failed"
		}
	}
	crcText := ""
	if finished.Err == nil || finished.Bytes > 0 {
		crcText = fmt.Sprintf("%08x", finished.CRC32)
	}

	e.mu.Lock()
	tr.state = state
	if finished.Path != "" {
		tr.path = finished.Path
	}
	tr.written = finished.Bytes
	if tr.direction == "download" && finished.Err == nil && tr.total == 0 {
		tr.total = finished.Bytes
	}
	tr.crc32 = crcText
	tr.failedFrames = finished.FailedFrames
	tr.retriedFrames = finished.RetriedFrames
	tr.finishedAt = time.Now()
	tr.postCursor = postCursor
	tr.tailOutput = tailOutput
	tr.err = errText
	close(tr.done)
	e.mu.Unlock()

	e.emit(finished)
	if len(leftover) > 0 {
		e.emit(Received{Data: append([]byte(nil), leftover...), At: time.Now()})
	}
}

type transferStream struct {
	ctx        context.Context
	endpoint   *endpoint
	generation uint64
	input      <-chan []byte
	pending    []byte
	last       byte
	canUnread  bool
}

func (s *transferStream) Read(data []byte) (int, error) {
	if s.ctx.Err() != nil || s.endpoint.ctx.Err() != nil {
		return 0, context.Canceled
	}
	for len(s.pending) == 0 {
		select {
		case chunk := <-s.input:
			s.pending = chunk
		case <-s.ctx.Done():
			return 0, context.Canceled
		case <-s.endpoint.ctx.Done():
			return 0, context.Canceled
		}
	}
	n := copy(data, s.pending)
	s.pending = s.pending[n:]
	if n > 0 {
		s.last, s.canUnread = data[n-1], true
	}
	return n, nil
}

// UnreadByte puts the last byte read back in front of the pending input.
func (s *transferStream) UnreadByte() error {
	if !s.canUnread {
		return errors.New("transfer stream: no byte to unread")
	}
	s.pending = append([]byte{s.last}, s.pending...)
	s.canUnread = false
	return nil
}

func (s *transferStream) Write(data []byte) (int, error) {
	if err := s.endpoint.writeTransfer(s.ctx, s.generation, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (e *endpoint) CancelTransfer() {
	e.mu.Lock()
	cancel := e.transferCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *endpoint) Quit() {
	e.markReady()
	e.cancel()
}

func (e *endpoint) emit(event Event) bool {
	select {
	case e.events <- event:
		return true
	case <-e.ctx.Done():
		return false
	}
}

func (e *endpoint) stop() {
	e.mu.Lock()
	e.stopping = true
	cancel := e.transferCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Session) Run(parent context.Context) error {
	if s.cfg.Port == nil {
		return errors.New("serial port is nil")
	}
	if s.cfg.Frontend == nil {
		return errors.New("frontend is nil")
	}

	ctx, cancel := context.WithCancel(parent)
	var reconnect func() (backend.Port, error)
	if s.cfg.Reconnect != nil {
		reconnect = func() (backend.Port, error) {
			port, err := s.cfg.Reconnect()
			if err == nil && s.cfg.Recorder != nil {
				return &capture.Port{ReadWriteCloser: port, Recorder: s.cfg.Recorder}, nil
			}
			return port, err
		}
	}
	port := s.cfg.Port
	if s.cfg.Recorder != nil {
		port = &capture.Port{ReadWriteCloser: port, Recorder: s.cfg.Recorder}
	}
	if _, err := s.cfg.Recorder.Append(capture.Record{Kind: "connected"}); err != nil {
		cancel()
		_ = port.Close()
		return err
	}
	if s.cfg.Debug != nil {
		s.cfg.Debug.SetConfig(debugConnection(s.cfg.Connection))
	}
	obs := &sessionObserver{debug: s.cfg.Debug}
	backendSession := backend.New(backend.Config{
		Observer:          obs,
		Port:              port,
		Reconnect:         reconnect,
		ReconnectInterval: s.cfg.ReconnectInterval,
	})
	ready := make(chan *backend.Endpoint, 1)
	backendDone := make(chan error, 1)
	go func() { backendDone <- backendSession.Run(ctx, ready) }()
	var backendEndpoint *backend.Endpoint
	select {
	case backendEndpoint = <-ready:
	case err := <-backendDone:
		cancel()
		return normalizeRunError(err)
	case <-parent.Done():
		cancel()
		err := <-backendDone
		return normalizeRunError(err)
	}
	e := &endpoint{
		sendGate: make(chan struct{}, 1), debug: s.cfg.Debug, observer: obs, ctx: ctx, cancel: cancel, events: make(chan Event, 32), logger: s.cfg.Logger,
		ready: make(chan struct{}), backend: backendEndpoint,
		openConnection: s.cfg.OpenConnection,
		recorder:       s.cfg.Recorder,
	}
	if s.cfg.Debug != nil {
		s.cfg.Debug.SetSender(e.sendRemote)
		defer s.cfg.Debug.SetSender(nil)
		s.cfg.Debug.SetTransferController(&transferController{e: e})
		defer s.cfg.Debug.SetTransferController(nil)
	}
	dispatcherDone := make(chan error, 1)
	go func() { dispatcherDone <- s.runBackendEvents(ctx, e) }()

	frontendDone := make(chan error, 1)
	go func() { frontendDone <- s.cfg.Frontend.Run(ctx, e) }()

	var runErr error
	dispatcherReturned := false
	frontendReturned := false
	select {
	case err := <-dispatcherDone:
		runErr = normalizeRunError(err)
		dispatcherReturned = true
	case err := <-frontendDone:
		runErr = normalizeRunError(err)
		frontendReturned = true
	case <-ctx.Done():
	case <-parent.Done():
	}

	// Backend completion closes its event stream. The dispatcher drains that
	// stream while the frontend is alive; a frontend exit cancels it immediately
	// rather than waiting on a producer blocked behind an abandoned UI queue.
	cancel()
	e.stop()
	if err := <-backendDone; runErr == nil {
		runErr = normalizeRunError(err)
	}
	if !dispatcherReturned {
		if err := <-dispatcherDone; runErr == nil {
			runErr = normalizeRunError(err)
		}
	}
	e.workers.Wait()
	// Cancellation unblocks the backend call. Wait for its caller to record the
	// outcome before appending the final journal event.
	e.sendGate <- struct{}{}
	<-e.sendGate
	close(e.events)

	if !frontendReturned {
		err := <-frontendDone
		if runErr == nil {
			runErr = normalizeRunError(err)
		}
	}
	_, recordErr := s.cfg.Recorder.Append(capture.Record{Kind: "closed"})
	if errors.Is(runErr, capture.ErrRecording) {
		return runErr
	}
	return errors.Join(runErr, recordErr)
}

func (s *Session) runBackendEvents(ctx context.Context, e *endpoint) error {
	select {
	case <-e.ready:
	case <-ctx.Done():
		return context.Canceled
	}
	var recorder io.Writer
	if s.cfg.ReceiveLog != nil {
		recorder = s.cfg.ReceiveLog
		if s.cfg.ReceiveTimeFormat != "" {
			recorder = linetime.NewWriter(recorder, s.cfg.ReceiveTimeFormat)
		}
	}
	for event := range e.backend.Events() {
		switch event := event.(type) {
		case backend.Received:
			if recorder != nil {
				if _, err := recorder.Write(event.Data); err != nil {
					return fmt.Errorf("record received data: %w", err)
				}
			}
			if !e.deliverReceived(ctx, event.Data, event.At) {
				return context.Canceled
			}
		case backend.Disconnected:
			if _, err := e.recorder.Append(capture.Record{Kind: "disconnected", Error: event.Err.Error()}); err != nil {
				return err
			}
			e.CancelTransfer()
			e.emit(Disconnected{Err: event.Err})
		case backend.Reconnecting:
			if _, err := e.recorder.Append(capture.Record{Kind: "reconnecting", Error: event.Err.Error(), Note: fmt.Sprintf("attempt %d", event.Attempt)}); err != nil {
				return err
			}
			e.emit(Reconnecting{Attempt: event.Attempt, Err: event.Err})
		case backend.Reconnected:
			if _, err := e.recorder.Append(capture.Record{Kind: "reconnected"}); err != nil {
				return err
			}
			e.emit(Reconnected{})
		}
	}
	return nil
}

func (e *endpoint) deliverReceived(ctx context.Context, data []byte, at time.Time) bool {
	e.deliverMu.Lock()
	defer e.deliverMu.Unlock()
	e.mu.Lock()
	input, done := e.transferInput, e.transferDone
	e.mu.Unlock()
	if input != nil {
		select {
		case input <- append([]byte(nil), data...):
			if e.observer != nil {
				e.observer.recordDelivered(len(data))
			}
			return true
		case <-done:
			// The transfer ended or canceled before taking this chunk; retain
			// it in leftover order instead of emitting ahead of YMODEMFinished.
			e.mu.Lock()
			if e.transferInput == input {
				e.transferOverflow = append(e.transferOverflow, append([]byte(nil), data...))
				e.mu.Unlock()
				if e.observer != nil {
					e.observer.recordDelivered(len(data))
				}
				return true
			}
			e.mu.Unlock()
		case <-ctx.Done():
			return false
		}
	}
	if e.observer != nil {
		e.observer.recordDelivered(len(data))
	}
	return e.emit(Received{Data: append([]byte(nil), data...), At: at})
}

func normalizeRunError(err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
