package secrets

import (
	"strings"
	"testing"
)

func TestRedactorJSONReturnsUnchangedDocuments(t *testing.T) {
	r := NewRedactor(map[string]string{"token": "hunter2", "quoted": `p"q\r`, "path": "a/b", "pin": "12345678"})
	for _, document := range []string{
		"{\n  \"b\": 1.50,\n  \"a\": [true, null, \"<&>\"]\n}\n",
		`{"k":"\u00e9\/x","n":1E+2}`,
		`{"same":1,"same":2}`,
		`  "text"  `,
		`{}`,
		strings.Repeat("[", 500) + strings.Repeat("]", 500),
	} {
		if clean, err := r.JSON([]byte(document)); err != nil || string(clean) != document {
			t.Errorf("%q became %q, %v", document, clean, err)
		}
	}
	// Each of these must be encoded again. Several hold the secret only in bytes
	// that decoding discards or rewrites.
	for name, tc := range map[string]struct{ document, want string }{
		"value":                     {`{ "k": "hunter2" }`, `{"k":"[REDACTED]"}`},
		"key":                       {`{ "hunter2": 1 }`, `{"[REDACTED]":1}`},
		"unicode escape":            {`{ "k": "\u0068unter2" }`, `{"k":"[REDACTED]"}`},
		"escaped quote":             {`{ "k": "\u0070\"q\\r" }`, `{"k":"[REDACTED]"}`},
		"escaped slash":             {`{ "k": "a\/b" }`, `{"k":"[REDACTED]"}`},
		"shadowed value":            {`{ "k": "hunter2", "k": "x" }`, `{"k":"x"}`},
		"shadowed escaped value":    {`{ "k": "\u0068unter2", "k": "x" }`, `{"k":"x"}`},
		"shadowed by an equal key":  {`{ "k": ["\u0068unter2"], "\u006b": "x" }`, `{"k":"x"}`},
		"nested in shadowed value":  {`{ "k": {"d": [{"\u0068unter2": 1}]}, "k": "x" }`, `{"k":"x"}`},
		"shadowed number":           {`{ "k": 12345678, "k": 0 }`, `{"k":0}`},
		"after the first document":  {`{ "k": 1 } "hunter2"`, `{"k":1}`},
		"invalid UTF-8":             {"{ \"k\": \"\xff\" }", `{"k":"` + "\ufffd" + `"}`},
		"number stays, as reported": {`{ "k": 12345678 }`, `{"k":12345678}`}, // Unlike JSONNumbers.
	} {
		if clean, err := r.JSON([]byte(tc.document)); err != nil || string(clean) != tc.want {
			t.Errorf("%s: got %q, %v", name, clean, err)
		}
	}
}

func TestRedactorJSONNumbers(t *testing.T) {
	r := NewRedactor(map[string]string{"pin": "12345678", "amount": "1.5e3", "token": "hunter2"})
	for name, tc := range map[string]struct{ document, want string }{
		"value":            {`{ "k": 12345678 }`, `{"k":"[REDACTED]"}`},
		"document":         {`12345678`, `"[REDACTED]"`},
		"nested":           {`{"a": [{"b": [0, 12345678]}]}`, `{"a":[{"b":[0,"[REDACTED]"]}]}`},
		"negative":         {`[-12345678]`, `["-[REDACTED]"]`},
		"fraction":         {`[12345678.0]`, `["[REDACTED].0"]`},
		"part of a number": {`[9912345678]`, `["99[REDACTED]"]`},
		"exponent":         {`[1.5e3]`, `["[REDACTED]"]`},
		"text and number":  {`{"hunter2": "hunter2", "k": 12345678}`, `{"[REDACTED]":"[REDACTED]","k":"[REDACTED]"}`},
		// Other numbers keep their type and every digit.
		"other numbers": {`["hunter2", 9007199254740993, 1.50, 1E+2, -0]`, `["[REDACTED]",9007199254740993,1.50,1E+2,-0]`},
		"no secret":     {"{ \"k\": 1234567 }\n", "{ \"k\": 1234567 }\n"},
	} {
		if clean, err := r.JSONNumbers([]byte(tc.document)); err != nil || string(clean) != tc.want {
			t.Errorf("%s: got %q, %v", name, clean, err)
		}
	}
}
