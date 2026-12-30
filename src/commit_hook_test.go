package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommitMessageHook(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		ok      bool
	}{
		"type":            {"feat: add login page", true},
		"scope":           {"fix(web): handle empty body", true},
		"breaking":        {"feat(api)!: drop the old route", true},
		"body":            {"fix: close the file\n\nIt stayed open.", true},
		"human co-author": {"feat: add x\n\nCo-authored-by: Ana <ana@example.com>", true},
		"merge":           {"Merge branch 'main' into dev", true},
		// 'git commit --verbose' adds the diff below the scissors line.
		"verbose diff": {"feat: add x\n# ------------------------ >8 ------------------------\n+Co-Authored-By: Claude <noreply@anthropic.com>", true},

		"empty":             {"", false},
		"no type":           {"add login page", false},
		"unknown type":      {"feature: add login page", false},
		"no subject":        {"feat: ", false},
		"upper case":        {"feat: Add login page", false},
		"full stop":         {"feat: add login page.", false},
		"long header":       {"feat: " + strings.Repeat("a", 95), false},
		"no blank line":     {"feat: add x\nbody", false},
		"ai co-author":      {"feat: add x\n\nCo-Authored-By: Claude <noreply@anthropic.com>", false},
		"lower case author": {"feat: add x\n\nco-authored-by: Codex <codex@openai.com>", false},
		"ai attribution":    {"feat: add x\n\nGenerated with [Claude Code](https://claude.com)", false},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "message")
			if err := os.WriteFile(file, []byte(tc.message+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("../.githooks/commit-msg", file).CombinedOutput()
			if (err == nil) != tc.ok {
				t.Errorf("accepted = %v, want %v: %s", err == nil, tc.ok, out)
			}
		})
	}
}
