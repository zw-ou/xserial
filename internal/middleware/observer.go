package middleware

import (
	"sync"
	"sync/atomic"

	"github.com/ZhiWei-Ou/xserial/internal/backend"
)

type PortObserver = backend.Observer

// MultiObserver fans out backend port lifecycle and I/O observations.
type MultiObserver []PortObserver

func (m MultiObserver) ConnectionChanged(generation uint64, connected bool) {
	for _, obs := range m {
		if obs != nil {
			obs.ConnectionChanged(generation, connected)
		}
	}
}

func (m MultiObserver) Received(generation uint64, data []byte) {
	for _, obs := range m {
		if obs != nil {
			obs.Received(generation, data)
		}
	}
}

func (m MultiObserver) Written(generation uint64, n int) {
	for _, obs := range m {
		if obs != nil {
			obs.Written(generation, n)
		}
	}
}

// TrafficMeter counts total TX and RX wire bytes across reconnects.
type TrafficMeter struct {
	tx atomic.Uint64
	rx atomic.Uint64
}

func (m *TrafficMeter) ConnectionChanged(uint64, bool) {}

func (m *TrafficMeter) Received(_ uint64, data []byte) {
	if len(data) > 0 {
		m.rx.Add(uint64(len(data)))
	}
}

func (m *TrafficMeter) Written(_ uint64, n int) {
	if n > 0 {
		m.tx.Add(uint64(n))
	}
}

func (m *TrafficMeter) Traffic() (tx, rx uint64) {
	return m.tx.Load(), m.rx.Load()
}

// Journal records session lifecycle and TX boundaries without coupling to a capture format.
type Journal interface {
	RecordLifecycle(kind string, err error, note string) error
	RecordTXStart(source string, data []byte) (uint64, error)
	RecordTXDone(requestID uint64, err error) error
}

// CursorProvider resolves a byte-offset cursor relative to the latest observed RX head.
type CursorProvider interface {
	CursorBack(generation uint64, back uint64) string
}

type sessionObserver struct {
	downstream PortObserver
	cursors    CursorProvider

	mu         sync.RWMutex
	generation uint64
	connected  bool
	rxBytes    uint64
}

func newSessionObserver(observers []PortObserver, cursors CursorProvider) *sessionObserver {
	var filtered []PortObserver
	for _, obs := range observers {
		if obs != nil {
			filtered = append(filtered, obs)
		}
	}
	var downstream PortObserver
	if len(filtered) == 1 {
		downstream = filtered[0]
	} else if len(filtered) > 1 {
		downstream = MultiObserver(filtered)
	}
	return &sessionObserver{
		downstream: downstream,
		cursors:    cursors,
	}
}

func (o *sessionObserver) ConnectionChanged(generation uint64, connected bool) {
	o.mu.Lock()
	o.generation = generation
	o.connected = connected
	if o.downstream != nil {
		o.downstream.ConnectionChanged(generation, connected)
	}
	o.mu.Unlock()
}

func (o *sessionObserver) Received(generation uint64, data []byte) {
	o.mu.Lock()
	o.rxBytes += uint64(len(data))
	if o.downstream != nil {
		o.downstream.Received(generation, data)
	}
	o.mu.Unlock()
}

func (o *sessionObserver) Written(generation uint64, n int) {
	if o.downstream != nil {
		o.downstream.Written(generation, n)
	}
}

func (o *sessionObserver) state() (uint64, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.generation, o.connected
}

func (o *sessionObserver) cursorBackForLeftover(generation uint64, leftover uint64, deliveredBytes uint64) string {
	if o.cursors == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var inFlight uint64
	if o.rxBytes > deliveredBytes {
		inFlight = o.rxBytes - deliveredBytes
	}
	return o.cursors.CursorBack(generation, leftover+inFlight)
}

func recordLifecycle(j Journal, kind string, err error, note string) error {
	if j == nil {
		return nil
	}
	return j.RecordLifecycle(kind, err, note)
}

func recordTXStart(j Journal, source string, data []byte) (uint64, error) {
	if j == nil {
		return 0, nil
	}
	return j.RecordTXStart(source, data)
}

func recordTXDone(j Journal, requestID uint64, err error) error {
	if j == nil {
		return nil
	}
	return j.RecordTXDone(requestID, err)
}

var (
	_ PortObserver = MultiObserver(nil)
	_ PortObserver = (*TrafficMeter)(nil)
	_ PortObserver = (*sessionObserver)(nil)
)
