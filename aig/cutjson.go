package main

import (
	"encoding/json"
	"strings"
)

// cutToFitJSON shortens a tool-call `arguments` JSON string to roughly
// budgetTok tokens while keeping it VALID JSON, so the endpoint can parse
// the history on the very next request.
//
// The generic cutToFit splices head + marker + tail and is fine for plain
// text — but tool-call arguments are a JSON object, and cutting them
// anywhere can split a string literal in half. The head half then ends with
// an unclosed quote and every later request dies with:
//
//	Failed to parse tool call arguments as JSON: ... invalid string:
//	missing closing quote
//
// The poison then sits in the saved history and poisons every subsequent
// turn (and the compression sub-call) until repaired.
//
// Strategy: walk the object one top-level member at a time, dropping the
// OLDEST members first (the newest arguments are the ones the current turn
// still needs) and shortening the surviving member values when the whole
// object still does not fit. The result is always a complete, parseable
// JSON object — possibly `{}` when even the newest member is too big.
func cutToFitJSON(args string, budgetTok int) string {
	if budgetTok <= 0 {
		return "{}"
	}
	var tmp interface{}
	if err := json.Unmarshal([]byte(args), &tmp); err != nil {
		// Not valid JSON to begin with — the wire pass cannot fix that here;
		// fall back to the plain text cut.
		return cutToFit(args, budgetTok)
	}
	keep := budgetTok * 4
	if keep >= len(args) {
		return args
	}
	return shortenJSON(args, keep, len(truncMarker))
}

// shortenJSON shrinks the serialized object `s` to about maxBytes, dropping
// the oldest top-level members first and then shortening surviving member
// values (string members keep their head, so paths and commands stay
// readable). markerBytes reserves room for truncMarker inside shortened
// string values. Always returns valid JSON.
func shortenJSON(s string, maxBytes, markerBytes int) string {
	if maxBytes <= 2 {
		return "{}"
	}
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "{")
	trimmed = strings.TrimSuffix(trimmed, "}")
	members := splitTopLevelJSONMembers(trimmed)

	// Drop oldest members until the object fits, always keeping the newest.
	for len(members) > 1 && joinedLen(members)+4 > maxBytes {
		members = members[1:]
	}
	// One member left and still too big: shorten its value first.
	if len(members) == 1 {
		key, val := splitJSONMember(members[0])
		if val != "" && (val[0] == '"' || val[0] == '[') {
			valBudget := maxBytes - len(key) - 6
			if valBudget < markerBytes+4 {
				valBudget = markerBytes + 4
			}
			if valBudget < len(val) {
				shortened := shortenJSONString(val, valBudget, markerBytes)
				members[0] = key + ":" + shortened
			}
		}
	}
	out := "{" + strings.Join(members, ",") + "}"
	if len(out) > maxBytes {
		// Degenerate guard: still over (huge escaped payload inside one
		// member that could not be shortened — numbers, bools, nested
		// objects). Give up gracefully instead of recursing forever.
		return "{}"
	}
	return out
}

// shortenJSONString shortens one serialized JSON string/array value to about
// maxBytes. String literals keep their head and gain truncMarker; arrays drop
// their oldest elements; other scalars are kept as-is.
func shortenJSONString(val string, maxBytes, markerBytes int) string {
	if maxBytes <= 2 || val == "" {
		return val
	}
	if val[0] == '[' {
		inner := strings.TrimPrefix(strings.TrimSuffix(val, "]"), "[")
		elems := splitTopLevelJSONMembers(inner)
		for len(elems) > 1 && joinedLen(elems)+2 > maxBytes-2 {
			elems = elems[1:]
		}
		out := "[" + strings.Join(elems, ",") + "]"
		if len(out) > maxBytes {
			return "[]"
		}
		return out
	}
	if val[0] != '"' {
		if len(val) <= maxBytes {
			return val
		}
		return val[:maxBytes]
	}
	if markerBytes+4 >= len(val) {
		return val
	}
	// Budget for the raw content: the full serialized length must land under
	// maxBytes, accounting for the marker and the two quotes.
	rawBudget := maxBytes - 2 - markerBytes
	if rawBudget < 4 {
		rawBudget = 4
	}
	// Walk escapes so the cut never splits a \uXXXX or \" pair.
	cut := rawBudget
	for cut > 0 && cut < len(val) && val[cut] == '\\' && cut+1 < len(val) {
		cut++
	}
	head := val[:cut]
	if head[len(head)-1] == '\\' {
		head = head[:len(head)-1]
	}
	return `"` + head + truncMarker + `"`
}

// splitTopLevelJSONMembers splits the comma-separated members of a JSON
// object/array body on top-level commas (commas inside nested strings,
// objects or arrays do not split).
func splitTopLevelJSONMembers(body string) []string {
	var members []string
	depth := 0
	inStr := false
	escaped := false
	start := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inStr && escaped:
			escaped = false
		case inStr && c == '\\':
			escaped = true
		case inStr && c == '"':
			inStr = false
		case !inStr:
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				if depth > 0 {
					depth--
				}
			case ',':
				if depth == 0 {
					if m := strings.TrimSpace(body[start:i]); m != "" {
						members = append(members, m)
					}
					start = i + 1
				}
			}
		}
	}
	if m := strings.TrimSpace(body[start:]); m != "" {
		members = append(members, m)
	}
	return members
}

// splitJSONMember splits one `key:value` member into its serialized key and
// value parts.
func splitJSONMember(m string) (key, val string) {
	depth := 0
	inStr := false
	escaped := false
	for i := 0; i < len(m); i++ {
		c := m[i]
		switch {
		case inStr && escaped:
			escaped = false
		case inStr && c == '\\':
			escaped = true
		case inStr && c == '"':
			inStr = false
		case !inStr:
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				if depth > 0 {
					depth--
				}
			case ':':
				if depth == 0 {
					return strings.TrimSpace(m[:i]), strings.TrimSpace(m[i+1:])
				}
			}
		}
	}
	return m, ""
}

// joinedLen is the serialized length of members joined with commas.
func joinedLen(members []string) int {
	n := 0
	for i, m := range members {
		if i > 0 {
			n++
		}
		n += len(m)
	}
	return n
}