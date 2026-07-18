// Package extract pulls JSON payloads out of raw LLM outputs, which are
// often wrapped in markdown fences or surrounded by prose.
package extract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrNoJSON is returned when no valid JSON value can be found in the output.
var ErrNoJSON = errors.New("no JSON payload found")

// JSON extracts the first JSON value (object or array) from a raw model
// output and returns it in compact form.
//
// The extraction tries, in order:
//  1. the whole output as-is (already clean JSON),
//  2. the content of a leading ``` markdown fence,
//  3. the first balanced {...} or [...] region found in the text.
func JSON(output string) (json.RawMessage, error) {
	s := strings.TrimSpace(output)
	if s == "" {
		return nil, ErrNoJSON
	}
	if raw, ok := valid(s); ok {
		return raw, nil
	}
	if unfenced, ok := stripFence(s); ok {
		if raw, ok := valid(unfenced); ok {
			return raw, nil
		}
		s = unfenced
	}
	if frag, ok := balanced(s); ok {
		if raw, ok := valid(frag); ok {
			return raw, nil
		}
	}
	return nil, fmt.Errorf("extract: %w (%d bytes inspected)", ErrNoJSON, len(output))
}

// valid reports whether s is a complete JSON document and returns it
// compacted.
func valid(s string) (json.RawMessage, bool) {
	if !json.Valid([]byte(s)) {
		return nil, false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// stripFence unwraps a leading markdown code fence: "```json\n...\n```"
// (the language tag is optional, trailing text after the closing fence is
// ignored).
func stripFence(s string) (string, bool) {
	if !strings.HasPrefix(s, "```") {
		return s, false
	}
	body := s[3:]
	nl := strings.IndexByte(body, '\n')
	if nl < 0 {
		return s, false
	}
	body = body[nl+1:]
	end := strings.Index(body, "```")
	if end < 0 {
		return s, false
	}
	return strings.TrimSpace(body[:end]), true
}

// balanced returns the first balanced {...} or [...] region in s. The scan
// is string- and escape-aware so braces inside JSON strings do not disturb
// the depth count.
func balanced(s string) (string, bool) {
	start := strings.IndexAny(s, "{[")
	if start < 0 {
		return "", false
	}
	var stack []byte
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) == 0 || !matches(stack[len(stack)-1], c) {
				return "", false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

func matches(open, close byte) bool {
	return open == '{' && close == '}' || open == '[' && close == ']'
}
