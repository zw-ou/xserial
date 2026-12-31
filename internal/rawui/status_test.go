package rawui

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	session "github.com/zw-ou/xserial/internal/middleware"
)

func TestStatusBarLifecycleAndResize(t *testing.T) {
	var out bytes.Buffer
	width, height := 80, 24
	b := &StatusBar{dst: &out, parser: ansi.NewParser(), size: func() (int, int, error) { return width, height, nil }}
	cfg := session.ConnectionConfig{PortName: "/dev/cu.usbserial", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}
	if err := b.start(cfg); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\x1b[1;23r") || !strings.Contains(got, "115200 8N1") || strings.Contains(got, "1049") {
		t.Fatalf("initial screen: %q", got)
	}
	if got := out.String(); !strings.HasPrefix(got, "\x1b7\x1b[r\x1b8\x1bD\x1bM\x1b7\x1b[1;23r\x1b8") {
		t.Fatalf("startup must preserve the content cursor: %q", got)
	}
	b.update("Reconnecting", inputNormal)
	out.Reset()
	if _, err := b.refresh(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), " reconnecting") {
		t.Fatal("missing connection state")
	}
	width, height = 60, 15
	out.Reset()
	resized, err := b.refresh()
	if err != nil || !resized || !strings.Contains(out.String(), "\x1b[1;14r") {
		t.Fatalf("resize=%v err=%v screen=%q", resized, err, out.String())
	}
	if strings.Contains(out.String(), "\x1b[14;1H") || !strings.Contains(out.String(), "\x1b[1;14r\x1b8") {
		t.Fatalf("resize must restore the content cursor: %q", out.String())
	}
	// The terminal may have reflowed or moved the old row anywhere below the
	// content cursor, so the resize erases that whole area.
	if got := out.String(); !strings.HasPrefix(got, "\x1b7\x1b[r\x1b8\x1bD\x1bM\x1b7\x1b[B\x1b[0m\x1b[2K\x1b[J\x1b8\x1b[1;14r\x1b8") || strings.Contains(got, "\x1b[24;1H") {
		t.Fatalf("resize must erase below the content cursor: %q", got)
	}
	out.Reset()
	if err := b.close(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\x1b[r") || !strings.Contains(got, "\x1b[15;1H\x1b[2K") || !strings.HasSuffix(got, "\x1b8") {
		t.Fatalf("restore: %q", got)
	}

}

var statusTestConfig = session.ConnectionConfig{PortName: "/dev/cu.usbserial-1110", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}

func TestStatusBarShowsPortSettingsTrafficAndHelp(t *testing.T) {
	b := &StatusBar{width: 80, state: "Connected", cfg: statusTestConfig, traffic: func() (uint64, uint64) { return 1229, 34 * 1024 }}
	b.sampleTraffic()
	want := "cu.usbserial-1110 115200 8N1  rx 34K tx 1.3K"
	want += strings.Repeat(" ", 79-len(want)-len("<C-p> h help")) + "<C-p> h help"
	if got := b.view(); got != want {
		t.Fatalf("view = %q, want %q", got, want)
	}
	b.color = true
	if got := ansi.Strip(b.view()); got != want {
		t.Fatalf("colored view = %q, want %q", got, want)
	}
}

func TestStatusBarDropsTrafficThenHintThenTruncatesPort(t *testing.T) {
	b := &StatusBar{state: "Connected", cfg: statusTestConfig, traffic: func() (uint64, uint64) { return 1229, 34 * 1024 }}
	b.sampleTraffic()
	for _, tc := range []struct {
		width int
		want  string
	}{
		{80, "cu.usbserial-1110 115200 8N1  rx 34K tx 1.3K"},
		{45, "cu.usbserial-1110 115200 8N1"},
		{40, "cu.usbserial-1110 115200 8N1  <C-p> h"},
		{30, "cu.usbserial-1110 115200 8N1"},
		{20, "cu.usbs… 115200 8N1"},
	} {
		b.width = tc.width
		line := b.view()
		if ansi.StringWidth(line) >= tc.width {
			t.Fatalf("width %d overflow: %q", tc.width, line)
		}
		if got := strings.Join(strings.Fields(line), " "); !strings.HasPrefix(got, strings.Join(strings.Fields(tc.want), " ")) {
			t.Fatalf("width %d: %q, want prefix %q", tc.width, line, tc.want)
		}
		if tc.width < 80 && strings.Contains(line, "rx ") {
			t.Fatalf("width %d keeps traffic: %q", tc.width, line)
		}
	}
}

func TestStatusBarHintsFollowMode(t *testing.T) {
	b := &StatusBar{width: 80, state: "Connected", cfg: statusTestConfig}
	for _, tc := range []struct {
		mode inputState
		want string
	}{
		{inputNormal, "<C-p> h help"},
		{inputYMODEMUploadPath, "Tab complete  Enter send  Esc cancel"},
		{inputYMODEMTransfer, "Esc cancel"},
		{inputCancellingTransfer, "canceling…"},
	} {
		b.update("", tc.mode)
		if line := b.view(); !strings.HasSuffix(line, "  "+tc.want) {
			t.Fatalf("mode %d: %q, want hint %q", tc.mode, line, tc.want)
		}
	}
}

func TestStatusBarDoesNotSplitEscapeOrUTF8(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	b := &StatusBar{dst: file, parser: ansi.NewParser(), started: true, active: true, width: 80, height: 24, state: "Connected"}
	w := &statusWriter{bar: b, file: file}
	for _, pair := range [][2]string{{"\x1b[", "31mred"}, {"\xe5", "\x9b\xba"}, {"\x1b]0;title", "\a"}} {
		start, _ := file.Seek(0, io.SeekCurrent)
		if _, err := w.Write([]byte(pair[0])); err != nil {
			t.Fatal(err)
		}
		pos, _ := file.Seek(0, io.SeekCurrent)
		if pos-start != int64(len(pair[0])) {
			t.Fatal("status bytes inserted inside partial sequence")
		}
		if _, err := w.Write([]byte(pair[1])); err != nil {
			t.Fatal(err)
		}
		pos, _ = file.Seek(0, io.SeekCurrent)
		data := make([]byte, pos-start)
		if _, err := file.ReadAt(data, start); err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(data, []byte(pair[0]+pair[1]+"\x1b7")) {
			t.Fatalf("device sequence changed: %q", data)
		}
	}
}

func TestStatusBarDisabledForRedirectedOutput(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	local, err := os.CreateTemp(t.TempDir(), "local")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	b := NewStatusBar(output, local, nil)
	if err := b.start(session.ConnectionConfig{}); err != nil {
		t.Fatal(err)
	}
	if b.active {
		t.Fatal("enabled on redirected output")
	}
	want := []byte("\x1b[31mdevice\r\n")
	if _, err := b.Output.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := b.close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output.Name())
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("output %q error %v", got, err)
	}
	got, err = os.ReadFile(local.Name())
	if err != nil || len(got) != 0 {
		t.Fatalf("local %q error %v", got, err)
	}
}

func TestYMODEMProgressRemainsSeparateFromStatusBar(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint := &fakeEndpoint{events: make(chan session.Event, 1), cancel: cancel}
	endpoint.events <- session.YMODEMProgress{Direction: "upload", Written: 1024, Total: 2048}
	close(endpoint.events)
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	var local, footer bytes.Buffer
	bar := &StatusBar{dst: &footer, parser: ansi.NewParser(), size: func() (int, int, error) { return 80, 24, nil }}
	frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &bytes.Buffer{}, Local: &local, StatusBar: bar})
	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	if line := ansi.Strip(local.String()); !strings.Contains(line, "Sending") || !strings.Contains(line, "50%") {
		t.Fatalf("missing independent progress: %q", line)
	}
	if strings.Contains(footer.String(), "50%") {
		t.Fatal("progress duplicated in status bar")
	}
}

func TestStatusBarMarksPendingPrefixLikeTmux(t *testing.T) {
	b := &StatusBar{width: 80, state: "Connected", cfg: statusTestConfig, mode: inputAfterPrefix}
	if line := b.view(); !strings.HasPrefix(line, "<C-p> cu.usbserial-1110 115200 8N1  ") || !strings.HasSuffix(line, "  h help") {
		t.Fatalf("pending prefix view = %q", line)
	}
	b.color = true
	if line := b.view(); !strings.HasPrefix(line, "\x1b[7m<C-p>\x1b[0m ") {
		t.Fatalf("pending prefix must be reverse video: %q", line)
	}
	// On a narrow terminal the marker stays and the port name gives way.
	b.color, b.width = false, 20
	if line := b.view(); !strings.HasPrefix(line, "<C-p> ") || ansi.StringWidth(line) >= 20 {
		t.Fatalf("narrow pending prefix view = %q", line)
	}
}

func TestRawFrontendShowsPrefixUntilTheNextKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint := &fakeEndpoint{events: make(chan session.Event), cancel: cancel}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	var footer lockedBuffer
	bar := &StatusBar{dst: &footer, parser: ansi.NewParser(), size: func() (int, int, error) { return 80, 24, nil }}
	frontend := New(Config{Terminal: &fakeTerminal{}, Input: input, Output: &bytes.Buffer{}, Local: &bytes.Buffer{}, StatusBar: bar, Connection: statusTestConfig})
	done := make(chan error, 1)
	go func() { done <- frontend.Run(ctx, endpoint) }()
	lastLine := func() string {
		bar.mu.Lock()
		defer bar.mu.Unlock()
		return bar.lastLine
	}

	waitForCondition(t, func() bool { return strings.HasPrefix(lastLine(), "cu.usbserial-1110 ") })
	if _, err := writer.Write([]byte{DefaultPrefixKey}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool { return strings.HasPrefix(ansi.Strip(lastLine()), "<C-p> cu.usbserial-1110 ") })
	// An unbound key goes to the device together with the prefix and clears the marker.
	if _, err := writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool {
		return bytes.Equal(endpoint.sentBytes(), []byte{DefaultPrefixKey, 'x'}) && strings.HasPrefix(lastLine(), "cu.usbserial-1110 ")
	})
	if _, err := writer.Write([]byte{DefaultPrefixKey, 'q'}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestHumanSizeMatchesLsH(t *testing.T) {
	for _, tc := range []struct {
		n    uint64
		want string
	}{
		{0, "0"}, {1023, "1023"}, {1024, "1.0K"}, {1229, "1.3K"}, {1300, "1.3K"},
		{10 * 1024, "10K"}, {34*1024 + 1, "35K"}, {5*1024*1024 + 600*1024, "5.6M"}, {3 << 30, "3.0G"},
	} {
		if got := humanSize(tc.n); got != tc.want {
			t.Fatalf("humanSize(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestStatusBarShowsStateOnlyWhenNotConnected(t *testing.T) {
	for _, tc := range []struct{ state, want string }{
		{"Connected", "cu.usbserial-1110 115200 8N1  "},
		{"Reconnecting", "cu.usbserial-1110 115200 8N1 reconnecting  "},
		{"Disconnected", "cu.usbserial-1110 115200 8N1 disconnected  "},
	} {
		b := &StatusBar{width: 80, state: tc.state, cfg: statusTestConfig}
		if line := b.view(); !strings.HasPrefix(line, tc.want) {
			t.Fatalf("%s: %q, want prefix %q", tc.state, line, tc.want)
		}
		b.color = true
		if line := ansi.Strip(b.view()); !strings.HasPrefix(line, tc.want) {
			t.Fatalf("colored %s: %q, want prefix %q", tc.state, line, tc.want)
		}
	}
}

func TestStatusBarSearchInlineAndActiveQuery(t *testing.T) {
	b := &StatusBar{width: 80, state: "Connected", mode: inputSearch, cfg: statusTestConfig}
	b.search = statusSearch{input: "error", cursor: 5}
	line := b.view()
	if !strings.HasPrefix(line, "/error▏") || !strings.HasSuffix(line, "  Enter apply  <C-c> clear  Esc cancel") {
		t.Fatalf("search view = %q", line)
	}
	if ansi.StringWidth(line) > 79 {
		t.Fatalf("search view exceeded width: %d > 79 (%q)", ansi.StringWidth(line), line)
	}
	b.color = true
	if colored := ansi.Strip(b.view()); colored != line {
		t.Fatalf("colored search view = %q, want %q", colored, line)
	}

	b.width = 24
	b.search = statusSearch{input: "very-long-search-keyword", cursor: 24}
	if narrow := ansi.Strip(b.view()); ansi.StringWidth(narrow) > 23 {
		t.Fatalf("narrow search view exceeded width: %d > 23 (%q)", ansi.StringWidth(narrow), narrow)
	}

	// An applied query replaces the help hint, like less shows its pattern.
	b.width = 80
	b.mode = inputNormal
	b.search = statusSearch{activeQuery: "error"}
	if badge := ansi.Strip(b.view()); !strings.HasSuffix(badge, "  /error") {
		t.Fatalf("expected active query, got %q", badge)
	}
}

func TestStatusBarClearResetsRegionAndRedrawsFooter(t *testing.T) {
	var out bytes.Buffer
	b := &StatusBar{
		dst:     &out,
		parser:  ansi.NewParser(),
		started: true,
		active:  true,
		width:   80,
		height:  24,
		state:   "Connected",
		size:    func() (int, int, error) { return 80, 24, nil },
		cfg:     session.ConnectionConfig{PortName: "/dev/cu.usbserial", BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"},
	}

	cleared, err := b.clear()
	if err != nil || !cleared {
		t.Fatalf("clear = (%v, %v), want (true, nil)", cleared, err)
	}
	got := out.String()
	wantPrefix := "\x1b[0m\x1b[2J\x1b[3J\x1b[1;23r\x1b[H\x1b7\x1b[24;1H\x1b[0m\x1b[2K"
	if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, "\x1b8") || !strings.Contains(got, "115200 8N1") {
		t.Fatalf("clear output = %q", got)
	}

	// Mid-escape parser state cancels the unfinished sequence before clearing.
	b.parser.Advance(0x1b)
	b.parser.Advance('[')
	out.Reset()
	cleared, err = b.clear()
	if err != nil || !cleared {
		t.Fatalf("mid-escape clear = (%v, %v)", cleared, err)
	}
	if !strings.HasPrefix(out.String(), "\x18"+wantPrefix) {
		t.Fatalf("mid-escape clear output = %q", out.String())
	}
}
