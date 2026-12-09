package debugsession

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestSearchDirectionContextAndExactLineCursor(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID

	// Build lines with ANSI escapes and CR overwrite so raw offsets are non-trivial.
	chunk1 := "boot\r\n"                                 // 0..6: "boot" at 0
	chunk2 := "10%\r\x1b[31mERROR: disk full\x1b[0m\r\n" // 6..37: "ERROR: disk full" starts at 6 + 4 + 5 = 15
	chunk3 := "retry 1\r\n"                              // 37..46
	chunk4 := "error: timeout\r\n"                       // 46..62: "error: timeout" at 46
	chunk5 := "recovered"                                // 62..71
	s.Received(1, []byte(chunk1+chunk2+chunk3+chunk4+chunk5))

	// Default direction = tail (newest first), case-sensitive literal "ERROR".
	res, err := s.Search(context.Background(), SearchInput{
		SessionID: sid,
		Pattern:   "ERROR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 1 || res.Truncated || len(res.Matches) != 1 || res.ScannedBytes != 71 {
		t.Fatalf("res = %+v", res)
	}
	m := res.Matches[0]
	if m.Line != "ERROR: disk full" || m.Cursor != sid+":15" {
		t.Fatalf("match = %+v, want cursor %s:15", m, sid)
	}
	if !slices.Equal(m.Before, []string{"boot"}) || !slices.Equal(m.After, []string{"retry 1"}) {
		t.Fatalf("context = before:%v after:%v", m.Before, m.After)
	}

	// Reading from SearchMatch.Cursor starts directly at the matched line.
	r, err := s.Read(context.Background(), ReadInput{SessionID: sid, Cursor: m.Cursor, WaitMS: ptr(0), MaxBytes: ptr(16)})
	if err != nil || r.Output != "ERROR: disk full" {
		t.Fatalf("read from match cursor = %+v, %v", r, err)
	}

	// Case-insensitive search returns newest first on default tail, oldest first on head.
	ciTail, err := s.Search(context.Background(), SearchInput{
		SessionID:       sid,
		Pattern:         "error",
		CaseInsensitive: true,
		ContextLines:    ptr(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ciTail.Matches) != 2 || ciTail.Matches[0].Line != "error: timeout" || ciTail.Matches[1].Line != "ERROR: disk full" {
		t.Fatalf("tail matches = %+v", ciTail.Matches)
	}
	if ciTail.Matches[0].Before != nil || ciTail.Matches[0].After != nil {
		t.Fatalf("expected nil context when context_lines=0: %+v", ciTail.Matches[0])
	}

	ciHead, err := s.Search(context.Background(), SearchInput{
		SessionID:       sid,
		Pattern:         "error",
		CaseInsensitive: true,
		Direction:       "head",
		ContextLines:    ptr(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ciHead.Matches) != 2 || ciHead.Matches[0].Line != "ERROR: disk full" || ciHead.Matches[1].Line != "error: timeout" {
		t.Fatalf("head matches = %+v", ciHead.Matches)
	}
}

func TestSearchRegexMaxMatchesTruncationAndLineBytes(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID

	// Create a long line with multi-byte UTF-8 near the 64-byte boundary.
	longLine := strings.Repeat("a", 62) + "中" + "tail_ERR"
	s.Received(1, []byte("ERR-1\n"+longLine+"\nERR-3\nERR-4\n"))

	res, err := s.Search(context.Background(), SearchInput{
		SessionID:    sid,
		Pattern:      `ERR`,
		Mode:         "regex",
		Direction:    "head",
		ContextLines: ptr(0),
		MaxMatches:   ptr(2),
		MaxLineBytes: ptr(64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalMatches != 4 || !res.Truncated || len(res.Matches) != 2 {
		t.Fatalf("res = %+v", res)
	}
	if res.Matches[0].Line != "ERR-1" || res.Matches[0].Truncated {
		t.Fatalf("match[0] = %+v", res.Matches[0])
	}
	// 'a'*62 is 62 bytes; '中' is 3 bytes (would reach 65 > 64), so cut at 62 without splitting UTF-8.
	if res.Matches[1].Line != strings.Repeat("a", 62) || !res.Matches[1].Truncated {
		t.Fatalf("match[1] = %+v", res.Matches[1])
	}
}

func TestSearchSinceCursorGapStaleAndEmptyNonNilMatches(t *testing.T) {
	h := newHistory("s", 16)
	h.append([]byte("old1\nkeep1\nkeep2\n")) // len = 17, oldest = 1, dropped from 0 = 1

	// Non-matching search still returns non-nil []SearchMatch{} that marshals as [].
	cfg, err := parseSearchConfig(SearchInput{Pattern: "MISSING"})
	if err != nil {
		t.Fatal(err)
	}
	none, err := h.search(context.Background(), SearchInput{Pattern: "MISSING", SinceCursor: "s:0"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if none.Matches == nil || len(none.Matches) != 0 || none.DroppedBytes != 1 || none.StartCursor != "s:1" || none.EndCursor != "s:17" {
		t.Fatalf("none = %+v", none)
	}
	rawJSON, err := json.Marshal(none)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"matches":[]`) {
		t.Fatalf("json = %s", rawJSON)
	}

	// SinceCursor within buffer limits scan range.
	cfg2, err := parseSearchConfig(SearchInput{Pattern: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	since, err := h.search(context.Background(), SearchInput{Pattern: "keep", SinceCursor: "s:11"}, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	if since.TotalMatches != 1 || since.Matches[0].Line != "keep2" || since.DroppedBytes != 0 || since.ScannedBytes != 6 {
		t.Fatalf("since = %+v", since)
	}

	// Stale cursor from another session.
	_, err = h.search(context.Background(), SearchInput{Pattern: "keep", SinceCursor: "other:0"}, cfg2)
	assertFaultCode(t, err, "stale_cursor")

	// Malformed / ahead cursor.
	_, err = h.search(context.Background(), SearchInput{Pattern: "keep", SinceCursor: "s:999"}, cfg2)
	assertFaultCode(t, err, "invalid_argument")
}

func TestSearchValidationAndContextCancel(t *testing.T) {
	s := New(Connection{Port: "test"})
	s.ConnectionChanged(1, true)
	sid := s.Status().SessionID

	for _, in := range []SearchInput{
		{SessionID: sid, Pattern: ""},
		{SessionID: sid, Pattern: "x", Mode: "glob"},
		{SessionID: sid, Pattern: "[", Mode: "regex"},
		{SessionID: sid, Pattern: "x", Direction: "middle"},
		{SessionID: sid, Pattern: "x", ContextLines: ptr(-1)},
		{SessionID: sid, Pattern: "x", ContextLines: ptr(11)},
		{SessionID: sid, Pattern: "x", MaxMatches: ptr(0)},
		{SessionID: sid, Pattern: "x", MaxMatches: ptr(101)},
		{SessionID: sid, Pattern: "x", MaxLineBytes: ptr(63)},
		{SessionID: sid, Pattern: "x", MaxLineBytes: ptr(4097)},
	} {
		_, err := s.Search(context.Background(), in)
		assertFaultCode(t, err, "invalid_argument")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Search(ctx, SearchInput{SessionID: sid, Pattern: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
}
