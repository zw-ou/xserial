package transfer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// YMODEMProbeRates lists the line rates an upload tries, after the configured
// one, while it listens for the receiver. All are standard rates that common
// USB serial adapters support on Linux, macOS and Windows.
var YMODEMProbeRates = []int{115200, 921600, 460800, 230400, 57600, 38400, 19200, 9600}

// ContextReader is a byte stream whose reads can stop at a deadline without
// ending the stream. UnreadByte returns the last byte read to the stream.
type ContextReader interface {
	ReadContext(ctx context.Context, p []byte) (int, error)
	UnreadByte() error
}

// YMODEMBaudProbe configures DetectYMODEMReceiver.
type YMODEMBaudProbe struct {
	// Preferred, when set, is tried before Current, such as the rate an
	// earlier upload in this session found the receiver at.
	Preferred int
	// Current is the rate the port uses now. It is tried first, unless
	// Preferred is set.
	Current int
	// Rates are tried after Current, in order, skipping duplicates.
	Rates []int
	// Dwell bounds the time spent listening at one rate. It should exceed the
	// receiver's 'C' poll interval, typically 1 to 3 seconds.
	Dwell time.Duration
	// Quiet is the silence required before and after a 'C' poll.
	Quiet time.Duration
	// SetBaudRate changes the port's line rate in place.
	SetBaudRate func(int) error
}

// DetectYMODEMReceiver waits for a YMODEM receiver's 'C' poll, switching the
// port through the probe rates until a poll arrives intact. It returns the rate
// the poll arrived at and leaves the poll unread for SendYMODEMFile. It never
// writes, so a receiver listening at another rate sees nothing.
//
// A poll is intact when only 'C' bytes arrive, with Quiet before and after
// them. A poll sent at another rate decodes as a burst of other bytes, or as
// nothing when the port is much slower than the receiver. A burst at a probe
// rate means the receiver just polled elsewhere, so the probe moves on without
// waiting out Dwell. At Current a burst may be device text, so it waits.
func DetectYMODEMReceiver(ctx context.Context, conn ContextReader, probe YMODEMBaudProbe) (int, error) {
	var rates []int
	if probe.Preferred > 0 && probe.SetBaudRate != nil {
		rates = append(rates, probe.Preferred)
	}
	if !slices.Contains(rates, probe.Current) {
		rates = append(rates, probe.Current)
	}
	for _, rate := range probe.Rates {
		if probe.SetBaudRate != nil && rate > 0 && !slices.Contains(rates, rate) {
			rates = append(rates, rate)
		}
	}
	applied := probe.Current
	buf := make([]byte, 1024)
	for i := 0; ; i = (i + 1) % len(rates) {
		if ctx.Err() != nil {
			return 0, context.Canceled
		}
		rate := rates[i]
		if rate != applied {
			if err := probe.SetBaudRate(rate); err != nil {
				// The adapter may not support this rate; the port's rate is now unknown.
				applied = 0
				rates = slices.Delete(rates, i, i+1)
				if len(rates) == 0 {
					return 0, fmt.Errorf("set baud rate %d: %w", rate, err)
				}
				i--
				continue
			}
			applied = rate
		}
		found, err := listenYMODEMPoll(ctx, conn, buf, probe, rate != probe.Current)
		if err != nil {
			return 0, err
		}
		if found {
			return rate, nil
		}
	}
}

// listenYMODEMPoll reports whether an intact poll arrives at the port's
// current rate within probe.Dwell.
func listenYMODEMPoll(ctx context.Context, conn ContextReader, buf []byte, probe YMODEMBaudProbe, leaveOnBurst bool) (bool, error) {
	start := time.Now()
	deadline := start.Add(probe.Dwell)
	// Bytes right after a rate change can be a cut-off frame.
	last := start
	for {
		n, err := readYMODEMBefore(ctx, conn, buf, deadline)
		if err != nil || n == 0 {
			return false, err
		}
		at := time.Now()
		intact := at.Sub(last) >= probe.Quiet && onlyYMODEMPolls(buf[:n])
		last = at
		for time.Now().Before(deadline.Add(probe.Quiet)) {
			n, err = readYMODEMBefore(ctx, conn, buf, time.Now().Add(probe.Quiet))
			if err != nil {
				return false, err
			}
			if n == 0 {
				break
			}
			intact = false
			last = time.Now()
		}
		if intact {
			_ = conn.UnreadByte()
			return true, nil
		}
		if leaveOnBurst && at.Sub(start) >= probe.Quiet {
			return false, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
	}
}

// readYMODEMBefore returns 0 bytes and no error once deadline passes.
func readYMODEMBefore(ctx context.Context, conn ContextReader, buf []byte, deadline time.Time) (int, error) {
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	n, err := conn.ReadContext(readCtx, buf)
	if err == nil {
		return n, nil
	}
	if ctx.Err() != nil {
		return n, context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return n, nil
	}
	return n, err
}

func onlyYMODEMPolls(data []byte) bool {
	for _, b := range data {
		if b != ymodemCRC {
			return false
		}
	}
	return len(data) > 0
}
