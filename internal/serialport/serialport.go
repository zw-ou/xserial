package serialport

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/zw-ou/xserial/internal/serialcfg"
	"go.bug.st/serial"
)

type Port = io.ReadWriteCloser

type Config struct {
	BaudRate int
	DataBits int
	Parity   string
	StopBits string
}

type Info struct {
	Name         string
	IsUSB        bool
	VID          string
	PID          string
	SerialNumber string
	Product      string
}

// List returns the available serial ports. Unless all is set, it omits
// platform system ports that are not useful connection targets.
func List(all bool) ([]Info, error) {
	ports, err := serial.GetPortsList()
	if err != nil {
		return nil, err
	}

	details := detailedPorts()
	infos := make([]Info, 0, len(ports))
	for _, port := range ports {
		if !all && isHiddenPort(port) {
			continue
		}
		if info, ok := details[port]; ok {
			infos = append(infos, info)
			continue
		}
		infos = append(infos, Info{Name: port})
	}
	return infos, nil
}

func FormatInfo(info Info) string {
	if !info.IsUSB {
		return info.Name
	}

	fields := []string{info.Name}
	if info.VID != "" {
		fields = append(fields, "vid="+info.VID)
	}
	if info.PID != "" {
		fields = append(fields, "pid="+info.PID)
	}
	if info.SerialNumber != "" {
		fields = append(fields, "serial="+info.SerialNumber)
	}
	if info.Product != "" {
		fields = append(fields, "product="+info.Product)
	}
	return strings.Join(fields, " ")
}

func Open(name string, cfg Config) (Port, error) {
	mode, err := modeFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	port, err := serial.Open(name, mode)
	if err != nil {
		return nil, err
	}
	if err := configureReadCancellation(port); err != nil {
		_ = port.Close()
		return nil, fmt.Errorf("configure serial read cancellation: %w", err)
	}
	return &openPort{Port: port, mode: *mode}, nil
}

// openPort remembers the mode it was opened with, so the line rate can change
// without touching the frame format.
type openPort struct {
	serial.Port
	mu   sync.Mutex
	mode serial.Mode
}

// SetBaudRate changes the line rate in place. The port stays open and its
// DTR/RTS lines keep their state, so the device is not reset.
func (p *openPort) SetBaudRate(baud int) error {
	if baud <= 0 {
		return fmt.Errorf("invalid baud rate %d", baud)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	mode := p.mode
	mode.BaudRate = baud
	if err := p.Port.SetMode(&mode); err != nil {
		return err
	}
	p.mode = mode
	return nil
}

func modeFromConfig(cfg Config) (*serial.Mode, error) {
	mode := &serial.Mode{
		BaudRate: cfg.BaudRate,
		DataBits: cfg.DataBits,
	}

	parity, err := serialcfg.NormalizeParity(cfg.Parity)
	if err != nil {
		return nil, err
	}
	switch parity {
	case "none":
		mode.Parity = serial.NoParity
	case "odd":
		mode.Parity = serial.OddParity
	case "even":
		mode.Parity = serial.EvenParity
	case "mark":
		mode.Parity = serial.MarkParity
	case "space":
		mode.Parity = serial.SpaceParity
	}

	stopBits, err := serialcfg.NormalizeStopBits(cfg.StopBits)
	if err != nil {
		return nil, err
	}
	switch stopBits {
	case "1":
		mode.StopBits = serial.OneStopBit
	case "1.5":
		mode.StopBits = serial.OnePointFiveStopBits
	case "2":
		mode.StopBits = serial.TwoStopBits
	}

	return mode, nil
}
