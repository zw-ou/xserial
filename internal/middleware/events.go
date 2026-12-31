package middleware

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/zw-ou/xserial/internal/serialcfg"
)

var (
	ErrDisconnected    = errors.New("serial port is disconnected")
	ErrTransferActive  = errors.New("transfer is active")
	ErrNotConfigurable = errors.New("serial session is not configurable")
	ErrDetached        = errors.New("serial session is detached")
	ErrBusy            = errors.New("YMODEM transfer is already active")
	ErrNotFound        = errors.New("YMODEM transfer not found")
	ErrInvalidArgument = errors.New("invalid argument")
)

type ConnectionConfig = serialcfg.Config

type SerialPort = io.ReadWriteCloser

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
}

func (YMODEMFrameRetry) isSessionEvent() {}

// YMODEMBaudRate reports that an upload heard its receiver at BaudRate instead
// of the configured rate, and uses BaudRate until the transfer ends. If
// restoring Configured afterwards fails, a second event carries Err.
type YMODEMBaudRate struct {
	Path       string
	BaudRate   int
	Configured int
	Err        error
}

func (YMODEMBaudRate) isSessionEvent() {}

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

type SessionEndpoint interface {
	Events() <-chan Event
	Send(context.Context, []byte) error
	Quit()
}

type TransferEndpoint interface {
	StartYMODEMUpload(context.Context, string) error
	StartYMODEMDownload(context.Context, string) error
	CancelTransfer()
}

type ConfigurableEndpoint interface {
	Configure(context.Context, ConnectionConfig) error
}

type Endpoint interface {
	SessionEndpoint
	TransferEndpoint
}

type Frontend interface {
	Run(context.Context, Endpoint) error
}

// TransferSnapshot describes a YMODEM transfer's current or final state.
type TransferSnapshot struct {
	TransferID    string
	Direction     string
	State         string
	Phase         string
	Path          string
	WrittenBytes  int64
	TotalBytes    int64
	Percent       float64
	CRC32         string
	FailedFrames  int
	RetriedFrames int
	// BaudRate is the rate the upload heard its receiver at, or 0 when the
	// port cannot change rate or no receiver was heard.
	BaudRate   int
	DurationMS int64
	PreCursor  string
	PostCursor string
	Leftover   []byte
	Error      string
}

// RemoteControl exposes generation-scoped session operations for out-of-band adapters.
type RemoteControl interface {
	SendGeneration(ctx context.Context, generation uint64, data []byte, checkpoint func()) error
	StartYMODEMUploadRemote(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error)
	WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (TransferSnapshot, error)
	CancelYMODEM(ctx context.Context, generation uint64, transferID string) (TransferSnapshot, error)
	TransferStatus(generation uint64) *TransferSnapshot
}
