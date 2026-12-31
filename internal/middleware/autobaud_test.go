package middleware

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zw-ou/xserial/internal/capture"
	"github.com/zw-ou/xserial/internal/transfer"
)

// rateSwitchPort is a pipe whose far end only understands the near end at
// one line rate.
type rateSwitchPort struct {
	ymodemTestPort
	mu   sync.Mutex
	rate int
	sets []int
}

func (p *rateSwitchPort) SetBaudRate(rate int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rate = rate
	p.sets = append(p.sets, rate)
	return nil
}

func (p *rateSwitchPort) state() (int, []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rate, slices.Clone(p.sets)
}

func shortenYMODEMProbe(t *testing.T) {
	t.Helper()
	dwell, quiet := ymodemProbeDwell, ymodemProbeQuiet
	ymodemProbeDwell, ymodemProbeQuiet = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { ymodemProbeDwell, ymodemProbeQuiet = dwell, quiet })
}

func TestYMODEMUploadFindsReceiverRateAndRestoresConfiguredRate(t *testing.T) {
	shortenYMODEMProbe(t)
	const deviceRate = 921600
	source := filepath.Join(t.TempDir(), "firmware.bin")
	want := bytes.Repeat([]byte("firmware-"), 300)
	if err := os.WriteFile(source, want, 0o600); err != nil {
		t.Fatal(err)
	}
	destinationDir := t.TempDir()

	sessionConn, devicePort := net.Pipe()
	defer devicePort.Close()
	port := &rateSwitchPort{ymodemTestPort: ymodemTestPort{Conn: sessionConn}, rate: 115200}
	receiveErr := make(chan error, 1)
	go func() {
		// Until the session reaches deviceRate, each poll arrives as garbage.
		// Holding the lock keeps a rate change from landing mid-poll.
		for {
			port.mu.Lock()
			reached := port.rate == deviceRate
			var err error
			if !reached {
				_, err = devicePort.Write([]byte{0xfc, 0x1e})
			}
			port.mu.Unlock()
			if err != nil {
				receiveErr <- err
				return
			}
			if reached {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		time.Sleep(4 * ymodemProbeQuiet)
		_, _, err := transfer.ReceiveYMODEMFile(context.Background(), destinationDir, devicePort, nil, nil)
		receiveErr <- err
	}()

	var events []YMODEMBaudRate
	var finished YMODEMFinished
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMUpload(ctx, source); err != nil {
			return err
		}
		for event := range endpoint.Events() {
			switch event := event.(type) {
			case YMODEMBaudRate:
				events = append(events, event)
			case YMODEMFinished:
				finished = event
				endpoint.Quit()
				return nil
			}
		}
		return fmt.Errorf("events closed before the transfer finished")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := New(Config{
		Connection: ConnectionConfig{PortName: "test", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"},
		Port:       port,
		// The recording wrapper must not hide the port's rate control.
		PortWrapper: func(p SerialPort) SerialPort { return &capture.Port{ReadWriteCloser: p} },
		Frontend:    frontend,
	}).Run(ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if finished.Err != nil {
		t.Fatalf("upload error = %v", finished.Err)
	}
	if err := <-receiveErr; err != nil {
		t.Fatalf("device receive error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(destinationDir, "firmware.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("device received bytes do not match source")
	}
	if len(events) != 1 || events[0].BaudRate != deviceRate || events[0].Configured != 115200 || events[0].Err != nil {
		t.Fatalf("baud events = %+v, want one switch to %d from 115200", events, deviceRate)
	}
	rate, sets := port.state()
	if rate != 115200 {
		t.Fatalf("rate after upload = %d, want configured 115200 restored (calls %v)", rate, sets)
	}
	if !slices.Contains(sets, deviceRate) {
		t.Fatalf("SetBaudRate calls = %v, want %d", sets, deviceRate)
	}
}

func TestYMODEMUploadRemembersDetectedRateForTheSession(t *testing.T) {
	shortenYMODEMProbe(t)
	const deviceRate = 460800
	source := filepath.Join(t.TempDir(), "firmware.bin")
	if err := os.WriteFile(source, bytes.Repeat([]byte("firmware-"), 300), 0o600); err != nil {
		t.Fatal(err)
	}

	sessionConn, devicePort := net.Pipe()
	defer devicePort.Close()
	port := &rateSwitchPort{ymodemTestPort: ymodemTestPort{Conn: sessionConn}, rate: 115200}
	receiveErr := make(chan error, 1)
	// setsBefore[i] is the number of SetBaudRate calls before upload i reached deviceRate.
	var setsBefore []int
	go func() {
		for upload := range 2 {
			for {
				port.mu.Lock()
				reached := port.rate == deviceRate
				var err error
				if reached {
					setsBefore = append(setsBefore, len(port.sets))
				} else {
					_, err = devicePort.Write([]byte{0xfc, 0x1e})
				}
				port.mu.Unlock()
				if err != nil {
					receiveErr <- err
					return
				}
				if reached {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			time.Sleep(4 * ymodemProbeQuiet)
			dir := filepath.Join(t.TempDir(), fmt.Sprint(upload))
			if err := os.Mkdir(dir, 0o700); err != nil {
				receiveErr <- err
				return
			}
			if _, _, err := transfer.ReceiveYMODEMFile(context.Background(), dir, devicePort, nil, nil); err != nil {
				receiveErr <- err
				return
			}
			// Wait for the session to restore the configured rate. The next
			// upload may switch away again within a poll interval, so look
			// for the restore in the call history, not the current rate.
			reachedAt := setsBefore[len(setsBefore)-1]
			for {
				if _, sets := port.state(); slices.Contains(sets[reachedAt:], 115200) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		receiveErr <- nil
	}()

	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		events := endpoint.Events()
		for range 2 {
			if err := endpoint.StartYMODEMUpload(ctx, source); err != nil {
				return err
			}
			for event := range events {
				if event, ok := event.(YMODEMFinished); ok {
					if event.Err != nil {
						return event.Err
					}
					break
				}
			}
		}
		endpoint.Quit()
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := New(Config{
		Connection: ConnectionConfig{PortName: "test", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"},
		Port:       port,
		Frontend:   frontend,
	}).Run(ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if err := <-receiveErr; err != nil {
		t.Fatalf("device receive error = %v", err)
	}
	_, sets := port.state()
	// First upload: 921600 (garbage), 460800, restore. Second: 460800 directly, restore.
	if want := []int{921600, deviceRate, 115200, deviceRate, 115200}; !slices.Equal(sets, want) {
		t.Fatalf("SetBaudRate calls = %v, want %v", sets, want)
	}
	if want := []int{2, 4}; !slices.Equal(setsBefore, want) {
		t.Fatalf("calls before reaching %d = %v, want %v", deviceRate, setsBefore, want)
	}
}

func TestYMODEMUploadWithoutRateControlWaitsAtConfiguredRate(t *testing.T) {
	shortenYMODEMProbe(t)
	source := filepath.Join(t.TempDir(), "firmware.bin")
	if err := os.WriteFile(source, []byte("firmware"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionConn, devicePort := net.Pipe()
	defer devicePort.Close()
	go func() {
		// Without rate control the sender keeps its old strict start: the first
		// byte must be the receiver's poll.
		_, _ = devicePort.Write([]byte("not ready\r\n"))
	}()

	var finished YMODEMFinished
	frontend := frontendFunc(func(ctx context.Context, endpoint Endpoint) error {
		if err := endpoint.StartYMODEMUpload(ctx, source); err != nil {
			return err
		}
		for event := range endpoint.Events() {
			if event, ok := event.(YMODEMFinished); ok {
				finished = event
				endpoint.Quit()
				return nil
			}
		}
		return fmt.Errorf("events closed before the transfer finished")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := New(Config{
		Connection: ConnectionConfig{PortName: "test", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"},
		Port:       ymodemTestPort{Conn: sessionConn},
		Frontend:   frontend,
	}).Run(ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if finished.Err == nil {
		t.Fatal("upload succeeded, want the unchanged receiver-not-ready failure")
	}
}
