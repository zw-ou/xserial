// Package sessionmcp adapts middleware remote-control APIs to debugsession.
package sessionmcp

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/zw-ou/xserial/internal/debugsession"
	"github.com/zw-ou/xserial/internal/middleware"
	"github.com/zw-ou/xserial/internal/serialcfg"
)

const maxTransferTailOutputBytes = 2048

// Connection converts a middleware serial config into debugsession metadata.
func Connection(cfg middleware.ConnectionConfig) debugsession.Connection {
	return debugsession.Connection{
		Port:     cfg.PortName,
		Baud:     cfg.BaudRate,
		DataBits: cfg.DataBits,
		Parity:   serialcfg.ParityCode(cfg.Parity),
		StopBits: cfg.StopBits,
	}
}

// Wire configures middleware.Config to observe, track cursors, and accept remote
// control requests from debug when debug is non-nil.
func Wire(cfg *middleware.Config, debug *debugsession.Session) {
	if cfg == nil || debug == nil {
		return
	}
	cfg.Observers = append(cfg.Observers, debug)
	if cfg.CursorProvider == nil {
		cfg.CursorProvider = debug
	}
	prevConfigChanged := cfg.OnConfigChanged
	cfg.OnConfigChanged = func(c middleware.ConnectionConfig) {
		debug.SetConfig(Connection(c))
		if prevConfigChanged != nil {
			prevConfigChanged(c)
		}
	}
	prevBind := cfg.BindRemote
	cfg.BindRemote = func(rc middleware.RemoteControl) func() {
		var prevUnbind func()
		if prevBind != nil {
			prevUnbind = prevBind(rc)
		}
		unbind := Attach(debug)(rc)
		return func() {
			unbind()
			if prevUnbind != nil {
				prevUnbind()
			}
		}
	}
}

// Attach returns a middleware.Config.BindRemote hook that connects debug to rc
// and clears its sender and transfer controller when the session stops.
func Attach(debug *debugsession.Session) func(middleware.RemoteControl) func() {
	return func(rc middleware.RemoteControl) func() {
		if debug == nil || rc == nil {
			return func() {}
		}
		debug.SetSender(NewSender(rc))
		debug.SetTransferController(NewTransferController(rc))
		return func() {
			debug.SetSender(nil)
			debug.SetTransferController(nil)
		}
	}
}

// NewSender adapts rc.SendGeneration into a debugsession.Sender.
func NewSender(rc middleware.RemoteControl) debugsession.Sender {
	return func(ctx context.Context, generation uint64, data []byte, checkpoint func()) error {
		return translateError(rc.SendGeneration(ctx, generation, data, checkpoint))
	}
}

// NewTransferController adapts rc into a debugsession.TransferController.
func NewTransferController(rc middleware.RemoteControl) debugsession.TransferController {
	return &transferController{rc: rc}
}

type transferController struct {
	rc middleware.RemoteControl
}

func (c *transferController) StartYMODEMUpload(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error) {
	id, err := c.rc.StartYMODEMUploadRemote(ctx, generation, path, preCursor)
	return id, translateError(err)
}

func (c *transferController) WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (debugsession.TransferStatus, error) {
	snap, err := c.rc.WaitYMODEM(ctx, generation, transferID, wait)
	return toTransferStatus(snap), translateError(err)
}

func (c *transferController) CancelYMODEM(ctx context.Context, generation uint64, transferID string) (debugsession.TransferStatus, error) {
	snap, err := c.rc.CancelYMODEM(ctx, generation, transferID)
	return toTransferStatus(snap), translateError(err)
}

func (c *transferController) TransferStatus(generation uint64) *debugsession.TransferStatus {
	snap := c.rc.TransferStatus(generation)
	if snap == nil {
		return nil
	}
	status := toTransferStatus(*snap)
	return &status
}

func translateError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, middleware.ErrDetached), errors.Is(err, middleware.ErrDisconnected):
		return &debugsession.Fault{Code: "detached", Message: err.Error()}
	case errors.Is(err, middleware.ErrBusy), errors.Is(err, middleware.ErrTransferActive):
		return &debugsession.Fault{Code: "busy", Message: "YMODEM transfer is active"}
	case errors.Is(err, middleware.ErrNotFound):
		return &debugsession.Fault{Code: "not_found", Message: err.Error()}
	case errors.Is(err, middleware.ErrInvalidArgument):
		return &debugsession.Fault{Code: "invalid_argument", Message: err.Error()}
	default:
		return err
	}
}

func toTransferStatus(snap middleware.TransferSnapshot) debugsession.TransferStatus {
	tail := ""
	if len(snap.Leftover) > 0 {
		tail = capTailOutput(debugsession.Display(snap.Leftover), maxTransferTailOutputBytes)
	}
	return debugsession.TransferStatus{
		TransferID:    snap.TransferID,
		Direction:     snap.Direction,
		State:         snap.State,
		Phase:         snap.Phase,
		Path:          snap.Path,
		WrittenBytes:  snap.WrittenBytes,
		TotalBytes:    snap.TotalBytes,
		Percent:       snap.Percent,
		CRC32:         snap.CRC32,
		FailedFrames:  snap.FailedFrames,
		RetriedFrames: snap.RetriedFrames,
		BaudRate:      snap.BaudRate,
		DurationMS:    snap.DurationMS,
		PreCursor:     snap.PreCursor,
		PostCursor:    snap.PostCursor,
		TailOutput:    tail,
		Error:         snap.Error,
	}
}

func capTailOutput(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
