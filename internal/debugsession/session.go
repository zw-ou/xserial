package debugsession

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"sync"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/hexdata"
)

// Sender validates generation at the serial writer boundary. checkpoint is
// called there before writing, and never after Sender returns.
type Sender func(ctx context.Context, generation uint64, data []byte, checkpoint func()) error

// TransferController bridges YMODEM transfer orchestration to the active
// serial session without creating a competing device receive path.
type TransferController interface {
	StartYMODEMUpload(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error)
	WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (TransferStatus, error)
	CancelYMODEM(ctx context.Context, generation uint64, transferID string) (TransferStatus, error)
	TransferStatus(generation uint64) *TransferStatus
}

// Session observes a terminal-owned connection. It owns only bounded history;
// no IPC reader or daemon is involved in the device's receive path.
type Session struct {
	mu         sync.Mutex
	cfg        Connection
	generation uint64
	history    *history
	txBytes    uint64
	totalTX    uint64
	totalRX    uint64
	sender     Sender
	transfer   TransferController
}

func New(cfg Connection) *Session { return &Session{cfg: cfg} }

func (s *Session) SetSender(sender Sender)  { s.mu.Lock(); s.sender = sender; s.mu.Unlock() }
func (s *Session) SetConfig(cfg Connection) { s.mu.Lock(); s.cfg = cfg; s.mu.Unlock() }
func (s *Session) SetTransferController(c TransferController) {
	s.mu.Lock()
	s.transfer = c
	s.mu.Unlock()
}

// ConnectionChanged runs synchronously with connection replacement. Finishing
// old history wakes readers holding it even after a new identity exists.
func (s *Session) ConnectionChanged(generation uint64, connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history != nil {
		s.history.finish("detached", nil)
	}
	s.history = nil
	s.generation = generation
	s.txBytes = 0
	if connected {
		s.history = newHistory(rand.Text(), HistoryBytes)
		s.history.connection = s.cfg
	}
}

func (s *Session) Received(generation uint64, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history != nil && s.generation == generation {
		s.history.append(data)
		s.totalRX += uint64(len(data))
	}
}

func (s *Session) Written(generation uint64, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history != nil && s.generation == generation {
		s.txBytes += uint64(n)
		s.totalTX += uint64(n)
	}
}

// Traffic returns bytes observed across all connections in this terminal run.
// Unlike MCP history counters, these totals survive disconnects and reconnects.
func (s *Session) Traffic() (tx, rx uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totalTX, s.totalRX
}

// CursorBack returns a cursor positioned `back` bytes before the current head
// of the given generation, clamped to the oldest buffered byte, or "" if stale.
func (s *Session) CursorBack(generation uint64, back uint64) string {
	s.mu.Lock()
	h := s.history
	gen := s.generation
	s.mu.Unlock()
	if h == nil || gen != generation {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var target uint64
	if h.end > back {
		target = h.end - back
	}
	if oldest := h.oldestOffset(); target < oldest {
		target = oldest
	}
	return h.cursor(target)
}

func (s *Session) Status() Status {
	s.mu.Lock()
	h := s.history
	gen := s.generation
	txBytes := s.txBytes
	ctrl := s.transfer
	s.mu.Unlock()
	if h == nil {
		return Status{State: "detached"}
	}
	h.mu.Lock()
	cfg := h.connection
	status := Status{
		SessionID:  h.id,
		State:      h.state,
		Connection: &cfg,
		RXBytes:    h.end,
		TXBytes:    txBytes,
		Cursor:     h.cursor(h.end),
		Error:      h.err,
	}
	h.mu.Unlock()
	if status.State == "connected" && ctrl != nil {
		status.Transfer = ctrl.TransferStatus(gen)
	}
	return status
}

func (s *Session) lookup(id string) (*history, uint64, Sender, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history == nil || id == "" || s.history.id != id {
		return nil, 0, nil, fault("detached", "serial session is detached; use serial_status to obtain a current session ID")
	}
	return s.history, s.generation, s.sender, nil
}

func (s *Session) lookupTransfer(id string) (*history, uint64, TransferController, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.history == nil || id == "" || s.history.id != id {
		return nil, 0, nil, fault("detached", "serial session is detached; use serial_status to obtain a current session ID")
	}
	return s.history, s.generation, s.transfer, nil
}

func DecodeSend(in SendInput) ([]byte, time.Duration, error) {
	timeout := 5000
	if in.TimeoutMS != nil {
		timeout = *in.TimeoutMS
	}
	if timeout < 1 || timeout > 30000 {
		return nil, 0, invalid("timeout_ms must be 1 through 30000")
	}
	if len(in.Data) > 256<<10 {
		return nil, 0, invalid("send data exceeds 256 KiB encoded limit")
	}
	var data []byte
	var err error
	switch in.Encoding {
	case "", "text":
		data = []byte(in.Data)
	case "hex":
		data, err = hexdata.Parse(in.Data)
	case "base64":
		data, err = base64.StdEncoding.DecodeString(in.Data)
	default:
		return nil, 0, invalid("encoding must be text, hex or base64")
	}
	if err != nil {
		return nil, 0, invalid("decode send data: %v", err)
	}
	if len(data) == 0 || len(data) > 65536 {
		return nil, 0, invalid("send must contain 1 through 65536 bytes")
	}
	return data, time.Duration(timeout) * time.Millisecond, nil
}

func (s *Session) Send(ctx context.Context, in SendInput) (SendResult, error) {
	data, timeout, err := DecodeSend(in)
	if err != nil {
		return SendResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h, generation, sender, err := s.lookup(in.SessionID)
	if err != nil {
		return SendResult{}, err
	}
	result := SendResult{SessionID: in.SessionID, Cursor: h.head(), Delivery: "unknown"}
	if sender == nil {
		return result, fault("detached", "terminal session is starting or stopping")
	}
	// Retain a checkpoint even when cancellation prevents entering the writer.
	// The boundary checkpoint includes output received while the send was queued.
	var mu sync.Mutex
	err = sender(ctx, generation, data, func() { mu.Lock(); result.Cursor = h.head(); mu.Unlock() })
	mu.Lock()
	defer mu.Unlock()
	if err == nil {
		result.Bytes, result.Delivery = len(data), "written"
	}
	return result, err
}

func (s *Session) Read(ctx context.Context, in ReadInput) (ReadResult, error) {
	h, _, _, err := s.lookup(in.SessionID)
	if err != nil {
		return ReadResult{}, err
	}
	return h.read(ctx, in)
}

// ClearHistory discards retained RX history for the current connection without
// changing the session identity or detaching MCP clients.
func (s *Session) ClearHistory() uint64 {
	s.mu.Lock()
	h := s.history
	s.mu.Unlock()
	if h == nil {
		return 0
	}
	cleared, _, _, _ := h.clear()
	return cleared
}

func (s *Session) Clear(ctx context.Context, in ClearInput) (ClearResult, error) {
	if err := ctx.Err(); err != nil {
		return ClearResult{}, err
	}
	h, _, _, err := s.lookup(in.SessionID)
	if err != nil {
		return ClearResult{}, err
	}
	cleared, cursor, state, errStr := h.clear()
	return ClearResult{
		SessionID:    in.SessionID,
		Cursor:       cursor,
		ClearedBytes: cleared,
		State:        state,
		Error:        errStr,
	}, nil
}

func (s *Session) Search(ctx context.Context, in SearchInput) (SearchResult, error) {
	cfg, err := parseSearchConfig(in)
	if err != nil {
		return SearchResult{}, err
	}
	h, _, _, err := s.lookup(in.SessionID)
	if err != nil {
		return SearchResult{}, err
	}
	return h.search(ctx, in, cfg)
}

func parseYMODEMWait(waitMS *int) (time.Duration, error) {
	w := 30000
	if waitMS != nil {
		w = *waitMS
	}
	if w < 0 || w > 60000 {
		return 0, invalid("wait_ms must be 0 through 60000")
	}
	return time.Duration(w) * time.Millisecond, nil
}

func (s *Session) YMODEM(ctx context.Context, in YMODEMInput) (YMODEMResult, error) {
	var waitDur time.Duration
	var err error
	switch in.Action {
	case "upload":
		if strings.TrimSpace(in.Path) == "" {
			return YMODEMResult{}, invalid("path is required for upload")
		}
		if in.TransferID != "" {
			return YMODEMResult{}, invalid("transfer_id is not allowed for upload")
		}
		waitDur, err = parseYMODEMWait(in.WaitMS)
		if err != nil {
			return YMODEMResult{}, err
		}
	case "wait":
		if in.Path != "" {
			return YMODEMResult{}, invalid("path is only allowed for upload")
		}
		if in.TransferID != "" && strings.TrimSpace(in.TransferID) == "" {
			return YMODEMResult{}, invalid("transfer_id must not be blank")
		}
		waitDur, err = parseYMODEMWait(in.WaitMS)
		if err != nil {
			return YMODEMResult{}, err
		}
	case "cancel":
		if in.Path != "" {
			return YMODEMResult{}, invalid("path is only allowed for upload")
		}
		if in.WaitMS != nil {
			return YMODEMResult{}, invalid("wait_ms is not allowed for cancel")
		}
		if in.TransferID != "" && strings.TrimSpace(in.TransferID) == "" {
			return YMODEMResult{}, invalid("transfer_id must not be blank")
		}
	default:
		return YMODEMResult{}, invalid("action must be upload, wait or cancel")
	}

	if err := ctx.Err(); err != nil {
		return YMODEMResult{SessionID: in.SessionID}, err
	}

	h, gen, ctrl, err := s.lookupTransfer(in.SessionID)
	if err != nil {
		return YMODEMResult{}, err
	}
	if ctrl == nil {
		return YMODEMResult{SessionID: in.SessionID}, fault("detached", "YMODEM controller is not configured")
	}

	switch in.Action {
	case "upload":
		transferID, err := ctrl.StartYMODEMUpload(ctx, gen, in.Path, h.head)
		if err != nil {
			return YMODEMResult{SessionID: in.SessionID}, err
		}
		st, err := ctrl.WaitYMODEM(ctx, gen, transferID, waitDur)
		return YMODEMResult{SessionID: in.SessionID, TransferStatus: st}, err
	case "wait":
		st, err := ctrl.WaitYMODEM(ctx, gen, in.TransferID, waitDur)
		return YMODEMResult{SessionID: in.SessionID, TransferStatus: st}, err
	case "cancel":
		st, err := ctrl.CancelYMODEM(ctx, gen, in.TransferID)
		return YMODEMResult{SessionID: in.SessionID, TransferStatus: st}, err
	}
	return YMODEMResult{}, nil
}
