package acpdbg

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
)

// jsonPathSegment is one object key, optionally followed by array indexes:
// `content[0]` is key "content" then index 0.
type jsonPathSegment struct {
	key     string
	indexes []int
}

// parseJSONPath reads dotted paths such as
// `params.update.rawOutput.content[0].text`.
func parseJSONPath(path string) ([]jsonPathSegment, error) {
	if path == "" {
		return nil, errors.New("empty JSON path")
	}
	parts := strings.Split(path, ".")
	segments := make([]jsonPathSegment, 0, len(parts))
	for _, part := range parts {
		segment, err := parseJSONPathSegment(part)
		if err != nil {
			return nil, fmt.Errorf("JSON path %q: %w", path, err)
		}
		segments = append(segments, segment)
	}
	return segments, nil
}

func parseJSONPathSegment(part string) (jsonPathSegment, error) {
	key, rest, _ := strings.Cut(part, "[")
	if key == "" {
		return jsonPathSegment{}, errors.New("empty key")
	}
	segment := jsonPathSegment{key: key}
	if rest == "" {
		return segment, nil
	}
	for _, raw := range strings.Split("["+rest, "[")[1:] {
		digits, ok := strings.CutSuffix(raw, "]")
		if !ok {
			return jsonPathSegment{}, fmt.Errorf("malformed index in %q", part)
		}
		index, err := strconv.Atoi(digits)
		if err != nil || index < 0 {
			return jsonPathSegment{}, fmt.Errorf("malformed index in %q", part)
		}
		segment.indexes = append(segment.indexes, index)
	}
	return segment, nil
}

// resolveJSONPath walks a decoded JSON value. It reports false when any step
// is missing or has the wrong shape.
func resolveJSONPath(value any, path string) (any, bool) {
	segments, err := parseJSONPath(path)
	if err != nil {
		return nil, false
	}
	current := value
	for _, segment := range segments {
		object, ok := asObject(current)
		if !ok {
			return nil, false
		}
		if current, ok = object[segment.key]; !ok {
			return nil, false
		}
		for _, index := range segment.indexes {
			list, ok := current.([]any)
			if !ok || index >= len(list) {
				return nil, false
			}
			current = list[index]
		}
	}
	return current, true
}

func asObject(value any) (map[string]any, bool) {
	switch typed := value.(type) {
	case map[string]any:
		return typed, true
	case Frame:
		return typed, true
	default:
		return nil, false
	}
}

// substituteCaptures replaces every `${name}` with its captured value. An
// unknown name is an error, never an empty string.
func substituteCaptures(text string, captures map[string]string) (string, error) {
	var missing string
	out := captureRef.ReplaceAllStringFunc(text, func(ref string) string {
		name := captureRef.FindStringSubmatch(ref)[1]
		value, ok := captures[name]
		if !ok && missing == "" {
			missing = name
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("${%s} has no captured value", missing)
	}
	return out, nil
}

// frameMatches reports whether every path in match resolves to the expected
// JSON value, after capture substitution in string values.
func frameMatches(frame Frame, match map[string]any, captures map[string]string) (bool, error) {
	for path, want := range match {
		if text, ok := want.(string); ok {
			resolved, err := substituteCaptures(text, captures)
			if err != nil {
				return false, err
			}
			want = resolved
		}
		got, ok := resolveJSONPath(frame, path)
		if !ok || !reflect.DeepEqual(got, want) {
			return false, nil
		}
	}
	return true, nil
}

func (c CaptureSpec) validate() error {
	if _, err := parseJSONPath(c.Path); err != nil {
		return err
	}
	if c.Regex == "" {
		return nil
	}
	compiled, err := regexp.Compile(c.Regex)
	if err != nil {
		return fmt.Errorf("regex: %w", err)
	}
	if compiled.NumSubexp() != 1 {
		return fmt.Errorf("regex %q must have exactly one group", c.Regex)
	}
	parsed, err := syntax.Parse(c.Regex, syntax.Perl)
	if err != nil {
		return fmt.Errorf("regex: %w", err)
	}
	if !boundedRegex(parsed) {
		return fmt.Errorf("regex %q must use bounded repetition such as {24}", c.Regex)
	}
	return nil
}

// boundedRegex rejects `*`, `+`, and open-ended `{n,}` so a capture can only
// take a value of known length out of a larger text block.
func boundedRegex(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpStar, syntax.OpPlus:
		return false
	case syntax.OpRepeat:
		if re.Max < 0 {
			return false
		}
	}
	for _, sub := range re.Sub {
		if !boundedRegex(sub) {
			return false
		}
	}
	return true
}

// extract returns the captured value from a matched frame. The path must
// resolve to a string; a regex must match it.
func (c CaptureSpec) extract(frame Frame) (string, error) {
	value, ok := resolveJSONPath(frame, c.Path)
	if !ok {
		return "", fmt.Errorf("path %q is absent", c.Path)
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("path %q is not a string", c.Path)
	}
	if c.Regex == "" {
		return text, nil
	}
	match := regexp.MustCompile(c.Regex).FindStringSubmatch(text)
	if match == nil {
		return "", fmt.Errorf("regex %q does not match path %q", c.Regex, c.Path)
	}
	return match[1], nil
}

// frameStringContains checks the string at an exact path. An absent path or
// an object or array value fails; the frame is never searched as text.
func frameStringContains(frame Frame, path string, wants []string) error {
	value, ok := resolveJSONPath(frame, path)
	if !ok {
		return fmt.Errorf("path %q is absent", path)
	}
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("path %q is not a string", path)
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			return fmt.Errorf("path %q does not contain %q", path, want)
		}
	}
	return nil
}
