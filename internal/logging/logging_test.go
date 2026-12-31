package logging

import (
	"bytes"
	"testing"
	"time"
)

func TestLoggerWritesGNUStyleDiagnosticsAndRawLocalOutput(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output)
	logger.Warnf("YMODEM block %d: %s, attempt %d", 3, "NAK", 2)
	logger.Errorf("%s: %v", "/dev/ttyUSB0", "no such file or directory\n")
	raw := []byte("\r\x1b[2Kprogress")
	if n, err := logger.Write(raw); err != nil || n != len(raw) {
		t.Fatalf("Write() = %d, %v", n, err)
	}
	// A pipe or file gets plain newlines and no color.
	want := "xserial: warning: YMODEM block 3: NAK, attempt 2\n" +
		"xserial: /dev/ttyUSB0: no such file or directory\n" +
		string(raw)
	if got := output.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestLoggerEndsTerminalLinesWithCarriageReturn(t *testing.T) {
	var output bytes.Buffer
	logger := &Logger{output: &output, terminal: true, color: true}
	logger.Warnf("slow")
	logger.Errorf("failed")
	want := "xserial: \x1b[1;35mwarning:\x1b[0m slow\r\n" +
		"\x1b[1;31mxserial:\x1b[0m failed\r\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestNilLoggerDiscardsOutput(t *testing.T) {
	var logger *Logger
	logger.Warnf("ignored")
	if n, err := logger.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("Write() = %d, %v", n, err)
	}
}

func TestTextFormatterWritesLogfmtLines(t *testing.T) {
	ts := time.Date(2026, 10, 1, 14, 35, 42, 123*1e6, time.UTC)

	tests := []struct {
		name      string
		formatter TextFormatter
		entry     Entry
		want      string
	}{
		{
			name:      "info alignment and unquoted tokens",
			formatter: TextFormatter{},
			entry: Entry{
				Time:    ts,
				Level:   InfoLevel,
				Message: "mcp.ymodem",
				Fields:  []any{"action", "upload", "path", "/tmp/fw.bin", "bytes", 128, "ok", true, "result", "completed"},
			},
			want: "14:35:42.123 INFO  mcp.ymodem action=upload path=/tmp/fw.bin bytes=128 ok=true result=completed\n",
		},
		{
			name:      "warn alignment and smart quoting",
			formatter: TextFormatter{},
			entry: Entry{
				Time:    ts,
				Level:   WarnLevel,
				Message: "session.warn",
				Fields: []any{
					"empty", "",
					"space", "two words",
					"quote", `a"b`,
					"eq", "k=v",
					"slash", `a\b`,
					"ctrl", "a\nb",
					"raw", []byte{0xff, 0xfe},
				},
			},
			want: "14:35:42.123 WARN  session.warn empty=\"\" space=\"two words\" quote=\"a\\\"b\" eq=\"k=v\" slash=\"a\\\\b\" ctrl=\"a\\nb\" raw=\"\\xff\\xfe\"\n",
		},
		{
			name:      "error alignment and missing trailing value",
			formatter: TextFormatter{},
			entry: Entry{
				Time:    ts,
				Level:   ErrorLevel,
				Message: "session.failed",
				Fields:  []any{"dangling"},
			},
			want: "14:35:42.123 ERROR session.failed dangling=<missing>\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(tc.formatter.Format(tc.entry))
			if got != tc.want {
				t.Fatalf("Format() = %q, want %q", got, tc.want)
			}
		})
	}
}
