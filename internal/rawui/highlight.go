package rawui

import (
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/zw-ou/xserial/internal/iox"
)

const (
	// Reverse video marks matches as less does. It swaps the terminal's own
	// foreground and background, so it reads on light and dark themes and
	// needs no color.
	highlightSeq       = "\x1b[7m"
	maxTrackedSGRBytes = 256
	resetSGRSeq        = "\x1b[0m"
)

type highlightRune struct {
	raw   []byte
	lower rune
}

// highlightWriter highlights case-insensitive literal matches in streaming
// device output while keeping ANSI/VT escape sequences and SGR colors intact.
// It is owned exclusively by Frontend.Run's event loop goroutine.
type highlightWriter struct {
	dst         io.Writer
	parser      *ansi.Parser
	queryLower  []rune
	pending     []highlightRune
	startSeq    string
	activeSGR   string
	escBuf      []byte
	out         []byte
	passthrough bool
}

func newHighlightWriter(dst io.Writer) *highlightWriter {
	seq := highlightSeq
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		seq = ""
	}
	return newHighlightWriterWithStyle(dst, seq)
}

func newHighlightWriterWithStyle(dst io.Writer, startSeq string) *highlightWriter {
	w := &highlightWriter{
		dst:      dst,
		parser:   ansi.NewParser(),
		startSeq: startSeq,
	}
	w.parser.SetDataSize(1)
	w.parser.SetHandler(ansi.Handler{
		Print:     w.print,
		Execute:   w.control,
		HandleCsi: w.csi,
	})
	return w
}

func (w *highlightWriter) HasPending() bool {
	return len(w.pending) > 0
}

func (w *highlightWriter) ResetDisplay() {
	w.pending = w.pending[:0]
	w.escBuf = w.escBuf[:0]
	w.activeSGR = ""
	w.parser.Reset()
}

func (w *highlightWriter) SetQuery(query string) error {
	if err := w.Flush(); err != nil {
		return err
	}
	if query == "" {
		w.queryLower = nil
		return nil
	}
	w.queryLower = []rune(strings.ToLower(query))
	return nil
}

func (w *highlightWriter) Flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	w.out = w.out[:0]
	w.flushPendingToOut()
	return iox.WriteFull(w.dst, w.out)
}

func (w *highlightWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if len(w.queryLower) == 0 || w.startSeq == "" {
		// Keep activeSGR accurate across chunks without altering pass-through bytes.
		for _, b := range data {
			w.advanceEscapeTracking(b)
			w.parser.Advance(b)
		}
		if err := iox.WriteFull(w.dst, data); err != nil {
			return 0, err
		}
		return len(data), nil
	}

	w.out = w.out[:0]
	for _, b := range data {
		state := w.parser.State()
		if state == parser.GroundState && (b == 0x1b || (b >= 0x80 && b <= 0x9f)) {
			w.flushPendingToOut()
		}
		w.advanceEscapeTracking(b)
		w.passthrough = state != parser.Utf8State && !(state == parser.GroundState && b >= 0xc2 && b <= 0xf4)
		w.parser.Advance(b)
		if w.passthrough {
			w.out = append(w.out, b)
		}
	}
	if len(w.out) > 0 {
		if err := iox.WriteFull(w.dst, w.out); err != nil {
			return 0, err
		}
	}
	return len(data), nil
}

func (w *highlightWriter) advanceEscapeTracking(b byte) {
	state := w.parser.State()
	if b == 0x1b {
		w.escBuf = append(w.escBuf[:0], b)
		return
	}
	if state != parser.GroundState && state != parser.Utf8State {
		if len(w.escBuf) < maxTrackedSGRBytes {
			w.escBuf = append(w.escBuf, b)
		}
	} else if len(w.escBuf) > 0 {
		w.escBuf = w.escBuf[:0]
	}
}

func (w *highlightWriter) print(r rune) {
	if len(w.queryLower) == 0 || w.startSeq == "" {
		return
	}
	w.passthrough = false
	var buf [utf8.UTFMax]byte
	n := utf8.EncodeRune(buf[:], r)
	raw := append([]byte(nil), buf[:n]...)
	w.pending = append(w.pending, highlightRune{
		raw:   raw,
		lower: unicode.ToLower(r),
	})

	for len(w.pending) > 0 && !w.pendingMatchesPrefix() {
		w.out = append(w.out, w.pending[0].raw...)
		w.pending = w.pending[1:]
	}

	if len(w.pending) == len(w.queryLower) {
		w.out = append(w.out, w.startSeq...)
		for _, item := range w.pending {
			w.out = append(w.out, item.raw...)
		}
		w.out = append(w.out, resetSGRSeq...)
		if w.activeSGR != "" {
			w.out = append(w.out, w.activeSGR...)
		}
		w.pending = w.pending[:0]
	}
}

func (w *highlightWriter) control(b byte) {
	if len(w.queryLower) == 0 || w.startSeq == "" {
		return
	}
	w.passthrough = false
	w.flushPendingToOut()
	w.out = append(w.out, b)
}

func (w *highlightWriter) csi(cmd ansi.Cmd, _ ansi.Params) {
	if cmd == 'm' && len(w.escBuf) >= 3 && w.escBuf[0] == 0x1b && w.escBuf[1] == '[' {
		w.applySGR(string(w.escBuf))
	}
}

func (w *highlightWriter) applySGR(seq string) {
	if !strings.HasPrefix(seq, "\x1b[") || !strings.HasSuffix(seq, "m") {
		return
	}
	body := seq[2 : len(seq)-1]
	switch {
	case body == "", body == "0":
		w.activeSGR = ""
	case strings.HasPrefix(body, "0;"):
		w.activeSGR = "\x1b[" + body[2:] + "m"
	default:
		if len(w.activeSGR)+len(seq) <= maxTrackedSGRBytes {
			w.activeSGR += seq
		}
	}
}

func (w *highlightWriter) pendingMatchesPrefix() bool {
	if len(w.pending) > len(w.queryLower) {
		return false
	}
	for i, item := range w.pending {
		if item.lower != w.queryLower[i] {
			return false
		}
	}
	return true
}

func (w *highlightWriter) flushPendingToOut() {
	for _, item := range w.pending {
		w.out = append(w.out, item.raw...)
	}
	w.pending = w.pending[:0]
}
