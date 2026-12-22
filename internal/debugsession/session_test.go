package debugsession

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTerminalHistoryAndIndependentObservers(t *testing.T) {
	s := New(Connection{Port: "test", Baud: 115200})
	s.ConnectionChanged(1, true)
	status := s.Status()
	s.SetSender(func(ctx context.Context, gen uint64, data []byte, checkpoint func()) error {
		if gen != 1 {
			t.Fatalf("generation = %d", gen)
		}
		checkpoint()
		s.Written(gen, len(data))
		s.Received(gen, []byte("running\r\nprompt> "))
		return nil
	})
	sent, err := s.Send(context.Background(), SendInput{SessionID: status.SessionID, Data: "help\n"})
	if err != nil || sent.Delivery != "written" || sent.Cursor != status.Cursor {
		t.Fatalf("send = %+v, %v", sent, err)
	}
	in := ReadInput{SessionID: status.SessionID, Cursor: sent.Cursor, WaitMS: ptr(0)}
	first, err := s.Read(context.Background(), in)
	if err != nil || first.Output != "running\nprompt> " {
		t.Fatalf("read = %+v, %v", first, err)
	}
	second, err := s.Read(context.Background(), in)
	if err != nil || second != first {
		t.Fatalf("second observer = %+v, %v", second, err)
	}
	if got := s.Status(); got.TXBytes != 5 || got.RXBytes != uint64(first.Bytes) {
		t.Fatalf("status = %+v", got)
	}
}

func TestIdentityReplacementDetachesOldHistory(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	old := s.Status()
	h, _, _, err := s.lookup(old.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	s.Received(1, []byte("last output"))
	s.ConnectionChanged(1, false)
	result, err := h.read(context.Background(), ReadInput{Cursor: old.Cursor})
	if err != nil || result.Reason != "detached" || result.Output != "last output" {
		t.Fatalf("detached = %+v, %v", result, err)
	}
	s.ConnectionChanged(2, true)
	if s.Status().SessionID == old.SessionID {
		t.Fatal("identity reused")
	}
	s.Received(1, []byte("old reader"))
	if s.Status().RXBytes != 0 {
		t.Fatal("old data leaked to new history")
	}
	if _, err := s.Send(context.Background(), SendInput{SessionID: old.SessionID, Data: "x"}); err == nil {
		t.Fatal("old send accepted")
	}
	if _, err := s.Read(context.Background(), ReadInput{SessionID: old.SessionID}); err == nil {
		t.Fatal("old read accepted")
	}
}

func TestFailedSendPreservesUnknownDelivery(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	status := s.Status()
	s.SetSender(func(ctx context.Context, gen uint64, data []byte, checkpoint func()) error {
		s.Received(gen, []byte("queued output"))
		checkpoint()
		return context.DeadlineExceeded
	})
	sent, err := s.Send(context.Background(), SendInput{SessionID: status.SessionID, Data: "command\n"})
	if !errors.Is(err, context.DeadlineExceeded) || sent.Delivery != "unknown" || sent.Cursor == status.Cursor {
		t.Fatalf("send = %+v, %v", sent, err)
	}
}

func TestTrafficTotalsSurviveReconnect(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	s.Written(1, 1024)
	s.Received(1, []byte("ACK"))
	s.ConnectionChanged(1, false)
	if tx, rx := s.Traffic(); tx != 1024 || rx != 3 {
		t.Fatalf("detached traffic: TX=%d RX=%d", tx, rx)
	}
	s.ConnectionChanged(2, true)
	s.Written(2, 512)
	s.Received(2, []byte("OK"))
	s.Received(1, []byte("stale"))
	s.Written(1, 99)
	if tx, rx := s.Traffic(); tx != 1536 || rx != 5 {
		t.Fatalf("total traffic: TX=%d RX=%d", tx, rx)
	}
	if status := s.Status(); status.TXBytes != 512 || status.RXBytes != 2 {
		t.Fatalf("MCP counters changed scope: %+v", status)
	}
	if tx, rx := New(Connection{}).Traffic(); tx != 0 || rx != 0 {
		t.Fatal("traffic leaked between runs")
	}
}

func TestCursorBack(t *testing.T) {
	s := New(Connection{Port: "test"})
	if got := s.CursorBack(1, 10); got != "" {
		t.Fatalf("detached CursorBack = %q", got)
	}
	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID
	s.Received(1, []byte("0123456789"))

	if got := s.CursorBack(1, 0); got != sid+":10" {
		t.Fatalf("back 0 = %q", got)
	}
	if got := s.CursorBack(1, 4); got != sid+":6" {
		t.Fatalf("back 4 = %q", got)
	}
	if got := s.CursorBack(1, 50); got != sid+":0" {
		t.Fatalf("back > end = %q", got)
	}
	if got := s.CursorBack(2, 4); got != "" {
		t.Fatalf("stale generation = %q", got)
	}

	// Clamps to oldest offset when exceeding ring buffer capacity.
	s.Received(1, make([]byte, HistoryBytes+100))
	if got := s.CursorBack(1, HistoryBytes+50); got != sid+":110" {
		t.Fatalf("wrapped back = %q, want %s:110", got, sid)
	}
}

type fakeTransferController struct {
	startFn  func(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error)
	waitFn   func(ctx context.Context, generation uint64, transferID string, wait time.Duration) (TransferStatus, error)
	cancelFn func(ctx context.Context, generation uint64, transferID string) (TransferStatus, error)
	statusFn func(generation uint64) *TransferStatus
}

func (f *fakeTransferController) StartYMODEMUpload(ctx context.Context, generation uint64, path string, preCursor func() string) (string, error) {
	return f.startFn(ctx, generation, path, preCursor)
}

func (f *fakeTransferController) WaitYMODEM(ctx context.Context, generation uint64, transferID string, wait time.Duration) (TransferStatus, error) {
	return f.waitFn(ctx, generation, transferID, wait)
}

func (f *fakeTransferController) CancelYMODEM(ctx context.Context, generation uint64, transferID string) (TransferStatus, error) {
	return f.cancelFn(ctx, generation, transferID)
}

func (f *fakeTransferController) TransferStatus(generation uint64) *TransferStatus {
	if f.statusFn == nil {
		return nil
	}
	return f.statusFn(generation)
}

func TestSessionYMODEMLifecycleAndStatusTransfer(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(7, true)
	s.Received(7, []byte("boot> "))
	sid := s.Status().SessionID

	var seenGen uint64
	var seenPath string
	var seenPre string
	var seenWait time.Duration
	ctrl := &fakeTransferController{
		startFn: func(_ context.Context, gen uint64, path string, preCursor func() string) (string, error) {
			seenGen = gen
			seenPath = path
			seenPre = preCursor()
			return "tx-42", nil
		},
		waitFn: func(_ context.Context, gen uint64, id string, wait time.Duration) (TransferStatus, error) {
			seenWait = wait
			return TransferStatus{
				TransferID:   id,
				Direction:    "upload",
				State:        "succeeded",
				Path:         seenPath,
				WrittenBytes: 1024,
				TotalBytes:   1024,
				Percent:      100,
				CRC32:        "deadbeef",
				PreCursor:    seenPre,
				PostCursor:   sid + ":12",
			}, nil
		},
		cancelFn: func(_ context.Context, gen uint64, id string) (TransferStatus, error) {
			if gen != 7 {
				t.Fatalf("cancel gen = %d", gen)
			}
			return TransferStatus{TransferID: id, Direction: "upload", State: "canceled"}, nil
		},
		statusFn: func(gen uint64) *TransferStatus {
			if gen != 7 {
				return nil
			}
			return &TransferStatus{TransferID: "tx-42", Direction: "upload", State: "running", Phase: "transferring", Percent: 50}
		},
	}
	s.SetTransferController(ctrl)

	st := s.Status()
	if st.Transfer == nil || st.Transfer.TransferID != "tx-42" || st.Transfer.Phase != "transferring" {
		t.Fatalf("status transfer = %+v", st.Transfer)
	}

	// Upload with default wait_ms (30000ms).
	up, err := s.YMODEM(context.Background(), YMODEMInput{SessionID: sid, Action: "upload", Path: "/tmp/fw.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if seenGen != 7 || seenPath != "/tmp/fw.bin" || seenPre != sid+":6" || seenWait != 30*time.Second {
		t.Fatalf("start/wait args = gen:%d path:%q pre:%q wait:%v", seenGen, seenPath, seenPre, seenWait)
	}
	if up.SessionID != sid || up.TransferID != "tx-42" || up.State != "succeeded" || up.CRC32 != "deadbeef" {
		t.Fatalf("upload result = %+v", up)
	}

	// Wait with custom wait_ms.
	waitRes, err := s.YMODEM(context.Background(), YMODEMInput{SessionID: sid, Action: "wait", TransferID: "tx-42", WaitMS: ptr(250)})
	if err != nil || seenWait != 250*time.Millisecond || waitRes.TransferID != "tx-42" {
		t.Fatalf("wait result = %+v, %v, wait=%v", waitRes, err, seenWait)
	}

	// Cancel.
	cancelRes, err := s.YMODEM(context.Background(), YMODEMInput{SessionID: sid, Action: "cancel", TransferID: "tx-42"})
	if err != nil || cancelRes.State != "canceled" || cancelRes.TransferID != "tx-42" {
		t.Fatalf("cancel result = %+v, %v", cancelRes, err)
	}

	// Detached status does not query TransferStatus.
	s.ConnectionChanged(7, false)
	if det := s.Status(); det.State != "detached" || det.Transfer != nil {
		t.Fatalf("detached status = %+v", det)
	}
}

func TestSessionYMODEMValidationAndErrors(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID

	for _, in := range []YMODEMInput{
		{SessionID: sid, Action: ""},
		{SessionID: sid, Action: "download", Path: "/tmp/a"},
		{SessionID: sid, Action: "upload"},
		{SessionID: sid, Action: "upload", Path: "   "},
		{SessionID: sid, Action: "upload", Path: "/tmp/a", TransferID: "tx-1"},
		{SessionID: sid, Action: "upload", Path: "/tmp/a", WaitMS: ptr(-1)},
		{SessionID: sid, Action: "upload", Path: "/tmp/a", WaitMS: ptr(60001)},
		{SessionID: sid, Action: "wait", Path: "/tmp/a"},
		{SessionID: sid, Action: "wait", TransferID: "   "},
		{SessionID: sid, Action: "wait", WaitMS: ptr(60001)},
		{SessionID: sid, Action: "cancel", Path: "/tmp/a"},
		{SessionID: sid, Action: "cancel", WaitMS: ptr(100)},
		{SessionID: sid, Action: "cancel", TransferID: "   "},
	} {
		_, err := s.YMODEM(context.Background(), in)
		assertFaultCode(t, err, "invalid_argument")
	}

	// Missing controller returns detached fault.
	_, err := s.YMODEM(context.Background(), YMODEMInput{SessionID: sid, Action: "wait"})
	assertFaultCode(t, err, "detached")

	// Stale/unknown session returns detached fault.
	_, err = s.YMODEM(context.Background(), YMODEMInput{SessionID: "wrong", Action: "cancel"})
	assertFaultCode(t, err, "detached")

	// Canceled context returns context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.YMODEM(ctx, YMODEMInput{SessionID: sid, Action: "wait"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
}

func TestSessionClearAndClearHistory(t *testing.T) {
	s := New(Connection{Port: "test"})
	if cleared := s.ClearHistory(); cleared != 0 {
		t.Fatalf("detached ClearHistory = %d, want 0", cleared)
	}
	_, err := s.Clear(context.Background(), ClearInput{SessionID: "missing"})
	assertFaultCode(t, err, "detached")

	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID
	s.Received(1, []byte("hello\n"))
	s.Written(1, 3)

	if cleared := s.ClearHistory(); cleared != 6 {
		t.Fatalf("ClearHistory = %d, want 6", cleared)
	}
	if back := s.CursorBack(1, 100); back != sid+":6" {
		t.Fatalf("CursorBack after clear = %q, want %q", back, sid+":6")
	}
	st := s.Status()
	if st.SessionID != sid || st.State != "connected" || st.RXBytes != 6 || st.TXBytes != 3 || st.Cursor != sid+":6" {
		t.Fatalf("status after ClearHistory = %+v", st)
	}
	if tx, rx := s.Traffic(); tx != 3 || rx != 6 {
		t.Fatalf("Traffic = (%d, %d), want (3, 6)", tx, rx)
	}

	s.Received(1, []byte("world\n"))
	res, err := s.Clear(context.Background(), ClearInput{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != sid || res.ClearedBytes != 6 || res.Cursor != sid+":12" || res.State != "connected" {
		t.Fatalf("Clear = %+v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Clear(ctx, ClearInput{SessionID: sid}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Clear err = %v", err)
	}
}
