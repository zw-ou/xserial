package serialcfg

import "testing"

func TestNormalizeParityAndParityCode(t *testing.T) {
	tests := []struct {
		in   string
		want string
		code string
	}{
		{"", "none", "N"},
		{"n", "none", "N"},
		{"NONE", "none", "N"},
		{"o", "odd", "O"},
		{"odd", "odd", "O"},
		{"E", "even", "E"},
		{"Even", "even", "E"},
		{"m", "mark", "M"},
		{"mark", "mark", "M"},
		{"S", "space", "S"},
		{"space", "space", "S"},
	}

	for _, tt := range tests {
		got, err := NormalizeParity(tt.in)
		if err != nil {
			t.Fatalf("NormalizeParity(%q) unexpected error: %v", tt.in, err)
		}
		if got != tt.want {
			t.Fatalf("NormalizeParity(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if code := ParityCode(tt.in); code != tt.code {
			t.Fatalf("ParityCode(%q) = %q, want %q", tt.in, code, tt.code)
		}
	}

	if _, err := NormalizeParity("invalid"); err == nil {
		t.Fatal("NormalizeParity(\"invalid\") succeeded, want error")
	}
	if got := ParityCode("invalid"); got != "N" {
		t.Fatalf("ParityCode(\"invalid\") = %q, want \"N\"", got)
	}
}

func TestParseSpec(t *testing.T) {
	tests := []struct {
		spec string
		want Config
	}{
		{"9600", Config{BaudRate: 9600, DataBits: 8, Parity: "none", StopBits: "1"}},
		{"9600,8", Config{BaudRate: 9600, DataBits: 8, Parity: "none", StopBits: "1"}},
		{"9600,8,n", Config{BaudRate: 9600, DataBits: 8, Parity: "none", StopBits: "1"}},
		{"9600,8,n,1", Config{BaudRate: 9600, DataBits: 8, Parity: "none", StopBits: "1"}},
		{"57600,7,e,2", Config{BaudRate: 57600, DataBits: 7, Parity: "even", StopBits: "2"}},
		{"115200,8,odd,1.5", Config{BaudRate: 115200, DataBits: 8, Parity: "odd", StopBits: "1.5"}},
	}

	for _, tt := range tests {
		got, err := ParseSpec(tt.spec)
		if err != nil {
			t.Fatalf("ParseSpec(%q) unexpected error: %v", tt.spec, err)
		}
		if got != tt.want {
			t.Fatalf("ParseSpec(%q) = %#v, want %#v", tt.spec, got, tt.want)
		}
	}

	for _, bad := range []string{"", "0", "baud", "9600,", "9600,0", "9600,4", "9600,9", "9600,8,", "9600,8,X", "9600,8,N,", "9600,8,N,3", "9600,8,N,1,extra"} {
		if _, err := ParseSpec(bad); err == nil {
			t.Fatalf("ParseSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(Config{BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "1"}); err != nil {
		t.Fatalf("Validate(valid) unexpected error: %v", err)
	}
	for _, bad := range []Config{
		{BaudRate: 0, DataBits: 8, Parity: "none", StopBits: "1"},
		{BaudRate: 115200, DataBits: 4, Parity: "none", StopBits: "1"},
		{BaudRate: 115200, DataBits: 8, Parity: "bad", StopBits: "1"},
		{BaudRate: 115200, DataBits: 8, Parity: "none", StopBits: "3"},
	} {
		if err := Validate(bad); err == nil {
			t.Fatalf("Validate(%#v) succeeded, want error", bad)
		}
	}
}
