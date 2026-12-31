package transfer

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// probeLine simulates a port and a YMODEM receiver that polls with 'C' at
// receiverRate. At other rates a poll arrives as garbage, or as nothing for
// rates listed in silent.
type probeLine struct {
	receiverRate int
	silent       map[int]bool
	unsupported  map[int]bool
	interval     time.Duration
	// first, when set, is sent once, halfway to the first poll.
	first []byte

	mu    sync.Mutex
	rate  int
	sets  []int
	polls int

	input     chan []byte
	pending   []byte
	last      byte
	canUnread bool
}

func startProbeLine(t *testing.T, line *probeLine) {
	t.Helper()
	line.input = make(chan []byte, 64)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		if line.first != nil {
			// Late enough that only its content, not its timing, disqualifies it.
			time.Sleep(line.interval / 2)
			line.input <- line.first
		}
		ticker := time.NewTicker(line.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			line.mu.Lock()
			rate := line.rate
			line.polls++
			line.mu.Unlock()
			switch {
			case rate == line.receiverRate:
				line.input <- []byte{'C'}
			case !line.silent[rate]:
				line.input <- []byte{0xfc, 0x1e}
			}
		}
	}()
}

func (l *probeLine) SetBaudRate(rate int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets = append(l.sets, rate)
	if l.unsupported[rate] {
		return errors.New("unsupported rate")
	}
	l.rate = rate
	return nil
}

func (l *probeLine) setCalls() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sets)
}

func (l *probeLine) pollCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.polls
}

func (l *probeLine) ReadContext(ctx context.Context, p []byte) (int, error) {
	for len(l.pending) == 0 {
		select {
		case chunk := <-l.input:
			l.pending = chunk
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	n := copy(p, l.pending)
	l.pending = l.pending[n:]
	l.last, l.canUnread = p[n-1], true
	return n, nil
}

func (l *probeLine) UnreadByte() error {
	if !l.canUnread {
		return errors.New("no byte to unread")
	}
	l.pending = append([]byte{l.last}, l.pending...)
	l.canUnread = false
	return nil
}

func testProbe(line *probeLine, current int, rates ...int) YMODEMBaudProbe {
	line.rate = current
	return YMODEMBaudProbe{
		Current:     current,
		Rates:       rates,
		Dwell:       120 * time.Millisecond,
		Quiet:       8 * time.Millisecond,
		SetBaudRate: line.SetBaudRate,
	}
}

func detectWithin(t *testing.T, line *probeLine, probe YMODEMBaudProbe) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rate, err := DetectYMODEMReceiver(ctx, line, probe)
	if err != nil {
		t.Fatalf("DetectYMODEMReceiver() error = %v", err)
	}
	return rate
}

func requireUnreadPoll(t *testing.T, line *probeLine) {
	t.Helper()
	buf := make([]byte, 1)
	if n, err := line.ReadContext(context.Background(), buf); err != nil || n != 1 || buf[0] != 'C' {
		t.Fatalf("next read = %q, %v; want the detected 'C' left unread", buf[:n], err)
	}
}

func TestDetectYMODEMReceiverKeepsConfiguredRateWhenReceiverAnswers(t *testing.T) {
	line := &probeLine{receiverRate: 115200, interval: 30 * time.Millisecond}
	probe := testProbe(line, 115200, 921600, 460800)
	startProbeLine(t, line)

	if rate := detectWithin(t, line, probe); rate != 115200 {
		t.Fatalf("rate = %d, want 115200", rate)
	}
	if sets := line.setCalls(); len(sets) != 0 {
		t.Fatalf("SetBaudRate calls = %v, want none", sets)
	}
	requireUnreadPoll(t, line)
}

func TestDetectYMODEMReceiverSwitchesToTheRateThatAnswers(t *testing.T) {
	line := &probeLine{
		receiverRate: 57600,
		interval:     30 * time.Millisecond,
		silent:       map[int]bool{460800: true},
		unsupported:  map[int]bool{230400: true},
	}
	probe := testProbe(line, 115200, 921600, 460800, 230400, 115200, 57600, 9600)
	startProbeLine(t, line)

	if rate := detectWithin(t, line, probe); rate != 57600 {
		t.Fatalf("rate = %d, want 57600", rate)
	}
	// 921600 answers with garbage, 460800 stays silent until Dwell, 230400 is
	// rejected by the adapter, and the duplicate 115200 is skipped.
	if got, want := line.setCalls(), []int{921600, 460800, 230400, 57600}; !slices.Equal(got, want) {
		t.Fatalf("SetBaudRate calls = %v, want %v", got, want)
	}
	requireUnreadPoll(t, line)
}

func TestDetectYMODEMReceiverIgnoresPollsMixedWithOtherBytes(t *testing.T) {
	line := &probeLine{receiverRate: 115200, interval: 40 * time.Millisecond, first: []byte("boot\r\nC")}
	probe := testProbe(line, 115200)
	probe.SetBaudRate = nil
	startProbeLine(t, line)

	if rate := detectWithin(t, line, probe); rate != 115200 {
		t.Fatalf("rate = %d, want 115200", rate)
	}
	if polls := line.pollCount(); polls < 1 {
		t.Fatalf("detected before the first clean poll (polls = %d)", polls)
	}
	requireUnreadPoll(t, line)
}

func TestDetectYMODEMReceiverStopsWhenCanceled(t *testing.T) {
	line := &probeLine{receiverRate: 1200, interval: 20 * time.Millisecond}
	probe := testProbe(line, 115200, 921600)
	startProbeLine(t, line)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := DetectYMODEMReceiver(ctx, line, probe); !errors.Is(err, context.Canceled) {
		t.Fatalf("DetectYMODEMReceiver() error = %v, want context.Canceled", err)
	}
}

func TestDetectYMODEMReceiverTriesPreferredRateFirst(t *testing.T) {
	line := &probeLine{receiverRate: 460800, interval: 30 * time.Millisecond}
	probe := testProbe(line, 115200, 921600, 460800)
	probe.Preferred = 460800
	startProbeLine(t, line)

	if rate := detectWithin(t, line, probe); rate != 460800 {
		t.Fatalf("rate = %d, want 460800", rate)
	}
	if got, want := line.setCalls(), []int{460800}; !slices.Equal(got, want) {
		t.Fatalf("SetBaudRate calls = %v, want %v", got, want)
	}
	requireUnreadPoll(t, line)
}

func TestDetectYMODEMReceiverFallsBackFromPreferredToCurrentThenProbe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		receiver int
		want     []int
	}{
		// The configured rate answers: leave the stale preferred rate at once.
		{"current", 115200, []int{460800, 115200}},
		// Neither answers: the usual current-then-probe order follows.
		{"probe", 57600, []int{460800, 115200, 921600, 57600}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := &probeLine{receiverRate: tc.receiver, interval: 30 * time.Millisecond}
			probe := testProbe(line, 115200, 921600, 460800, 57600)
			probe.Preferred = 460800
			startProbeLine(t, line)

			if rate := detectWithin(t, line, probe); rate != tc.receiver {
				t.Fatalf("rate = %d, want %d", rate, tc.receiver)
			}
			if got := line.setCalls(); !slices.Equal(got, tc.want) {
				t.Fatalf("SetBaudRate calls = %v, want %v", got, tc.want)
			}
		})
	}
}
