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
		"number stays, as reported": {`{ "k": 12345678 }`, `{"k":12345678}`},
	} {
		if clean, err := r.JSON([]byte(tc.document)); err != nil || string(clean) != tc.want {
			t.Errorf("%s: got %q, %v", name, clean, err)
		}
	}
}
