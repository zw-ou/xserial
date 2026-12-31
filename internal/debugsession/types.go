// Package debugsession provides persistent, cursor-based device debugging.
package debugsession

import (
	"fmt"
)

const HistoryBytes = 1 << 20

type Fault struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *Fault) Error() string         { return f.Message }
func fault(code, message string) error { return &Fault{code, message} }

type Connection struct {
	Port     string `json:"port"`
	Baud     int    `json:"baud,omitempty" jsonschema:"Baud rate; default 115200"`
	DataBits int    `json:"data_bits,omitempty" jsonschema:"Data bits, 5 through 8; default 8"`
	Parity   string `json:"parity,omitempty" jsonschema:"N, O, E, M or S; default N"`
	StopBits string `json:"stop_bits,omitempty" jsonschema:"1, 1.5 or 2; default 1"`
}

type StatusResult struct {
	Sessions []Status `json:"sessions"`
}

type Status struct {
	SessionID  string          `json:"session_id,omitempty"`
	State      string          `json:"state"`
	Connection *Connection     `json:"connection,omitempty"`
	RXBytes    uint64          `json:"rx_bytes"`
	TXBytes    uint64          `json:"tx_bytes"`
	Cursor     string          `json:"cursor,omitempty"`
	Transfer   *TransferStatus `json:"transfer,omitempty"`
	Error      string          `json:"error,omitempty"`
}

type SendInput struct {
	SessionID string `json:"session_id"`
	Data      string `json:"data" jsonschema:"Exact data to send; include newline explicitly for shell commands"`
	Encoding  string `json:"encoding,omitempty" jsonschema:"text, hex or base64; default text"`
	TimeoutMS *int   `json:"timeout_ms,omitempty" jsonschema:"Host write wait budget, 1 through 30000 milliseconds; default 5000. Timeout does not undo bytes already sent."`
}

type SendResult struct {
	SessionID string `json:"session_id"`
	Cursor    string `json:"cursor"`
	Bytes     int    `json:"bytes"`
	Delivery  string `json:"delivery"`
}

type ReadInput struct {
	SessionID string `json:"session_id"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"Previous next_cursor or send cursor; omit for latest output, now for a checkpoint"`
	WaitMS    *int   `json:"wait_ms,omitempty" jsonschema:"Total wait budget in milliseconds, 0 through 30000; default 2000"`
	IdleMS    *int   `json:"idle_ms,omitempty" jsonschema:"Return after this much silence following data, 0 through 5000; default 150 (ignored while waiting for until)"`
	MaxBytes  *int   `json:"max_bytes,omitempty" jsonschema:"Maximum raw bytes returned, 1 through 65536; default 4096"`
	Format    string `json:"format,omitempty" jsonschema:"Output format: text (default), hex, base64 or text+base64"`
	Until     string `json:"until,omitempty" jsonschema:"Wait until pattern appears in ANSI-stripped output"`
	UntilMode string `json:"until_mode,omitempty" jsonschema:"Pattern mode for until: literal (default) or regex (RE2)"`
	Exclude   string `json:"exclude,omitempty" jsonschema:"RE2 regex of lines to omit from text output"`
	TailLines *int   `json:"tail_lines,omitempty" jsonschema:"Keep only the last N lines of text output, 1 through 500"`
}

type ReadResult struct {
	SessionID     string `json:"session_id"`
	Output        string `json:"output,omitempty"`
	DataHex       string `json:"data_hex,omitempty"`
	DataBase64    string `json:"data_base64,omitempty"`
	Bytes         int    `json:"bytes"`
	NextCursor    string `json:"next_cursor"`
	MatchCursor   string `json:"match_cursor,omitempty"`
	Reason        string `json:"reason"`
	HasMore       bool   `json:"has_more"`
	SkippedBytes  uint64 `json:"skipped_bytes,omitempty"`
	DroppedBytes  uint64 `json:"dropped_bytes"`
	FilteredLines int    `json:"filtered_lines,omitempty"`
	OmittedLines  int    `json:"omitted_lines,omitempty"`
	State         string `json:"state"`
	Error         string `json:"error,omitempty"`
}

type SearchInput struct {
	SessionID       string `json:"session_id"`
	Pattern         string `json:"pattern" jsonschema:"Non-empty literal substring or RE2 regex to search for"`
	Mode            string `json:"mode,omitempty" jsonschema:"Search mode: literal (default) or regex"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty" jsonschema:"Perform case-insensitive matching"`
	SinceCursor     string `json:"since_cursor,omitempty" jsonschema:"Start searching from this cursor; omit to search entire buffered history"`
	Direction       string `json:"direction,omitempty" jsonschema:"Result order: tail (default, newest first) or head (oldest first)"`
	ContextLines    *int   `json:"context_lines,omitempty" jsonschema:"Context lines before and after each match, 0 through 10; default 1"`
	MaxMatches      *int   `json:"max_matches,omitempty" jsonschema:"Maximum matches returned, 1 through 100; default 20"`
	MaxLineBytes    *int   `json:"max_line_bytes,omitempty" jsonschema:"Maximum bytes per returned line, 64 through 4096; default 512"`
}

type SearchMatch struct {
	Cursor    string   `json:"cursor"`
	Line      string   `json:"line"`
	Truncated bool     `json:"truncated,omitempty"`
	Before    []string `json:"before,omitempty"`
	After     []string `json:"after,omitempty"`
}

type SearchResult struct {
	SessionID    string        `json:"session_id"`
	Matches      []SearchMatch `json:"matches"`
	TotalMatches int           `json:"total_matches"`
	Truncated    bool          `json:"truncated"`
	ScannedBytes uint64        `json:"scanned_bytes"`
	StartCursor  string        `json:"start_cursor"`
	EndCursor    string        `json:"end_cursor"`
	DroppedBytes uint64        `json:"dropped_bytes"`
	State        string        `json:"state"`
	Error        string        `json:"error,omitempty"`
}

type TransferStatus struct {
	TransferID    string  `json:"transfer_id"`
	Direction     string  `json:"direction"`
	State         string  `json:"state"`
	Phase         string  `json:"phase,omitempty"`
	Path          string  `json:"path"`
	WrittenBytes  int64   `json:"written_bytes"`
	TotalBytes    int64   `json:"total_bytes"`
	Percent       float64 `json:"percent"`
	CRC32         string  `json:"crc32,omitempty"`
	FailedFrames  int     `json:"failed_frames,omitempty"`
	RetriedFrames int     `json:"retried_frames,omitempty"`
	BaudRate      int     `json:"baud_rate,omitempty"`
	DurationMS    int64   `json:"duration_ms"`
	PreCursor     string  `json:"pre_cursor,omitempty"`
	PostCursor    string  `json:"post_cursor,omitempty"`
	TailOutput    string  `json:"tail_output,omitempty"`
	Error         string  `json:"error,omitempty"`
}

type YMODEMInput struct {
	SessionID  string `json:"session_id"`
	Action     string `json:"action" jsonschema:"YMODEM action: upload, wait or cancel"`
	Path       string `json:"path,omitempty" jsonschema:"Local file path to upload (required for upload, invalid for wait/cancel)"`
	TransferID string `json:"transfer_id,omitempty" jsonschema:"Transfer ID to wait on or cancel; omit for active/latest transfer"`
	WaitMS     *int   `json:"wait_ms,omitempty" jsonschema:"Wait budget in milliseconds for upload or wait, 0 through 60000; default 30000"`
}

type YMODEMResult struct {
	SessionID string `json:"session_id"`
	TransferStatus
}

type ClearInput struct {
	SessionID string `json:"session_id"`
}

type ClearResult struct {
	SessionID    string `json:"session_id"`
	Cursor       string `json:"cursor"`
	ClearedBytes uint64 `json:"cleared_bytes"`
	State        string `json:"state"`
	Error        string `json:"error,omitempty"`
}

func invalid(format string, args ...any) error {
	return fault("invalid_argument", fmt.Sprintf(format, args...))
}
