package rawui

import "testing"

func feedSearchBytes(p *searchPrompt, input []byte) (last searchFeedResult) {
	for _, b := range input {
		last = p.feed(b)
	}
	return last
}

func TestSearchPromptEditingAndNavigation(t *testing.T) {
	var p searchPrompt
	p.begin("")
	res := feedSearchBytes(&p, []byte("err"))
	if !res.changed || p.text() != "err" || p.cursor != 3 {
		t.Fatalf("after typing 'err': res=%+v text=%q cursor=%d", res, p.text(), p.cursor)
	}

	// Left arrow + insert + Delete
	feedSearchBytes(&p, []byte("\x1b[D"))
	feedSearchBytes(&p, []byte("X"))
	if p.text() != "erXr" || p.cursor != 3 {
		t.Fatalf("after insert: text=%q cursor=%d", p.text(), p.cursor)
	}
	res = feedSearchBytes(&p, []byte("\x1b[3~"))
	if !res.changed || p.text() != "erX" {
		t.Fatalf("after delete: res=%+v text=%q", res, p.text())
	}

	// UTF-8 multi-byte input + Home + Backspace
	res = feedSearchBytes(&p, []byte("警"))
	if !res.changed || p.text() != "erX警" {
		t.Fatalf("after UTF-8 input: res=%+v text=%q", res, p.text())
	}
	res = feedSearchBytes(&p, []byte("\b"))
	if !res.changed || p.text() != "erX" {
		t.Fatalf("after backspace: res=%+v text=%q", res, p.text())
	}

	// Ctrl-C clears entire keyword
	res = feedSearchBytes(&p, []byte{0x03})
	if !res.changed || p.text() != "" || p.cursor != 0 {
		t.Fatalf("after Ctrl-C: res=%+v text=%q cursor=%d", res, p.text(), p.cursor)
	}

	// Enter submits
	feedSearchBytes(&p, []byte("warn"))
	res = p.feed('\r')
	if !res.submit || p.text() != "warn" {
		t.Fatalf("after Enter: res=%+v text=%q", res, p.text())
	}
}

func TestSearchPromptPreselectedAndEscape(t *testing.T) {
	var p searchPrompt
	p.begin("old")
	if !p.allSelected || p.text() != "old" {
		t.Fatalf("begin() state: allSelected=%v text=%q", p.allSelected, p.text())
	}

	// Typing replaces preselected keyword.
	res := p.feed('n')
	if !res.changed || p.allSelected || p.text() != "n" {
		t.Fatalf("replace preselected: res=%+v allSelected=%v text=%q", res, p.allSelected, p.text())
	}

	// Re-open with existing keyword and move right to deselect without clearing.
	p.begin("keep")
	feedSearchBytes(&p, []byte("\x1b[C"))
	if p.allSelected {
		t.Fatal("expected arrow right to clear allSelected")
	}
	p.feed('!')
	if p.text() != "keep!" {
		t.Fatalf("expected append after deselect, got %q", p.text())
	}

	// Bare Esc triggers pendingEsc.
	res = p.feed(0x1b)
	if !res.pendingEsc || !p.hasPendingBareEsc() {
		t.Fatalf("expected pendingEsc on bare Esc, got %+v", res)
	}
}
