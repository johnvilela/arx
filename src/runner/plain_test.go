package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The output of a build comes from the repository of somebody else, and the
// admin reads it in a terminal and on a page.
func TestPlainTakesOutWhatATerminalObeys(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string // The calls: Docker writes when it wants.
		want  string
	}{
		{"text", []string{"a line\n\twith a tab, é and 日本\n"}, "a line\n\twith a tab, é and 日本\n"},
		{"colors", []string{"\x1b[1;31mred\x1b[0m\n"}, "red\n"},
		{"a clean screen and line", []string{"\x1b[2J\x1b[H\r\x1b[Kok\n"}, "ok\n"},
		{"a title", []string{"\x1b]0;evil title\x07ok\n"}, "ok\n"},
		{"a link", []string{"\x1b]8;;https://evil.example\x1b\\click\x1b]8;;\x1b\\\n"}, "click\n"},
		{"short sequences", []string{"\x1bcreset\x1b(B\n"}, "reset\n"},
		{"control characters", []string{"a\bb\x7fc\x00d\x07e\x0cf\x0bg\n"}, "abcdefg\n"},
		{"control characters above ASCII", []string{"a\u009b31mb\u009d0;x\u009cc\u0085d\n"}, "a31mb0;xcd\n"},
		{"bytes that are not UTF-8", []string{"a\x9b31m\xffb\xc3\n"}, "a31mb\n"},
		{"a sequence in parts", []string{"cut \x1b[3", "1mlater\x1b", "[0m.\n"}, "cut later.\n"},
		{"a title in parts", []string{"\x1b]0;ev", "il\x07ok\n"}, "ok\n"},
		{"characters in parts", []string{"caf\xc3", "\xa9 \xe6", "\x97", "\xa5\n"}, "café 日\n"},
		{"a control character in parts", []string{"a\xc2", "\x9b2Jb\n"}, "a2Jb\n"},
		{"a part of a character at the end", []string{"a\xe6\x97"}, "a"},
		{"the sign for a lost character", []string{"a\ufffdb"}, "a\ufffdb"},
		// A direction control shows the rest of its line in another order.
		{"direction controls", []string{"a\u202ab\u202bc\u202cd\u202de\u202ef\u2066g\u2067h\u2068i\u2069j\u200ek\u200fl\u061cm\n"}, "abcdefghijklm\n"},
		{"a hidden end of a name", []string{"open \u202egpj.exe\u202c now\n"}, "open gpj.exe now\n"},
		{"a direction control in parts", []string{"a\xe2\x80", "\xaeb\n"}, "ab\n"},
		{"text from right to left", []string{"שלום and مرحبا\n"}, "שלום and مرحبا\n"},
		// Some programs break the line at a separator: all must show the same lines.
		{"line separators", []string{"one\u2028two\u2029three\n"}, "one\ntwo\nthree\n"},
		{"a line separator in a title", []string{"\x1b]0;evil\u2028title\x07ok\n"}, "ok\n"},
		{"nothing", []string{"", "a", ""}, "a"},
	} {
		var plain Plain
		got := ""
		for _, part := range tc.parts {
			got += string(plain.Text([]byte(part)))
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if !utf8.ValidString(got) || strings.ContainsFunc(got, func(r rune) bool {
			return r < ' ' && r != '\n' && r != '\t' || r >= 0x7f && r <= 0x9f || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029'
		}) {
			t.Errorf("%s: %q has something that a terminal obeys", tc.name, got)
		}
	}
}

// Text does not keep the bytes of the caller: Docker uses them again.
func TestPlainCopiesThePartOfACharacter(t *testing.T) {
	var plain Plain
	buffer := []byte("a\xc3")
	if got := plain.Text(buffer); string(got) != "a" {
		t.Fatalf("%q, want a", got)
	}
	copy(buffer, "zz")
	if got := plain.Text([]byte("\xa9")); string(got) != "é" {
		t.Errorf("%q, want é", got)
	}
}

// The admin reads the file of a job with cat or less: the terminal must obey
// nothing that a build printed. A sequence can come in two writes.
func TestRunKeepsTheOutputFileSafeForATerminal(t *testing.T) {
	r, web := start(t)
	docker(t, `printf 'app  | \033[1;31mred\033[0m \033]0;title\007\r\033[Kend\n'
		printf 'cut \033[3'; sleep 0.05; printf '1mlater\033'; sleep 0.05; printf '[0m.\n'; exit 1`)
	// The reason of a failure goes to the file too.
	actions["test"] = func(ctx context.Context, r *Runner, service int64, out io.Writer) error {
		return errors.Join(deployService(ctx, r, service, out), errors.New("no \x1b[2Jaccess to \x1b]0;x\aacme/app"))
	}
	t.Cleanup(func() { delete(actions, "test") })
	setState(t, r, web, "Deployed")
	run(t, r)
	const want = "app  | red end\ncut later.\n\nexit status 1\nno access to acme/app\n"
	output, job := act(t, r, web, "test")
	file, err := os.ReadFile(r.path(job))
	if err != nil || string(file) != want || output != want {
		t.Errorf("the file has %q, %v, and the follower got %q, want %q", file, err, output, want)
	}
}
