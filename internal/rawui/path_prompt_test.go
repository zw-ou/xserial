package rawui

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	session "github.com/zw-ou/xserial/internal/middleware"
)

func TestUploadPathEditingAndCompletion(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"firmware one.bin", "firmware two.bin", "固件.bin", ".hidden", "Release.bin", "Äudio.bin", "MixedOne.bin", "mixedTwo.bin"} {
		if err := os.WriteFile(name, []byte("firmware"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir("build", 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, input, want string }{
		{"common prefix", "fi\t", "firmware "},
		{"uppercase common prefix", "FI\t", "firmware "},
		{"preserve filename case", "rel\t", "Release.bin"},
		{"Unicode case", "äu\t", "Äudio.bin"},
		{"mixed case common prefix", "MIX\t", "Mixed"},
		{"mixed case selects candidate on second tab", "MIX\t\t", "MixedOne.bin"},
		{"space in filename", "firmware o\t", "firmware one.bin"},
		{"quoted filename", "\"firmware o\t", "\"firmware one.bin\""},
		{"directory", "bu\t", "build" + string(os.PathSeparator)},
		{"uppercase directory", "BU\t", "build" + string(os.PathSeparator)},
		{"UTF8 backspace", "固错\x7f件.b\t", "固件.bin"},
		{"insert at cursor", "fime\x1b[D\x1b[Dr", "firme"},
		{"delete home end", "XfirmwareX\x1b[H\x1b[3~\x1b[F\x7f", "firmware"},
		{"clear input", "wrong\x15fi\t", "firmware "},
		{"clear entire path from middle", "固件.bin\x02\x02\x03", ""},
		{"edit after clearing entire path", "wrong.bin\x01\x03fi\t", "firmware "},
		{"unsupported key stays local", "fi\x1b[5~\t", "firmware "},
		{"bracketed paste", "\x1b[200~firmware one.bin\r\n\x1b[201~", "firmware one.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p pathPrompt
			var out bytes.Buffer
			for _, b := range []byte(tc.input) {
				if submit, cancel := p.feed(b, &out); submit || cancel {
					t.Fatalf("unexpected submit=%v cancel=%v", submit, cancel)
				}
			}
			if got := string(p.line); got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
	var p pathPrompt
	var out bytes.Buffer
	for _, b := range []byte("FI\t") {
		p.feed(b, &out)
	}
	if !strings.Contains(out.String(), "firmware one.bin") || !strings.Contains(out.String(), "firmware two.bin") {
		t.Fatalf("missing candidates: %q", out.String())
	}
	p.feed('\t', &out)
	if got := string(p.line); got != "firmware one.bin" {
		t.Fatalf("second tab path = %q, want %q", got, "firmware one.bin")
	}
}

func TestUploadPathMultiStagePrefixCompletion(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{
		"PL9x_APP_v1.bin",
		"PL9x_App_v2.bin",
		"PL9x_BOOT_v1.bin",
		"PL9x_BOOT_v2.bin",
	} {
		if err := os.WriteFile(name, []byte("firmware"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, input, want string }{
		{"first stage prefix", "pl\t", "PL9x_"},
		{"second stage uppercase", "pl\tA\t", "PL9x_APP_v"},
		{"second stage lowercase", "pl\ta\t", "PL9x_APP_v"},
		{"third stage unique v2", "pl\tA\t2\t", "PL9x_App_v2.bin"},
		{"third stage unique v1", "pl\tA\t1\t", "PL9x_APP_v1.bin"},
		{"second stage boot", "pl\tb\t", "PL9x_BOOT_v"},
		{"quoted multi stage", "\"pl\tA\t", "\"PL9x_APP_v"},
		{"quoted multi stage unique", "\"pl\tA\t1\t", "\"PL9x_APP_v1.bin\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p pathPrompt
			var out bytes.Buffer
			for _, b := range []byte(tc.input) {
				if submit, cancel := p.feed(b, &out); submit || cancel {
					t.Fatalf("unexpected submit=%v cancel=%v", submit, cancel)
				}
			}
			if got := string(p.line); got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUploadPathCaseCollision(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"Firmware.bin", "firmware.bin"} {
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Skip("filesystem does not support names differing only in case")
	}
	var p pathPrompt
	var out bytes.Buffer
	for _, b := range []byte("fir") {
		p.feed(b, &out)
	}
	if string(p.line) != "fir" || !p.showMenu || p.menuActive || p.ghostSuffix() != "" ||
		!strings.Contains(out.String(), "Firmware.bin") || !strings.Contains(out.String(), "firmware.bin") {
		t.Fatalf("ambiguous completion: path=%q showMenu=%v menuActive=%v ghost=%q output=%q",
			string(p.line), p.showMenu, p.menuActive, p.ghostSuffix(), out.String())
	}
	p.feed('\t', &out)
	if !p.menuActive || string(p.line) != "Firmware.bin" {
		t.Fatalf("first cycle: menuActive=%v path=%q, want %q", p.menuActive, string(p.line), "Firmware.bin")
	}
	p.feed('\t', &out)
	if string(p.line) != "firmware.bin" {
		t.Fatalf("second cycle = %q, want %q", string(p.line), "firmware.bin")
	}
}

func TestCommonPrefixCaseCollision(t *testing.T) {
	matches := []string{"Firmware.bin", "firmware.bin"}
	got := commonPrefix("fir", matches)
	if got != "fir" {
		t.Fatalf("commonPrefix = %q, want %q", got, "fir")
	}
	p := pathPrompt{
		line:     []rune("fir"),
		cursor:   3,
		showMenu: true,
		comp: pathCompletion{
			matches:     matches,
			common:      got,
			prefixMatch: true,
		},
	}
	if ghost := p.ghostSuffix(); ghost != "" {
		t.Fatalf("ghostSuffix = %q, want empty", ghost)
	}
}

func TestUploadPathSubstringFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"app_v1_release.bin", "boot_v1_debug.bin", "unique_tag_99.bin"} {
		if err := os.WriteFile(name, []byte("fw"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var p pathPrompt
	var out bytes.Buffer
	for _, b := range []byte("tag_99\t") {
		p.feed(b, &out)
	}
	if got := string(p.line); got != "unique_tag_99.bin" {
		t.Fatalf("unique substring path = %q, want %q", got, "unique_tag_99.bin")
	}

	p = pathPrompt{}
	out.Reset()
	for _, b := range []byte("v1") {
		p.feed(b, &out)
	}
	if !p.showMenu || len(p.comp.matches) != 2 || p.comp.prefixMatch {
		t.Fatalf("expected substring suggestions, got showMenu=%v matches=%v prefix=%v", p.showMenu, p.comp.matches, p.comp.prefixMatch)
	}
	p.feed('\t', &out)
	if got := string(p.line); got != "app_v1_release.bin" {
		t.Fatalf("first substring candidate = %q, want %q", got, "app_v1_release.bin")
	}
	p.feed('\t', &out)
	if got := string(p.line); got != "boot_v1_debug.bin" {
		t.Fatalf("second substring candidate = %q, want %q", got, "boot_v1_debug.bin")
	}
}

func TestUploadPathInteractiveNavigationAndCleanup(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"alpha.bin", "beta.bin", "gamma.bin"} {
		if err := os.WriteFile(name, []byte("fw"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir("sub", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("sub", "nested.bin"), []byte("fw"), 0600); err != nil {
		t.Fatal(err)
	}

	// Right arrow accepts ghost common prefix/unique completion at end of line.
	var p pathPrompt
	var out bytes.Buffer
	for _, b := range []byte("al\x1b[C") {
		p.feed(b, &out)
	}
	if got := string(p.line); got != "alpha.bin" {
		t.Fatalf("right arrow accept = %q, want %q", got, "alpha.bin")
	}

	// Tab / Shift-Tab / Down / Up cycle candidates and preserve trailing text.
	p = pathPrompt{width: 80, height: 24}
	out.Reset()
	for _, b := range []byte("a") {
		p.feed(b, &out)
	}
	if p.drawnLines == 0 || !strings.Contains(out.String(), "alpha.bin") {
		t.Fatalf("expected live candidate list, drawn=%d out=%q", p.drawnLines, out.String())
	}

	p = pathPrompt{width: 80, height: 24}
	out.Reset()
	for _, b := range []byte("\t") {
		p.feed(b, &out)
	}
	if !p.showMenu || p.menuActive {
		t.Fatalf("first Tab on empty should open menu without selecting item: show=%v active=%v", p.showMenu, p.menuActive)
	}
	// Down selects alpha.bin, Down moves to beta.bin (or next row), Shift-Tab wraps backward.
	for _, b := range []byte("\x1b[B") {
		p.feed(b, &out)
	}
	if !p.menuActive || string(p.line) != "alpha.bin" {
		t.Fatalf("after Down: active=%v line=%q", p.menuActive, string(p.line))
	}
	for _, b := range []byte("\x1b[Z") {
		p.feed(b, &out)
	}
	wantSub := "sub" + string(os.PathSeparator)
	if string(p.line) != wantSub {
		t.Fatalf("after Shift-Tab wrap: line=%q, want %q", string(p.line), wantSub)
	}
	// Enter on directory navigates into directory instead of submitting.
	if submit, cancel := p.feed('\r', &out); submit || cancel {
		t.Fatalf("Enter on directory should not submit/cancel: submit=%v cancel=%v", submit, cancel)
	}
	if string(p.line) != wantSub || !p.showMenu || !strings.Contains(out.String(), "nested.bin") {
		t.Fatalf("expected directory contents after Enter: line=%q show=%v out=%q", string(p.line), p.showMenu, out.String())
	}
	// Accept nested.bin and submit; drawnLines must be cleared to 0.
	for _, b := range []byte("\t") {
		p.feed(b, &out)
	}
	if got := string(p.line); got != filepath.Join("sub", "nested.bin") {
		t.Fatalf("nested completion = %q", got)
	}
	submit, cancel := p.feed('\r', &out)
	if !submit || cancel || p.drawnLines != 0 {
		t.Fatalf("submit failed or candidates not cleared: submit=%v cancel=%v drawn=%d", submit, cancel, p.drawnLines)
	}

	// Cancel clears candidates too.
	p = pathPrompt{width: 80, height: 24}
	out.Reset()
	for _, b := range []byte("a") {
		p.feed(b, &out)
	}
	if p.drawnLines == 0 {
		t.Fatal("expected drawn candidate lines before cancel")
	}
	p.clearCandidates(&out)
	if p.drawnLines != 0 {
		t.Fatalf("drawnLines after clearCandidates = %d, want 0", p.drawnLines)
	}
}

func TestUploadPathHomeDirectory(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	got, err := inputPath("\"~/firmware one.bin\"")
	if err != nil || got != filepath.Join(home, "firmware one.bin") {
		t.Fatalf("path=%q err=%v", got, err)
	}
}

func TestUploadFileSelectionRetriesAndKeepsKeysLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("固件 one.bin", []byte("firmware"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel}
	var local bytes.Buffer
	frontend := New(Config{
		Terminal: &fakeTerminal{},
		Input:    strings.NewReader("\x10\x15missing\r\x15固错\x7f件 O\t\x1b[D\x1b[C\r"),
		Output:   &bytes.Buffer{}, Local: &local,
	})
	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	if endpoint.ymodemUpload != "固件 one.bin" {
		t.Fatalf("upload=%q", endpoint.ymodemUpload)
	}
	if endpoint.sent.Len() != 0 {
		t.Fatalf("file selection leaked to serial: %q", endpoint.sent.String())
	}
	if !strings.Contains(local.String(), "xserial: upload failed:") || !strings.Contains(local.String(), "xserial: waiting for receiver (Esc cancels)") {
		t.Fatalf("output=%q", local.String())
	}
	if !strings.Contains(local.String(), "\x1b[?2004h") || !strings.Contains(local.String(), "\x1b[?2004l") {
		t.Fatal("bracketed paste not restored")
	}
}

func TestUploadPathReusedWithinSession(t *testing.T) {
	t.Chdir(t.TempDir())
	const name = "固件 one.bin"
	if err := os.WriteFile(name, []byte("firmware"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, input string }{
		{"repeat with Enter", "\x10\x15\r"},
		{"canceled edit preserves previous path", "\x10\x15\x15wrong.bin\x1by\x10\x15\r"},
		{"edit prefilled path", "\x10\x15\x15./固件 one.bin\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			endpoint := &fakeEndpoint{events: make(chan session.Event, 2), cancel: cancel, autoFinish: true}
			input, inputWriter, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			defer inputWriter.Close()
			local := &signalWriter{match: []byte("xserial: sent"), done: make(chan struct{})}
			frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &bytes.Buffer{}, Local: local})
			result := make(chan error, 1)
			go func() { result <- frontend.Run(ctx, endpoint) }()
			if _, err := inputWriter.WriteString("\x10\x15" + name + "\r"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-local.done:
			case <-ctx.Done():
				t.Fatal("first upload did not finish")
			}
			if _, err := inputWriter.WriteString(tc.input); err != nil {
				t.Fatal(err)
			}
			inputWriter.Close()
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(local.String(), "xserial: waiting for receiver"); got != 2 {
				t.Fatalf("started %d uploads, want 2: %q", got, local.String())
			}
			if !strings.Contains(local.String(), uploadPrompt+name) {
				t.Fatalf("missing prefilled path: %q", local.String())
			}
		})
	}
}
