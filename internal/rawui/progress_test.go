package rawui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	session "github.com/zw-ou/xserial/internal/middleware"
)

func TestTransferProgressLayout(t *testing.T) {
	now := time.Now()
	p := transferProgress{started: now.Add(-32 * time.Second)}
	event := session.YMODEMProgress{Direction: "upload", Path: "/tmp/firmware.bin", Written: 328 * 1024, Total: 512 * 1024}
	for _, width := range []int{100, 79, 59, 39, 19} {
		line := p.view(event, now, width, false)
		if ansi.StringWidth(line) > width || !strings.Contains(line, "64%") {
			t.Fatalf("width %d: %q", width, line)
		}
		if width >= 39 && !strings.Contains(line, "=>") {
			t.Fatalf("width %d dropped the bar: %q", width, line)
		}
		t.Logf("width %d: %s", width, line)
	}
	want := "firmware.bin   64% [====================>           ]  328K/512K  11K/s  eta 18s"
	if full := ansi.Strip(p.view(event, now, 100, true)); full != want {
		t.Fatalf("view = %q, want %q", full, want)
	}
	// Only the figures are styled, and only as dim, so the line follows the
	// terminal theme.
	if colored := p.view(event, now, 100, true); !strings.Contains(colored, "\x1b[2m328K/512K") || strings.Count(colored, "\x1b[") != 2 {
		t.Fatalf("colored view: %q", colored)
	}
	event.Written = event.Total
	if line := p.view(event, now, 100, false); !strings.Contains(line, "100% [================================]") || strings.Contains(line, "eta") {
		t.Fatalf("data complete before protocol result: %q", line)
	}
}

func TestTransferProgressBarLengthIsStable(t *testing.T) {
	now := time.Now()
	event := session.YMODEMProgress{Direction: "upload", Path: "fw.bin", Written: 1024, Total: 512 * 1024}
	barLen := func(started time.Time) int {
		p := transferProgress{started: started}
		line := p.view(event, now, 80, false)
		return strings.Index(line, "]") - strings.Index(line, "[")
	}
	// No speed yet versus a multi-hour ETA must not change the bar.
	if a, b := barLen(now), barLen(now.Add(-10*time.Second)); a != b {
		t.Fatalf("bar length changed between redraws: %d vs %d", a, b)
	}
}

func TestTransferProgressUnknownTotal(t *testing.T) {
	now := time.Now()
	p := transferProgress{started: now.Add(-2 * time.Second)}
	event := session.YMODEMProgress{Direction: "download", Written: 4096}
	line := ansi.Strip(p.view(event, now, 80, false))
	if line != "4.0K  2.0K/s" {
		t.Fatalf("line: %q", line)
	}
}

func TestProgressBarASCII(t *testing.T) {
	for _, tc := range []struct {
		percent float64
		want    string
	}{
		{0, ">         "},
		{0.25, "==>       "},
		{0.99, "=========>"},
		{1, "=========="},
	} {
		if got := progressBar(tc.percent, 10); got != tc.want {
			t.Fatalf("progressBar(%v) = %q, want %q", tc.percent, got, tc.want)
		}
	}
}

func TestYMODEMResultLine(t *testing.T) {
	event := session.YMODEMFinished{Direction: "upload", Path: "out/PL9X_Bootloader.bin", Bytes: 16360, CRC32: 0x5eb37fd3}
	if got, want := formatYMODEMResult(event, 2300*time.Millisecond), "sent PL9X_Bootloader.bin: 16360 bytes in 2.3s (7.0K/s), crc32 5eb37fd3"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	event.Direction, event.RetriedFrames = "download", 1
	if got, want := formatYMODEMResult(event, 0), "received PL9X_Bootloader.bin: 16360 bytes, crc32 5eb37fd3, 1 retry"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestTransferProgressFailureReplacesFullBar(t *testing.T) {
	p := transferProgress{open: true}
	var out bytes.Buffer
	p.finish(&out, session.YMODEMFinished{Direction: "upload", Err: errors.New("final ACK timeout")})
	if got := out.String(); got != "\r\x1b[2Kxserial: upload failed: final ACK timeout\r\n" || p.open {
		t.Fatalf("finish output: %q, open: %v", got, p.open)
	}
}

func TestTransferProgressCursorRestore(t *testing.T) {
	var out bytes.Buffer
	p := transferProgress{open: true, cursorHidden: true}
	p.finish(&out, session.YMODEMFinished{Direction: "upload", Path: "fw.bin", Bytes: 1024})
	if !strings.Contains(out.String(), "\x1b[?25h") || p.cursorHidden {
		t.Fatalf("finish did not restore cursor: out=%q hidden=%v", out.String(), p.cursorHidden)
	}

	out.Reset()
	p.finish(&out, session.YMODEMFinished{Direction: "upload", Path: "fw.bin", Bytes: 1024})
	if strings.Contains(out.String(), "\x1b[?25h") {
		t.Fatalf("finish emitted extra cursor restore: %q", out.String())
	}

	out.Reset()
	p = transferProgress{open: true, cursorHidden: true}
	p.endLine(&out)
	if !strings.Contains(out.String(), "\x1b[?25h") || p.cursorHidden || p.open {
		t.Fatalf("endLine did not restore cursor: out=%q hidden=%v open=%v", out.String(), p.cursorHidden, p.open)
	}

	out.Reset()
	p.endLine(&out)
	if strings.Contains(out.String(), "\x1b[?25h") {
		t.Fatalf("endLine emitted extra cursor restore: %q", out.String())
	}
}
