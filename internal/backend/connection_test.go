package backend

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

type countedPort struct {
	*fakePort
	closes atomic.Int32
}

func (p *countedPort) Close() error { p.closes.Add(1); return p.fakePort.Close() }

func TestConnectionIsClosedOnceOnShutdownAndEarlyCancellation(t *testing.T) {
	for _, early := range []bool{false, true} {
		port := &countedPort{fakePort: newFakePort()}
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan *Endpoint)
		if early {
			cancel()
		}
		done := make(chan error, 1)
		go func() { done <- New(Config{Port: port}).Run(ctx, ready) }()
		if !early {
			<-ready
			cancel()
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if count := port.closes.Load(); count != 1 {
			t.Fatalf("early=%v, closes=%d", early, count)
		}
	}
}

type ratePort struct {
	*fakePort
	rates []int
}

func (p *ratePort) SetBaudRate(rate int) error { p.rates = append(p.rates, rate); return nil }

func TestSetBaudRateAppliesOnlyToItsConnectionGeneration(t *testing.T) {
	port := &ratePort{fakePort: newFakePort()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *Endpoint)
	done := make(chan error, 1)
	go func() { done <- New(Config{Port: port}).Run(ctx, ready) }()
	e := <-ready
	_, generation := e.connection()

	if !e.CanSetBaudRate(generation) || e.CanSetBaudRate(generation+1) {
		t.Fatalf("CanSetBaudRate(current, stale) = %v, %v; want true, false", e.CanSetBaudRate(generation), e.CanSetBaudRate(generation+1))
	}
	if err := e.SetBaudRate(generation, 921600); err != nil {
		t.Fatalf("SetBaudRate(current) error = %v", err)
	}
	if err := e.SetBaudRate(generation+1, 9600); !errors.Is(err, ErrStaleConnection) {
		t.Fatalf("SetBaudRate(stale) error = %v, want ErrStaleConnection", err)
	}
	if len(port.rates) != 1 || port.rates[0] != 921600 {
		t.Fatalf("port rates = %v, want only 921600", port.rates)
	}
	if _, current := e.connection(); current != generation {
		t.Fatalf("generation changed from %d to %d; an in-place rate change must keep it", generation, current)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSetBaudRateReportsPortsWithoutRateControl(t *testing.T) {
	port := newFakePort()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *Endpoint)
	done := make(chan error, 1)
	go func() { done <- New(Config{Port: port}).Run(ctx, ready) }()
	e := <-ready
	_, generation := e.connection()
	if e.CanSetBaudRate(generation) {
		t.Fatal("CanSetBaudRate() = true for a port without SetBaudRate")
	}
	if err := e.SetBaudRate(generation, 9600); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetBaudRate() error = %v, want errors.ErrUnsupported", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
