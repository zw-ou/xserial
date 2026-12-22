package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
)

type journalEntry struct {
	kind    string
	data    []byte
	request uint64
	errText string
	note    string
}

type fakeFatalErr struct{ err error }

func (e fakeFatalErr) Error() string { return "journal failed: " + e.err.Error() }
func (e fakeFatalErr) Unwrap() error { return e.err }
func (e fakeFatalErr) IsFatal() bool { return true }

type memoryJournal struct {
	mu      sync.Mutex
	seq     uint64
	entries []journalEntry
	failAt  int
	sticky  error
}

func (j *memoryJournal) appendEntry(e journalEntry) (uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.sticky != nil {
		return 0, j.sticky
	}
	j.seq++
	if j.failAt > 0 && int(j.seq) >= j.failAt {
		j.sticky = fakeFatalErr{err: io.ErrClosedPipe}
		return 0, j.sticky
	}
	j.entries = append(j.entries, e)
	return j.seq, nil
}

func (j *memoryJournal) RecordLifecycle(kind string, err error, note string) error {
	var errText string
	if err != nil {
		errText = err.Error()
	}
	_, recErr := j.appendEntry(journalEntry{kind: kind, errText: errText, note: note})
	return recErr
}

func (j *memoryJournal) RecordTXStart(source string, data []byte) (uint64, error) {
	return j.appendEntry(journalEntry{kind: "tx_request", data: append([]byte(nil), data...), note: source})
}

func (j *memoryJournal) RecordTXDone(requestID uint64, err error) error {
	kind := "tx_complete"
	var errText string
	if err != nil {
		kind = "tx_failed"
		errText = err.Error()
	}
	_, recErr := j.appendEntry(journalEntry{kind: kind, request: requestID, errText: errText})
	return recErr
}

type wireSpyPort struct {
	SerialPort
	mu     sync.Mutex
	actual bytes.Buffer
}

func (p *wireSpyPort) Write(data []byte) (int, error) {
	n, err := p.SerialPort.Write(data)
	if n > 0 {
		p.mu.Lock()
		_, _ = p.actual.Write(data[:n])
		p.mu.Unlock()
	}
	return n, err
}

func TestSessionRecordsRequestActualShortWritesAndCompletion(t *testing.T) {
	port := newBlockingPort()
	port.shortWrite = 2
	journal := &memoryJournal{}
	var spy *wireSpyPort
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error {
		if err := e.Send(ctx, []byte("abcdef")); err != nil {
			return err
		}
		e.Quit()
		return nil
	})
	err := New(Config{
		Port:     port,
		Frontend: frontend,
		Journal:  journal,
		PortWrapper: func(p SerialPort) SerialPort {
			spy = &wireSpyPort{SerialPort: p}
			return spy
		},
	}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var requested []byte
	complete := false
	for _, entry := range journal.entries {
		switch entry.kind {
		case "tx_request":
			requested = append(requested, entry.data...)
		case "tx_complete":
			complete = true
		}
	}
	if string(requested) != "abcdef" || spy == nil || spy.actual.String() != "abcdef" || !complete || journal.entries[len(journal.entries)-1].kind != "closed" {
		t.Fatalf("incomplete journal: %+v", journal.entries)
	}
}

func TestDiskFailureEndsSessionAndClosesSerialPort(t *testing.T) {
	port := newBlockingPort()
	journal := &memoryJournal{failAt: 3}
	frontend := frontendFunc(func(ctx context.Context, e Endpoint) error { return e.Send(ctx, []byte{1, 2, 3}) })
	err := New(Config{Port: port, Frontend: frontend, Journal: journal}).Run(context.Background())
	var fatal fatalError
	if !errors.As(err, &fatal) || !fatal.IsFatal() || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("recording failure = %v", err)
	}
	select {
	case <-port.readDone:
	default:
		t.Fatal("port remained open after disk failure")
	}
}
