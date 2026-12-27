package secrets

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRedactorMasksEncodingsOfOtherLanguages(t *testing.T) {
	for name, tc := range map[string]struct{ value, encoded string }{
		"encodeURIComponent":        {"P@ss!word", "P%40ss!word"},
		"every byte escaped":        {"P@s", "%50%40%73"},
		"lower-case hex":            {"a/b?c", "a%2fb%3fc"},
		"form space":                {" a b", "+a+b"},
		"percent sign":              {"50%+x", "50%25%2Bx"},
		"looks escaped":             {"%41b", "%41b"},
		"JSON without HTML escapes": {`a"b&c`, `a\"b&c`},
		"PHP slashes":               {"ab/cd", `ab\/cd`},
		"Python ASCII":              {"p\u00e4ssword", `p\u00e4ssword`},
		"Python ASCII, upper case":  {"p\u00e4ssword", `p\u00E4ssword`},
		"surrogate pair":            {"k\U0001f511y", `k\ud83d\udd11y`},
		"backslash":                 {`DOM\user`, `DOM\\user`},
		"escaped first character":   {"\tab", `\tab`},
	} {
		if got := NewRedactor(map[string]string{"x": tc.value}).Text("v=" + tc.encoded + "."); got != "v=[REDACTED]." {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestRedactorKeepsOtherText(t *testing.T) {
	r := NewRedactor(map[string]string{"a": "a b", "b": `c\d`, "c": "%zz", "d": "x\U0001f511"})
	for _, text := range []string{"", "a%2", "a%", "a%2gb", "a-b", `c\`, `c\u005`, `c\ud`, `c\e`, "%z", `x\ud83d`, `x\ud83d\u0041`, `x\udd11\ud83d`} {
		if got := r.Text(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
}

func BenchmarkRedactorText(b *testing.B) {
	values := map[string]string{}
	for _, name := range strings.Split("abcdefghijklmnop", "") {
		values[name] = name + "-P@ssw0rd/" + name
	}
	r := NewRedactor(values)
	text := strings.Repeat(`{"path":"C:\\work\\a","message":"a plain log line, 50% done"}`+"\n", 16<<10)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		_ = r.Text(text)
	}
}

// Output made up of beginnings of a long secret must not keep a command's slot
// busy. It is masked entirely if searching it would take too long.
func TestRedactorBoundsItsWork(t *testing.T) {
	for name, test := range map[string]struct{ secret, output string }{
		"plain": {strings.Repeat("a", MaxValue-1) + "b", strings.Repeat("a", 256<<10)},
		"JSON":  {strings.Repeat("\n", MaxValue-1) + "b", strings.Repeat(`\n`, 128<<10)},
		"URL":   {strings.Repeat("a", MaxValue-1) + "b", strings.Repeat("%61", 85<<10)},
		// Secrets that have nothing to do with the output do not add to its share.
		"others": {strings.Repeat("a", MaxValue-1) + "b", strings.Repeat("a", 256<<10)},
	} {
		values := map[string]string{"s": test.secret}
		for i := range 127 {
			if name == "others" {
				values[strconv.Itoa(i)] = "unrelated " + strconv.Itoa(i)
			}
		}
		began := time.Now()
		if got := NewRedactor(values).Text(test.output); got != mask {
			t.Errorf("%s: kept %d bytes", name, len(got))
		}
		if took := time.Since(began); took > 30*time.Second { // Under the race detector as well.
			t.Errorf("%s: took %s", name, took)
		}
	}
	// Zeros and rulers are ordinary, also with many secrets that begin alike.
	values := map[string]string{"zeros": strings.Repeat("0", 63) + "1", "in every form": strings.Repeat("0", 60) + "% x", "Base64": strings.Repeat("U", 45) + "x"}
	for i := range 127 {
		values[strconv.Itoa(i)] = []string{"-----BEGIN PRIVATE KEY-----\n", strings.Repeat("0", 60)}[i%2] + "x" + strconv.Itoa(i)
	}
	output := strings.Repeat("0", 128<<10) + strings.Repeat("-", 128<<10) + strings.Repeat("V", 512<<10)
	if got := NewRedactor(values).Text(output); got != output {
		t.Error("masked ordinary output")
	}
}
