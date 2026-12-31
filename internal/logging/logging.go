package logging

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

// Program prefixes every diagnostic, as in "xserial: warning: ...".
const Program = "xserial"

type Level uint8

const (
	InfoLevel Level = iota
	WarnLevel
	ErrorLevel
)

func (l Level) String() string {
	switch l {
	case InfoLevel:
		return "INFO"
	case WarnLevel:
		return "WARN"
	case ErrorLevel:
		return "ERROR"
	default:
		return "UNKNOWN"
	}
}

// Entry is one machine-readable record, formatted by TextFormatter.
type Entry struct {
	Time    time.Time
	Level   Level
	Message string
	Fields  []any
}

// TextFormatter writes logfmt lines for records that tools parse, such as the
// MCP audit stream: "15:04:05.000 INFO  event key=value".
type TextFormatter struct{}

func (TextFormatter) Format(entry Entry) []byte {
	var line bytes.Buffer
	line.WriteString(entry.Time.Format("15:04:05.000"))
	line.WriteByte(' ')
	level := entry.Level.String()
	line.WriteString(level)
	if pad := 5 - len(level); pad > 0 {
		line.WriteString(strings.Repeat(" ", pad))
	}
	if entry.Message != "" {
		line.WriteByte(' ')
		line.WriteString(entry.Message)
	}
	for i := 0; i < len(entry.Fields); i += 2 {
		key := fmt.Sprint(entry.Fields[i])
		if i+1 >= len(entry.Fields) {
			fmt.Fprintf(&line, " %s=<missing>", key)
			continue
		}
		fmt.Fprintf(&line, " %s=%s", key, formatValue(entry.Fields[i+1]))
	}
	line.WriteByte('\n')
	return line.Bytes()
}

// Logger writes diagnostics for people and unformatted local output. A nil
// *Logger discards both without returning an error.
type Logger struct {
	output io.Writer
	// A terminal may be in raw mode, which needs an explicit carriage return.
	terminal bool
	color    bool
	mu       sync.Mutex
}

func New(output io.Writer) *Logger {
	terminal := isTerminal(output)
	return &Logger{
		output:   output,
		terminal: terminal,
		color:    terminal && colorAllowed(),
	}
}

// Warnf writes "xserial: warning: <message>".
func (l *Logger) Warnf(format string, args ...any) {
	l.write(WarnLevel, fmt.Sprintf(format, args...))
}

// Errorf writes "xserial: <message>".
func (l *Logger) Errorf(format string, args ...any) {
	l.write(ErrorLevel, fmt.Sprintf(format, args...))
}

func (l *Logger) write(level Level, message string) {
	if l == nil || l.output == nil {
		return
	}
	var line strings.Builder
	switch level {
	case WarnLevel:
		// GCC's warning color; yellow is hard to read on light themes.
		line.WriteString(Program + ": " + l.paint("warning:", "1;35") + " ")
	default:
		line.WriteString(l.paint(Program+":", "1;31") + " ")
	}
	line.WriteString(strings.TrimRight(message, "\r\n"))
	if l.terminal {
		line.WriteString("\r\n")
	} else {
		line.WriteByte('\n')
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = io.WriteString(l.output, line.String())
}

func (l *Logger) paint(text, sgr string) string {
	if !l.color {
		return text
	}
	return "\x1b[" + sgr + "m" + text + "\x1b[0m"
}

// Raw writes data exactly as provided, without log formatting.
func (l *Logger) Raw(data []byte) (int, error) {
	if l == nil || l.output == nil {
		return len(data), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.output.Write(data)
}

// Write makes Logger an io.Writer backed by Raw.
func (l *Logger) Write(data []byte) (int, error) {
	return l.Raw(data)
}

func isTerminal(output io.Writer) bool {
	file, ok := output.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
}

func colorAllowed() bool {
	return os.Getenv("NO_COLOR") == "" && !strings.EqualFold(os.Getenv("TERM"), "dumb")
}

func formatValue(value any) string {
	var s string
	switch value := value.(type) {
	case string:
		s = value
	case []byte:
		s = string(value)
	case error:
		s = value.Error()
	default:
		s = fmt.Sprint(value)
	}
	if needsQuoting(s) {
		return strconv.Quote(s)
	}
	return s
}

func needsQuoting(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r == '"' || r == '=' || r == '\\' || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}
