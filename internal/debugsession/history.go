package debugsession

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi/parser"
)

// One session collector appends. Readers observe snapshots without consuming
// bytes. Closing changed wakes every reader; its replacement is never sent to.
type history struct {
	mu         sync.Mutex
	id         string
	connection Connection // Immutable identity/configuration snapshot.
	data       []byte
	start      uint64
	end        uint64
	lastData   time.Time
	state      string
	err        string
	changed    chan struct{}
}

func newHistory(id string, capacity int) *history {
	return &history{id: id, data: make([]byte, capacity), state: "connected", changed: make(chan struct{})}
}

func (h *history) append(data []byte) {
	if len(data) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	end := h.end + uint64(len(data))
	if len(data) > len(h.data) {
		data = data[len(data)-len(h.data):]
	}
	start := (end - uint64(len(data))) % uint64(len(h.data))
	n := copy(h.data[start:], data)
	copy(h.data, data[n:])
	h.end = end
	h.lastData = time.Now()
	h.notify()
}

func (h *history) finish(state string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state = state
	if err != nil {
		h.err = err.Error()
	}
	h.notify()
}

func (h *history) notify()                     { close(h.changed); h.changed = make(chan struct{}) }
func (h *history) cursor(offset uint64) string { return fmt.Sprintf("%s:%d", h.id, offset) }
func (h *history) head() string                { h.mu.Lock(); defer h.mu.Unlock(); return h.cursor(h.end) }

func (h *history) clear() (uint64, string, string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	oldest := h.oldestOffset()
	cleared := h.end - oldest
	if cleared > 0 {
		clear(h.data)
		h.start = h.end
		h.notify()
	}
	return cleared, h.cursor(h.end), h.state, h.err
}

// copyRange copies [offset, h.end) from the ring buffer. Caller must hold h.mu.
func (h *history) copyRange(offset uint64) []byte {
	avail := h.end - offset
	raw := make([]byte, avail)
	if avail == 0 {
		return raw
	}
	start := offset % uint64(len(h.data))
	copied := copy(raw, h.data[start:])
	copy(raw[copied:], h.data)
	return raw
}

func (h *history) oldestOffset() uint64 {
	oldest := h.start
	if h.end > uint64(len(h.data)) && h.end-uint64(len(h.data)) > oldest {
		oldest = h.end - uint64(len(h.data))
	}
	return oldest
}

// resolveCursor parses a cursor string relative to h.end. Caller must hold h.mu.
func (h *history) resolveCursor(cursor, emptyMode string, maxBytes uint64) (uint64, error) {
	switch cursor {
	case "now":
		return h.end, nil
	case "":
		oldest := h.oldestOffset()
		if emptyMode == "tail" {
			if h.end-oldest > maxBytes {
				return h.end - maxBytes, nil
			}
			return oldest, nil
		}
		return oldest, nil
	default:
		prefix := h.id + ":"
		if !strings.HasPrefix(cursor, prefix) {
			return 0, fault("stale_cursor", "cursor belongs to a different serial session")
		}
		offset, err := strconv.ParseUint(strings.TrimPrefix(cursor, prefix), 10, 64)
		if err != nil || offset > h.end {
			return 0, invalid("cursor is malformed or ahead of received data")
		}
		return offset, nil
	}
}

type readConfig struct {
	wait      time.Duration
	idle      time.Duration
	maxBytes  int
	format    string
	until     string
	untilMode string
	untilRe   *regexp.Regexp
	excludeRe *regexp.Regexp
	tailLines int
}

func parseReadConfig(in ReadInput) (readConfig, error) {
	w, i, n := 2000, 150, 4096
	if in.WaitMS != nil {
		w = *in.WaitMS
	}
	if in.IdleMS != nil {
		i = *in.IdleMS
	}
	if in.MaxBytes != nil {
		n = *in.MaxBytes
	}
	if w < 0 || w > 30000 || i < 0 || i > 5000 || n < 1 || n > 65536 {
		return readConfig{}, invalid("wait_ms must be 0..30000, idle_ms 0..5000 and max_bytes 1..65536")
	}

	format := in.Format
	if format == "" {
		format = "text"
	}
	switch format {
	case "text", "hex", "base64", "text+base64":
	default:
		return readConfig{}, invalid("format must be text, hex, base64 or text+base64")
	}

	untilMode := in.UntilMode
	if untilMode == "" {
		untilMode = "literal"
	}
	switch untilMode {
	case "literal", "regex":
	default:
		return readConfig{}, invalid("until_mode must be literal or regex")
	}

	var untilRe *regexp.Regexp
	if in.Until != "" && untilMode == "regex" {
		re, err := regexp.Compile(in.Until)
		if err != nil {
			return readConfig{}, invalid("invalid until regex: %v", err)
		}
		untilRe = re
	}

	textRequested := format == "text" || format == "text+base64"
	var excludeRe *regexp.Regexp
	if in.Exclude != "" {
		if !textRequested {
			return readConfig{}, invalid("exclude is only valid when format includes text")
		}
		re, err := regexp.Compile(in.Exclude)
		if err != nil {
			return readConfig{}, invalid("invalid exclude regex: %v", err)
		}
		excludeRe = re
	}

	tailLines := 0
	if in.TailLines != nil {
		if !textRequested {
			return readConfig{}, invalid("tail_lines is only valid when format includes text")
		}
		if *in.TailLines < 1 || *in.TailLines > 500 {
			return readConfig{}, invalid("tail_lines must be 1 through 500")
		}
		tailLines = *in.TailLines
	}

	return readConfig{
		wait:      time.Duration(w) * time.Millisecond,
		idle:      time.Duration(i) * time.Millisecond,
		maxBytes:  n,
		format:    format,
		until:     in.Until,
		untilMode: untilMode,
		untilRe:   untilRe,
		excludeRe: excludeRe,
		tailLines: tailLines,
	}, nil
}

func (h *history) read(ctx context.Context, in ReadInput) (ReadResult, error) {
	cfg, err := parseReadConfig(in)
	if err != nil {
		return ReadResult{}, err
	}
	h.mu.Lock()
	offset, err := h.resolveCursor(in.Cursor, "tail", uint64(cfg.maxBytes))
	h.mu.Unlock()
	if err != nil {
		return ReadResult{}, err
	}
	if cfg.until != "" {
		return h.readUntil(ctx, cfg, offset)
	}
	return h.readStream(ctx, cfg, offset)
}

func (h *history) readStream(ctx context.Context, cfg readConfig, offset uint64) (ReadResult, error) {
	deadline := time.Now().Add(cfg.wait)
	for {
		if err := ctx.Err(); err != nil {
			return ReadResult{}, err
		}
		h.mu.Lock()
		oldest := h.oldestOffset()
		lost := uint64(0)
		if offset < oldest {
			lost = oldest - offset
			offset = oldest
		}
		available := h.end - offset
		n := int(min(available, uint64(cfg.maxBytes)))
		raw := make([]byte, n)
		if n > 0 {
			start := offset % uint64(len(h.data))
			copied := copy(raw, h.data[start:])
			copy(raw[copied:], h.data)
		}
		result := ReadResult{
			SessionID:    h.id,
			Bytes:        n,
			NextCursor:   h.cursor(offset + uint64(n)),
			HasMore:      available > uint64(n),
			DroppedBytes: lost,
			State:        h.state,
			Error:        h.err,
		}
		lastData, changed := h.lastData, h.changed
		h.mu.Unlock()

		now := time.Now()
		switch {
		case result.State == "detached":
			result.Reason = "detached"
		case lost > 0:
			result.Reason = "gap"
		case n == cfg.maxBytes:
			result.Reason = "limit"
		case result.State != "connected":
			result.Reason = result.State
		case cfg.wait == 0:
			result.Reason = "snapshot"
		case !now.Before(deadline):
			result.Reason = "deadline"
		case n > 0 && !now.Before(lastData.Add(cfg.idle)):
			result.Reason = "idle"
		}
		if result.Reason != "" {
			populateReadResult(&result, raw, cfg)
			return result, nil
		}
		wake := deadline
		if n > 0 && lastData.Add(cfg.idle).Before(wake) {
			wake = lastData.Add(cfg.idle)
		}
		if err := waitChange(ctx, changed, wake); err != nil {
			return ReadResult{}, err
		}
	}
}

func (h *history) readUntil(ctx context.Context, cfg readConfig, offset uint64) (ReadResult, error) {
	deadline := time.Now().Add(cfg.wait)
	prevLen := -1
	for {
		if err := ctx.Err(); err != nil {
			return ReadResult{}, err
		}
		h.mu.Lock()
		oldest := h.oldestOffset()
		lost := uint64(0)
		if offset < oldest {
			lost = oldest - offset
			offset = oldest
		}
		raw := h.copyRange(offset)
		endOffset := h.end
		state, errStr, changed := h.state, h.err, h.changed
		h.mu.Unlock()

		if lost > 0 {
			winStart := max(0, len(raw)-cfg.maxBytes)
			window := raw[winStart:]
			res := ReadResult{
				SessionID:    h.id,
				Bytes:        len(window),
				NextCursor:   h.cursor(endOffset),
				Reason:       "gap",
				HasMore:      false,
				SkippedBytes: uint64(winStart),
				DroppedBytes: lost,
				State:        state,
				Error:        errStr,
			}
			populateReadResult(&res, window, cfg)
			return res, nil
		}

		if len(raw) != prevLen {
			prevLen = len(raw)
			cleaned, starts, ends := cleanWithMap(raw)
			if matched, cStart, cEnd := findUntilMatch(cleaned, cfg); matched {
				var mStart, mEnd int
				if cStart < cEnd {
					mStart = starts[cStart]
					mEnd = ends[cEnd-1]
				} else {
					if cStart < len(starts) {
						mStart = starts[cStart]
					} else {
						mStart = len(raw)
					}
					mEnd = mStart
				}
				absStart := offset + uint64(mStart)
				absEnd := offset + uint64(mEnd)
				winStart := max(0, mEnd-cfg.maxBytes)
				window := raw[winStart:mEnd]
				res := ReadResult{
					SessionID:    h.id,
					Bytes:        len(window),
					NextCursor:   h.cursor(absEnd),
					MatchCursor:  h.cursor(absStart),
					Reason:       "match",
					HasMore:      endOffset > absEnd,
					SkippedBytes: uint64(winStart),
					DroppedBytes: 0,
					State:        state,
					Error:        errStr,
				}
				populateReadResult(&res, window, cfg)
				return res, nil
			}
		}

		now := time.Now()
		var reason string
		switch {
		case state == "detached":
			reason = "detached"
		case state != "connected":
			reason = state
		case cfg.wait == 0:
			reason = "snapshot"
		case !now.Before(deadline):
			reason = "deadline"
		}
		if reason != "" {
			winStart := max(0, len(raw)-cfg.maxBytes)
			window := raw[winStart:]
			res := ReadResult{
				SessionID:    h.id,
				Bytes:        len(window),
				NextCursor:   h.cursor(endOffset),
				Reason:       reason,
				HasMore:      false,
				SkippedBytes: uint64(winStart),
				DroppedBytes: 0,
				State:        state,
				Error:        errStr,
			}
			populateReadResult(&res, window, cfg)
			return res, nil
		}

		if err := waitChange(ctx, changed, deadline); err != nil {
			return ReadResult{}, err
		}
	}
}

func waitChange(ctx context.Context, changed <-chan struct{}, wake time.Time) error {
	timer := time.NewTimer(time.Until(wake))
	defer timer.Stop()
	select {
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func findUntilMatch(cleaned string, cfg readConfig) (bool, int, int) {
	if cfg.untilRe != nil {
		loc := cfg.untilRe.FindStringIndex(cleaned)
		if loc == nil {
			return false, 0, 0
		}
		return true, loc[0], loc[1]
	}
	idx := strings.Index(cleaned, cfg.until)
	if idx < 0 {
		return false, 0, 0
	}
	return true, idx, idx + len(cfg.until)
}

func populateReadResult(result *ReadResult, window []byte, cfg readConfig) {
	switch cfg.format {
	case "hex":
		result.DataHex = hex.EncodeToString(window)
	case "base64":
		result.DataBase64 = base64.StdEncoding.EncodeToString(window)
	case "text+base64":
		result.DataBase64 = base64.StdEncoding.EncodeToString(window)
		result.Output, result.FilteredLines, result.OmittedLines = formatTextOutput(Display(window), cfg.excludeRe, cfg.tailLines)
	default:
		result.Output, result.FilteredLines, result.OmittedLines = formatTextOutput(Display(window), cfg.excludeRe, cfg.tailLines)
	}
}

func formatTextOutput(text string, excludeRe *regexp.Regexp, tailLines int) (string, int, int) {
	if excludeRe == nil && tailLines == 0 {
		return text, 0, 0
	}
	if text == "" {
		return "", 0, 0
	}
	type linePart struct {
		body  string
		hasNL bool
	}
	var lines []linePart
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			lines = append(lines, linePart{body: text[start:i], hasNL: true})
			start = i + 1
		}
	}
	if start < len(text) {
		lines = append(lines, linePart{body: text[start:], hasNL: false})
	}

	filtered := 0
	if excludeRe != nil {
		kept := lines[:0]
		for _, l := range lines {
			if excludeRe.MatchString(l.body) {
				filtered++
				continue
			}
			kept = append(kept, l)
		}
		lines = kept
	}

	omitted := 0
	if tailLines > 0 && len(lines) > tailLines {
		omitted = len(lines) - tailLines
		lines = lines[omitted:]
	}

	if len(lines) == 0 {
		return "", filtered, omitted
	}
	var out strings.Builder
	for _, l := range lines {
		out.WriteString(l.body)
		if l.hasNL {
			out.WriteByte('\n')
		}
	}
	return out.String(), filtered, omitted
}

// Display formats raw serial output as a readable transcript, stripping ANSI
// sequences, collapsing standalone CR overwrites, normalizing invalid UTF-8,
// and escaping non-printable control characters.
func Display(data []byte) string {
	text, _, _ := cleanBytes(data, false)
	return text
}

func cleanWithMap(raw []byte) (string, []int, []int) {
	return cleanBytes(raw, true)
}

func cleanBytes(raw []byte, wantMap bool) (string, []int, []int) {
	var (
		out       = make([]byte, 0, len(raw))
		starts    []int
		ends      []int
		lineStart int
		crPending bool
		pstate    = parser.GroundState
		ri, rw    int
	)
	if wantMap {
		starts = make([]int, 0, len(raw))
		ends = make([]int, 0, len(raw))
	}

	appendBytes := func(b []byte, rStart, rEnd int) {
		out = append(out, b...)
		if wantMap {
			for range b {
				starts = append(starts, rStart)
				ends = append(ends, rEnd)
			}
		}
	}

	emitRune := func(r rune, rStart, rEnd int) {
		switch r {
		case '\r':
			crPending = true
		case '\n':
			crPending = false
			appendBytes([]byte{'\n'}, rStart, rEnd)
			lineStart = len(out)
		default:
			if crPending {
				out = out[:lineStart]
				if wantMap {
					starts = starts[:lineStart]
					ends = ends[:lineStart]
				}
				crPending = false
			}
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				const hexDigits = "0123456789abcdef"
				var esc [4]byte
				esc[0] = '\\'
				esc[1] = 'x'
				esc[2] = hexDigits[byte(r)>>4]
				esc[3] = hexDigits[byte(r)&0x0f]
				appendBytes(esc[:], rStart, rEnd)
			} else {
				var rbuf [utf8.UTFMax]byte
				rn := utf8.EncodeRune(rbuf[:], r)
				appendBytes(rbuf[:rn], rStart, rEnd)
			}
		}
	}

	var utf8Buf [utf8.UTFMax]byte
	for i := 0; i < len(raw); {
		rStart := i
		if raw[i] < utf8.RuneSelf {
			b := raw[i]
			i++
			rEnd := i
			if pstate == parser.Utf8State {
				pstate = parser.GroundState
				ri, rw = 0, 0
			}
			state, action := parser.Table.Transition(pstate, b)
			pstate = state
			if action == parser.PrintAction || action == parser.ExecuteAction {
				emitRune(rune(b), rStart, rEnd)
			}
			continue
		}

		decoded, size := utf8.DecodeRune(raw[i:])
		var r rune
		if decoded == utf8.RuneError && size == 1 {
			j := i + 1
			for j < len(raw) && raw[j] >= utf8.RuneSelf {
				if d2, s2 := utf8.DecodeRune(raw[j:]); !(d2 == utf8.RuneError && s2 == 1) {
					break
				}
				j++
			}
			r = '\uFFFD'
			i = j
		} else {
			r = decoded
			i += size
		}
		rEnd := i
		n := utf8.EncodeRune(utf8Buf[:], r)
		for k := 0; k < n; k++ {
			if pstate == parser.Utf8State {
				ri++
				if ri >= rw {
					pstate = parser.GroundState
					ri, rw = 0, 0
					emitRune(r, rStart, rEnd)
				}
				continue
			}
			state, action := parser.Table.Transition(pstate, utf8Buf[k])
			if action == parser.CollectAction && state == parser.Utf8State {
				rw = n
				ri = 1
				pstate = parser.Utf8State
				continue
			}
			pstate = state
			if action == parser.PrintAction || action == parser.ExecuteAction {
				emitRune(rune(utf8Buf[k]), rStart, rEnd)
			}
		}
	}

	return string(out), starts, ends
}
