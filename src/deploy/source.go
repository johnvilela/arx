// Package deploy translates a small, unprivileged subset of Compose into
// projects managed by the local Docker Engine.
package deploy

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	image  = regexp.MustCompile(`^((docker\.io|ghcr\.io)/)?([a-z0-9][a-z0-9_-]*/)*[a-z0-9][a-z0-9_.-]*(:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}|@sha256:[0-9a-f]{64})?$`)
	repo   = regexp.MustCompile(`^https://(github\.com|gitlab\.com)/[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	ref    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	cores  = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})(\.[0-9]{1,2})?$`)
	name   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	key    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	target = regexp.MustCompile(`^(/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*)+$`)
)

// Valid rejects credentials and restricts remote sources to public hosts.
func Valid(kind, source string) bool {
	switch kind {
	case "image":
		return len(source) <= 255 && image.MatchString(source) && !strings.HasPrefix(source, "localhost/")
	case "git":
		return len(source) <= 512 && repo.MatchString(source)
	case "compose":
		return len(source) <= 65536 && services(source) != nil
	}
	return false
}

// ValidBranch keeps a branch from changing the build: BuildKit reads
// "#ref:folder" and "?ref=" in the address. Empty is the default branch.
func ValidBranch(branch string) bool {
	return branch == "" || ref.MatchString(branch) && !strings.Contains(branch, "..")
}

// Parse only service names and images. Never pass submitted YAML to
// Compose, where additional keys could mount the host or read local files.
func services(source string) map[string]string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(source, "\r\n", "\n")), "\n")
	if lines[0] != "services:" || len(lines)%2 == 0 || len(lines) < 3 || len(lines) > 33 {
		return nil
	}
	entries := make(map[string]string)
	for i := 1; i < len(lines); i += 2 {
		id := strings.TrimSuffix(strings.TrimPrefix(lines[i], "  "), ":")
		value, ok := strings.CutPrefix(lines[i+1], "    image: ")
		if !ok || lines[i] != "  "+id+":" || !name.MatchString(id) || entries[id] != "" {
			return nil
		}
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		if !Valid("image", value) {
			return nil
		}
		entries[id] = value
	}
	return entries
}

// ValidKey checks the name of an environment variable.
func ValidKey(k string) bool { return key.MatchString(k) }

// ValidSettings checks line-oriented environment and named volume fields.
// Ports bind only to the server's loopback interface.
func ValidSettings(env, volumes, ports string) bool {
	if len(env) > 65536 || !utf8.ValidString(env) || strings.ContainsAny(env, "\r\x00") || len(volumes) > 4096 {
		return false
	}
	if env != "" {
		keys := make(map[string]bool)
		for line := range strings.SplitSeq(env, "\n") {
			k, _, ok := strings.Cut(line, "=")
			if !ok || !ValidKey(k) || keys[k] {
				return false
			}
			keys[k] = true
		}
	}
	if volumes != "" {
		names, paths := make(map[string]bool), make(map[string]bool)
		for line := range strings.SplitSeq(volumes, "\n") {
			n, p, _ := strings.Cut(line, ":")
			if len(names) >= 16 || !name.MatchString(n) || !target.MatchString(p) || names[n] || paths[p] {
				return false
			}
			names[n], paths[p] = true, true
		}
	}
	if ports == "" {
		return true
	}
	h, c, _ := strings.Cut(ports, ":")
	host, _ := strconv.Atoi(h)
	container, _ := strconv.Atoi(c)
	return host >= 1024 && host <= 65535 && container >= 1 && container <= 65535 && strconv.Itoa(host)+":"+strconv.Itoa(container) == ports
}

// ValidLimits accepts plain numbers only: more than 0 and less than 1000
// cores, and 6 MB, the minimum of Docker, to 1 TiB. Empty is no limit.
func ValidLimits(cpus, memory string) bool {
	if cpus != "" && (!cores.MatchString(cpus) || strings.Trim(cpus, "0.") == "") {
		return false
	}
	mb, _ := strconv.Atoi(memory)
	return memory == "" || mb >= 6 && mb <= 1<<20 && strconv.Itoa(mb) == memory
}
