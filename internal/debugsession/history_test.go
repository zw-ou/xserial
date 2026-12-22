package debugsession

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func ptr(n int) *int { return &n }

func raw(t *testing.T, result ReadResult) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(result.DataBase64)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertFaultCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected fault %q, got nil", code)
	}
	var f *Fault
	if !errors.As(err, &f) || f.Code != code {
		t.Fatalf("err = %v (%T), want fault code %q", err, err, code)
	}
}

func TestReadPaginationReplayAndHistoryGap(t *testing.T) {
	h := newHistory("session", 8)
	h.append([]byte("abcdefghijkl"))
	in := ReadInput{Cursor: "session:0", WaitMS: ptr(0), MaxBytes: ptr(4), Format: "text+base64"}
	first, err := h.read(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if raw(t, first) != "efgh" || first.Reason != "gap" || first.DroppedBytes != 4 || !first.HasMore || first.NextCursor != "session:8" {
		t.Fatalf("first = %+v", first)
	}
	again, err := h.read(context.Background(), in)
	if err != nil || again != first {
		t.Fatalf("repeated read = %+v, %v; want %+v", again, err, first)
	}
	in.Cursor = first.NextCursor
	second, err := h.read(context.Background(), in)
	if err != nil || raw(t, second) != "ijkl" || second.HasMore || second.DroppedBytes != 0 {
		t.Fatalf("second = %+v, %v", second, err)
	}
	checkpoint, err := h.read(context.Background(), ReadInput{Cursor: "now", WaitMS: ptr(0)})
	if err != nil || checkpoint.Bytes != 0 || checkpoint.NextCursor != "session:12" {
		t.Fatalf("checkpoint = %+v, %v", checkpoint, err)
	}
}

func TestReadTailsAndPreservesBinary(t *testing.T) {
	h := newHistory("s", 128)
	h.append([]byte("earlier\r\n\x1b[31merror\x1b[0m\r\nprompt>\x00\xff"))
	result, err := h.read(context.Background(), ReadInput{WaitMS: ptr(0), Format: "text+base64"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != "earlier\nerror\nprompt>\\x00\uFFFD" {
		t.Fatalf("display = %q", result.Output)
	}
	if got := raw(t, result); got != "earlier\r\n\x1b[31merror\x1b[0m\r\nprompt>\x00\xff" {
		t.Fatalf("raw = %q", got)
	}
	tail, err := h.read(context.Background(), ReadInput{WaitMS: ptr(0), MaxBytes: ptr(2), Format: "base64"})
	if err != nil || raw(t, tail) != "\x00\xff" || tail.DroppedBytes != 0 || tail.Output != "" {
		t.Fatalf("tail = %+v, %v", tail, err)
	}
}

func TestReadFormatsAndDefaultMaxBytes(t *testing.T) {
	h := newHistory("s", 16384)
	payload := []byte(strings.Repeat("A", 5000))
	h.append(payload)

	def, err := h.read(context.Background(), ReadInput{WaitMS: ptr(0)})
	if err != nil {
		t.Fatal(err)
	}
	if def.Bytes != 4096 || len(def.Output) != 4096 || def.DataBase64 != "" || def.DataHex != "" {
		t.Fatalf("default format/max_bytes = bytes:%d out:%d b64:%q hex:%q", def.Bytes, len(def.Output), def.DataBase64, def.DataHex)
	}

	h2 := newHistory("h", 64)
	h2.append([]byte{0x01, 0xAB, 0xff})

	textOnly, err := h2.read(context.Background(), ReadInput{Cursor: "h:0", WaitMS: ptr(0), Format: "text"})
	if err != nil {
		t.Fatal(err)
	}
	if textOnly.Output != "\\x01\uFFFD" || textOnly.DataHex != "" || textOnly.DataBase64 != "" {
		t.Fatalf("textOnly = %+v", textOnly)
	}

	hexOnly, err := h2.read(context.Background(), ReadInput{Cursor: "h:0", WaitMS: ptr(0), Format: "hex"})
	if err != nil {
		t.Fatal(err)
	}
	if hexOnly.DataHex != "01abff" || hexOnly.Output != "" || hexOnly.DataBase64 != "" {
		t.Fatalf("hexOnly = %+v", hexOnly)
	}

	b64Only, err := h2.read(context.Background(), ReadInput{Cursor: "h:0", WaitMS: ptr(0), Format: "base64"})
	if err != nil {
		t.Fatal(err)
	}
	if b64Only.DataBase64 != base64.StdEncoding.EncodeToString([]byte{0x01, 0xAB, 0xff}) || b64Only.Output != "" || b64Only.DataHex != "" {
		t.Fatalf("b64Only = %+v", b64Only)
	}

	both, err := h2.read(context.Background(), ReadInput{Cursor: "h:0", WaitMS: ptr(0), Format: "text+base64"})
	if err != nil {
		t.Fatal(err)
	}
	if both.Output != "\\x01\uFFFD" || both.DataBase64 != base64.StdEncoding.EncodeToString([]byte{0x01, 0xAB, 0xff}) || both.DataHex != "" {
		t.Fatalf("both = %+v", both)
	}
}

func TestDisplayAndCleanWithMapCRCollapseAndANSI(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"cr_progress", []byte("10%\r50%\r100%\r\nDone> "), "100%\nDone> "},
		{"cr_shrink", []byte("loading...\rOK\n"), "OK\n"},
		{"crlf_double_cr", []byte("OK\r\r\nnext"), "OK\nnext"},
		{"cr_trailing", []byte("hello\r"), "hello"},
		{"cr_with_ansi", []byte("old\r\x1b[32mnew\x1b[0m\n"), "new\n"},
		{"osc_with_utf8", []byte("\x1b]0;标题\x07prompt> "), "prompt> "},
		{"invalid_utf8_run", []byte("a\xff\xfe\x9bb"), "a\uFFFDb"},
		{"controls_tab_nl", []byte("a\tb\x00\x07\x7fc\n"), "a\tb\\x00\\x07\\x7fc\n"},
	}
	for _, tc := range cases {
		if got := Display(tc.raw); got != tc.want {
			t.Errorf("%s: Display = %q, want %q", tc.name, got, tc.want)
		}
	}

	rawInput := []byte("10%\r\x1b[32mroot@box\x1b[0m:~# ")
	cleaned, starts, ends := cleanWithMap(rawInput)
	if cleaned != "root@box:~# " {
		t.Fatalf("cleaned = %q", cleaned)
	}
	// 'r' in root@box starts after "10%\r\x1b[32m" (4 + 5 = 9)
	if starts[0] != 9 || ends[0] != 10 {
		t.Fatalf("first char range = [%d,%d), want [9,10)", starts[0], ends[0])
	}
	// ':' starts after "\x1b[0m" (9 + 8 + 4 = 21)
	idxColon := strings.IndexByte(cleaned, ':')
	if starts[idxColon] != 21 || ends[len(cleaned)-1] != len(rawInput) {
		t.Fatalf("colon=%d end=%d, want 21, %d", starts[idxColon], ends[len(cleaned)-1], len(rawInput))
	}
}

func TestReadWaitsForDataAndReturnsAfterIdle(t *testing.T) {
	h := newHistory("s", 128)
	done := make(chan ReadResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := h.read(context.Background(), ReadInput{Cursor: "s:0", WaitMS: ptr(1000), IdleMS: ptr(5), Format: "text+base64"})
		done <- result
		errCh <- err
	}()
	h.append([]byte("split "))
	h.append([]byte("response>"))
	select {
	case result := <-done:
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
		if raw(t, result) != "split response>" || result.Reason != "idle" {
			t.Fatalf("result = %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not return")
	}
}

func TestReadUntilLiteralRegexWindowAndIdleIgnore(t *testing.T) {
	// 1. Literal match across ANSI escapes & prompt without trailing \n.
	h := newHistory("s", 4096)
	h.append([]byte("booting...\r\n\x1b[32muboot\x1b[0m=> extra"))
	res, err := h.read(context.Background(), ReadInput{
		Cursor:    "s:0",
		WaitMS:    ptr(0),
		Until:     "uboot=>",
		UntilMode: "literal",
	})
	if err != nil {
		t.Fatal(err)
	}
	// "booting...\r\n" (12) + "\x1b[32m" (5) = 17 -> start of "uboot"
	// 17 + "uboot" (5) + "\x1b[0m" (4) + "=>" (2) = 28 -> end of "=>"
	if res.Reason != "match" || res.MatchCursor != "s:17" || res.NextCursor != "s:28" || !res.HasMore {
		t.Fatalf("literal match = %+v", res)
	}
	if res.Output != "booting...\nuboot=>" || res.Bytes != 28 {
		t.Fatalf("literal output/bytes = %+v", res)
	}

	// Follow-up read from NextCursor gets remaining " extra".
	next, err := h.read(context.Background(), ReadInput{Cursor: res.NextCursor, WaitMS: ptr(0)})
	if err != nil || next.Output != " extra" || next.HasMore {
		t.Fatalf("follow-up = %+v, %v", next, err)
	}

	// 2. Regex match exceeding max_bytes: must NOT stop prematurely at max_bytes;
	// returns tail max_bytes window ending at matchEnd and sets SkippedBytes.
	h2 := newHistory("s2", 4096)
	h2.append([]byte("0123456789\r\nREADY #42\r\ntrailing"))
	res2, err := h2.read(context.Background(), ReadInput{
		Cursor:    "s2:0",
		WaitMS:    ptr(0),
		MaxBytes:  ptr(9),
		Until:     `READY #\d+`,
		UntilMode: "regex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Reason != "match" || res2.MatchCursor != "s2:12" || res2.NextCursor != "s2:21" || !res2.HasMore {
		t.Fatalf("regex match = %+v", res2)
	}
	if res2.Output != "READY #42" || res2.Bytes != 9 || res2.SkippedBytes != 12 {
		t.Fatalf("regex window = %+v", res2)
	}

	// 3. Streaming until ignores idle_ms while waiting for pattern.
	h3 := newHistory("s3", 1024)
	done := make(chan ReadResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, e := h3.read(context.Background(), ReadInput{
			Cursor: "s3:0",
			WaitMS: ptr(1000),
			IdleMS: ptr(5),
			Until:  "DONE",
		})
		done <- r
		errCh <- e
	}()
	h3.append([]byte("working..."))
	time.Sleep(25 * time.Millisecond) // Longer than IdleMS=5ms
	h3.append([]byte(" DONE"))
	select {
	case r := <-done:
		if e := <-errCh; e != nil {
			t.Fatal(e)
		}
		if r.Reason != "match" || r.Output != "working... DONE" || r.MatchCursor != "s3:11" || r.NextCursor != "s3:15" {
			t.Fatalf("streaming until = %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("streaming until did not finish")
	}
}

func TestReadUntilDeadlineGapAndDetachedAdvanceNextCursor(t *testing.T) {
	// Deadline expiration without match advances NextCursor and returns tail window.
	h := newHistory("d", 1024)
	h.append([]byte("0123456789abcdef"))
	res, err := h.read(context.Background(), ReadInput{
		Cursor:   "d:0",
		WaitMS:   ptr(5),
		MaxBytes: ptr(6),
		Until:    "NEVER",
		Format:   "hex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != "deadline" || res.NextCursor != "d:16" || res.Bytes != 6 || res.SkippedBytes != 10 || res.HasMore {
		t.Fatalf("deadline = %+v", res)
	}
	if res.DataHex != hex.EncodeToString([]byte("abcdef")) {
		t.Fatalf("hex = %q", res.DataHex)
	}

	// Snapshot with wait_ms=0 without match.
	snap, err := h.read(context.Background(), ReadInput{
		Cursor:   "d:0",
		WaitMS:   ptr(0),
		MaxBytes: ptr(4),
		Until:    "NEVER",
	})
	if err != nil || snap.Reason != "snapshot" || snap.NextCursor != "d:16" || snap.Output != "cdef" || snap.SkippedBytes != 12 {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}

	// Gap in until mode.
	hg := newHistory("g", 8)
	hg.append([]byte("abcdefghijkl"))
	gap, err := hg.read(context.Background(), ReadInput{
		Cursor:   "g:0",
		WaitMS:   ptr(0),
		MaxBytes: ptr(4),
		Until:    "ijkl",
	})
	if err != nil || gap.Reason != "gap" || gap.DroppedBytes != 4 || gap.NextCursor != "g:12" || gap.Output != "ijkl" || gap.SkippedBytes != 4 {
		t.Fatalf("gap = %+v, %v", gap, err)
	}

	// Detached in until mode without match.
	hd := newHistory("x", 64)
	hd.append([]byte("abcdef"))
	hd.finish("detached", nil)
	det, err := hd.read(context.Background(), ReadInput{
		Cursor:   "x:0",
		WaitMS:   ptr(100),
		MaxBytes: ptr(3),
		Until:    "MISSING",
	})
	if err != nil || det.Reason != "detached" || det.NextCursor != "x:6" || det.Output != "def" || det.SkippedBytes != 3 {
		t.Fatalf("detached = %+v, %v", det, err)
	}
}

func TestReadExcludeAndTailLines(t *testing.T) {
	h := newHistory("f", 4096)
	h.append([]byte("boot\ndebug: hb1\nerror: disk\ndebug: hb2\nready\n"))

	res, err := h.read(context.Background(), ReadInput{
		Cursor:    "f:0",
		WaitMS:    ptr(0),
		Exclude:   `^debug:`,
		TailLines: ptr(2),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "error: disk\nready\n" || res.FilteredLines != 2 || res.OmittedLines != 1 {
		t.Fatalf("exclude+tail = %+v", res)
	}

	// Exclude everything leaves empty output.
	empty, err := h.read(context.Background(), ReadInput{
		Cursor:  "f:0",
		WaitMS:  ptr(0),
		Exclude: `.*`,
	})
	if err != nil || empty.Output != "" || empty.FilteredLines != 5 || empty.OmittedLines != 0 {
		t.Fatalf("exclude all = %+v, %v", empty, err)
	}

	// Allowed with text+base64.
	tb, err := h.read(context.Background(), ReadInput{
		Cursor:    "f:0",
		WaitMS:    ptr(0),
		Format:    "text+base64",
		TailLines: ptr(1),
	})
	if err != nil || tb.Output != "ready\n" || tb.OmittedLines != 4 || tb.DataBase64 == "" {
		t.Fatalf("text+base64 tail = %+v, %v", tb, err)
	}
}

func TestReadDeadlineCancellationAndDisconnect(t *testing.T) {
	h := newHistory("s", 128)
	started := time.Now()
	result, err := h.read(context.Background(), ReadInput{Cursor: "s:0", WaitMS: ptr(5)})
	if err != nil || result.Reason != "deadline" || result.Bytes != 0 || time.Since(started) < 5*time.Millisecond {
		t.Fatalf("timeout = %+v, %v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := h.read(ctx, ReadInput{Cursor: "s:0", WaitMS: ptr(30000)}); done <- err }()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
	h.append([]byte("last bytes"))
	h.finish("disconnected", errors.New("device removed"))
	result, err = h.read(context.Background(), ReadInput{Cursor: "s:0", Format: "text+base64"})
	if err != nil || result.Reason != "disconnected" || raw(t, result) != "last bytes" || result.Error != "device removed" {
		t.Fatalf("disconnect = %+v, %v", result, err)
	}
}

func TestReadRejectsInvalidInputs(t *testing.T) {
	h := newHistory("s", 128)
	assertFaultCode(t, func() error { _, err := h.read(context.Background(), ReadInput{Cursor: "old:0"}); return err }(), "stale_cursor")
	for _, in := range []ReadInput{
		{Cursor: "s:1"},
		{Cursor: "s:bad"},
		{WaitMS: ptr(-1)},
		{WaitMS: ptr(30001)},
		{IdleMS: ptr(-1)},
		{IdleMS: ptr(5001)},
		{MaxBytes: ptr(0)},
		{MaxBytes: ptr(65537)},
		{Format: "xml"},
		{UntilMode: "glob"},
		{Until: "[", UntilMode: "regex"},
		{Exclude: "["},
		{Exclude: "x", Format: "hex"},
		{Exclude: "x", Format: "base64"},
		{TailLines: ptr(0)},
		{TailLines: ptr(501)},
		{TailLines: ptr(5), Format: "hex"},
		{TailLines: ptr(5), Format: "base64"},
	} {
		_, err := h.read(context.Background(), in)
		assertFaultCode(t, err, "invalid_argument")
	}
}

func TestHistoryClearPreservesMonotonicCursorsAndReportsGaps(t *testing.T) {
	h := newHistory("s", 128)
	if cleared, cursor, _, _ := h.clear(); cleared != 0 || cursor != "s:0" {
		t.Fatalf("empty clear = (%d, %q), want (0, s:0)", cleared, cursor)
	}

	h.append([]byte("old-error-line\n"))
	cleared, cursor, state, _ := h.clear()
	if cleared != 15 || cursor != "s:15" || state != "connected" {
		t.Fatalf("clear = (%d, %q, %q), want (15, s:15, connected)", cleared, cursor, state)
	}

	// Cursor-less read and search after clear see empty history without a spurious gap.
	afterRead, err := h.read(context.Background(), ReadInput{WaitMS: ptr(0), Format: "text+base64"})
	if err != nil {
		t.Fatal(err)
	}
	if afterRead.Bytes != 0 || afterRead.Reason != "snapshot" || afterRead.DroppedBytes != 0 || afterRead.NextCursor != "s:15" {
		t.Fatalf("after clear read = %+v", afterRead)
	}
	cfg, err := parseSearchConfig(SearchInput{Pattern: "old"})
	if err != nil {
		t.Fatal(err)
	}
	afterSearch, err := h.search(context.Background(), SearchInput{Pattern: "old"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if afterSearch.TotalMatches != 0 || afterSearch.ScannedBytes != 0 || afterSearch.StartCursor != "s:15" || afterSearch.EndCursor != "s:15" || afterSearch.DroppedBytes != 0 {
		t.Fatalf("after clear search = %+v", afterSearch)
	}

	// Pre-clear cursors report a gap and advance to the post-clear start.
	gapRead, err := h.read(context.Background(), ReadInput{Cursor: "s:0", WaitMS: ptr(0)})
	if err != nil || gapRead.Reason != "gap" || gapRead.DroppedBytes != 15 || gapRead.NextCursor != "s:15" {
		t.Fatalf("pre-clear stream read = %+v, %v", gapRead, err)
	}
	gapUntil, err := h.read(context.Background(), ReadInput{Cursor: "s:4", Until: "old", WaitMS: ptr(50)})
	if err != nil || gapUntil.Reason != "gap" || gapUntil.DroppedBytes != 11 || gapUntil.NextCursor != "s:15" {
		t.Fatalf("pre-clear until read = %+v, %v", gapUntil, err)
	}
	gapSearch, err := h.search(context.Background(), SearchInput{Pattern: "old", SinceCursor: "s:4"}, cfg)
	if err != nil || gapSearch.DroppedBytes != 11 || gapSearch.ScannedBytes != 0 {
		t.Fatalf("pre-clear search = %+v, %v", gapSearch, err)
	}

	// New output after clear works cleanly without seeing cleared bytes.
	h.append([]byte("new-ok\n"))
	newRead, err := h.read(context.Background(), ReadInput{WaitMS: ptr(0), Format: "text+base64"})
	if err != nil || raw(t, newRead) != "new-ok\n" || newRead.DroppedBytes != 0 || newRead.NextCursor != "s:22" {
		t.Fatalf("post-clear read = %+v, %v", newRead, err)
	}
	newCfg, err := parseSearchConfig(SearchInput{Pattern: "new-ok"})
	if err != nil {
		t.Fatal(err)
	}
	newSearch, err := h.search(context.Background(), SearchInput{Pattern: "new-ok"}, newCfg)
	if err != nil || newSearch.TotalMatches != 1 || newSearch.ScannedBytes != 7 || newSearch.Matches[0].Cursor != "s:15" {
		t.Fatalf("post-clear search = %+v, %v", newSearch, err)
	}

	// Waiting until-read wakes immediately when cleared and reports gap.
	waitDone := make(chan ReadResult, 1)
	go func() {
		res, _ := h.read(context.Background(), ReadInput{Cursor: "s:15", Until: "never", WaitMS: ptr(5000)})
		waitDone <- res
	}()
	time.Sleep(10 * time.Millisecond)
	h.clear()
	select {
	case woke := <-waitDone:
		if woke.Reason != "gap" || woke.DroppedBytes != 7 || woke.NextCursor != "s:22" {
			t.Fatalf("woken until read = %+v", woke)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting readUntil did not wake on clear")
	}
}
