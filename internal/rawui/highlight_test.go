package rawui

import (
	"bytes"
	"testing"
)

func TestHighlightWriterPassThroughWhenEmptyQuery(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	raw := []byte("\x1b[31mERROR\x1b[0m: hello \xff\xfe\r\n")
	if _, err := w.Write(raw); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Fatalf("got %q, want %q", out.Bytes(), raw)
	}
}

func TestHighlightWriterCaseInsensitiveAndUTF8(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	if err := w.SetQuery("err"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("ok Error err eRr\r\n")); err != nil {
		t.Fatal(err)
	}
	want := "ok <HL>Err\x1b[0mor <HL>err\x1b[0m <HL>eRr\x1b[0m\r\n"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}

	out.Reset()
	if err := w.SetQuery("告警"); err != nil {
		t.Fatal(err)
	}
	// Split UTF-8 rune across two writes.
	payload := []byte("状态: 告警!\r\n")
	if _, err := w.Write(payload[:8]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload[8:]); err != nil {
		t.Fatal(err)
	}
	wantUTF8 := "状态: <HL>告警\x1b[0m!\r\n"
	if out.String() != wantUTF8 {
		t.Fatalf("got %q, want %q", out.String(), wantUTF8)
	}
}

func TestHighlightWriterOverlappingAndCrossChunkMatches(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	if err := w.SetQuery("aab"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("aa")); err != nil {
		t.Fatal(err)
	}
	if !w.HasPending() {
		t.Fatal("expected pending prefix after 'aa'")
	}
	if _, err := w.Write([]byte("ab")); err != nil {
		t.Fatal(err)
	}
	if w.HasPending() {
		t.Fatal("expected no pending prefix after match")
	}
	want := "a<HL>aab\x1b[0m"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

func TestHighlightWriterFlushReleasesPartialPrefix(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	if err := w.SetQuery("error"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("er")); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected buffered prefix, got %q", out.String())
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "er" || w.HasPending() {
		t.Fatalf("after Flush(): out=%q pending=%v", out.String(), w.HasPending())
	}
}

func TestHighlightWriterPreservesSurroundingSGRAndEscapes(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	// Establish active color before query is even set.
	if _, err := w.Write([]byte("\x1b[31m")); err != nil {
		t.Fatal(err)
	}
	if err := w.SetQuery("fail"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("fa\x1b[2KFAIL\x1b[0m done")); err != nil {
		t.Fatal(err)
	}
	want := "\x1b[31mfa\x1b[2K<HL>FAIL\x1b[0m\x1b[31m\x1b[0m done"
	if out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

func TestHighlightWriterResetDisplayPreservesQuery(t *testing.T) {
	var out bytes.Buffer
	w := newHighlightWriterWithStyle(&out, "<HL>")
	if err := w.SetQuery("fail"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("\x1b[31mfa")); err != nil {
		t.Fatal(err)
	}
	if !w.HasPending() {
		t.Fatal("expected pending prefix before ResetDisplay")
	}
	w.ResetDisplay()
	if w.HasPending() || w.activeSGR != "" {
		t.Fatalf("ResetDisplay left state pending=%v activeSGR=%q", w.HasPending(), w.activeSGR)
	}
	out.Reset()
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected flush after ResetDisplay: %q", out.String())
	}
	if _, err := w.Write([]byte("FAIL")); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "<HL>FAIL\x1b[0m" {
		t.Fatalf("post-reset highlight = %q, want %q", got, "<HL>FAIL\x1b[0m")
	}
}
