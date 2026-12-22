package tui

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

const maxTranscriptLines = 5000

// terminalScreen maintains the ANSI terminal screen buffer, scrollback lines,
// cursor coordinates, and active SGR styling.
type terminalScreen struct {
	lines        []string
	lineStyles   [][]string
	terminalCol  int
	terminalRow  int
	terminalCols int
	terminalRows int
	screenTop    int
	savedCol     int
	savedRow     int
	terminalSGR  string
	terminalANSI []byte
}

func newTerminalScreen() terminalScreen {
	return terminalScreen{
		lines:        []string{""},
		lineStyles:   [][]string{nil},
		terminalCols: 80,
		terminalRows: 1,
	}
}

func (s *terminalScreen) clear() {
	s.resetTerminalScreen()
	s.terminalANSI = nil
}

func (s *terminalScreen) appendTerminalData(data []byte) {
	s.terminalANSI = append(s.terminalANSI, data...)
	s.ensureTerminalScreen()
	for len(s.terminalANSI) > 0 {
		if s.terminalANSI[0] == 0x1b {
			consumed, complete := s.consumeANSI(s.terminalANSI)
			if !complete {
				break
			}
			s.terminalANSI = s.terminalANSI[consumed:]
			continue
		}

		var r rune
		if s.terminalANSI[0] < utf8.RuneSelf {
			r = rune(s.terminalANSI[0])
			s.terminalANSI = s.terminalANSI[1:]
		} else {
			if !utf8.FullRune(s.terminalANSI) {
				break
			}
			var size int
			r, size = utf8.DecodeRune(s.terminalANSI)
			s.terminalANSI = s.terminalANSI[size:]
		}
		switch r {
		case '\r':
			s.terminalCol = 0
		case '\n':
			s.terminalLineFeed()
		case '\b':
			if s.terminalCol > 0 {
				s.terminalCol--
			}
		case '\t':
			spaces := 8 - s.terminalCol%8
			for range spaces {
				s.putTerminalRune(' ')
			}
		default:
			if unicode.IsPrint(r) {
				s.putTerminalRune(r)
			}
		}
	}
	s.trimTranscript()
}

func (s *terminalScreen) consumeANSI(data []byte) (consumed int, complete bool) {
	if len(data) < 2 {
		return 0, false
	}
	switch data[1] {
	case '[':
		for i := 2; i < len(data); i++ {
			if data[i] < 0x40 || data[i] > 0x7e {
				continue
			}
			params := data[2:i]
			if data[i] == 'm' {
				sequence := string(data[:i+1])
				if resetsSGR(params) {
					s.terminalSGR = sequence
				} else {
					s.terminalSGR += sequence
				}
			} else {
				s.applyCSI(data[i], parseCSIParams(params))
			}
			return i + 1, true
		}
		return 0, false
	case ']':
		for i := 2; i < len(data); i++ {
			if data[i] == '\a' {
				return i + 1, true
			}
			if data[i] == 0x1b {
				if i+1 >= len(data) {
					return 0, false
				}
				if data[i+1] == '\\' {
					return i + 2, true
				}
			}
		}
		return 0, false
	case '7':
		s.savedRow, s.savedCol = s.terminalRow, s.terminalCol
		return 2, true
	case '8':
		s.terminalRow, s.terminalCol = s.savedRow, s.savedCol
		s.clampTerminalCursor()
		return 2, true
	case 'D':
		s.terminalLineFeed()
		return 2, true
	case 'E':
		s.terminalCol = 0
		s.terminalLineFeed()
		return 2, true
	case 'M':
		s.terminalReverseIndex()
		return 2, true
	case 'c':
		s.resetTerminalScreen()
		return 2, true
	case '(', ')', '*', '+':
		if len(data) < 3 {
			return 0, false
		}
		return 3, true
	default:
		return 2, true
	}
}

func parseCSIParams(raw []byte) []int {
	text := strings.TrimLeft(string(raw), "?<=>!")
	if text == "" {
		return nil
	}
	fields := strings.Split(text, ";")
	params := make([]int, len(fields))
	for i, field := range fields {
		field = strings.SplitN(field, ":", 2)[0]
		if field == "" {
			continue
		}
		params[i], _ = strconv.Atoi(field)
	}
	return params
}

func csiParam(params []int, index, defaultValue int) int {
	if index >= len(params) || params[index] == 0 {
		return defaultValue
	}
	return params[index]
}

func (s *terminalScreen) applyCSI(final byte, params []int) {
	switch final {
	case 'A':
		s.terminalRow -= csiParam(params, 0, 1)
	case 'B':
		s.terminalRow += csiParam(params, 0, 1)
	case 'C':
		s.terminalCol += csiParam(params, 0, 1)
	case 'D':
		s.terminalCol -= csiParam(params, 0, 1)
	case 'E':
		s.terminalRow += csiParam(params, 0, 1)
		s.terminalCol = 0
	case 'F':
		s.terminalRow -= csiParam(params, 0, 1)
		s.terminalCol = 0
	case 'G':
		s.terminalCol = csiParam(params, 0, 1) - 1
	case 'H', 'f':
		s.terminalRow = csiParam(params, 0, 1) - 1
		s.terminalCol = csiParam(params, 1, 1) - 1
	case 'd':
		s.terminalRow = csiParam(params, 0, 1) - 1
	case 'J':
		s.eraseTerminalDisplay(csiParam(params, 0, 0))
	case 'K':
		s.eraseTerminalLine(csiParam(params, 0, 0))
	case 'P':
		s.deleteTerminalChars(csiParam(params, 0, 1))
	case '@':
		s.insertTerminalChars(csiParam(params, 0, 1))
	case 'X':
		s.eraseTerminalChars(csiParam(params, 0, 1))
	case 'L':
		s.insertTerminalLines(csiParam(params, 0, 1))
	case 'M':
		s.deleteTerminalLines(csiParam(params, 0, 1))
	case 'S':
		s.scrollTerminalUp(csiParam(params, 0, 1))
	case 'T':
		s.scrollTerminalDown(csiParam(params, 0, 1))
	case 's':
		s.savedRow, s.savedCol = s.terminalRow, s.terminalCol
	case 'u':
		s.terminalRow, s.terminalCol = s.savedRow, s.savedCol
	}
	s.clampTerminalCursor()
}

func resetsSGR(params []byte) bool {
	if len(params) == 0 {
		return true
	}
	for _, param := range strings.Split(string(params), ";") {
		if param == "" || param == "0" {
			return true
		}
	}
	return false
}

func (s *terminalScreen) putTerminalRune(r rune) {
	if s.terminalCol >= s.terminalCols {
		s.terminalCol = 0
		s.terminalLineFeed()
	}
	index := s.activeTerminalLine()
	line := []rune(s.lines[index])
	styles := s.lineStyles[index]
	for len(styles) < len(line) {
		styles = append(styles, "")
	}
	for len(line) < s.terminalCol {
		line = append(line, ' ')
		styles = append(styles, s.terminalSGR)
	}
	if s.terminalCol < len(line) {
		line[s.terminalCol] = r
		styles[s.terminalCol] = s.terminalSGR
	} else {
		line = append(line, r)
		styles = append(styles, s.terminalSGR)
	}
	s.lines[index] = string(line)
	s.lineStyles[index] = styles
	s.terminalCol++
}

func (s *terminalScreen) activeTerminalLine() int {
	s.ensureTerminalScreen()
	return s.screenTop + s.terminalRow
}

func (s *terminalScreen) ensureTerminalScreen() {
	if s.terminalCols < 1 {
		s.terminalCols = 1
	}
	if s.terminalRows < 1 {
		s.terminalRows = 1
	}
	needed := s.screenTop + s.terminalRows
	for len(s.lines) < needed {
		s.lines = append(s.lines, "")
	}
	for len(s.lineStyles) < len(s.lines) {
		s.lineStyles = append(s.lineStyles, nil)
	}
}

func (s *terminalScreen) resizeTerminalScreen(cols, rows int) {
	cols, rows = max(1, cols), max(1, rows)
	absoluteCursor := s.screenTop + s.terminalRow
	s.terminalCols, s.terminalRows = cols, rows
	s.screenTop = max(0, len(s.lines)-rows)
	s.terminalRow = absoluteCursor - s.screenTop
	s.clampTerminalCursor()
	s.ensureTerminalScreen()
}

func (s *terminalScreen) clampTerminalCursor() {
	s.terminalRow = min(max(0, s.terminalRow), max(0, s.terminalRows-1))
	s.terminalCol = min(max(0, s.terminalCol), max(0, s.terminalCols-1))
}

func (s *terminalScreen) terminalLineFeed() {
	if s.terminalRow < s.terminalRows-1 {
		s.terminalRow++
		s.ensureTerminalScreen()
		return
	}
	s.screenTop++
	s.ensureTerminalScreen()
}

func (s *terminalScreen) terminalReverseIndex() {
	if s.terminalRow > 0 {
		s.terminalRow--
		return
	}
	s.ensureTerminalScreen()
	index := s.screenTop
	s.lines = append(s.lines[:index], append([]string{""}, s.lines[index:]...)...)
	s.lineStyles = append(s.lineStyles[:index], append([][]string{nil}, s.lineStyles[index:]...)...)
	bottom := s.screenTop + s.terminalRows
	s.lines = append(s.lines[:bottom], s.lines[bottom+1:]...)
	s.lineStyles = append(s.lineStyles[:bottom], s.lineStyles[bottom+1:]...)
}

func (s *terminalScreen) resetTerminalScreen() {
	s.lines = make([]string, max(1, s.terminalRows))
	s.lineStyles = make([][]string, len(s.lines))
	s.screenTop, s.terminalRow, s.terminalCol = 0, 0, 0
	s.savedRow, s.savedCol = 0, 0
	s.terminalSGR = ""
}

func (s *terminalScreen) eraseTerminalDisplay(mode int) {
	s.ensureTerminalScreen()
	switch mode {
	case 0:
		s.eraseTerminalLine(0)
		for row := s.terminalRow + 1; row < s.terminalRows; row++ {
			s.clearTerminalRow(row)
		}
	case 1:
		for row := 0; row < s.terminalRow; row++ {
			s.clearTerminalRow(row)
		}
		s.eraseTerminalLine(1)
	case 2:
		for row := range s.terminalRows {
			s.clearTerminalRow(row)
		}
	case 3:
		s.lines = append([]string(nil), s.lines[s.screenTop:]...)
		s.lineStyles = append([][]string(nil), s.lineStyles[s.screenTop:]...)
		s.screenTop = 0
	}
}

func (s *terminalScreen) eraseTerminalLine(mode int) {
	index := s.activeTerminalLine()
	line := []rune(s.lines[index])
	styles := s.lineStyles[index]
	for len(styles) < len(line) {
		styles = append(styles, "")
	}
	switch mode {
	case 0:
		if s.terminalCol < len(line) {
			line = line[:s.terminalCol]
			styles = styles[:min(s.terminalCol, len(styles))]
		}
	case 1:
		end := min(s.terminalCol+1, len(line))
		for i := 0; i < end; i++ {
			line[i] = ' '
			if i < len(styles) {
				styles[i] = ""
			}
		}
	case 2:
		line, styles = nil, nil
	}
	s.lines[index], s.lineStyles[index] = string(line), styles
}

func (s *terminalScreen) deleteTerminalChars(count int) {
	index := s.activeTerminalLine()
	line := []rune(s.lines[index])
	if s.terminalCol >= len(line) {
		return
	}
	end := min(len(line), s.terminalCol+count)
	line = append(line[:s.terminalCol], line[end:]...)
	styles := s.lineStyles[index]
	if s.terminalCol < len(styles) {
		styleEnd := min(len(styles), end)
		styles = append(styles[:s.terminalCol], styles[styleEnd:]...)
	}
	s.lines[index], s.lineStyles[index] = string(line), styles
}

func (s *terminalScreen) insertTerminalChars(count int) {
	index := s.activeTerminalLine()
	line := []rune(s.lines[index])
	styles := s.lineStyles[index]
	for len(styles) < len(line) {
		styles = append(styles, "")
	}
	for len(line) < s.terminalCol {
		line = append(line, ' ')
		styles = append(styles, "")
	}
	blanks := make([]rune, count)
	for i := range blanks {
		blanks[i] = ' '
	}
	line = append(line[:s.terminalCol], append(blanks, line[s.terminalCol:]...)...)
	styles = append(styles[:s.terminalCol], append(make([]string, count), styles[s.terminalCol:]...)...)
	if len(line) > s.terminalCols {
		line = line[:s.terminalCols]
		styles = styles[:min(len(styles), s.terminalCols)]
	}
	s.lines[index], s.lineStyles[index] = string(line), styles
}

func (s *terminalScreen) eraseTerminalChars(count int) {
	index := s.activeTerminalLine()
	line := []rune(s.lines[index])
	styles := s.lineStyles[index]
	for len(styles) < len(line) {
		styles = append(styles, "")
	}
	for len(line) < min(s.terminalCols, s.terminalCol+count) {
		line = append(line, ' ')
		styles = append(styles, "")
	}
	for i := s.terminalCol; i < min(len(line), s.terminalCol+count); i++ {
		line[i] = ' '
		styles[i] = ""
	}
	s.lines[index], s.lineStyles[index] = string(line), styles
}

func (s *terminalScreen) insertTerminalLines(count int) {
	s.ensureTerminalScreen()
	count = min(count, s.terminalRows-s.terminalRow)
	start := s.screenTop + s.terminalRow
	bottom := s.screenTop + s.terminalRows
	for range count {
		s.lines = append(s.lines[:start], append([]string{""}, s.lines[start:]...)...)
		s.lineStyles = append(s.lineStyles[:start], append([][]string{nil}, s.lineStyles[start:]...)...)
		s.lines = append(s.lines[:bottom], s.lines[bottom+1:]...)
		s.lineStyles = append(s.lineStyles[:bottom], s.lineStyles[bottom+1:]...)
	}
}

func (s *terminalScreen) deleteTerminalLines(count int) {
	s.ensureTerminalScreen()
	count = min(count, s.terminalRows-s.terminalRow)
	start := s.screenTop + s.terminalRow
	bottom := s.screenTop + s.terminalRows
	for range count {
		s.lines = append(s.lines[:start], s.lines[start+1:]...)
		s.lineStyles = append(s.lineStyles[:start], s.lineStyles[start+1:]...)
		s.lines = append(s.lines[:bottom-1], append([]string{""}, s.lines[bottom-1:]...)...)
		s.lineStyles = append(s.lineStyles[:bottom-1], append([][]string{nil}, s.lineStyles[bottom-1:]...)...)
	}
}

func (s *terminalScreen) scrollTerminalUp(count int) {
	row := s.terminalRow
	s.terminalRow = s.terminalRows - 1
	for range min(count, s.terminalRows) {
		s.terminalLineFeed()
	}
	s.terminalRow = row
}

func (s *terminalScreen) scrollTerminalDown(count int) {
	row := s.terminalRow
	s.terminalRow = 0
	for range min(count, s.terminalRows) {
		s.terminalReverseIndex()
	}
	s.terminalRow = row
}

func (s *terminalScreen) clearTerminalRow(row int) {
	index := s.screenTop + row
	s.lines[index], s.lineStyles[index] = "", nil
}

func (s *terminalScreen) trimTranscript() {
	if len(s.lines) > maxTranscriptLines {
		start := len(s.lines) - maxTranscriptLines
		s.lines = append([]string(nil), s.lines[start:]...)
		if start < len(s.lineStyles) {
			s.lineStyles = append([][]string(nil), s.lineStyles[start:]...)
		} else {
			s.lineStyles = nil
		}
		s.screenTop = max(0, s.screenTop-start)
	}
}

func (s *terminalScreen) render(width, height, scroll int) string {
	visual, _, _ := s.terminalVisual(width)
	end := len(visual) - scroll
	if end < 0 {
		end = 0
	}
	start := max(0, end-height)
	visible := append([]string(nil), visual[start:end]...)
	for len(visible) < height {
		visible = append(visible, " ")
	}
	return strings.Join(visible, "\n")
}

func (s *terminalScreen) visualLines(width int) []string {
	visual, _, _ := s.terminalVisual(width)
	return visual
}

func (s *terminalScreen) terminalVisual(width int) (visual []string, cursorX, cursorLine int) {
	cursorLine = -1
	activeLine := s.screenTop + s.terminalRow
	for i := range s.lines {
		line := s.renderTerminalLine(i)
		wrapped := ansi.Hardwrap(line, width, false)
		wrappedLines := strings.Split(wrapped, "\n")
		if i == activeLine {
			plain := []rune(s.lines[i])
			column := min(s.terminalCol, len(plain))
			prefixLines := strings.Split(ansi.Hardwrap(string(plain[:column]), width, false), "\n")
			cursorY := len(prefixLines) - 1
			cursorX = ansi.StringWidth(prefixLines[cursorY])
			if cursorX >= width {
				cursorX = 0
				cursorY++
			}
			for len(wrappedLines) <= cursorY {
				wrappedLines = append(wrappedLines, "")
			}
			cursorLine = len(visual) + cursorY
		}
		visual = append(visual, wrappedLines...)
	}
	return visual, cursorX, cursorLine
}

func (s *terminalScreen) cursorPosition(width, height, scroll int) (x, y int, ok bool) {
	visual, cursorX, cursorLine := s.terminalVisual(width)
	if cursorLine < 0 {
		return 0, 0, false
	}
	end := max(0, len(visual)-scroll)
	start := max(0, end-height)
	if cursorLine < start || cursorLine >= end {
		return 0, 0, false
	}
	return cursorX, cursorLine - start, true
}

func (s *terminalScreen) renderTerminalLine(index int) string {
	if index >= len(s.lineStyles) || len(s.lineStyles[index]) == 0 {
		return s.lines[index]
	}
	runes := []rune(s.lines[index])
	styles := s.lineStyles[index]
	var rendered strings.Builder
	active := ""
	for i, r := range runes {
		style := ""
		if i < len(styles) {
			style = styles[i]
		}
		if style != active {
			if active != "" {
				rendered.WriteString("\x1b[0m")
			}
			rendered.WriteString(style)
			active = style
		}
		rendered.WriteRune(r)
	}
	if active != "" {
		rendered.WriteString("\x1b[0m")
	}
	return rendered.String()
}
