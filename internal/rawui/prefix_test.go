package rawui

import (
	"bytes"
	"context"
	"strings"
	"testing"

	session "github.com/zw-ou/xserial/internal/middleware"
)

func TestParsePrefixKey(t *testing.T) {
	for _, tc := range []struct {
		spec  string
		key   byte
		label string
	}{
		{"C-a", 0x01, "<C-a>"},
		{"c-A", 0x01, "<C-a>"},
		{"^A", 0x01, "<C-a>"},
		{"<C-p>", 0x10, "<C-p>"},
		{" C-z ", 0x1a, "<C-z>"},
		{`C-\`, 0x1c, `<C-\>`},
		{"C-]", 0x1d, "<C-]>"},
		{"C-_", 0x1f, "<C-_>"},
	} {
		key, err := ParsePrefixKey(tc.spec)
		if err != nil || key != tc.key || prefixLabel(key) != tc.label {
			t.Fatalf("ParsePrefixKey(%q) = %#x, %v, label %q; want %#x, %q", tc.spec, key, err, prefixLabel(key), tc.key, tc.label)
		}
	}
	for _, tc := range []struct{ spec, err string }{
		{"", "invalid prefix key"},
		{"a", "invalid prefix key"},
		{"C-1", "invalid prefix key"},
		{"C-ab", "invalid prefix key"},
		{"M-a", "invalid prefix key"},
		{"C-u", "<C-u> is the YMODEM upload command"},
		{"C-d", "<C-d> is the YMODEM download command"},
		{"C-m", "<C-m> is Enter"},
		{"C-i", "<C-i> is Tab"},
	} {
		if _, err := ParsePrefixKey(tc.spec); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Fatalf("ParsePrefixKey(%q) error = %v, want %q", tc.spec, err, tc.err)
		}
	}
}

func TestRawFrontendUsesConfiguredPrefixKey(t *testing.T) {
	const prefix = 0x01 // C-a
	ctx, cancel := context.WithCancel(context.Background())
	endpoint := &fakeEndpoint{events: make(chan session.Event), cancel: cancel}
	var local bytes.Buffer
	frontend := New(Config{
		Terminal:  &fakeTerminal{},
		Input:     bytes.NewReader([]byte{DefaultPrefixKey, 'h', prefix, prefix, prefix, 'h', prefix, 'q'}),
		Output:    &bytes.Buffer{},
		Local:     &local,
		PrefixKey: prefix,
	})
	if err := frontend.Run(ctx, endpoint); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	// C-p is ordinary input now; C-a C-a sends a literal C-a.
	if got := endpoint.sentBytes(); !bytes.Equal(got, []byte{DefaultPrefixKey, 'h', prefix}) {
		t.Fatalf("serial output = %v", got)
	}
	help := local.String()
	if !strings.Contains(help, "<C-a> h ") || !strings.Contains(help, "<C-a> <C-a>    send <C-a>") || strings.Contains(help, "<C-p>") {
		t.Fatalf("help = %q", help)
	}
}

func TestStatusBarShowsConfiguredPrefixKey(t *testing.T) {
	b := &StatusBar{width: 80, state: "Connected", cfg: statusTestConfig, prefix: "<C-a>"}
	if line := b.view(); !strings.HasSuffix(line, "  <C-a> h help") {
		t.Fatalf("view = %q", line)
	}
	b.mode = inputAfterPrefix
	if line := b.view(); !strings.HasPrefix(line, "<C-a> cu.usbserial-1110 ") {
		t.Fatalf("pending view = %q", line)
	}
}
