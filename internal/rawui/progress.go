package rawui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	session "github.com/zw-ou/xserial/internal/middleware"
	"golang.org/x/term"
)

type transferProgress struct {
	started      time.Time
	lastDraw     time.Time
	open         bool
	cursorHidden bool
}

func (p *transferProgress) render(w io.Writer, event session.YMODEMProgress) {
	now := time.Now()
	if p.started.IsZero() {
		p.started = now
	}
	if p.open && now.Sub(p.lastDraw) < 80*time.Millisecond && event.Written != event.Total {
		return
	}
	p.lastDraw = now
	width := 80
	if columns, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && columns > 0 {
		width = columns
	}
	prefix := ""
	if !p.cursorHidden && localTerminalEnabled() {
		prefix = "\x1b[?25l"
		p.cursorHidden = true
	}
	fmt.Fprintf(w, "%s\r\x1b[2K%s", prefix, p.view(event, now, width-1, localColorsEnabled()))
	p.open = true
}

const (
	progressBarMax = 32
	progressBarMin = 10
	// Reserved widths keep the bar length steady while speed and ETA text
	// change length between redraws.
	progressSpeedWidth = len("1024K/s")
	progressETAWidth   = len("eta 99h59m")
	progressNameMax    = 24
)

// view lays out "fw.bin  64% [=============>        ]  328K/512K  10K/s  eta 18s",
// as wget does. Optional fields are dropped (speed, ETA, name, amount) before
// the bar shrinks below a useful width; the layout depends only on the total
// and the terminal width, so the bar does not jitter between redraws. Only
// the secondary figures are dimmed, so the line follows the terminal theme.
func (p *transferProgress) view(event session.YMODEMProgress, now time.Time, width int, color bool) string {
	width = max(1, width)
	name := ""
	if event.Path != "" {
		name = ansi.Truncate(filepath.Base(event.Path), progressNameMax, "…")
	}
	known := event.Total > 0
	written := uint64(max(0, event.Written))

	amount, amountWidth := humanSize(written), 0
	if known {
		total := humanSize(uint64(event.Total))
		amount, amountWidth = amount+"/"+total, len("1024K/")+len(total)
	}
	speed, eta := "", ""
	if elapsed := now.Sub(p.started).Seconds(); elapsed >= 0.5 && written > 0 {
		rate := float64(written) / elapsed
		speed = humanSize(uint64(rate)) + "/s"
		if known && event.Total > event.Written {
			eta = "eta " + transferETA(time.Duration(float64(event.Total-event.Written)/rate*float64(time.Second)))
		}
	}

	type field struct {
		text    string
		reserve int
	}
	// Field order is display order; drop order is speed, ETA, name, amount.
	amountField, speedField, etaField := &field{amount, amountWidth}, &field{speed, progressSpeedWidth}, &field{eta, progressETAWidth}
	if !known {
		etaField.reserve = 0
	}
	details := []*field{amountField, speedField, etaField}
	showName := name != ""
	fixedWidth := func() int {
		n := 0
		if showName {
			n += ansi.StringWidth(name) + 2
		}
		if known {
			n += len("100% []")
		}
		for _, d := range details {
			if w := max(d.reserve, ansi.StringWidth(d.text)); w > 0 {
				n += 2 + w
			}
		}
		return n
	}
	fits := func() bool {
		if known {
			return width-fixedWidth() >= progressBarMin
		}
		return fixedWidth() <= width
	}
	for _, drop := range []func(){
		func() { *speedField = field{} },
		func() { *etaField = field{} },
		func() { showName = false },
		func() { *amountField = field{} },
	} {
		if fits() {
			break
		}
		drop()
	}

	var parts []string
	if showName {
		parts = append(parts, name)
	}
	if known {
		percent := min(1, max(0, float64(event.Written)/float64(event.Total)))
		gauge := fmt.Sprintf("%3.0f%%", percent*100)
		if barWidth := min(progressBarMax, width-fixedWidth()); barWidth >= progressBarMin {
			gauge += " [" + progressBar(percent, barWidth) + "]"
		}
		parts = append(parts, gauge)
	}
	var figures []string
	for _, d := range details {
		if d.text != "" {
			figures = append(figures, d.text)
		}
	}
	if len(figures) > 0 {
		text := strings.Join(figures, "  ")
		if color {
			text = "\x1b[2m" + text + "\x1b[0m"
		}
		parts = append(parts, text)
	}
	return ansi.Truncate(strings.Join(parts, "  "), width, "…")
}

// progressBar draws "=====>    " in plain ASCII, as wget does.
func progressBar(percent float64, width int) string {
	filled := int(percent * float64(width))
	if filled >= width {
		return strings.Repeat("=", width)
	}
	return strings.Repeat("=", filled) + ">" + strings.Repeat(" ", width-filled-1)
}

// transferETA keeps the estimate to two units: "18s", "8m50s", "1h25m".
func transferETA(d time.Duration) string {
	d = d.Round(time.Second)
	if d >= time.Hour {
		d = d.Round(time.Minute)
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return d.String()
}

// transferElapsed shows tenths below ten seconds: "2.3s", "18s", "1m5s".
func transferElapsed(d time.Duration) string {
	if d < 10*time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return transferETA(d)
}

// finish replaces the progress line with one transcript line.
func (p *transferProgress) finish(w io.Writer, event session.YMODEMFinished) {
	if p.open {
		fmt.Fprint(w, "\r\x1b[2K")
		p.open = false
	}
	switch {
	case errors.Is(event.Err, context.Canceled):
		printLocalLine(w, localNote(event.Direction+" canceled"))
	case event.Err != nil:
		printLocalLine(w, localError(fmt.Sprintf("%s failed: %v", event.Direction, event.Err)))
	default:
		var elapsed time.Duration
		if !p.started.IsZero() {
			elapsed = time.Since(p.started)
		}
		printLocalLine(w, localNote(formatYMODEMResult(event, elapsed)))
	}
	if p.cursorHidden {
		fmt.Fprint(w, "\x1b[?25h")
		p.cursorHidden = false
	}
}

// formatYMODEMResult writes "sent fw.bin: 16360 bytes in 2.3s (7.1K/s), crc32 5eb37fd3".
// The exact byte count matches what bootloaders usually print.
func formatYMODEMResult(event session.YMODEMFinished, elapsed time.Duration) string {
	action := "sent"
	if event.Direction == "download" {
		action = "received"
	}
	result := fmt.Sprintf("%s %s: %d bytes", action, filepath.Base(event.Path), event.Bytes)
	if elapsed > 0 {
		result += fmt.Sprintf(" in %s (%s/s)", transferElapsed(elapsed), humanSize(uint64(float64(event.Bytes)/elapsed.Seconds())))
	}
	result += fmt.Sprintf(", crc32 %08x", event.CRC32)
	switch event.RetriedFrames {
	case 0:
	case 1:
		result += ", 1 retry"
	default:
		result += fmt.Sprintf(", %d retries", event.RetriedFrames)
	}
	return result
}

func (p *transferProgress) endLine(w io.Writer) {
	if p.open {
		fmt.Fprint(w, "\r\n")
		p.open = false
	}
	if p.cursorHidden {
		fmt.Fprint(w, "\x1b[?25h")
		p.cursorHidden = false
	}
}
