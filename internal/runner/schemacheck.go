package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ValidateJSON checks doc against schema. It supports the JSON Schema keywords mill's own
// output schemas use: type (a name or an array of names), properties, required,
// additionalProperties (boolean), items, enum, minItems, maxItems, minLength, maxLength,
// pattern, minimum and maximum, plus the annotations description and title. Any other
// keyword makes it fail, so a schema it cannot fully check never passes. Each error names
// the JSON path of the offending value, e.g. "tasks[0].size: must be one of S, M".
func ValidateJSON(schema json.RawMessage, doc []byte) error {
	s, err := decodeJSON(schema)
	if err != nil {
		return fmt.Errorf("schema is not valid JSON: %w", err)
	}
	if err := checkSchema(s, ""); err != nil {
		return err
	}
	v, err := decodeJSON(doc)
	if err != nil {
		return fmt.Errorf("document is not valid JSON: %w; answer with a single JSON value", err)
	}
	var errs []error
	validateValue(s.(map[string]any), v, "", &errs)
	return errors.Join(errs...)
}

// decodeJSON decodes exactly one JSON value, keeping numbers as json.Number.
func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

var schemaTypes = []string{"array", "boolean", "integer", "null", "number", "object", "string"}

// checkSchema rejects keywords and keyword values ValidateJSON does not support.
func checkSchema(s any, path string) error {
	m, ok := s.(map[string]any)
	if !ok {
		return fmt.Errorf("schema at %s: must be an object", displayPath(path))
	}
	bad := func(kw, why string) error {
		return fmt.Errorf("schema at %s: keyword %q %s", displayPath(path), kw, why)
	}
	keys := sortedKeys(m)
	for _, kw := range keys {
		val := m[kw]
		switch kw {
		case "description", "title":
			if _, ok := val.(string); !ok {
				return bad(kw, "must be a string")
			}
		case "type":
			names, ok := typeNames(val)
			if !ok {
				return bad(kw, "must be a type name or an array of type names")
			}
			for _, n := range names {
				if !slices.Contains(schemaTypes, n) {
					return bad(kw, fmt.Sprintf("has unknown type %q", n))
				}
			}
		case "properties":
			props, ok := val.(map[string]any)
			if !ok {
				return bad(kw, "must be an object")
			}
			for _, name := range sortedKeys(props) {
				if err := checkSchema(props[name], joinKey(path, name)); err != nil {
					return err
				}
			}
		case "required":
			if _, ok := stringList(val); !ok {
				return bad(kw, "must be an array of strings")
			}
		case "additionalProperties":
			if _, ok := val.(bool); !ok {
				return bad(kw, "is supported only as a boolean")
			}
		case "items":
			if err := checkSchema(val, path+"[]"); err != nil {
				return err
			}
		case "enum":
			if _, ok := val.([]any); !ok {
				return bad(kw, "must be an array")
			}
		case "minItems", "maxItems", "minLength", "maxLength":
			n, ok := val.(json.Number)
			if !ok {
				return bad(kw, "must be a non-negative integer")
			}
			if i, err := strconv.ParseInt(n.String(), 10, 64); err != nil || i < 0 {
				return bad(kw, "must be a non-negative integer")
			}
		case "minimum", "maximum":
			n, ok := val.(json.Number)
			if !ok {
				return bad(kw, "must be a number")
			}
			if _, err := n.Float64(); err != nil {
				return bad(kw, "must be a number")
			}
		case "pattern":
			p, ok := val.(string)
			if !ok {
				return bad(kw, "must be a string")
			}
			if _, err := regexp.Compile(p); err != nil {
				return bad(kw, fmt.Sprintf("is not a valid regular expression: %v", err))
			}
		default:
			return fmt.Errorf("schema at %s: unsupported keyword %q; ValidateJSON cannot check it, so use only the supported keywords", displayPath(path), kw)
		}
	}
	return nil
}

// validateValue appends to errs every way v breaks schema s, which checkSchema accepted.
func validateValue(s map[string]any, v any, path string, errs *[]error) {
	fail := func(format string, a ...any) {
		*errs = append(*errs, fmt.Errorf("%s: %s", displayPath(path), fmt.Sprintf(format, a...)))
	}
	if t, ok := s["type"]; ok {
		names, _ := typeNames(t)
		if !slices.ContainsFunc(names, func(n string) bool { return hasType(v, n) }) {
			fail("must be %s, got %s", strings.Join(names, " or "), typeOf(v))
			return
		}
	}
	if e, ok := s["enum"]; ok {
		opts := e.([]any)
		if !slices.ContainsFunc(opts, func(o any) bool { return jsonEqual(o, v) }) {
			shown := make([]string, len(opts))
			for i, o := range opts {
				shown[i] = showValue(o)
			}
			fail("must be one of %s", strings.Join(shown, ", "))
		}
	}
	switch x := v.(type) {
	case string:
		n := utf8.RuneCountInString(x)
		if lim, ok := intKeyword(s, "minLength"); ok && n < lim {
			fail("must be at least %d characters long, got %d", lim, n)
		}
		if lim, ok := intKeyword(s, "maxLength"); ok && n > lim {
			fail("must be at most %d characters long, got %d", lim, n)
		}
		if p, ok := s["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(x) {
			fail("must match pattern %s, got %q", p, x)
		}
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			fail("is not a representable number: %v", err)
			return
		}
		if lim, ok := s["minimum"].(json.Number); ok {
			if l, _ := lim.Float64(); f < l {
				fail("must be at least %s, got %s", lim, x)
			}
		}
		if lim, ok := s["maximum"].(json.Number); ok {
			if l, _ := lim.Float64(); f > l {
				fail("must be at most %s, got %s", lim, x)
			}
		}
	case []any:
		if lim, ok := intKeyword(s, "minItems"); ok && len(x) < lim {
			fail("must have at least %d items, got %d", lim, len(x))
		}
		if lim, ok := intKeyword(s, "maxItems"); ok && len(x) > lim {
			fail("must have at most %d items, got %d", lim, len(x))
		}
		if items, ok := s["items"].(map[string]any); ok {
			for i, el := range x {
				validateValue(items, el, fmt.Sprintf("%s[%d]", path, i), errs)
			}
		}
	case map[string]any:
		if req, ok := s["required"]; ok {
			names, _ := stringList(req)
			for _, name := range names {
				if _, ok := x[name]; !ok {
					*errs = append(*errs, fmt.Errorf("%s: required property is missing", displayPath(joinKey(path, name))))
				}
			}
		}
		props, _ := s["properties"].(map[string]any)
		for _, name := range sortedKeys(x) {
			if ps, ok := props[name]; ok {
				validateValue(ps.(map[string]any), x[name], joinKey(path, name), errs)
			} else if ap, ok := s["additionalProperties"].(bool); ok && !ap {
				*errs = append(*errs, fmt.Errorf("%s: property is not allowed", displayPath(joinKey(path, name))))
			}
		}
	}
}

func typeNames(v any) ([]string, bool) {
	if s, ok := v.(string); ok {
		return []string{s}, true
	}
	names, ok := stringList(v)
	return names, ok && len(names) > 0
}

func stringList(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, len(list))
	for i, el := range list {
		s, ok := el.(string)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

func intKeyword(s map[string]any, kw string) (int, bool) {
	n, ok := s[kw].(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n.String())
	return i, err == nil
}

func hasType(v any, name string) bool {
	switch name {
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f)
	case "number":
		_, ok := v.(json.Number)
		return ok
	}
	return typeOf(v) == name
}

func typeOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// jsonEqual reports whether two decoded JSON values are equal, comparing numbers by value.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, errx := x.Float64()
		fy, erry := y.Float64()
		return errx == nil && erry == nil && fx == fy
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, jsonEqual)
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !jsonEqual(xv, yv) {
				return false
			}
		}
		return true
	}
	return a == b
}

func showValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func joinKey(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func displayPath(path string) string {
	if path == "" {
		return "(root)"
	}
	return path
}

// ExtractJSON returns the JSON object in an agent's answer: the whole text when it is a
// JSON object, otherwise the last ```json (or bare ```) fenced block holding one, otherwise
// the outermost {...} object in the text. It fails when the answer holds no JSON object.
func ExtractJSON(text string) ([]byte, error) {
	if obj, ok := jsonObject(text); ok {
		return obj, nil
	}
	blocks := fencedBlocks(text)
	for i := len(blocks) - 1; i >= 0; i-- {
		if obj, ok := jsonObject(blocks[i]); ok {
			return obj, nil
		}
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start >= 0 && end > start {
		if obj, ok := jsonObject(text[start : end+1]); ok {
			return obj, nil
		}
	}
	return nil, errors.New("answer contains no JSON object; answer with the JSON object alone or in a ```json fenced block")
}

// jsonObject returns s trimmed when it is exactly one valid JSON object.
func jsonObject(s string) ([]byte, bool) {
	b := []byte(strings.TrimSpace(s))
	if len(b) == 0 || b[0] != '{' || !json.Valid(b) {
		return nil, false
	}
	return b, true
}

// fencedBlocks returns the contents of the ```json and bare ``` fenced blocks in text, in
// order.
func fencedBlocks(text string) []string {
	var blocks []string
	var cur []string
	in, keep := false, false
	for line := range strings.SplitSeq(text, "\n") {
		t := strings.TrimSpace(line)
		if !in {
			if info, ok := strings.CutPrefix(t, "```"); ok {
				info = strings.TrimSpace(info)
				in, keep, cur = true, info == "" || strings.EqualFold(info, "json"), nil
			}
			continue
		}
		if t == "```" {
			if keep {
				blocks = append(blocks, strings.Join(cur, "\n"))
			}
			in = false
			continue
		}
		cur = append(cur, line)
	}
	return blocks
}
