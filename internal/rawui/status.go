package rawui

import (
	"cmp"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	session "github.com/ZhiWei-Ou/xserial/internal/middleware"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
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
	tipIndex      int
	tipChanged    time.Time
	tipHidden     bool
	tipDuration   time.Duration
	color         bool
	traffic       func() (tx, rx uint64)
	samples       []trafficSample
	tx, rx        uint64
	rate          float64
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
	b.sampleTraffic(time.Now())
	return b.drawLocked()
}

// refresh also detects size changes on platforms without SIGWINCH.
func (b *StatusBar) refresh() (bool, error) {
	if b == nil || b.size == nil {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sampleTraffic(time.Now())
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
	line := b.view(time.Now())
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
	line := b.view(time.Now())
	_, err := fmt.Fprintf(b.dst, "\x1b7\x1b[%d;1H\x1b[0m\x1b[2K%s\x1b8", b.height, line)
	if err == nil {
		b.lastLine = line
	}
	return err
}

func (b *StatusBar) view(now time.Time) string {
	width := max(1, b.width-1)
	if b.mode == inputSearch {
		return b.searchView(width)
	}
	port := sanitizeSingleLine(b.cfg.PortName)
	parity := "N"
	if b.cfg.Parity != "" {
		parity = strings.ToUpper(b.cfg.Parity[:1])
	}
	settings := fmt.Sprintf("/%d/%d%s%s", b.cfg.BaudRate, b.cfg.DataBits, parity, b.cfg.StopBits)
	port = filepath.Base(port)
	statusColor, statusText := localSuccessColor, "up"
	switch b.state {
	case "Reconnecting":
		statusColor, statusText = localWarningColor, "retry"
	case "Disconnected":
		statusColor, statusText = localErrorColor, "down"
	}
	indicator := "* "
	if !b.color {
		indicator += "[" + statusText + "] "
	}
	indicatorWidth := ansi.StringWidth(indicator)
	activeQuery := sanitizeSingleLine(b.search.activeQuery)
	var right, compact string
	if activeQuery != "" {
		right = "/" + activeQuery + " · <C-p> /"
		compact = "/" + ansi.Truncate(activeQuery, max(4, width/4), "…")
	} else {
		right, compact = b.tip(now)
	}
	available := width
	if right != "" {
		available -= ansi.StringWidth(right) + 3
		if available-indicatorWidth-ansi.StringWidth(settings) < 8 {
			right = compact
			available = width - ansi.StringWidth(right) - 3
		}
		if available-indicatorWidth-ansi.StringWidth(settings) < 4 {
			right = ""
			available = width
		}
	}
	runtime := ""
	if b.traffic != nil {
		runtime = fmt.Sprintf(" · TX %s · RX %s · %s/s",
			transferSize(float64(b.tx)), transferSize(float64(b.rx)), transferSize(b.rate))
		if indicatorWidth+ansi.StringWidth(port+settings+runtime) > available {
			runtime = ""
		}
	}
	port = ansi.Truncate(port, max(1, available-indicatorWidth-ansi.StringWidth(settings+runtime)), "…")
	left := ansi.Truncate(indicator+port+settings+runtime, available, "…")
	gap := ""
	if right != "" {
		gap = strings.Repeat(" ", max(3, width-ansi.StringWidth(left)-ansi.StringWidth(right)))
	}
	if !b.color {
		return left + gap + right
	}
	// The port name leads; serial settings and traffic recede toward the tip.
	indicator = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColor)).Render("*") + " "
	port = lipgloss.NewStyle().Foreground(lipgloss.Color("#E5E7EB")).Bold(true).Render(port)
	settings = lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8")).Render(settings)
	muted := lipgloss.NewStyle().Foreground(lipgloss.Color("#808080"))
	if runtime != "" {
		runtime = muted.Render(runtime)
	}
	left = ansi.Truncate(indicator+port+settings+runtime, available, "…")
	if activeQuery != "" && right != "" {
		badge, hint, hasHint := strings.Cut(right, " · ")
		styledRight := lipgloss.NewStyle().Foreground(lipgloss.Color(localWarningColor)).Bold(true).Render(badge)
		if hasHint {
			styledRight += muted.Render(" · " + hint)
		}
		return left + gap + styledRight
	}
	return left + gap + muted.Render(right)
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
		fullHint    = "Enter apply · <C-c> clear · Esc cancel"
		compactHint = "Enter · Esc"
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
		avail -= ansi.StringWidth(right) + 3
	}
	room := max(1, avail-2)
	runes := []rune(sanitizeSingleLine(b.search.input))
	cursor := max(0, min(b.search.cursor, len(runes)))

	textRoom := max(0, room-1)
	start := 0
	for start < cursor && ansi.StringWidth(string(runes[start:cursor])) > textRoom {
		start++
	}
	before := string(runes[start:cursor])
	after := ansi.Truncate(string(runes[cursor:]), max(0, textRoom-ansi.StringWidth(before)), "")
	leftPlain := "/ " + before + "▏" + after
	var leftStyled string
	if b.color {
		prefix := lipgloss.NewStyle().Foreground(lipgloss.Color(localWarningColor)).Bold(true).Render("/ ")
		queryStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E5E7EB"))
		cursorStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(localWarningColor)).Bold(true)
		leftStyled = prefix + queryStyle.Render(before) + cursorStyle.Render("▏") + queryStyle.Render(after)
	}

	gap := ""
	if right != "" {
		gap = strings.Repeat(" ", max(3, width-ansi.StringWidth(leftPlain)-ansi.StringWidth(right)))
	}
	if !b.color {
		return leftPlain + gap + right
	}
	muted := lipgloss.NewStyle().Foreground(lipgloss.Color("#808080"))
	return leftStyled + gap + muted.Render(right)
}

var normalTips = []string{
	"<C-p> / search highlight",
	"<C-p> l clear screen",
	"<C-p> h help",
	"<C-p> i port info",
	"<C-p> <C-u> upload file",
	"<C-p> <C-d> receive file",
	"<C-p> q quit",
}

const (
	tipVisibleDuration = 8 * time.Second
	tipHiddenChance    = 0.4
	tipHiddenMin       = 5 * time.Second
	tipHiddenMax       = 20 * time.Second
)

// Tips change slowly and never repeat immediately, regardless of output rate.
func (b *StatusBar) tip(now time.Time) (string, string) {
	switch b.mode {
	case inputYMODEMUploadPath:
		return "Tab/↑↓ complete · <C-c> clear · Enter send · Esc cancel", "Tab · <C-c> clear · Enter send · Esc cancel"
	case inputYMODEMTransfer:
		return "Esc cancel transfer", "Esc cancel"
	case inputCancellingTransfer:
		return "Canceling transfer…", "Canceling…"
	}
	if b.tipChanged.IsZero() {
		b.tipIndex = rand.IntN(len(normalTips))
		b.tipChanged, b.tipDuration = now, tipVisibleDuration
	} else if now.Sub(b.tipChanged) >= cmp.Or(b.tipDuration, tipVisibleDuration) {
		// Some periods stay quiet for a random while so tips feel occasional.
		b.tipChanged, b.tipHidden = now, rand.Float64() < tipHiddenChance
		if b.tipHidden {
			b.tipDuration = tipHiddenMin + rand.N(tipHiddenMax-tipHiddenMin)
		} else {
			b.tipDuration = tipVisibleDuration
			b.tipIndex = (b.tipIndex + 1 + rand.IntN(len(normalTips)-1)) % len(normalTips)
		}
	}
	if b.tipHidden {
		return "", ""
	}
	return normalTips[b.tipIndex], normalTips[b.tipIndex]
}

type trafficSample struct {
	at    time.Time
	total uint64
}

// sampleTraffic runs on the 200 ms refresh timer, independently of terminal
// writes. Retain the sample before the cutoff to interpolate a two-second window.
func (b *StatusBar) sampleTraffic(now time.Time) {
	if b.traffic == nil {
		return
	}
	b.tx, b.rx = b.traffic()
	b.samples = append(b.samples, trafficSample{at: now, total: b.tx + b.rx})
	cutoff := now.Add(-2 * time.Second)
	for len(b.samples) > 1 && !b.samples[1].at.After(cutoff) {
		b.samples = b.samples[1:]
	}
	first := b.samples[0]
	start := first.at
	delta := float64(b.tx + b.rx - first.total)
	if start.Before(cutoff) && len(b.samples) > 1 {
		next := b.samples[1]
		delta -= float64(next.total-first.total) * cutoff.Sub(start).Seconds() / next.at.Sub(start).Seconds()
		start = cutoff
	}
	b.rate = 0
	if elapsed := now.Sub(start).Seconds(); elapsed > 0 {
		b.rate = max(0, delta/elapsed)
	}
}
