package logging

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestLoggerFormatsEventsAndPreservesRawLocalOutput(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output)
	logger.Warn("session.warning", "detail", "first\nsecond")
	logger.Error("session.failed", "error", "device disconnected")
	raw := []byte("\r\x1b[2Kprogress")
	if n, err := logger.Write(raw); err != nil || n != len(raw) {
		t.Fatalf("Write() = %d, %v", n, err)
	}
	got := output.String()
	if !strings.Contains(got, "WARN  session.warning detail=\"first\\nsecond\"\r\n") ||
		!strings.Contains(got, "ERROR session.failed error=\"device disconnected\"\r\n") ||
		strings.Contains(got, "[WARN]") || strings.Contains(got, "[ERROR]") ||
		strings.Count(got, "\n") != 2 || !bytes.HasSuffix(output.Bytes(), raw) {
		t.Fatalf("output = %q", got)
	}
}

func TestTextFormatterAlignmentQuotingAndColor(t *testing.T) {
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
			want: "14:35:42.123 INFO  mcp.ymodem action=upload path=/tmp/fw.bin bytes=128 ok=true result=completed\r\n",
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
			want: "14:35:42.123 WARN  session.warn empty=\"\" space=\"two words\" quote=\"a\\\"b\" eq=\"k=v\" slash=\"a\\\\b\" ctrl=\"a\\nb\" raw=\"\\xff\\xfe\"\r\n",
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
			want: "14:35:42.123 ERROR session.failed dangling=<missing>\r\n",
		},
		{
			name:      "color wraps timestamp and level without padding",
			formatter: TextFormatter{Color: true},
			entry: Entry{
				Time:    ts,
				Level:   InfoLevel,
				Message: "mcp.started",
			},
			want: "\x1b[2m14:35:42.123\x1b[0m \x1b[32mINFO\x1b[0m  mcp.started\r\n",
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
