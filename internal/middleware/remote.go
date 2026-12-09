package middleware

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/ZhiWei-Ou/xserial/internal/debugsession"
	"github.com/ZhiWei-Ou/xserial/internal/transfer"
)

const maxTransferTailOutputBytes = 2048

func (e *endpoint) sendRemote(ctx context.Context, generation uint64, data []byte, checkpoint func()) error {
	err := e.send(ctx, data, generation, checkpoint, "mcp")
	if errors.Is(err, ErrTransferActive) {
		return &debugsession.Fault{Code: "busy", Message: "YMODEM transfer is active"}
	}
	if errors.Is(err, ErrDisconnected) {
		return &debugsession.Fault{Code: "detached", Message: err.Error()}
	}
	return err
}

func debugConnection(cfg ConnectionConfig) debugsession.Connection {
	parity := map[string]string{"none": "N", "odd": "O", "even": "E", "mark": "M", "space": "S"}[cfg.Parity]
	return debugsession.Connection{Port: cfg.PortName, Baud: cfg.BaudRate, DataBits: cfg.DataBits, Parity: parity, StopBits: cfg.StopBits}
}

type transferController struct{ e *endpoint }

func (c *transferController) StartYMODEMUpload(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error) {
	return c.e.startYMODEMUploadRemote(ctx, generation, path, preCursor)
}

func (c *transferController) WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (debugsession.TransferStatus, error) {
	return c.e.waitYMODEM(ctx, generation, transferID, wait)
}

func (c *transferController) CancelYMODEM(ctx context.Context, generation uint64, transferID string) (debugsession.TransferStatus, error) {
	return c.e.cancelYMODEM(ctx, generation, transferID)
}

func (c *transferController) TransferStatus(generation uint64) *debugsession.TransferStatus {
	return c.e.transferStatus(generation)
}

func (e *endpoint) startYMODEMUploadRemote(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if gen, connected := e.connectionState(); !connected || gen != generation {
		return "", &debugsession.Fault{Code: "detached", Message: "serial session is detached"}
	}
	size, err := transfer.ValidateYMODEMSendFile(path)
	if err != nil {
		return "", &debugsession.Fault{Code: "invalid_argument", Message: err.Error()}
	}
	tr, err := e.startTransfer(ctx, transferRequest{
		generation: generation,
		requireGen: true,
		direction:  "upload",
		path:       path,
		total:      size,
		preCursor:  preCursor,
		run: func(transferCtx context.Context, tr *trackedTransfer, stream *transferStream) {
			e.runYMODEMUpload(transferCtx, tr, path, stream)
		},
	})
	if err != nil {
		return "", err
	}
	return tr.transferID, nil
}

func (e *endpoint) waitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (debugsession.TransferStatus, error) {
	if err := ctx.Err(); err != nil {
		return debugsession.TransferStatus{}, err
	}
	e.mu.Lock()
	tr, err := e.lookupTransferLocked(generation, transferID)
	if err != nil {
		e.mu.Unlock()
		return debugsession.TransferStatus{}, err
	}
	done := tr.done
	snap := tr.snapshotLocked()
	e.mu.Unlock()

	select {
	case <-done:
		return e.transferSnapshot(tr), nil
	default:
	}
	if wait <= 0 {
		return snap, nil
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return e.transferSnapshot(tr), nil
	case <-timer.C:
		return e.transferSnapshot(tr), nil
	case <-ctx.Done():
		return e.transferSnapshot(tr), ctx.Err()
	}
}

func (e *endpoint) cancelYMODEM(ctx context.Context, generation uint64, transferID string) (debugsession.TransferStatus, error) {
	if err := ctx.Err(); err != nil {
		return debugsession.TransferStatus{}, err
	}
	e.mu.Lock()
	tr, err := e.lookupTransferLocked(generation, transferID)
	if err != nil {
		e.mu.Unlock()
		return debugsession.TransferStatus{}, err
	}
	done := tr.done
	e.mu.Unlock()

	e.CancelTransfer()
	select {
	case <-done:
		return e.transferSnapshot(tr), nil
	case <-ctx.Done():
		return e.transferSnapshot(tr), ctx.Err()
	}
}

func (e *endpoint) transferStatus(generation uint64) *debugsession.TransferStatus {
	if generation == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.transfer == nil || e.transfer.generation != generation {
		return nil
	}
	snap := e.transfer.snapshotLocked()
	return &snap
}

func (e *endpoint) lookupTransferLocked(generation uint64, transferID string) (*trackedTransfer, error) {
	gen, connected := e.connectionState()
	if e.stopping || !connected || gen != generation {
		return nil, &debugsession.Fault{Code: "detached", Message: "serial session is detached"}
	}
	tr := e.transfer
	if tr == nil || tr.generation != generation {
		return nil, &debugsession.Fault{Code: "not_found", Message: "no YMODEM transfer for current session"}
	}
	if transferID != "" && tr.transferID != transferID {
		return nil, &debugsession.Fault{Code: "not_found", Message: fmt.Sprintf("YMODEM transfer %q not found", transferID)}
	}
	return tr, nil
}

func (e *endpoint) transferSnapshot(tr *trackedTransfer) debugsession.TransferStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return tr.snapshotLocked()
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
