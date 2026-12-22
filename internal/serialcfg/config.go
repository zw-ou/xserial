package serialcfg

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	DefaultBaudRate = 115200
	DefaultDataBits = 8
	DefaultParity   = "none"
	DefaultStopBits = "1"
)

// Config describes serial connection parameters shared across CLI, TUI, and serialport.
type Config struct {
	PortName string
	BaudRate int
	DataBits int
	Parity   string
	StopBits string
}

// NormalizeParity converts empty, shorthand (N/O/E/M/S), or full parity names
// into canonical lowercase parity names ("none", "odd", "even", "mark", "space").
func NormalizeParity(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "n", "none":
		return "none", nil
	case "o", "odd":
		return "odd", nil
	case "e", "even":
		return "even", nil
	case "m", "mark":
		return "mark", nil
	case "s", "space":
		return "space", nil
	default:
		return "", fmt.Errorf("unsupported parity %q", value)
	}
}

// NormalizeStopBits validates and normalizes stop-bit specifications ("1", "1.5", "2").
func NormalizeStopBits(value string) (string, error) {
	switch strings.TrimSpace(value) {
	case "", "1":
		return "1", nil
	case "1.5":
		return "1.5", nil
	case "2":
		return "2", nil
	default:
		return "", fmt.Errorf("unsupported stop bits %q", value)
	}
}

// ParityCode returns the single-letter uppercase parity code ("N", "O", "E", "M", "S").
func ParityCode(value string) string {
	normalized, err := NormalizeParity(value)
	if err != nil {
		return "N"
	}
	switch normalized {
	case "odd":
		return "O"
	case "even":
		return "E"
	case "mark":
		return "M"
	case "space":
		return "S"
	default:
		return "N"
	}
}

// ParseSpec parses a comma-separated "baud[,data-bits[,parity[,stop-bits]]]"
// serial specification, filling omitted trailing fields with defaults.
func ParseSpec(spec string) (Config, error) {
	cfg := Config{
		BaudRate: DefaultBaudRate,
		DataBits: DefaultDataBits,
		Parity:   DefaultParity,
		StopBits: DefaultStopBits,
	}

	fields := strings.Split(spec, ",")
	if len(fields) > 4 {
		return Config{}, fmt.Errorf("invalid serial cfg %q: want baud[,data-bits[,parity[,stop-bits]]]", spec)
	}

	if len(fields) >= 1 {
		baud, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || baud <= 0 {
			return Config{}, fmt.Errorf("invalid baud rate %q", fields[0])
		}
		cfg.BaudRate = baud
	}

	if len(fields) >= 2 {
		dataBits, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil || dataBits <= 0 {
			return Config{}, fmt.Errorf("invalid data bits %q", fields[1])
		}
		cfg.DataBits = dataBits
	}

	if len(fields) >= 3 {
		rawParity := strings.TrimSpace(fields[2])
		if rawParity == "" {
			return Config{}, fmt.Errorf("invalid parity %q: want N, O, E, M, or S", fields[2])
		}
		parity, err := NormalizeParity(rawParity)
		if err != nil {
			return Config{}, fmt.Errorf("invalid parity %q: want N, O, E, M, or S", fields[2])
		}
		cfg.Parity = parity
	}

	if len(fields) >= 4 {
		rawStopBits := strings.TrimSpace(fields[3])
		if rawStopBits == "" {
			return Config{}, fmt.Errorf("invalid stop bits %q: want 1, 1.5, or 2", fields[3])
		}
		stopBits, err := NormalizeStopBits(rawStopBits)
		if err != nil {
			return Config{}, fmt.Errorf("invalid stop bits %q: want 1, 1.5, or 2", fields[3])
		}
		cfg.StopBits = stopBits
	}

	if err := Validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks that cfg contains valid serial framing parameters.
func Validate(cfg Config) error {
	if cfg.BaudRate <= 0 {
		return fmt.Errorf("invalid baud rate %d", cfg.BaudRate)
	}
	if cfg.DataBits < 5 || cfg.DataBits > 8 {
		return fmt.Errorf("invalid data bits %d", cfg.DataBits)
	}
	if _, err := NormalizeParity(cfg.Parity); err != nil {
		return err
	}
	if _, err := NormalizeStopBits(cfg.StopBits); err != nil {
		return err
	}
	return nil
}
