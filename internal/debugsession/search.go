package debugsession

import (
	"context"
	"regexp"
	"strings"
	"unicode/utf8"
)

type searchConfig struct {
	direction    string
	contextLines int
	maxMatches   int
	maxLineBytes int
	match        func(string) bool
}

func parseSearchConfig(in SearchInput) (searchConfig, error) {
	if in.Pattern == "" {
		return searchConfig{}, invalid("pattern must not be empty")
	}

	mode := in.Mode
	if mode == "" {
		mode = "literal"
	}
	switch mode {
	case "literal", "regex":
	default:
		return searchConfig{}, invalid("mode must be literal or regex")
	}

	direction := in.Direction
	if direction == "" {
		direction = "tail"
	}
	switch direction {
	case "tail", "head":
	default:
		return searchConfig{}, invalid("direction must be tail or head")
	}

	contextLines := 1
	if in.ContextLines != nil {
		contextLines = *in.ContextLines
	}
	if contextLines < 0 || contextLines > 10 {
		return searchConfig{}, invalid("context_lines must be 0 through 10")
	}

	maxMatches := 20
	if in.MaxMatches != nil {
		maxMatches = *in.MaxMatches
	}
	if maxMatches < 1 || maxMatches > 100 {
		return searchConfig{}, invalid("max_matches must be 1 through 100")
	}

	maxLineBytes := 512
	if in.MaxLineBytes != nil {
		maxLineBytes = *in.MaxLineBytes
	}
	if maxLineBytes < 64 || maxLineBytes > 4096 {
		return searchConfig{}, invalid("max_line_bytes must be 64 through 4096")
	}

	var matchFn func(string) bool
	if mode == "regex" {
		if _, err := regexp.Compile(in.Pattern); err != nil {
			return searchConfig{}, invalid("invalid search regex: %v", err)
		}
		expr := in.Pattern
		if in.CaseInsensitive {
			expr = "(?i)(?:" + in.Pattern + ")"
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return searchConfig{}, invalid("invalid search regex: %v", err)
		}
		matchFn = re.MatchString
	} else if in.CaseInsensitive {
		re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(in.Pattern))
		matchFn = re.MatchString
	} else {
		pattern := in.Pattern
		matchFn = func(line string) bool {
			return strings.Contains(line, pattern)
		}
	}

	return searchConfig{
		direction:    direction,
		contextLines: contextLines,
		maxMatches:   maxMatches,
		maxLineBytes: maxLineBytes,
		match:        matchFn,
	}, nil
}

func (h *history) search(ctx context.Context, in SearchInput, cfg searchConfig) (SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}

	h.mu.Lock()
	offset, err := h.resolveCursor(in.SinceCursor, "oldest", 0)
	if err != nil {
		h.mu.Unlock()
		return SearchResult{}, err
	}
	oldest := h.oldestOffset()
	var dropped uint64
	if offset < oldest {
		dropped = oldest - offset
		offset = oldest
	}
	raw := h.copyRange(offset)
	endOffset := h.end
	state, errStr := h.state, h.err
	h.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}

	type searchLine struct {
		text      string
		rawOffset uint64
	}

	cleaned, starts, _ := cleanWithMap(raw)
	var lines []searchLine
	start := 0
	for i := 0; i < len(cleaned); i++ {
		if cleaned[i] == '\n' {
			lines = append(lines, searchLine{
				text:      cleaned[start:i],
				rawOffset: offset + uint64(starts[start]),
			})
			start = i + 1
		}
	}
	if start < len(cleaned) {
		lines = append(lines, searchLine{
			text:      cleaned[start:],
			rawOffset: offset + uint64(starts[start]),
		})
	}

	matches := make([]SearchMatch, 0, min(cfg.maxMatches, len(lines)))
	totalMatches := 0
	addMatch := func(idx int) {
		totalMatches++
		if len(matches) >= cfg.maxMatches {
			return
		}
		lineText, anyTruncated := truncateUTF8(lines[idx].text, cfg.maxLineBytes)
		var before, after []string
		if cfg.contextLines > 0 {
			bStart := max(0, idx-cfg.contextLines)
			if bStart < idx {
				before = make([]string, 0, idx-bStart)
				for j := bStart; j < idx; j++ {
					t, tr := truncateUTF8(lines[j].text, cfg.maxLineBytes)
					if tr {
						anyTruncated = true
					}
					before = append(before, t)
				}
			}
			aEnd := min(len(lines), idx+1+cfg.contextLines)
			if idx+1 < aEnd {
				after = make([]string, 0, aEnd-(idx+1))
				for j := idx + 1; j < aEnd; j++ {
					t, tr := truncateUTF8(lines[j].text, cfg.maxLineBytes)
					if tr {
						anyTruncated = true
					}
					after = append(after, t)
				}
			}
		}
		matches = append(matches, SearchMatch{
			Cursor:    h.cursor(lines[idx].rawOffset),
			Line:      lineText,
			Truncated: anyTruncated,
			Before:    before,
			After:     after,
		})
	}

	if cfg.direction == "head" {
		for i := 0; i < len(lines); i++ {
			if cfg.match(lines[i].text) {
				addMatch(i)
			}
		}
	} else {
		for i := len(lines) - 1; i >= 0; i-- {
			if cfg.match(lines[i].text) {
				addMatch(i)
			}
		}
	}

	return SearchResult{
		SessionID:    h.id,
		Matches:      matches,
		TotalMatches: totalMatches,
		Truncated:    totalMatches > len(matches),
		ScannedBytes: uint64(len(raw)),
		StartCursor:  h.cursor(offset),
		EndCursor:    h.cursor(endOffset),
		DroppedBytes: dropped,
		State:        state,
		Error:        errStr,
	}, nil
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
