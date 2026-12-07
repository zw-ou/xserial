package rawui

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	uploadPrompt         = "YMODEM upload file: "
	maxCandidateMenuRows = 6
)

type pathCompletion struct {
	quote       string   // leading `"` or `'`, if any
	dir         string   // user-typed dir prefix (preserves relative and `~/`)
	base        string   // filename fragment after dir
	matches     []string // matched basenames; directories end with os.PathSeparator
	common      string   // completed path for Tab common-prefix expansion
	prefixMatch bool     // true when matches are prefix matches; false for substring fallback
}

// pathPrompt owns only local file selection; no input here reaches the device.
type pathPrompt struct {
	line        []rune
	cursor      int
	allSelected bool // pre-filled path is selected; first edit replaces the whole line
	pending     []byte
	paste       bool
	width       int
	height      int
	comp        pathCompletion
	menuActive  bool
	selected    int
	menuSuffix  []rune
	showMenu    bool
	statusNote  string
	drawnLines  int
}

func (p *pathPrompt) effectiveWidth() int {
	if p.width < 1 {
		return 80
	}
	return p.width
}

func (p *pathPrompt) render(w io.Writer) {
	// Keep long paths on one physical line, including on narrow terminals.
	width := p.effectiveWidth()
	label := uploadPrompt
	if ansi.StringWidth(label)+10 >= width {
		label = "File: "
	}
	room := max(1, width-ansi.StringWidth(label)-1)
	start := 0
	for start < p.cursor && ansi.StringWidth(string(p.line[start:p.cursor])) >= room {
		start++
	}
	visible := ansi.Truncate(string(p.line[start:]), room, "")

	var buf strings.Builder
	color := localColorsEnabled()
	if p.allSelected && color && len(p.line) > 0 {
		highlighted := lipgloss.NewStyle().
			Foreground(lipgloss.Color("#F8FAFC")).
			Background(lipgloss.Color("#334155")).
			Render(visible)
		fmt.Fprintf(&buf, "\r\x1b[2K%s%s", localColor(label, localInfoColor), highlighted)
	} else {
		fmt.Fprintf(&buf, "\r\x1b[2K%s%s", localColor(label, localInfoColor), visible)
	}

	if color && !p.allSelected {
		if ghost := p.ghostSuffix(); ghost != "" {
			if avail := room - ansi.StringWidth(visible); avail > 0 {
				if ghostVisible := ansi.Truncate(ghost, avail, ""); ghostVisible != "" {
					buf.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color("#6B7280")).Render(ghostVisible))
				}
			}
		}
	}

	var lines []string
	maxRows := maxCandidateMenuRows
	if p.height > 0 {
		maxRows = min(maxCandidateMenuRows, max(0, p.height-3))
	}
	if p.showMenu && len(p.comp.matches) > 0 && maxRows > 0 {
		lines = p.candidateLines(width, maxRows, color)
	} else if p.statusNote != "" && maxRows > 0 {
		note := ansi.Truncate("  "+p.statusNote, max(1, width-1), "…")
		if color {
			note = lipgloss.NewStyle().Foreground(lipgloss.Color(localWarningColor)).Render(note)
		}
		lines = []string{note}
	}

	prevDrawn := p.drawnLines
	if p.height > 0 && prevDrawn > max(0, p.height-2) {
		prevDrawn = max(0, p.height-2)
	}
	totalLines := max(prevDrawn, len(lines))
	if totalLines > 0 {
		for i := range totalLines {
			buf.WriteString("\r\n\x1b[2K")
			if i < len(lines) {
				buf.WriteString(lines[i])
			}
		}
		fmt.Fprintf(&buf, "\x1b[%dA", totalLines)
	}
	buf.WriteByte('\r')
	if col := ansi.StringWidth(label) + ansi.StringWidth(string(p.line[start:p.cursor])); col > 0 {
		fmt.Fprintf(&buf, "\x1b[%dC", col)
	}
	p.drawnLines = len(lines)
	_, _ = w.Write([]byte(buf.String()))
}

func (p *pathPrompt) clearCandidates(w io.Writer) {
	if p.drawnLines <= 0 {
		p.drawnLines = 0
		return
	}
	lines := p.drawnLines
	if p.height > 0 && lines > max(0, p.height-2) {
		lines = max(0, p.height-2)
	}
	p.drawnLines = 0
	if lines <= 0 {
		return
	}
	var buf strings.Builder
	for range lines {
		buf.WriteString("\r\n\x1b[2K")
	}
	fmt.Fprintf(&buf, "\x1b[%dA\r", lines)
	_, _ = w.Write([]byte(buf.String()))
}

func (p *pathPrompt) ghostSuffix() string {
	if p.menuActive || p.cursor != len(p.line) || !p.showMenu || !p.comp.prefixMatch || len(p.comp.matches) == 0 {
		return ""
	}
	prefix := string(p.line[:p.cursor])
	target := p.comp.common
	prefixRunes := []rune(prefix)
	targetRunes := []rune(target)
	if len(targetRunes) <= len(prefixRunes) || !hasFoldedPrefix(target, prefix) {
		return ""
	}
	return string(targetRunes[len(prefixRunes):])
}

func candidateGridLayout(width int, matches []string) (cols, colWidth int) {
	availWidth := max(1, width-2)
	maxItemWidth := 0
	for _, m := range matches {
		if w := ansi.StringWidth(m); w > maxItemWidth {
			maxItemWidth = w
		}
	}
	capWidth := max(12, width-4)
	if maxItemWidth > capWidth {
		maxItemWidth = capWidth
	}
	colWidth = min(availWidth, maxItemWidth+3)
	if colWidth < 1 {
		colWidth = 1
	}
	cols = max(1, availWidth/colWidth)
	return cols, colWidth
}

func (p *pathPrompt) candidateLines(width, maxRows int, color bool) []string {
	matches := p.comp.matches
	if len(matches) == 0 || maxRows <= 0 {
		return nil
	}
	cols, colWidth := candidateGridLayout(width, matches)
	totalRows := (len(matches) + cols - 1) / cols
	gridRows := maxRows
	hasFooter := false
	if totalRows > maxRows && maxRows >= 2 {
		gridRows = maxRows - 1
		hasFooter = true
	}

	startRow := 0
	if p.menuActive && p.selected >= 0 && p.selected < len(matches) {
		selRow := p.selected / cols
		if selRow >= gridRows {
			startRow = selRow - gridRows + 1
		}
		if startRow+gridRows > totalRows {
			startRow = max(0, totalRows-gridRows)
		}
	}
	endRow := min(totalRows, startRow+gridRows)

	rowCap := max(1, width-1)
	maxItemWidth := max(1, colWidth-3)
	lines := make([]string, 0, (endRow-startRow)+1)
	for r := startRow; r < endRow; r++ {
		var row strings.Builder
		for c := range cols {
			idx := r*cols + c
			if idx >= len(matches) {
				break
			}
			isSelected := p.menuActive && idx == p.selected
			item := styleCandidate(matches[idx], p.comp.base, p.comp.prefixMatch, isSelected, maxItemWidth, color)
			row.WriteString(item)
			if c < cols-1 && idx+1 < len(matches) {
				if pad := colWidth - ansi.StringWidth(item); pad > 0 {
					row.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		lines = append(lines, ansi.Truncate(row.String(), rowCap, "…"))
	}

	if hasFooter {
		footer := ""
		if p.menuActive {
			footer = fmt.Sprintf("  %d/%d", p.selected+1, len(matches))
		} else if hidden := len(matches) - min(len(matches), endRow*cols); hidden > 0 {
			footer = fmt.Sprintf("  … +%d more", hidden)
		} else {
			footer = fmt.Sprintf("  %d matches", len(matches))
		}
		footer = ansi.Truncate(footer, rowCap, "…")
		if color {
			footer = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080")).Render(footer)
		}
		lines = append(lines, footer)
	}
	return lines
}

func styleCandidate(name, base string, prefixMatch, selected bool, maxItemWidth int, color bool) string {
	display := ansi.Truncate(name, maxItemWidth, "…")
	if !color {
		if selected {
			return "> " + display
		}
		return "  " + display
	}
	if selected {
		return lipgloss.NewStyle().
			Foreground(lipgloss.Color("#F8FAFC")).
			Background(lipgloss.Color("#334155")).
			Bold(true).
			Render("▸ " + display)
	}
	isDir := strings.HasSuffix(name, string(os.PathSeparator))
	tailColor := "#E5E7EB"
	if isDir {
		tailColor = localInfoColor
	}
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#6B7280"))
	tailStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(tailColor))

	if prefixMatch {
		matchRunes := foldedMatchRuneCount(display, base)
		runes := []rune(display)
		head := string(runes[:matchRunes])
		tail := string(runes[matchRunes:])
		var out strings.Builder
		out.WriteString("  ")
		if head != "" {
			out.WriteString(dimStyle.Render(head))
		}
		if tail != "" {
			out.WriteString(tailStyle.Render(tail))
		}
		return out.String()
	}

	subStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8"))
	hitStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(localInfoColor))
	if start, length, ok := findFoldedSubstring(display, base); ok {
		runes := []rune(display)
		var out strings.Builder
		out.WriteString("  ")
		if start > 0 {
			out.WriteString(subStyle.Render(string(runes[:start])))
		}
		out.WriteString(hitStyle.Render(string(runes[start : start+length])))
		if start+length < len(runes) {
			out.WriteString(subStyle.Render(string(runes[start+length:])))
		}
		return out.String()
	}
	return "  " + subStyle.Render(display)
}

func foldedMatchRuneCount(s, prefix string) int {
	sr := []rune(s)
	pr := []rune(prefix)
	n := min(len(sr), len(pr))
	for i := range n {
		if unicode.ToLower(sr[i]) != unicode.ToLower(pr[i]) {
			return i
		}
	}
	return n
}

func findFoldedSubstring(s, sub string) (start, length int, ok bool) {
	sr := []rune(s)
	subr := []rune(sub)
	if len(subr) == 0 || len(sr) < len(subr) {
		return 0, 0, false
	}
	for i := 0; i <= len(sr)-len(subr); i++ {
		matched := true
		for j, r := range subr {
			if unicode.ToLower(sr[i+j]) != unicode.ToLower(r) {
				matched = false
				break
			}
		}
		if matched {
			return i, len(subr), true
		}
	}
	return 0, 0, false
}

// feed returns a completed/canceled selection. A lone Esc is resolved by the
// frontend's short timer so arrow-key and paste sequences remain local.
func (p *pathPrompt) feed(b byte, w io.Writer) (submit, cancel bool) {
	if len(p.pending) > 0 && p.pending[0] == 0x1b {
		p.pending = append(p.pending, b)
		if len(p.pending) == 2 {
			if b == '[' || b == 'O' {
				return
			}
			p.pending = nil
			p.clearCandidates(w)
			return false, true
		}
		if b < 0x40 || b > 0x7e {
			return
		}
		seq := string(p.pending)
		p.pending = nil
		if seq == "\x1b[201~" {
			p.paste = false
			p.refreshAfterEdit()
			p.render(w)
			return
		}
		if p.paste {
			return
		}
		switch seq {
		case "\x1b[200~":
			p.paste = true
		case "\x1b[D", "\x1bOD":
			if p.allSelected {
				p.allSelected = false
				p.cursor = 0
				p.refreshAfterCursorMove()
			} else {
				p.cursor = max(0, p.cursor-1)
				p.refreshAfterCursorMove()
			}
		case "\x1b[C", "\x1bOC":
			if p.allSelected {
				p.allSelected = false
				p.cursor = len(p.line)
				p.refreshAfterCursorMove()
			} else if p.cursor < len(p.line) {
				p.cursor = min(len(p.line), p.cursor+1)
				p.refreshAfterCursorMove()
			} else if !p.menuActive && p.ghostSuffix() != "" {
				p.acceptCommonPrefix()
			}
		case "\x1b[A", "\x1bOA":
			p.allSelected = false
			p.stepMenu(-1, true)
		case "\x1b[B", "\x1bOB":
			p.allSelected = false
			p.stepMenu(1, true)
		case "\x1b[Z":
			p.allSelected = false
			p.stepMenu(-1, false)
		case "\x1b[H", "\x1bOH", "\x1b[1~", "\x1b[7~":
			p.allSelected = false
			p.cursor = 0
			p.refreshAfterCursorMove()
		case "\x1b[F", "\x1bOF", "\x1b[4~", "\x1b[8~":
			p.allSelected = false
			p.cursor = len(p.line)
			p.refreshAfterCursorMove()
		case "\x1b[3~":
			if p.allSelected {
				p.line = nil
				p.cursor = 0
				p.allSelected = false
			} else if p.cursor < len(p.line) {
				p.line = append(p.line[:p.cursor], p.line[p.cursor+1:]...)
			}
			p.refreshAfterEdit()
		}
		p.render(w)
		return
	}
	if b == 0x1b {
		p.pending = []byte{b}
		return
	}
	if p.paste && (b < 0x20 || b == 0x7f) {
		return
	}
	switch b {
	case '\r', '\n':
		if p.menuActive && p.selected >= 0 && p.selected < len(p.comp.matches) &&
			strings.HasSuffix(p.comp.matches[p.selected], string(os.PathSeparator)) {
			p.menuActive = false
			p.menuSuffix = nil
			p.allSelected = false
			p.refreshSuggestions()
			p.showMenu = len(p.comp.matches) > 0
			p.render(w)
			return false, false
		}
		p.allSelected = false
		p.clearCandidates(w)
		return true, false
	case 0x03:
		p.line = nil
		p.cursor = 0
		p.allSelected = false
		p.pending = nil // Ctrl-C clears the entire path without leaving the prompt.
		p.refreshAfterEdit()
	case '\t':
		p.allSelected = false
		p.handleTab()
	case 0x7f, '\b':
		if p.allSelected {
			p.line = nil
			p.cursor = 0
			p.allSelected = false
		} else if p.cursor > 0 {
			p.line = append(p.line[:p.cursor-1], p.line[p.cursor:]...)
			p.cursor--
		}
		p.refreshAfterEdit()
	case 0x01:
		p.allSelected = false
		p.cursor = 0 // Ctrl-A
		p.refreshAfterCursorMove()
	case 0x05:
		p.allSelected = false
		p.cursor = len(p.line) // Ctrl-E
		p.refreshAfterCursorMove()
	case 0x02:
		p.allSelected = false
		p.cursor = max(0, p.cursor-1) // Ctrl-B
		p.refreshAfterCursorMove()
	case 0x06:
		p.allSelected = false
		p.cursor = min(len(p.line), p.cursor+1) // Ctrl-F
		p.refreshAfterCursorMove()
	case 0x15:
		p.line = p.line[p.cursor:]
		p.cursor = 0
		p.allSelected = false // Ctrl-U
		p.refreshAfterEdit()
	case 0x0b:
		p.line = p.line[:p.cursor]
		p.allSelected = false // Ctrl-K
		p.refreshAfterEdit()
	default:
		if b < 0x20 {
			return
		}
		p.pending = append(p.pending, b)
		if !utf8.FullRune(p.pending) {
			return
		}
		r, _ := utf8.DecodeRune(p.pending)
		p.pending = nil
		if unicode.IsPrint(r) {
			if p.allSelected {
				p.line = []rune{r}
				p.cursor = 1
				p.allSelected = false
			} else {
				p.line = append(p.line[:p.cursor], append([]rune{r}, p.line[p.cursor:]...)...)
				p.cursor++
			}
			if !p.paste {
				p.refreshAfterEdit()
			}
		}
	}
	p.render(w)
	return
}

func (p *pathPrompt) refreshSuggestions() {
	prefix := string(p.line[:p.cursor])
	comp, err := findPathCompletion(prefix)
	if err != nil {
		p.comp = pathCompletion{}
		return
	}
	p.comp = comp
}

func (p *pathPrompt) shouldShowSuggestions(prefix string) bool {
	if len(p.comp.matches) == 0 {
		return false
	}
	if len(p.comp.matches) == 1 && !strings.HasSuffix(p.comp.matches[0], string(os.PathSeparator)) &&
		p.comp.common == prefix {
		return false
	}
	return true
}

func (p *pathPrompt) refreshAfterEdit() {
	p.menuActive = false
	p.menuSuffix = nil
	p.statusNote = ""
	if len(p.line) == 0 {
		p.comp = pathCompletion{}
		p.showMenu = false
		return
	}
	if p.paste {
		return
	}
	p.refreshSuggestions()
	p.showMenu = p.shouldShowSuggestions(string(p.line[:p.cursor]))
}

func (p *pathPrompt) refreshAfterCursorMove() {
	p.menuActive = false
	p.menuSuffix = nil
	p.statusNote = ""
	if len(p.line) == 0 {
		p.comp = pathCompletion{}
		p.showMenu = false
		return
	}
	p.refreshSuggestions()
	p.showMenu = p.shouldShowSuggestions(string(p.line[:p.cursor]))
}

func (p *pathPrompt) replacePrefix(completed string) {
	completedRunes := []rune(completed)
	p.line = append(completedRunes, p.line[p.cursor:]...)
	p.cursor = len(completedRunes)
}

func (p *pathPrompt) acceptCommonPrefix() {
	if p.comp.common == "" {
		return
	}
	isSingleDir := len(p.comp.matches) == 1 && strings.HasSuffix(p.comp.matches[0], string(os.PathSeparator))
	isSingleFile := len(p.comp.matches) == 1 && !isSingleDir
	p.replacePrefix(p.comp.common)
	p.statusNote = ""
	if isSingleFile {
		p.comp = pathCompletion{}
		p.showMenu = false
		return
	}
	p.refreshSuggestions()
	p.showMenu = len(p.comp.matches) > 0
}

func (p *pathPrompt) selectCandidate(index int) {
	if index < 0 || index >= len(p.comp.matches) {
		return
	}
	p.selected = index
	completed := formatPathCandidate(p.comp.quote, p.comp.dir, p.comp.matches[index])
	completedRunes := []rune(completed)
	p.line = append(completedRunes, p.menuSuffix...)
	p.cursor = len(completedRunes)
}

func (p *pathPrompt) handleTab() {
	p.statusNote = ""
	if p.menuActive && len(p.comp.matches) > 0 {
		p.selectCandidate((p.selected + 1) % len(p.comp.matches))
		return
	}
	prefix := string(p.line[:p.cursor])
	comp, err := findPathCompletion(prefix)
	if err != nil {
		p.comp = pathCompletion{}
		p.showMenu = false
		p.statusNote = err.Error()
		return
	}
	p.comp = comp
	if len(comp.matches) == 0 {
		p.showMenu = false
		p.statusNote = "No matching files"
		return
	}
	if len(comp.matches) == 1 {
		isDir := strings.HasSuffix(comp.matches[0], string(os.PathSeparator))
		p.replacePrefix(comp.common)
		if isDir {
			p.refreshSuggestions()
			p.showMenu = len(p.comp.matches) > 0
		} else {
			p.comp = pathCompletion{}
			p.showMenu = false
		}
		return
	}
	if comp.prefixMatch && comp.common != prefix {
		p.replacePrefix(comp.common)
		p.refreshSuggestions()
		p.menuActive = false
		p.showMenu = true
		return
	}
	if !p.showMenu {
		p.showMenu = true
		p.menuActive = false
		return
	}
	p.menuActive = true
	p.menuSuffix = append([]rune(nil), p.line[p.cursor:]...)
	p.selectCandidate(0)
}

func (p *pathPrompt) stepMenu(dir int, gridNav bool) {
	p.statusNote = ""
	if !p.showMenu || len(p.comp.matches) == 0 {
		p.refreshSuggestions()
		if len(p.comp.matches) > 0 {
			p.showMenu = true
		}
	}
	n := len(p.comp.matches)
	if n == 0 {
		return
	}
	if !p.menuActive {
		p.menuActive = true
		p.menuSuffix = append([]rune(nil), p.line[p.cursor:]...)
		p.showMenu = true
		if dir > 0 {
			p.selectCandidate(0)
		} else {
			p.selectCandidate(n - 1)
		}
		return
	}
	if gridNav {
		cols, _ := candidateGridLayout(p.effectiveWidth(), p.comp.matches)
		rows := (n + cols - 1) / cols
		if rows > 1 {
			next := p.selected + dir*cols
			if next >= 0 && next < n {
				p.selectCandidate(next)
				return
			}
		}
	}
	p.selectCandidate((p.selected + dir + n) % n)
}

func inputPath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	}
	if value == "~" || strings.HasPrefix(value, "~/") || (os.PathSeparator == '\\' && strings.HasPrefix(value, "~\\")) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		value = filepath.Join(home, strings.TrimLeft(value[1:], `/\`))
	}
	return value, nil
}

func findPathCompletion(value string) (pathCompletion, error) {
	// Preserve the user's relative or ~/ spelling in the editor.
	quote := ""
	if len(value) > 0 && (value[0] == '"' || value[0] == '\'') {
		quote, value = value[:1], value[1:]
		value = strings.TrimSuffix(value, quote)
	}
	if value == "~" {
		value += string(os.PathSeparator)
	}
	dir, base := filepath.Split(value)
	lookup, err := inputPath(dir)
	if err != nil {
		return pathCompletion{quote: quote, dir: dir, base: base, common: quote + value}, err
	}
	if lookup == "" {
		lookup = "."
	}
	entries, err := os.ReadDir(lookup)
	if err != nil {
		return pathCompletion{quote: quote, dir: dir, base: base, common: quote + value}, err
	}

	var prefixMatches, subMatches []string
	foldedBase := strings.ToLower(base)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		// Control characters in filenames cannot be represented by this line editor.
		if strings.IndexFunc(name, unicode.IsControl) >= 0 {
			continue
		}
		isPrefix := hasFoldedPrefix(name, base)
		isSub := !isPrefix && base != "" && strings.Contains(strings.ToLower(name), foldedBase)
		if !isPrefix && !isSub {
			continue
		}
		typ := entry.Type()
		var isDir, isRegular bool
		switch {
		case typ.IsDir():
			isDir = true
		case typ.IsRegular():
			isRegular = true
		case typ&os.ModeSymlink != 0 || typ == 0:
			info, statErr := os.Stat(filepath.Join(lookup, name))
			if statErr != nil {
				continue
			}
			isDir = info.IsDir()
			isRegular = info.Mode().IsRegular()
		}
		if !isDir && !isRegular {
			continue
		}
		if isDir {
			name += string(os.PathSeparator)
		}
		if isPrefix {
			prefixMatches = append(prefixMatches, name)
		} else {
			subMatches = append(subMatches, name)
		}
	}

	matches := prefixMatches
	prefixMatch := true
	if len(matches) == 0 && len(subMatches) > 0 {
		matches = subMatches
		prefixMatch = false
	}
	sort.Slice(matches, func(i, j int) bool {
		li, lj := strings.ToLower(matches[i]), strings.ToLower(matches[j])
		if li != lj {
			return li < lj
		}
		return matches[i] < matches[j]
	})

	comp := pathCompletion{
		quote:       quote,
		dir:         dir,
		base:        base,
		matches:     matches,
		prefixMatch: prefixMatch,
	}
	switch {
	case len(matches) == 0:
		comp.common = quote + value
	case len(matches) == 1:
		comp.common = formatPathCandidate(quote, dir, matches[0])
	case prefixMatch:
		comp.common = quote + dir + commonPrefix(base, matches)
	default:
		comp.common = quote + value
	}
	return comp, nil
}

func formatPathCandidate(quote, dir, match string) string {
	result := quote + dir + match
	if quote != "" && !strings.HasSuffix(match, string(os.PathSeparator)) {
		result += quote
	}
	return result
}

func hasFoldedPrefix(s, prefix string) bool {
	sr := []rune(s)
	pr := []rune(prefix)
	if len(sr) < len(pr) {
		return false
	}
	for i, r := range pr {
		if unicode.ToLower(sr[i]) != unicode.ToLower(r) {
			return false
		}
	}
	return true
}

func allFoldedEqual(matches []string) bool {
	if len(matches) < 2 {
		return false
	}
	first := strings.ToLower(matches[0])
	for _, m := range matches[1:] {
		if strings.ToLower(m) != first {
			return false
		}
	}
	return true
}

func commonPrefix(base string, matches []string) string {
	if len(matches) == 0 {
		return base
	}
	if allFoldedEqual(matches) {
		return base
	}
	baseRunes := []rune(base)
	matchRunes := make([][]rune, len(matches))
	minLen := len([]rune(matches[0]))
	for i, m := range matches {
		r := []rune(m)
		matchRunes[i] = r
		if len(r) < minLen {
			minLen = len(r)
		}
	}
	var out []rune
	for i := range minLen {
		r0 := matchRunes[0][i]
		lower0 := unicode.ToLower(r0)
		sameExact := true
		diffFold := false
		for _, mr := range matchRunes[1:] {
			ri := mr[i]
			if unicode.ToLower(ri) != lower0 {
				diffFold = true
				break
			}
			if ri != r0 {
				sameExact = false
			}
		}
		if diffFold {
			break
		}
		if sameExact {
			out = append(out, r0)
		} else if i < len(baseRunes) {
			out = append(out, baseRunes[i])
		} else {
			out = append(out, r0)
		}
	}
	return string(out)
}
