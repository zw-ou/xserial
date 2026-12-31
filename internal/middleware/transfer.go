package middleware

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"time"

	"github.com/zw-ou/xserial/internal/backend"
	"github.com/zw-ou/xserial/internal/transfer"
)

const (
	transferInputBufferSize = 32
	maxTrackedLeftoverBytes = 64 << 10
)

// Upload baud detection timing. Receivers poll with 'C' every 1 to 3 seconds;
// variables so tests can shorten them.
var (
	ymodemProbeDwell = 3 * time.Second
	ymodemProbeQuiet = 50 * time.Millisecond
)

type trackedTransfer struct {
	transferID string
	generation uint64
	direction  string
	path       string
	startedAt  time.Time
	preCursor  string
	cancel     context.CancelFunc
	done       chan struct{}

	finalizeOnce sync.Once
	mu           sync.Mutex
	state        string
	written      int64
	total        int64
	crc32        string
	failedFrames int
	retried      int
	baudRate     int
	finishedAt   time.Time
	postCursor   string
	leftover     []byte
	err          string
}

func (tr *trackedTransfer) updateProgress(written, total int64) {
	tr.mu.Lock()
	tr.written = written
	if total > 0 {
		tr.total = total
	}
	tr.mu.Unlock()
}

func (tr *trackedTransfer) snapshot() TransferSnapshot {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.snapshotLocked()
}

func (tr *trackedTransfer) snapshotLocked() TransferSnapshot {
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
	return TransferSnapshot{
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
		RetriedFrames: tr.retried,
		BaudRate:      tr.baudRate,
		DurationMS:    durationMS,
		PreCursor:     tr.preCursor,
		PostCursor:    tr.postCursor,
		Leftover:      append([]byte(nil), tr.leftover...),
		Error:         tr.err,
	}
}

func (tr *trackedTransfer) finalize(finished YMODEMFinished, postCursor string, leftover []byte) {
	tr.finalizeOnce.Do(func() {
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
		var cappedLeftover []byte
		if len(leftover) > 0 {
			start := max(0, len(leftover)-maxTrackedLeftoverBytes)
			cappedLeftover = append([]byte(nil), leftover[start:]...)
		}

		tr.mu.Lock()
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
		tr.retried = finished.RetriedFrames
		tr.finishedAt = time.Now()
		tr.postCursor = postCursor
		tr.leftover = cappedLeftover
		tr.err = errText
		tr.mu.Unlock()
		close(tr.done)
	})
}

type activeTransferState struct {
	tr        *trackedTransfer
	cancel    context.CancelFunc
	done      <-chan struct{}
	input     chan []byte
	canceling bool
	overflow  [][]byte
}

type transferRequest struct {
	generation uint64
	requireGen bool
	direction  string
	path       string
	total      int64
	preCursor  func() string
	run        func(context.Context, *activeTransferState, *trackedTransfer, *transferStream)
}

type startTransferResult struct {
	tr  *trackedTransfer
	err error
}

type startTransferCmd struct {
	req   transferRequest
	reply chan startTransferResult
}

type finishTransferCmd struct {
	active        *activeTransferState
	streamPending []byte
	finished      YMODEMFinished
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
		run: func(transferCtx context.Context, active *activeTransferState, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMUpload(transferCtx, active, tr, path, stream)
		},
	})
	return err
}

func (e *endpoint) StartYMODEMDownload(ctx context.Context, dir string) error {
	_, err := e.startTransfer(ctx, transferRequest{
		direction: "download",
		path:      dir,
		run: func(transferCtx context.Context, active *activeTransferState, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMDownload(transferCtx, active, tr, dir, stream)
		},
	})
	return err
}

func (e *endpoint) CancelTransfer() {
	if tr := e.latestTransfer.Load(); tr != nil && tr.cancel != nil {
		tr.cancel()
	}
	select {
	case e.cancelCh <- struct{}{}:
	default:
	}
}

func (e *endpoint) startTransfer(ctx context.Context, req transferRequest) (*trackedTransfer, error) {
	if err := e.acquireSend(ctx); err != nil {
		return nil, err
	}
	defer func() { <-e.sendGate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cmd := startTransferCmd{
		req:   req,
		reply: make(chan startTransferResult, 1),
	}
	select {
	case e.startCh <- cmd:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.ctx.Done():
		return nil, startCancelErr(req)
	}
	select {
	case res := <-cmd.reply:
		return res.tr, res.err
	case <-e.ctx.Done():
		return nil, startCancelErr(req)
	}
}

func startCancelErr(req transferRequest) error {
	if req.requireGen {
		return ErrDetached
	}
	return context.Canceled
}

func (e *endpoint) startTransferInLoop(req transferRequest) (*activeTransferState, *trackedTransfer, error) {
	gen, connected := e.connectionState()
	if req.requireGen {
		if e.stopping.Load() || !connected || gen != req.generation {
			return nil, nil, ErrDetached
		}
		if e.transferActive.Load() {
			return nil, nil, ErrBusy
		}
	} else {
		if e.stopping.Load() {
			return nil, nil, context.Canceled
		}
		if e.transferActive.Load() {
			return nil, nil, ErrTransferActive
		}
	}

	var pre string
	if req.preCursor != nil {
		pre = req.preCursor()
	} else if e.cursors != nil && connected {
		pre = e.cursors.CursorBack(gen, 0)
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
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	input := make(chan []byte, transferInputBufferSize)
	active := &activeTransferState{
		tr:     tr,
		cancel: cancel,
		done:   transferCtx.Done(),
		input:  input,
	}
	stream := &transferStream{
		ctx:        transferCtx,
		endpoint:   e,
		generation: gen,
		input:      input,
	}
	e.transferActive.Store(true)
	e.latestTransfer.Store(tr)
	e.workers.Add(1)
	go func() {
		defer e.workers.Done()
		req.run(transferCtx, active, tr, stream)
	}()
	return active, tr, nil
}

func (e *endpoint) runYMODEMUpload(ctx context.Context, active *activeTransferState, tr *trackedTransfer, path string, stream *transferStream) {
	var stats transfer.YMODEMStats
	restore, err := e.detectYMODEMReceiver(ctx, tr, path, stream)
	if err == nil {
		stats, err = transfer.SendYMODEMFile(ctx, path, stream, func(written, total int64) {
			tr.updateProgress(written, total)
			e.emit(YMODEMProgress{Direction: "upload", Path: path, Written: written, Total: total})
		}, func(retry transfer.YMODEMRetry) {
			e.reportYMODEMRetry("upload", path, retry)
		})
	}
	// Restore before completion, so output after the transfer and the next
	// keyboard or MCP write use the configured rate.
	restore()
	e.finishTransfer(active, stream, newYMODEMFinished("upload", path, stats, err))
}

// detectYMODEMReceiver probes line rates until the receiver's poll arrives,
// when the port can change rate in place and the configured rate is known.
// Otherwise SendYMODEMFile waits at the current rate, as before. The returned
// func restores the configured rate.
//
// The first upload tries the configured rate, then the probe rates. Once an
// upload finds the receiver at another rate, later uploads in the session try
// that rate first, then fall back to the same configured-then-probe order. A
// receiver found at the configured rate keeps the remembered rate, so a device
// that alternates between its application and bootloader rates stays fast.
func (e *endpoint) detectYMODEMReceiver(ctx context.Context, tr *trackedTransfer, path string, stream *transferStream) (func(), error) {
	configured := int(e.baudRate.Load())
	if configured <= 0 || !e.backend.CanSetBaudRate(tr.generation) {
		return func() {}, nil
	}
	switched := false
	rate, err := transfer.DetectYMODEMReceiver(ctx, stream, transfer.YMODEMBaudProbe{
		Preferred: int(e.ymodemBaudRate.Load()),
		Current:   configured,
		Rates:     transfer.YMODEMProbeRates,
		Dwell:     ymodemProbeDwell,
		Quiet:     ymodemProbeQuiet,
		SetBaudRate: func(baud int) error {
			switched = true
			return e.backend.SetBaudRate(tr.generation, baud)
		},
	})
	restore := func() {
		if !switched {
			return
		}
		err := e.backend.SetBaudRate(tr.generation, configured)
		if err == nil || errors.Is(err, backend.ErrStaleConnection) || errors.Is(err, backend.ErrDisconnected) {
			// A replacement connection is opened at the configured rate.
			return
		}
		e.logger.Errorf("cannot restore %d baud: %v", configured, err)
		e.emit(YMODEMBaudRate{Path: path, BaudRate: configured, Configured: configured, Err: err})
	}
	if err != nil {
		return restore, fmt.Errorf("wait for receiver: %w", err)
	}
	tr.mu.Lock()
	tr.baudRate = rate
	tr.mu.Unlock()
	if rate != configured {
		e.ymodemBaudRate.Store(int64(rate))
		e.logger.Warnf("YMODEM receiver at %d baud (configured %d)", rate, configured)
		e.emit(YMODEMBaudRate{Path: path, BaudRate: rate, Configured: configured})
	}
	return restore, nil
}

func (e *endpoint) runYMODEMDownload(ctx context.Context, active *activeTransferState, tr *trackedTransfer, dir string, stream *transferStream) {
	path, stats, err := transfer.ReceiveYMODEMFile(ctx, dir, stream, func(written, total int64) {
		tr.updateProgress(written, total)
		e.emit(YMODEMProgress{Direction: "download", Written: written, Total: total})
	}, func(retry transfer.YMODEMRetry) {
		e.reportYMODEMRetry("download", retry.Path, retry)
	})
	e.finishTransfer(active, stream, newYMODEMFinished("download", path, stats, err))
}

func newYMODEMFinished(direction, path string, stats transfer.YMODEMStats, err error) YMODEMFinished {
	return YMODEMFinished{
		Direction:     direction,
		Path:          path,
		Bytes:         stats.Bytes,
		CRC32:         stats.CRC32,
		FailedFrames:  stats.FailedFrames,
		RetriedFrames: stats.RetriedFrames,
		Err:           err,
	}
}

func (e *endpoint) reportYMODEMRetry(direction, path string, retry transfer.YMODEMRetry) {
	e.emit(YMODEMFrameRetry{
		Direction: direction,
		Path:      path,
		Block:     retry.Block,
		Attempt:   retry.Attempt,
		Reason:    retry.Reason,
	})
	e.logger.Warnf("YMODEM block %d: %s, attempt %d", retry.Block, retry.Reason, retry.Attempt)
}

func (e *endpoint) finishTransfer(active *activeTransferState, stream *transferStream, finished YMODEMFinished) {
	cmd := finishTransferCmd{
		active:        active,
		streamPending: stream.pending,
		finished:      finished,
	}
	select {
	case e.finishCh <- cmd:
		<-active.tr.done
	case <-e.ctx.Done():
		e.finalizeTransferFallback(active, stream.pending, finished)
	}
}

func (e *endpoint) finalizeTransferFallback(active *activeTransferState, streamPending []byte, finished YMODEMFinished) {
	active.cancel()
	// Wait for runEventLoop to exit so active.overflow and e.deliveredBytes have no concurrent writer.
	if e.routerDone != nil {
		<-e.routerDone
	}
	leftover := drainTransferBytes(streamPending, active.input, active.overflow)
	var postCursor string
	if e.observer != nil {
		postCursor = e.observer.cursorBackForLeftover(active.tr.generation, uint64(len(leftover)), e.deliveredBytes.Load())
	}
	e.transferActive.Store(false)
	active.tr.finalize(finished, postCursor, leftover)
}

func drainTransferBytes(streamPending []byte, input <-chan []byte, overflow [][]byte) []byte {
	leftover := append([]byte(nil), streamPending...)
	for drained := false; !drained; {
		select {
		case chunk := <-input:
			leftover = append(leftover, chunk...)
		default:
			drained = true
		}
	}
	for _, chunk := range overflow {
		leftover = append(leftover, chunk...)
	}
	return leftover
}

// runEventLoop owns active transfer routing, deliveredBytes, and ordered
// emission of backend and transfer-completion events onto e.events.
func (e *endpoint) runEventLoop(ctx context.Context) error {
	if e.routerDone != nil {
		defer close(e.routerDone)
	}
	backendEvents := e.backend.Events()
	var active *activeTransferState

	for isReady := false; !isReady; {
		select {
		case <-e.ready:
			isReady = true
		case cmd := <-e.startCh:
			nextActive, tr, err := e.startTransferInLoop(cmd.req)
			if err == nil {
				active = nextActive
				e.markReady()
				isReady = true
			}
			cmd.reply <- startTransferResult{tr: tr, err: err}
		case <-ctx.Done():
			return context.Canceled
		}
	}

	for {
		if backendEvents == nil && active == nil {
			return nil
		}
		var activeDone <-chan struct{}
		if active != nil && !active.canceling {
			activeDone = active.done
		}
		select {
		case <-ctx.Done():
			if active != nil {
				active.cancel()
			}
			return context.Canceled
		case <-activeDone:
			active.canceling = true
		case <-e.cancelCh:
			if active != nil {
				active.cancel()
				active.canceling = true
			}
		case cmd := <-e.startCh:
			if active != nil {
				if cmd.req.requireGen {
					cmd.reply <- startTransferResult{err: ErrBusy}
				} else {
					cmd.reply <- startTransferResult{err: ErrTransferActive}
				}
				continue
			}
			nextActive, tr, err := e.startTransferInLoop(cmd.req)
			if err == nil {
				active = nextActive
			}
			cmd.reply <- startTransferResult{tr: tr, err: err}
		case cmd := <-e.finishCh:
			if err := e.completeTransferInLoop(cmd.active, cmd.streamPending, cmd.finished); err != nil {
				return err
			}
			active = nil
		case event, ok := <-backendEvents:
			if !ok {
				backendEvents = nil
				if active != nil {
					active.cancel()
					active.canceling = true
				}
				continue
			}
			nextActive, err := e.handleBackendEvent(ctx, active, event)
			active = nextActive
			if err != nil {
				return err
			}
		}
	}
}

func (e *endpoint) handleBackendEvent(ctx context.Context, active *activeTransferState, event backend.Event) (*activeTransferState, error) {
	switch event := event.(type) {
	case backend.Received:
		if e.receiveLog != nil {
			if _, err := e.receiveLog.Write(event.Data); err != nil {
				return active, fmt.Errorf("record received data: %w", err)
			}
		}
		return e.routeReceived(ctx, active, event.Data, event.At)
	case backend.Disconnected:
		if err := recordLifecycle(e.journal, "disconnected", event.Err, ""); err != nil {
			return active, err
		}
		if active != nil {
			active.cancel()
			active.canceling = true
		}
		if !e.emit(Disconnected{Err: event.Err}) {
			return active, context.Canceled
		}
	case backend.Reconnecting:
		if err := recordLifecycle(e.journal, "reconnecting", event.Err, fmt.Sprintf("attempt %d", event.Attempt)); err != nil {
			return active, err
		}
		if !e.emit(Reconnecting{Attempt: event.Attempt, Err: event.Err}) {
			return active, context.Canceled
		}
	case backend.Reconnected:
		if err := recordLifecycle(e.journal, "reconnected", nil, ""); err != nil {
			return active, err
		}
		if !e.emit(Reconnected{}) {
			return active, context.Canceled
		}
	}
	return active, nil
}

func (e *endpoint) routeReceived(ctx context.Context, active *activeTransferState, data []byte, at time.Time) (*activeTransferState, error) {
	chunk := append([]byte(nil), data...)
	if active == nil {
		e.deliveredBytes.Add(uint64(len(chunk)))
		if !e.emit(Received{Data: chunk, At: at}) {
			return nil, context.Canceled
		}
		return nil, nil
	}
	if active.canceling {
		active.overflow = append(active.overflow, chunk)
		e.deliveredBytes.Add(uint64(len(chunk)))
		return active, nil
	}

	for {
		if active.canceling {
			active.overflow = append(active.overflow, chunk)
			e.deliveredBytes.Add(uint64(len(chunk)))
			return active, nil
		}
		select {
		case active.input <- chunk:
			e.deliveredBytes.Add(uint64(len(chunk)))
			return active, nil
		case <-active.done:
			active.canceling = true
			active.overflow = append(active.overflow, chunk)
			e.deliveredBytes.Add(uint64(len(chunk)))
			return active, nil
		case <-e.cancelCh:
			active.cancel()
			active.canceling = true
		case cmd := <-e.finishCh:
			active.overflow = append(active.overflow, chunk)
			e.deliveredBytes.Add(uint64(len(chunk)))
			if err := e.completeTransferInLoop(cmd.active, cmd.streamPending, cmd.finished); err != nil {
				return nil, err
			}
			return nil, nil
		case <-ctx.Done():
			active.cancel()
			return active, context.Canceled
		}
	}
}

func (e *endpoint) completeTransferInLoop(active *activeTransferState, streamPending []byte, finished YMODEMFinished) error {
	active.cancel()
	leftover := drainTransferBytes(streamPending, active.input, active.overflow)
	var postCursor string
	if e.observer != nil {
		postCursor = e.observer.cursorBackForLeftover(active.tr.generation, uint64(len(leftover)), e.deliveredBytes.Load())
	}
	// Mark transfer inactive before waking WaitYMODEM/CancelYMODEM callers via tr.done
	// so an immediately following Send/Start call never races with completion.
	e.transferActive.Store(false)
	active.tr.finalize(finished, postCursor, leftover)
	if !e.emit(finished) {
		return context.Canceled
	}
	if len(leftover) > 0 {
		if !e.emit(Received{Data: append([]byte(nil), leftover...), At: time.Now()}) {
			return context.Canceled
		}
	}
	return nil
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
	return s.ReadContext(s.ctx, data)
}

// ReadContext is Read that also stops when ctx ends, returning ctx.Err(). Input
// not yet received stays queued for the next read.
func (s *transferStream) ReadContext(ctx context.Context, data []byte) (int, error) {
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
		case <-ctx.Done():
			return 0, ctx.Err()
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

func (e *endpoint) SendGeneration(ctx context.Context, generation uint64, data []byte, checkpoint func()) error {
	return e.send(ctx, data, generation, checkpoint, "mcp")
}

func (e *endpoint) StartYMODEMUploadRemote(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if gen, connected := e.connectionState(); !connected || gen != generation {
		return "", ErrDetached
	}
	size, err := transfer.ValidateYMODEMSendFile(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	tr, err := e.startTransfer(ctx, transferRequest{
		generation: generation,
		requireGen: true,
		direction:  "upload",
		path:       path,
		total:      size,
		preCursor:  preCursor,
		run: func(transferCtx context.Context, active *activeTransferState, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMUpload(transferCtx, active, tr, path, stream)
		},
	})
	if err != nil {
		return "", err
	}
	return tr.transferID, nil
}

func (e *endpoint) WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (TransferSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return TransferSnapshot{}, err
	}
	tr, err := e.lookupTransfer(generation, transferID)
	if err != nil {
		return TransferSnapshot{}, err
	}
	snap := tr.snapshot()
	select {
	case <-tr.done:
		return tr.snapshot(), nil
	default:
	}
	if wait <= 0 {
		return snap, nil
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-tr.done:
		return tr.snapshot(), nil
	case <-timer.C:
		return tr.snapshot(), nil
	case <-ctx.Done():
		return tr.snapshot(), ctx.Err()
	}
}

func (e *endpoint) CancelYMODEM(ctx context.Context, generation uint64, transferID string) (TransferSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return TransferSnapshot{}, err
	}
	tr, err := e.lookupTransfer(generation, transferID)
	if err != nil {
		return TransferSnapshot{}, err
	}
	e.CancelTransfer()
	select {
	case <-tr.done:
		return tr.snapshot(), nil
	case <-ctx.Done():
		return tr.snapshot(), ctx.Err()
	}
}

func (e *endpoint) TransferStatus(generation uint64) *TransferSnapshot {
	if generation == 0 {
		return nil
	}
	tr := e.latestTransfer.Load()
	if tr == nil || tr.generation != generation {
		return nil
	}
	snap := tr.snapshot()
	return &snap
}

func (e *endpoint) lookupTransfer(generation uint64, transferID string) (*trackedTransfer, error) {
	gen, connected := e.connectionState()
	if e.stopping.Load() || !connected || gen != generation {
		return nil, ErrDetached
	}
	tr := e.latestTransfer.Load()
	if tr == nil || tr.generation != generation {
		return nil, ErrNotFound
	}
	if transferID != "" && tr.transferID != transferID {
		return nil, fmt.Errorf("%w: YMODEM transfer %q not found", ErrNotFound, transferID)
	}
	return tr, nil
}
