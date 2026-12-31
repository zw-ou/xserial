package rawui

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	session "github.com/zw-ou/xserial/internal/middleware"
	"golang.org/x/term"
)

// StatusBar shares one output lock between device data, local messages and the
// bottom row. It only activates when stdout and stderr are the same terminal.
type StatusBar struct {
	Output        io.Writer
	Local         io.Writer
	mu            sync.Mutex
	dst           io.Writer
	size          func() (int, int, error)
	parser        *ansi.Parser
	started       bool
	active        bool
	tmux          bool
	width, height int
	lastLine      string
	cfg           session.ConnectionConfig
	state         string
	mode          inputState
	color         bool
	traffic       func() (tx, rx uint64)
	tx, rx        uint64
	search        statusSearch
}

type statusSearch struct {
	activeQuery string
	input       string
	cursor      int
}

func NewStatusBar(output, local *os.File, traffic func() (tx, rx uint64)) *StatusBar {
	b := &StatusBar{dst: local, traffic: traffic, color: localColorsEnabled(), parser: ansi.NewParser(), tmux: os.Getenv("TMUX") != ""}
	b.parser.SetDataSize(1) // Only the parser state is needed, not OSC/DCS payloads.
	b.Output = &statusWriter{bar: b, file: output}
	b.Local = &statusWriter{bar: b, file: local}
	outInfo, outErr := output.Stat()
	localInfo, localErr := local.Stat()
	if outErr == nil && localErr == nil && os.SameFile(outInfo, localInfo) &&
		term.IsTerminal(int(output.Fd())) && term.IsTerminal(int(local.Fd())) && !strings.EqualFold(os.Getenv("TERM"), "dumb") {
		b.size = func() (int, int, error) { return term.GetSize(int(local.Fd())) }
	}
	return b
}

type statusWriter struct {
	bar  *StatusBar
	file *os.File
}

func (w *statusWriter) Fd() uintptr { return w.file.Fd() }
func (w *statusWriter) Write(data []byte) (int, error) {
	b := w.bar
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started {
		return w.file.Write(data)
	}
	// A resize can reset the scroll region before the refresh timer fires.
	if err := b.resizeLocked(); err != nil {
		return 0, err
	}
	n, err := w.file.Write(data)
	for _, c := range data[:n] {
		b.parser.Advance(c)
	}
	if err == nil {
		err = b.drawLocked()
	}
	return n, err
}

func (b *StatusBar) start(cfg session.ConnectionConfig) error {
	if b == nil || b.size == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.started = true
	b.cfg, b.state = cfg, "Connected"
	b.sampleTraffic()
	return b.drawLocked()
}

// refresh also detects size changes on platforms without SIGWINCH.
func (b *StatusBar) refresh() (bool, error) {
	if b == nil || b.size == nil {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sampleTraffic()
	oldWidth, oldHeight := b.width, b.height
	if err := b.drawLocked(); err != nil {
		return false, err
	}
	return oldWidth != b.width || oldHeight != b.height, nil
}

func (b *StatusBar) resizeLocked() error {
	if b.size == nil || b.parser.State() != parser.GroundState {
		return nil
	}
	width, height, err := b.size()
	if err != nil {
		return err
	}
	if width == b.width && height == b.height {
		return nil
	}
	var control strings.Builder
	control.WriteString("\x1b7")
	if b.active {
		lastRow, rows := min(b.height, height), 1
		if b.tmux {
			switch {
			case height < b.height:
				// tmux removes the row below the content cursor when shrinking.
				rows = 0
			case height == b.height && width > 0 && width < b.width:
				// Width reflow splits even unwrapped lines and keeps the footer
				// at the bottom. Clear its entire old footprint before redrawing.
				rows += strings.Count(ansi.Hardwrap(b.lastLine, width, true), "\n")
			}
		}
		for row := max(1, lastRow-rows+1); row <= lastRow; row++ {
			fmt.Fprintf(&control, "\x1b[%d;1H\x1b[0m\x1b[2K", row)
		}
	}
	b.width, b.height = width, height
	b.active = width >= 12 && height >= 3
	// Changing margins homes the cursor, so restore it before reserving the row.
	control.WriteString("\x1b[r\x1b8")
	if b.active {
		// IND followed by RI preserves an interior cursor. At the last row it
		// scrolls once and leaves the cursor above the new status row.
		control.WriteString("\x1bD\x1bM\x1b7")
		fmt.Fprintf(&control, "\x1b[1;%dr\x1b8", height-1)
	}
	_, err = io.WriteString(b.dst, control.String())
	return err
}

func (b *StatusBar) clear() (bool, error) {
	if b == nil {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started {
		return false, nil
	}
	prefix := ""
	if b.parser.State() != parser.GroundState {
		prefix = "\x18"
		b.parser.Reset()
	}
	if err := b.resizeLocked(); err != nil {
		return false, err
	}
	if !b.active {
		_, err := io.WriteString(b.dst, prefix+"\x1b[0m\x1b[2J\x1b[3J\x1b[H")
		return true, err
	}
	line := b.view()
	_, err := fmt.Fprintf(b.dst, "%s\x1b[0m\x1b[2J\x1b[3J\x1b[1;%dr\x1b[H\x1b7\x1b[%d;1H\x1b[0m\x1b[2K%s\x1b8",
		prefix, b.height-1, b.height, line)
	if err == nil {
		b.lastLine = line
	}
	return true, err
}

func (b *StatusBar) close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.started = false
	if !b.active {
		return nil
	}
	b.active = false
	// Cancel a possible unfinished device escape before restoring the terminal.
	_, err := fmt.Fprintf(b.dst, "\x18\x1b7\x1b[0m\x1b[r\x1b[%d;1H\x1b[2K\x1b8", b.height)
	return err
}

func (b *StatusBar) update(state string, mode inputState) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if state != "" {
		b.state = state
	}
	b.mode = mode
}

// setMode changes the input mode and redraws at once, so a pending prefix key
// shows without waiting for the refresh timer.
func (b *StatusBar) setMode(mode inputState) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.mode == mode {
		return nil
	}
	b.mode = mode
	if !b.started {
		return nil
	}
	return b.drawLocked()
}

func (b *StatusBar) isActive() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active
}

func (b *StatusBar) setSearch(mode inputState, search statusSearch) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mode = mode
	b.search = search
	if !b.started {
		return nil
	}
	return b.drawLocked()
}

func (b *StatusBar) drawLocked() error {
	if b.parser.State() != parser.GroundState {
		return nil
	}
	if err := b.resizeLocked(); err != nil {
		return err
	}
	if !b.active {
		return nil
	}
	line := b.view()
	_, err := fmt.Fprintf(b.dst, "\x1b7\x1b[%d;1H\x1b[0m\x1b[2K%s\x1b8", b.height, line)
	if err == nil {
		b.lastLine = line
	}
	return err
}

// view lays out "cu.usbserial-1110 115200 8N1  rx 34K tx 1.2K    <C-p> h help".
// The connection state appears only when it is not connected. While the prefix
// key waits for its command, a reverse-video "<C-p>" leads the line, as tmux
// marks a pending prefix. As the terminal narrows, traffic goes first, then
// the hint, then the port name is truncated.
func (b *StatusBar) view() string {
	width := max(1, b.width-1)
	if b.mode == inputSearch {
		return b.searchView(width)
	}
	port := filepath.Base(sanitizeSingleLine(b.cfg.PortName))
	prefix := ""
	if b.mode == inputAfterPrefix {
		prefix = prefixIndicator
	}
	parity := "N"
	if b.cfg.Parity != "" {
		parity = strings.ToUpper(b.cfg.Parity[:1])
	}
	settings := fmt.Sprintf(" %d %d%s%s", b.cfg.BaudRate, b.cfg.DataBits, parity, b.cfg.StopBits)
	state, stateColor := "", ""
	switch b.state {
	case "Reconnecting":
		state, stateColor = " reconnecting", "33"
	case "Disconnected":
		state, stateColor = " disconnected", "31"
	}
	traffic := ""
	if b.traffic != nil {
		traffic = "  rx " + humanSize(b.rx) + " tx " + humanSize(b.tx)
	}

	right, compact, rightColor := b.hint()
	if query := sanitizeSingleLine(b.search.activeQuery); query != "" {
		right, compact, rightColor = "/"+query, "/"+ansi.Truncate(query, max(4, width/4), "…"), "1;33"
	}
	essential := ansi.StringWidth(prefix + port + settings + state)
	fits := func(right, traffic string) bool {
		used := essential + ansi.StringWidth(traffic)
		if right != "" {
			used += 2 + ansi.StringWidth(right)
		}
		return used <= width
	}
	switch {
	case fits(right, traffic):
	case fits(right, ""):
		traffic = ""
	case fits(compact, ""):
		right, traffic = compact, ""
	default:
		right, traffic = "", ""
	}
	port = ansi.Truncate(port, max(1, width-ansi.StringWidth(prefix+settings+state)), "…")
	left := ansi.Truncate(prefix+port+settings+state+traffic, width, "…")
	styled := left
	if b.color {
		if prefix != "" {
			prefix = b.paint(prefixIndicator[:len(prefixIndicator)-1], "7") + " "
		}
		styled = ansi.Truncate(prefix+b.paint(port, "1")+b.paint(settings, "2")+b.paint(state, stateColor)+b.paint(traffic, "2"), width, "…")
	}
	if right == "" {
		return styled
	}
	gap := strings.Repeat(" ", max(2, width-ansi.StringWidth(left)-ansi.StringWidth(right)))
	return styled + gap + b.paint(right, rightColor)
}

// prefixIndicator leads the status line while the prefix key is pending.
const prefixIndicator = "<C-p> "

// paint wraps text in an SGR sequence. Plain ANSI attributes follow the
// terminal's own palette.
func (b *StatusBar) paint(text, sgr string) string {
	if !b.color || text == "" || sgr == "" {
		return text
	}
	return "\x1b[" + sgr + "m" + text + "\x1b[0m"
}

// humanSize formats a byte count like "ls -h": 512, 1.2K, 34K, 5.6M.
func humanSize(n uint64) string {
	if n < 1024 {
		return strconv.FormatUint(n, 10)
	}
	value := float64(n)
	for _, unit := range []string{"K", "M", "G", "T"} {
		value /= 1024
		if value < 1024 || unit == "T" {
			if value < 10 {
				return strconv.FormatFloat(math.Ceil(value*10)/10, 'f', 1, 64) + unit
			}
			return strconv.FormatFloat(math.Ceil(value), 'f', 0, 64) + unit
		}
	}
	return ""
}

func sanitizeSingleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func (b *StatusBar) searchView(width int) string {
	const (
		fullHint    = "Enter apply  <C-c> clear  Esc cancel"
		compactHint = "Enter  Esc"
	)
	right := fullHint
	if width < ansi.StringWidth(right)+14 {
		right = compactHint
	}
	if width < ansi.StringWidth(right)+10 {
		right = ""
	}
	avail := width
	if right != "" {
		avail -= ansi.StringWidth(right) + 2
	}
	room := max(1, avail-1)
	runes := []rune(sanitizeSingleLine(b.search.input))
	cursor := max(0, min(b.search.cursor, len(runes)))

	textRoom := max(0, room-1)
	start := 0
	for start < cursor && ansi.StringWidth(string(runes[start:cursor])) > textRoom {
		start++
	}
	before := string(runes[start:cursor])
	after := ansi.Truncate(string(runes[cursor:]), max(0, textRoom-ansi.StringWidth(before)), "")
	left := "/" + before + "▏" + after
	gap := ""
	if right != "" {
		gap = strings.Repeat(" ", max(2, width-ansi.StringWidth(left)-ansi.StringWidth(right)))
	}
	if !b.color {
		return left + gap + right
	}
	return "/" + before + b.paint("▏", "1;33") + after + gap + b.paint(right, "2")
}

// hint returns the full and compact key hint for the input mode, and its SGR.
func (b *StatusBar) hint() (string, string, string) {
	switch b.mode {
	case inputYMODEMUploadPath:
		return "Tab complete  Enter send  Esc cancel", "Enter send  Esc cancel", "2"
	case inputYMODEMTransfer:
		return "Esc cancel", "Esc cancel", "2"
	case inputCancellingTransfer:
		return "canceling…", "canceling…", "2"
	case inputAfterPrefix:
		// The prefix is already pressed; name the next key only.
		return "h help", "h", "2"
	}
	return "<C-p> h help", "<C-p> h", "2"
}

// sampleTraffic runs on the 200 ms refresh timer, independently of terminal
// writes.
func (b *StatusBar) sampleTraffic() {
	if b.traffic == nil {
		return
	}
	b.tx, b.rx = b.traffic()
}
