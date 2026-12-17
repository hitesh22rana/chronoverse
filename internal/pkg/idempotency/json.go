package idempotency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// DecodeUniqueJSON decodes one JSON value while rejecting duplicate object
// keys at every nesting level. Numbers retain their original lexical token.
func DecodeUniqueJSON(reader io.Reader, destination any) error {
	canonical, err := canonicalJSON(reader, true)
	if err != nil {
		return err
	}
	return json.Unmarshal(canonical, destination)
}

// maxJSONNestingDepth bounds recursion in decodeUniqueValue so a small
// deeply-nested body cannot exhaust gateway memory. 100 is far beyond any
// legitimate request or workflow payload shape.
const maxJSONNestingDepth = 100

func canonicalJSON(reader io.Reader, escapeHTML bool) ([]byte, error) {
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	// Go's decoder silently replaces invalid bytes inside strings with
	// U+FFFD, which would mutate the value before it is hashed or stored.
	// JSON is UTF-8 by definition, so reject it here like the previous
	// JSONB storage did. A literal U+FFFD is valid UTF-8 and stays accepted.
	if !utf8.Valid(raw) {
		return nil, errors.New("JSON input is not valid UTF-8")
	}
	if valErr := validateUnicodeEscapes(raw); valErr != nil {
		return nil, valErr
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeUniqueValue(decoder, 0)
	if err != nil {
		return nil, err
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("multiple JSON values are not allowed")
		}
		return nil, err
	}
	return marshalCanonicalJSON(value, escapeHTML), nil
}

// validateUnicodeEscapes rejects malformed Unicode surrogate escapes before
// decoding. Go's decoder silently replaces unpaired surrogates with the
// replacement character, which would silently change the persisted value;
// the previous JSONB storage rejected such input outright. Valid surrogate
// pairs and escaped literal backslashes are unaffected.
func validateUnicodeEscapes(raw []byte) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		switch c {
		case '"':
			inString = false
		case '\\':
			next, err := scanUnicodeEscape(raw, i)
			if err != nil {
				return err
			}
			i = next
		}
	}
	return nil
}

// scanUnicodeEscape validates the escape sequence at raw[i] (a backslash
// inside a string) and returns the index of its last byte.
func scanUnicodeEscape(raw []byte, i int) (int, error) {
	if i+1 >= len(raw) {
		return i, nil
	}
	if raw[i+1] != 'u' {
		return i + 1, nil
	}
	code, ok := parseUnicodeEscape(raw[i+2:])
	if !ok {
		return i, errors.New("invalid unicode escape in JSON string")
	}
	next := i + 5
	if code >= 0xd800 && code <= 0xdbff {
		if next+6 >= len(raw) || raw[next+1] != '\\' || raw[next+2] != 'u' {
			return i, errors.New("unpaired high surrogate in JSON string")
		}
		low, ok := parseUnicodeEscape(raw[next+3:])
		if !ok || low < 0xdc00 || low > 0xdfff {
			return i, errors.New("unpaired high surrogate in JSON string")
		}
		return next + 6, nil
	}
	if code >= 0xdc00 && code <= 0xdfff {
		return i, errors.New("unpaired low surrogate in JSON string")
	}
	return next, nil
}

func parseUnicodeEscape(b []byte) (uint32, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var code uint32
	for _, c := range b[:4] {
		code <<= 4
		switch {
		case c >= '0' && c <= '9':
			code |= uint32(c - '0')
		case c >= 'a' && c <= 'f':
			code |= uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			code |= uint32(c-'A') + 10
		default:
			return 0, false
		}
	}
	return code, true
}

// marshalCanonicalJSON encodes a decoded JSON value. Decoder-produced
// values (maps, slices, strings, json.Number, booleans, nil) always encode,
// so an encode failure is a programming error, not a data error.
func marshalCanonicalJSON(value any, escapeHTML bool) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(escapeHTML)
	if err := encoder.Encode(value); err != nil {
		panic(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// CanonicalJSON returns JSON with recursively sorted object keys, preserved
// array order, and lexically preserved numeric tokens.
func CanonicalJSON(raw string) ([]byte, error) {
	return canonicalJSON(strings.NewReader(raw), true)
}

// CanonicalJSONWithoutHTMLEscaping returns the same canonical JSON as
// CanonicalJSON but encodes <, > and & literally instead of as six-byte
// Unicode escapes. Storage paths use it so escape-heavy string content
// cannot inflate stored forms several-fold; hash paths keep CanonicalJSON
// so existing digests remain stable.
func CanonicalJSONWithoutHTMLEscaping(raw string) ([]byte, error) {
	return canonicalJSON(strings.NewReader(raw), false)
}

// CanonicalJSONObject returns canonical JSON while requiring the top-level
// value to be an object. Nested arrays and scalar values remain valid.
func CanonicalJSONObject(raw string) ([]byte, error) {
	canonical, err := CanonicalJSON(raw)
	if err != nil {
		return nil, err
	}
	if canonical[0] != '{' {
		return nil, errors.New("top-level JSON value must be an object")
	}
	return canonical, nil
}

func decodeUniqueValue(decoder *json.Decoder, depth int) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return token, nil
	}
	if depth >= maxJSONNestingDepth {
		return nil, fmt.Errorf("JSON nesting exceeds maximum depth of %d", maxJSONNestingDepth)
	}

	// At a value position, Decoder.Token only returns opening delimiters.
	if delimiter == '{' {
		object := make(map[string]any)
		for decoder.More() {
			keyToken, keyErr := decoder.Token()
			if keyErr != nil {
				return nil, keyErr
			}
			// encoding/json only returns string keys inside objects.
			key := keyToken.(string) //nolint:errcheck,forcetypeassert // Object keys are always strings.
			if _, duplicate := object[key]; duplicate {
				return nil, fmt.Errorf("duplicate JSON key %q", key)
			}
			value, valueErr := decodeUniqueValue(decoder, depth+1)
			if valueErr != nil {
				return nil, valueErr
			}
			object[key] = value
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return object, nil
	}

	array := make([]any, 0)
	for decoder.More() {
		value, valueErr := decodeUniqueValue(decoder, depth+1)
		if valueErr != nil {
			return nil, valueErr
		}
		array = append(array, value)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return array, nil
}
