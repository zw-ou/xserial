package rawui

import (
	"unicode"
	"unicode/utf8"
)

type searchFeedResult struct {
	changed    bool
	submit     bool
	cancel     bool
	pendingEsc bool
}

// searchPrompt owns local keyword editing for RawUI search mode.
type searchPrompt struct {
	line        []rune
	cursor      int
	allSelected bool
	previous    string
	pending     []byte
	utf8Buf     []byte
}

func (p *searchPrompt) begin(current string) {
	p.previous = current
	p.line = []rune(current)
	p.cursor = len(p.line)
	p.allSelected = len(p.line) > 0
	p.pending = p.pending[:0]
	p.utf8Buf = p.utf8Buf[:0]
}

func (p *searchPrompt) text() string {
	return string(p.line)
}

func (p *searchPrompt) hasPendingBareEsc() bool {
	return len(p.pending) == 1 && p.pending[0] == 0x1b
}

func (p *searchPrompt) clearPending() {
	p.pending = p.pending[:0]
	p.utf8Buf = p.utf8Buf[:0]
}

func (p *searchPrompt) feed(b byte) searchFeedResult {
	if len(p.pending) > 0 && p.pending[0] == 0x1b {
		p.pending = append(p.pending, b)
		if len(p.pending) == 2 {
			if b == '[' || b == 'O' {
				return searchFeedResult{pendingEsc: true}
			}
			p.pending = p.pending[:0]
			return searchFeedResult{cancel: true}
		}
		if b < 0x40 || b > 0x7e {
			return searchFeedResult{pendingEsc: true}
		}
		seq := string(p.pending)
		p.pending = p.pending[:0]
		return p.handleEscapeSequence(seq)
	}

	if b == 0x1b {
		p.utf8Buf = p.utf8Buf[:0]
		p.pending = append(p.pending[:0], b)
		return searchFeedResult{pendingEsc: true}
	}

	switch b {
	case '\r', '\n':
		p.utf8Buf = p.utf8Buf[:0]
		p.allSelected = false
		return searchFeedResult{submit: true}
	case 0x03, 0x15: // Ctrl-C / Ctrl-U clears the entire keyword.
		p.utf8Buf = p.utf8Buf[:0]
		hadContent := len(p.line) > 0 || p.allSelected
		p.line = nil
		p.cursor = 0
		p.allSelected = false
		return searchFeedResult{changed: hadContent}
	case 0x7f, '\b':
		p.utf8Buf = p.utf8Buf[:0]
		if p.allSelected {
			p.line = nil
			p.cursor = 0
			p.allSelected = false
			return searchFeedResult{changed: true}
		}
		if p.cursor > 0 {
			p.line = append(p.line[:p.cursor-1], p.line[p.cursor:]...)
			p.cursor--
			return searchFeedResult{changed: true}
		}
		return searchFeedResult{}
	case 0x01: // Ctrl-A
		p.utf8Buf = p.utf8Buf[:0]
		p.allSelected = false
		p.cursor = 0
		return searchFeedResult{}
	case 0x05: // Ctrl-E
		p.utf8Buf = p.utf8Buf[:0]
		p.allSelected = false
		p.cursor = len(p.line)
		return searchFeedResult{}
	case 0x02: // Ctrl-B
		p.utf8Buf = p.utf8Buf[:0]
		p.allSelected = false
		p.cursor = max(0, p.cursor-1)
		return searchFeedResult{}
	case 0x06: // Ctrl-F
		p.utf8Buf = p.utf8Buf[:0]
		p.allSelected = false
		p.cursor = min(len(p.line), p.cursor+1)
		return searchFeedResult{}
	default:
		if b < 0x20 {
			p.utf8Buf = p.utf8Buf[:0]
			return searchFeedResult{}
		}
		p.utf8Buf = append(p.utf8Buf, b)
		if !utf8.FullRune(p.utf8Buf) {
			return searchFeedResult{}
		}
		r, _ := utf8.DecodeRune(p.utf8Buf)
		p.utf8Buf = p.utf8Buf[:0]
		if !unicode.IsPrint(r) {
			return searchFeedResult{}
		}
		if p.allSelected {
			p.line = []rune{r}
			p.cursor = 1
			p.allSelected = false
		} else {
			p.line = append(p.line[:p.cursor], append([]rune{r}, p.line[p.cursor:]...)...)
			p.cursor++
		}
		return searchFeedResult{changed: true}
	}
}

func (p *searchPrompt) handleEscapeSequence(seq string) searchFeedResult {
	switch seq {
	case "\x1b[D", "\x1bOD":
		if p.allSelected {
			p.allSelected = false
			p.cursor = 0
		} else {
			p.cursor = max(0, p.cursor-1)
		}
	case "\x1b[C", "\x1bOC":
		if p.allSelected {
			p.allSelected = false
			p.cursor = len(p.line)
		} else {
			p.cursor = min(len(p.line), p.cursor+1)
		}
	case "\x1b[H", "\x1bOH", "\x1b[1~", "\x1b[7~":
		p.allSelected = false
		p.cursor = 0
	case "\x1b[F", "\x1bOF", "\x1b[4~", "\x1b[8~":
		p.allSelected = false
		p.cursor = len(p.line)
	case "\x1b[3~":
		if p.allSelected {
			p.line = nil
			p.cursor = 0
			p.allSelected = false
			return searchFeedResult{changed: true}
		}
		if p.cursor < len(p.line) {
			p.line = append(p.line[:p.cursor], p.line[p.cursor+1:]...)
			return searchFeedResult{changed: true}
		}
	}
	return searchFeedResult{}
}
