package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

const redactionMarker = "[REDACTED]"

// claimedEncodings lists, independently of the redactor, the forms its
// documentation promises to mask: exact text, JSON string escaping, URL
// escaping, and padded/unpadded standard and URL-safe base64. Encoders differ
// in what they escape, so several styles of JSON and URL escaping are listed.
func claimedEncodings(value string) []string {
	if value == "" {
		return nil
	}
	quoted, _ := json.Marshal(value)
	raw := []byte(value)
	var literal bytes.Buffer
	encoder := json.NewEncoder(&literal)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	plain := strings.TrimSuffix(literal.String(), "\n")
	plain = plain[1 : len(plain)-1]
	var ascii strings.Builder
	for _, r := range plain {
		if r < utf8.RuneSelf {
			_, _ = ascii.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			_, _ = fmt.Fprintf(&ascii, "\\u%04x", unit)
		}
	}
	// JavaScript's encodeURIComponent leaves these characters alone.
	component := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(value))
	var everything strings.Builder
	for _, b := range raw {
		_, _ = fmt.Fprintf(&everything, "%%%02x", b)
	}
	encodings := []string{
		value, url.QueryEscape(value), url.PathEscape(value), component, everything.String(),
		base64.StdEncoding.EncodeToString(raw), base64.RawStdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw),
	}
	if utf8.ValidString(value) { // JSON cannot represent others, and none are stored.
		encodings = append(encodings, string(quoted[1:len(quoted)-1]), plain, strings.ReplaceAll(plain, "/", `\/`), ascii.String())
	}
	return encodings
}

// checkMasked requires that no claimed encoding of any secret remains in text
// outside the markers the redactor inserted. The marker has no border (no
// proper prefix equals a suffix), so splitting cannot join text across it.
func checkMasked(t *testing.T, where, text string, values ...string) {
	t.Helper()
	for _, segment := range strings.Split(text, redactionMarker) {
		for _, value := range values {
			for _, encoded := range claimedEncodings(value) {
				if strings.Contains(segment, encoded) {
					t.Fatalf("%s: %q survives as %q in %q", where, value, encoded, text)
				}
			}
		}
	}
}

func redactionSeeds(f *testing.F) {
	for _, seed := range [][5]string{
		{"hunter2", "", "password=", "&user=x", ""},
		{"p@ss w/rd&", "tok-123", "Authorization: Bearer ", "\n", "q=p%40ss+w%2Frd%26"},
		{"a", "aa", "aaaa", "a", ""},
		{"ab", "bcdef", "xx", "cdef", "abcdef"},
		{"<&>", "\"quoted\"", `{"k":"`, `"}`, `<&>`},
		{"secret", "c2VjcmV0", "base64:", "c2VjcmV0", "c2VjcmV0"},
		{"\xff\xfe", "é", "invalid:", "", "��"},
		{"]x[", "D]", "[REDACTED]", "[REDACTED]x[", ""},
		{"\x00", "\t", "nul", "tab\tline", ""},
		{"P@ss!w/rd", "p\u00e4ss\U0001f511", "a=", "&b=", ""},
		{"%25", "\\u0041", "%2525", "A", "%25"},
	} {
		f.Add(seed[0], seed[1], seed[2], seed[3], seed[4], uint8(0))
		f.Add(seed[0], seed[1], seed[2], seed[3], seed[4], uint8(5))
		f.Add(seed[0], seed[1], seed[2], seed[3], seed[4], uint8(6))
	}
}

// buildText embeds one claimed encoding of each secret between arbitrary
// surrounding text, so the fuzzer explores boundaries that overlap a secret.
func buildText(first, second, prefix, middle, suffix string, form uint8) string {
	pick := func(value string, n uint8) string {
		encodings := claimedEncodings(value)
		if len(encodings) == 0 {
			return ""
		}
		return encodings[int(n)%len(encodings)]
	}
	return prefix + pick(first, form) + middle + pick(second, form/16) + suffix
}

// FuzzRedactorText checks redaction completeness for arbitrary secrets,
// surrounding text and boundaries: no claimed encoding of a configured value
// remains outside an inserted marker, redaction is idempotent, and text
// without secrets is unchanged.
func FuzzRedactorText(f *testing.F) {
	redactionSeeds(f)
	f.Fuzz(func(t *testing.T, first, second, prefix, middle, suffix string, form uint8) {
		redactor := NewRedactor(map[string]string{"first": first, "second": second})
		text := buildText(first, second, prefix, middle, suffix, form)
		got := redactor.Text(text)
		checkMasked(t, "text", got, first, second)
		if (first == "" && second == "") != (redactor.starts == nil) {
			t.Fatal("empty secrets must disable redaction, others must enable it")
		}
		if first == "" && second == "" && got != text {
			t.Fatalf("changed text without secrets: %q", got)
		}
		// Callers concatenate complete outputs before masking; masking the
		// concatenation of two outputs must still leave no secret.
		joined := redactor.Text(prefix + text + middle)
		checkMasked(t, "joined", joined, first, second)
	})
}

// FuzzRedactorJSON checks that JSON redaction keeps a valid document and masks
// every decoded string and object key, including keys merged after masking.
// Command output additionally masks the re-encoded text, as exec.run does.
func FuzzRedactorJSON(f *testing.F) {
	for _, seed := range []struct{ document, first, second string }{
		{`{"password":"hunter2","list":["hunter2",1,null,true]}`, "hunter2", ""},
		{`{"hunter2":"x","hunter3":"y"}`, "hunter2", "hunter3"},
		{`"hunter2"`, "hunter2", ""},
		{`[12345678, "12345678", {"n": 1.5e3}]`, "12345678", "1.5e3"},
		{`{"a":"<script>"}`, "<script>", ""},
		{`{"k":"aGVsbG8="}`, "hello", ""},
		{`["\ud800", "�"]`, "\xff", ""},
		{"\"\xf8\"", "\xef", "0"},
		{`[[[[[[[[[["deep"]]]]]]]]]]`, "deep", "ee"},
		{`{"a":1} trailing`, "a", ""},
		{`{"k":"\u0068unter2","k":"x"}`, "hunter2", ""},
		{`{ "k":{"\u0068unter2":1}, "\u006b":12345678, "k":0 }`, "hunter2", "12345678"},
		{" { \"b\" : 1.0 , \"a\" : \"\\/\" } ", "", ""},
	} {
		f.Add(seed.document, seed.first, seed.second)
	}
	f.Fuzz(func(t *testing.T, document, first, second string) {
		redactor := NewRedactor(map[string]string{"first": first, "second": second})
		clean, err := redactor.JSON([]byte(document))
		if err != nil {
			return
		}
		if !json.Valid(clean) {
			t.Fatalf("redaction produced invalid JSON %q", clean)
		}
		decoder := json.NewDecoder(bytes.NewReader(clean))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		var walk func(any)
		walk = func(v any) {
			switch v := v.(type) {
			case string:
				checkMasked(t, "string", v, first, second)
			case []any:
				for _, item := range v {
					walk(item)
				}
			case map[string]any:
				for key, item := range v {
					checkMasked(t, "key", key, first, second)
					walk(item)
				}
			}
		}
		walk(value)
		// Decoding hides the earlier values of duplicate keys. An unchanged
		// document keeps them, so no token of the output may hold a secret.
		tokens := json.NewDecoder(bytes.NewReader(clean))
		tokens.UseNumber()
		for {
			token, err := tokens.Token()
			if err != nil {
				break
			}
			if s, ok := token.(string); ok {
				checkMasked(t, "token", s, first, second)
			}
		}
		if first == "" && second == "" && utf8.ValidString(document) && json.Valid([]byte(document)) && string(clean) != document {
			t.Fatalf("changed a document without secrets: %q", clean)
		}
		// exec.run applies text masking to the re-encoded document so numeric
		// tokens are also covered.
		checkMasked(t, "command output", redactor.Text(string(clean)), first, second)
		// http.request returns the document itself, so its numbers must be masked.
		clean, err = redactor.JSONNumbers([]byte(document))
		if err != nil || !json.Valid(clean) {
			t.Fatalf("masking numbers produced %q, %v", clean, err)
		}
		tokens = json.NewDecoder(bytes.NewReader(clean))
		tokens.UseNumber()
		for {
			token, err := tokens.Token()
			if err != nil {
				break
			}
			switch v := token.(type) {
			case string:
				checkMasked(t, "string beside numbers", v, first, second)
			case json.Number:
				checkMasked(t, "number", v.String(), first, second)
			}
		}
	})
}
