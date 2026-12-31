package middleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zw-ou/xserial/internal/backend"
	"github.com/zw-ou/xserial/internal/logging"
)

type Config struct {
	Connection        ConnectionConfig
	Port              SerialPort
	Reconnect         func() (SerialPort, error)
	ReconnectInterval time.Duration
	OpenConnection    func(ConnectionConfig) (SerialPort, error)
	Frontend          Frontend
	Observers         []PortObserver
	PortWrapper       func(SerialPort) SerialPort
	Journal           Journal
	ReceiveLog        io.Writer
	CursorProvider    CursorProvider
	OnConfigChanged   func(ConnectionConfig)
	BindRemote        func(RemoteControl) func()
	Logger            *logging.Logger
}

type Session struct {
	cfg Config
}

func New(cfg Config) *Session { return &Session{cfg: cfg} }

type endpoint struct {
	ctx             context.Context
	cancel          context.CancelFunc
	events          chan Event
	ready           chan struct{}
	readyOnce       sync.Once
	logger          *logging.Logger
	backend         *backend.Endpoint
	openConnection  func(ConnectionConfig) (SerialPort, error)
	portWrapper     func(SerialPort) SerialPort
	onConfigChanged func(ConnectionConfig)
	// baudRate is the configured line rate; YMODEM uploads restore it.
	baudRate atomic.Int64
	// ymodemBaudRate is the rate, other than the configured one, at which an
	// upload last found its receiver. Later uploads in this session try it first.
	ymodemBaudRate atomic.Int64

	// A sender owns the gate for one whole request. Waiting senders can cancel;
	// configuration and transfer startup use the same gate. It is never closed.
	sendGate   chan struct{}
	observer   *sessionObserver
	cursors    CursorProvider
	journal    Journal
	receiveLog io.Writer

	stopping       atomic.Bool
	transferActive atomic.Bool
	latestTransfer atomic.Pointer[trackedTransfer]
	deliveredBytes atomic.Uint64

	startCh    chan startTransferCmd
	cancelCh   chan struct{}
	finishCh   chan finishTransferCmd
	routerDone chan struct{}
	workers    sync.WaitGroup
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
	if e.stopping.Load() {
		return context.Canceled
	}
	if e.transferActive.Load() {
		if generation != 0 {
			return ErrBusy
		}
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
	if e.stopping.Load() {
		return context.Canceled
	}
	if e.transferActive.Load() {
		return ErrTransferActive
	}
	if e.openConnection == nil {
		return ErrNotConfigurable
	}
	return e.backend.Reconfigure(ctx, func() (backend.Port, error) {
		port, err := e.openConnection(cfg)
		if err != nil {
			return port, err
		}
		e.baudRate.Store(int64(cfg.BaudRate))
		if e.onConfigChanged != nil {
			e.onConfigChanged(cfg)
		}
		if e.portWrapper != nil {
			return e.portWrapper(port), nil
		}
		return port, nil
	})
}

func (e *endpoint) writeTransfer(ctx context.Context, generation uint64, data []byte) error {
	return e.writeFromGeneration(ctx, "transfer.active", data, generation, nil)
}

func (e *endpoint) writeFromGeneration(ctx context.Context, source string, data []byte, generation uint64, checkpoint func()) error {
	requestID, err := recordTXStart(e.journal, source, data)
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
		if generation != 0 {
			sendErr = fmt.Errorf("%w: %w", ErrDetached, sendErr)
		} else {
			// Frontends already handle ErrDisconnected while waiting to reconnect.
			sendErr = fmt.Errorf("%w: %w", ErrDisconnected, sendErr)
		}
	}
	if recordErr := recordTXDone(e.journal, requestID, sendErr); recordErr != nil {
		e.cancel()
		return errors.Join(sendErr, recordErr)
	}
	if errors.Is(sendErr, backend.ErrDisconnected) {
		return fmt.Errorf("%w: %w", ErrDisconnected, sendErr)
	}
	return sendErr
}

func (e *endpoint) connectionState() (uint64, bool) {
	if e.observer == nil {
		return 0, false
	}
	return e.observer.state()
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
	e.stopping.Store(true)
	e.CancelTransfer()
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
			if err == nil && s.cfg.PortWrapper != nil {
				return s.cfg.PortWrapper(port), nil
			}
			return port, err
		}
	}
	port := s.cfg.Port
	if s.cfg.PortWrapper != nil {
		port = s.cfg.PortWrapper(port)
	}
	if err := recordLifecycle(s.cfg.Journal, "connected", nil, ""); err != nil {
		cancel()
		_ = port.Close()
		return err
	}
	if s.cfg.OnConfigChanged != nil {
		s.cfg.OnConfigChanged(s.cfg.Connection)
	}

	obs := newSessionObserver(s.cfg.Observers, s.cfg.CursorProvider)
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
		ctx:             ctx,
		cancel:          cancel,
		events:          make(chan Event, 32),
		ready:           make(chan struct{}),
		logger:          s.cfg.Logger,
		backend:         backendEndpoint,
		openConnection:  s.cfg.OpenConnection,
		portWrapper:     s.cfg.PortWrapper,
		onConfigChanged: s.cfg.OnConfigChanged,
		sendGate:        make(chan struct{}, 1),
		observer:        obs,
		cursors:         s.cfg.CursorProvider,
		journal:         s.cfg.Journal,
		receiveLog:      s.cfg.ReceiveLog,
		startCh:         make(chan startTransferCmd),
		cancelCh:        make(chan struct{}, 1),
		finishCh:        make(chan finishTransferCmd),
		routerDone:      make(chan struct{}),
	}
	e.baudRate.Store(int64(s.cfg.Connection.BaudRate))
	if s.cfg.BindRemote != nil {
		if unbind := s.cfg.BindRemote(e); unbind != nil {
			defer unbind()
		}
	}

	routerDone := make(chan error, 1)
	go func() { routerDone <- e.runEventLoop(ctx) }()

	frontendDone := make(chan error, 1)
	go func() { frontendDone <- s.cfg.Frontend.Run(ctx, e) }()

	var runErr error
	routerReturned := false
	frontendReturned := false
	select {
	case err := <-routerDone:
		runErr = normalizeRunError(err)
		routerReturned = true
	case err := <-frontendDone:
		runErr = normalizeRunError(err)
		frontendReturned = true
	case <-ctx.Done():
	case <-parent.Done():
	}

	// Backend completion closes its event stream. The router drains that stream
	// while the frontend is alive; a frontend exit cancels it immediately
	// rather than waiting on a producer blocked behind an abandoned UI queue.
	cancel()
	e.stop()
	if err := <-backendDone; runErr == nil {
		runErr = normalizeRunError(err)
	}
	if !routerReturned {
		if err := <-routerDone; runErr == nil {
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
	recordErr := recordLifecycle(s.cfg.Journal, "closed", nil, "")
	if isFatalError(runErr) {
		return runErr
	}
	return errors.Join(runErr, recordErr)
}

type fatalError interface {
	error
	IsFatal() bool
}

func isFatalError(err error) bool {
	var target fatalError
	return errors.As(err, &target) && target.IsFatal()
}

func normalizeRunError(err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

var (
	_ Endpoint             = (*endpoint)(nil)
	_ ConfigurableEndpoint = (*endpoint)(nil)
	_ RemoteControl        = (*endpoint)(nil)
)
