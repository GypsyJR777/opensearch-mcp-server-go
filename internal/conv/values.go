// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package conv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type Object = map[string]any

func Map(v any) Object { m, _ := v.(Object); return m }
func List(v any) []any { a, _ := v.([]any); return a }
func String(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func Number(v any) float64     { x, _ := strconv.ParseFloat(String(v), 64); return x }
func Int(v any) int            { return int(Number(v)) }
func Bool(v any) bool          { return strings.EqualFold(String(v), "true") || String(v) == "1" }
func Env(k string) string      { return strings.TrimSpace(os.Getenv(k)) }
func EnvEnabled(k string) bool { return strings.EqualFold(Env(k), "true") }
func Split(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func Names(v any) []string {
	if s, ok := v.([]string); ok {
		return s
	}
	var out []string
	for _, x := range List(v) {
		out = append(out, String(x))
	}
	return out
}

func Keys(m Object) []string { return slices.Sorted(maps.Keys(m)) }
func Get(v any, path ...string) any {
	for _, k := range path {
		v = Map(v)[k]
	}
	return v
}

func JSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "null"
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func Display(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return JSON(v)
}

func ParseJSON(v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	var result any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if !json.Valid([]byte(s)) {
		return nil, fmt.Errorf("query is not valid JSON: %s", jsonError(s))
	}
	err := d.Decode(&result)
	return result, err
}

func Repr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		quote := "'"
		if strings.Contains(x, "'") && !strings.Contains(x, "\"") {
			quote = "\""
		}
		return quote + strings.NewReplacer("\\", "\\\\", quote, "\\"+quote, "\n", "\\n", "\r", "\\r", "\t", "\\t").Replace(x) + quote
	case bool:
		if x {
			return "True"
		}
		return "False"
	case Object:
		return ReprObject(x, Keys(x))
	case []any:
		var items []string
		for _, item := range x {
			items = append(items, Repr(item))
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	return String(v)
}

func Plain(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return Repr(v)
}

func Pick(a Object, fields ...string) Object {
	out := Object{}
	for _, k := range fields {
		if a[k] != nil {
			out[k] = a[k]
		}
	}
	return out
}

func Convert(v any, out any) error { return json.Unmarshal([]byte(JSON(v)), out) }

func FloatString(n float64) string {
	if n >= 1e16 || n <= -1e16 || (n != 0 && n > -1e-4 && n < 1e-4) {
		return strconv.FormatFloat(n, 'e', -1, 64)
	}
	s := strconv.FormatFloat(n, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func SpacedJSON(v any) string { return FormatJSON([]byte(JSON(v)), true) }

// Match json.dumps separators and ensure_ascii without reordering object keys.
func FormatJSON(raw []byte, spaced bool) string {
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return string(raw)
	}
	var b strings.Builder
	b.Grow(compact.Len())
	quoted, escaped := false, false
	for _, r := range compact.String() {
		switch {
		case r > 0xffff:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, "\\u%04x\\u%04x", hi, lo)
		case r >= 0x7f:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
		if escaped {
			escaped = false
		} else if r == '\\' {
			escaped = true
		} else if r == '"' {
			quoted = !quoted
		} else if spaced && !quoted && (r == ':' || r == ',') {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func jsonError(s string) error {
	var v any
	err := json.Unmarshal([]byte(s), &v)
	e, ok := err.(*json.SyntaxError)
	if !ok {
		return err
	}
	pos := max(0, int(e.Offset)-1)
	msg := "Expecting value"
	text := e.Error()
	if text == "unexpected end of JSON input" {
		pos = len(s)
		start := -1
		for i := 0; i < len(s); i++ {
			if s[i] == '"' {
				if start < 0 {
					start = i
				} else {
					start = -1
				}
			} else if start >= 0 && s[i] == '\\' {
				i++
			}
		}
		last := strings.TrimSpace(s)
		if start >= 0 {
			pos, msg = start, "Unterminated string starting at"
		} else if len(last) > 0 && !strings.ContainsAny(last[len(last)-1:], "[{:,") {
			msg = "Expecting ',' delimiter"
		}
	}
	prev := strings.TrimRight(s[:pos], " \r\n\t")
	switch {
	case pos < len(s) && (s[pos] == '}' || s[pos] == ']') && strings.HasSuffix(prev, ","):
		msg = "Illegal trailing comma before end of object"
		if s[pos] == ']' {
			msg = "Illegal trailing comma before end of array"
		}
		pos = len(prev) - 1
	case strings.Contains(text, "object key string"), msg == "Expecting value" && strings.HasSuffix(prev, "{"):
		msg = "Expecting property name enclosed in double quotes"
	case strings.Contains(text, "after object key") && !strings.Contains(text, "key:value"):
		msg = "Expecting ':' delimiter"
	case strings.Contains(text, "after object key:value pair"), strings.Contains(text, "after array element"):
		msg = "Expecting ',' delimiter"
	case strings.Contains(text, "after top-level value"):
		msg = "Extra data"
	case strings.Contains(text, "in string escape code"):
		msg = "Invalid \\escape"
		pos = max(0, pos-1)
	case strings.Contains(text, "in string literal"):
		msg = "Invalid control character at"
	}
	prefix := s[:pos]
	line := 1 + strings.Count(prefix, "\n")
	column := 1 + utf8.RuneCountInString(prefix[strings.LastIndexByte(prefix, '\n')+1:])
	return fmt.Errorf("%s (line %d, col %d)", msg, line, column)
}

// OpenSearch date ranges reject epoch values in exponential notation.
// Convert only floating-point tokens, preserving exact integer values and strings.
func NormalizeQueryNumbers(v any) any {
	switch x := v.(type) {
	case Object:
		for k, item := range x {
			x[k] = NormalizeQueryNumbers(item)
		}
	case []any:
		for i, item := range x {
			x[i] = NormalizeQueryNumbers(item)
		}
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			n, err := x.Float64()
			if err != nil {
				return nil
			}
			return json.Number(strconv.FormatFloat(n, 'f', -1, 64))
		}
	}
	return v
}

func PythonType(v any) string {
	switch x := v.(type) {
	case string:
		return "str"
	case bool:
		return "bool"
	case Object:
		return "dict"
	case []any:
		return "list"
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return "float"
		}
		return "int"
	}
	return "NoneType"
}

func ObjectOrder(dec *json.Decoder) []string {
	var order []string
	if first, _ := dec.Token(); first == json.Delim('{') {
		for dec.More() {
			key, _ := dec.Token()
			order = append(order, String(key))
			var value json.RawMessage
			if dec.Decode(&value) != nil {
				break
			}
		}
	}
	return order
}

func ReprObject(m Object, order []string) string {
	fields := make([]string, 0, len(order))
	for _, k := range order {
		fields = append(fields, Repr(k)+": "+Repr(m[k]))
	}
	return "{" + strings.Join(fields, ", ") + "}"
}

func Without(a Object, exclude ...string) Object {
	out := Object{}
	for k, v := range a {
		if !slices.Contains(exclude, k) && v != nil {
			out[k] = v
		}
	}
	return out
}
