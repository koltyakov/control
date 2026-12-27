package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Redactor masks exact values and common text encodings. Arbitrary transforms,
// screenshots, and application-managed files are outside this protection.
type Redactor struct{ starts *[256][]*form } // By the first byte of the text.

// A form is one way in which a text can contain values. Its functions read the
// next character of a text, escaped or not, and of a value, with their lengths.
type form struct {
	index  int
	values []string // Sorted, so that a common beginning is compared only once.
	text   func(string) (rune, int)
	value  func(string) (rune, int)
}

// maxCompared bounds the comparisons for each byte of a text and each form, on
// average. Only a text made up of repeated beginnings of a long secret needs
// more. It is masked entirely, because searching it could take longer than the
// command that wrote it.
const (
	maxCompared = 64
	mask        = "[REDACTED]"
)

func NewRedactor(values map[string]string) Redactor {
	exact := &form{index: 0, text: rawCharacter, value: rawCharacter}
	// Encoders disagree on which characters need escaping, but a percent sign or
	// backslash always does. In a form, a plus sign stands for a space.
	path := &form{index: 1, text: urlCharacter, value: rawCharacter}
	query := &form{index: 2, text: formCharacter, value: rawCharacter}
	quoted := &form{index: 3, text: jsonCharacter, value: utf8.DecodeRuneInString}
	for _, value := range values {
		if value == "" {
			continue
		}
		path.values = append(path.values, value)
		if strings.Contains(value, " ") {
			query.values = append(query.values, value)
		}
		quoted.values = append(quoted.values, string([]rune(value))) // Replaces invalid UTF-8 as JSON does.
		if strings.Contains(value, "%") {                            // Otherwise the path form includes it.
			exact.values = append(exact.values, value)
		}
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			exact.values = append(exact.values, encoding.EncodeToString([]byte(value)))
		}
	}
	if len(path.values) == 0 {
		return Redactor{}
	}
	var starts [256][]*form
	for f, escapes := range map[*form]string{exact: "", path: "%", query: "%+", quoted: `\`} {
		slices.Sort(f.values)
		f.values = slices.Compact(f.values)
		first := map[byte]bool{}
		for _, value := range f.values {
			first[value[0]] = true
			for i := range len(escapes) {
				first[escapes[i]] = true
			}
		}
		for b := range first {
			starts[b] = append(starts[b], f)
		}
	}
	return Redactor{starts: &starts}
}

func (r Redactor) Text(text string) string {
	if r.starts == nil {
		return text
	}
	// Scanning once keeps short credentials from corrupting the replacement. The
	// longest form at a position wins, so none of a longer one remains.
	var clean strings.Builder
	copied := 0
	var work [4]int // Comparisons of each form.
	for i := 0; i < len(text); {
		longest := 0
		for _, f := range r.starts[text[i]] {
			length, compared := f.longest(text[i:])
			longest = max(longest, length)
			if work[f.index] += compared; work[f.index] > (len(text)+512)*maxCompared {
				return mask
			}
		}
		if longest == 0 {
			i++
			continue
		}
		_, _ = clean.WriteString(text[copied:i])
		_, _ = clean.WriteString(mask)
		i += longest
		copied = i
	}
	if copied == 0 {
		return text
	}
	_, _ = clean.WriteString(text[copied:])
	return clean.String()
}

// longest returns the length of the longest value at the start of a text, or
// zero, and how many characters it compared.
func (f *form) longest(text string) (length, compared int) {
	values, n, depth := f.values, 0, 0 // All of values begin with the same depth bytes.
	for len(values) != 0 {
		got, size := f.text(text[n:])
		if size == 0 {
			break
		}
		compared++
		at := func(i int) rune { r, _ := f.value(values[i][depth:]); return r }
		if at(0) != got || at(len(values)-1) != got {
			from := sort.Search(len(values), func(i int) bool { return at(i) >= got })
			to := from + sort.Search(len(values)-from, func(i int) bool { return at(from+i) > got })
			if values = values[from:to]; len(values) == 0 {
				break
			}
		}
		_, width := f.value(values[0][depth:])
		n, depth = n+size, depth+width
		if len(values[0]) == depth {
			length, values = n, values[1:]
		}
	}
	return length, compared
}

func rawCharacter(text string) (rune, int) {
	if text == "" {
		return 0, 0
	}
	return rune(text[0]), 1
}

func urlCharacter(text string) (rune, int) {
	if text == "" || text[0] != '%' {
		return rawCharacter(text)
	}
	if len(text) < 3 {
		return 0, 0
	}
	escaped, err := strconv.ParseUint(text[1:3], 16, 8)
	if err != nil {
		return 0, 0
	}
	return rune(escaped), 3
}

func formCharacter(text string) (rune, int) {
	if strings.HasPrefix(text, "+") {
		return ' ', 1
	}
	return urlCharacter(text)
}

// jsonCharacter reads one possibly escaped character and its encoded length.
func jsonCharacter(text string) (rune, int) {
	if text == "" || text[0] != '\\' {
		return utf8.DecodeRuneInString(text)
	}
	if len(text) < 2 {
		return 0, 0
	}
	if i := strings.IndexByte(`"\/bfnrt`, text[1]); i >= 0 {
		return rune("\"\\/\b\f\n\r\t"[i]), 2
	}
	first, ok := jsonHex(text)
	if !ok {
		return 0, 0
	}
	if utf16.IsSurrogate(first) {
		if second, ok := jsonHex(text[6:]); ok {
			if r := utf16.DecodeRune(first, second); r != utf8.RuneError {
				return r, 12
			}
		}
		return 0, 0
	}
	return first, 6
}

func jsonHex(text string) (rune, bool) {
	if len(text) < 6 || text[:2] != `\u` {
		return 0, false
	}
	value, err := strconv.ParseUint(text[2:6], 16, 16)
	return rune(value), err == nil
}

// JSON redacts decoded strings, preserving JSON syntax even for short values.
// A document with nothing to redact is returned as it is, sharing data's memory;
// otherwise the result is encoded again, without its original formatting.
// Numbers keep their value, even one that equals a secret; see JSONNumbers.
func (r Redactor) JSON(data []byte) ([]byte, error) { return r.json(data, false) }

// JSONNumbers is JSON for documents of unknown origin, where a number can be a
// numeric secret. A number that contains one becomes a string.
func (r Redactor) JSONNumbers(data []byte) ([]byte, error) { return r.json(data, true) }

func (r Redactor) json(data []byte, numbers bool) ([]byte, error) {
	if r.unchanged(data) {
		return data, nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var clean func(any) any
	clean = func(v any) any {
		switch v := v.(type) {
		case string:
			return r.Text(v)
		case json.Number:
			if text := r.Text(v.String()); numbers && text != v.String() {
				return text
			}
		case []any:
			for i := range v {
				v[i] = clean(v[i])
			}
		case map[string]any:
			m := make(map[string]any, len(v))
			for key, item := range v {
				m[r.Text(key)] = clean(item)
			}
			return m
		}
		return v
	}
	return json.Marshal(clean(value))
}

// unchanged reports whether the original bytes of a document are free of
// secrets. Decoding it whole would not show that: the decoder drops all but the
// last of duplicate keys, replaces invalid UTF-8 and ignores what follows the
// first value. So every string token is checked, shadowed or not, and the other
// two are refused. The raw text covers what is not a string, such as a number.
func (r Redactor) unchanged(data []byte) bool {
	text := string(data)
	if !utf8.Valid(data) || !json.Valid(data) || r.Text(text) != text {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err != nil {
			return errors.Is(err, io.EOF)
		}
		if s, ok := token.(string); ok && r.Text(s) != s {
			return false
		}
	}
}
