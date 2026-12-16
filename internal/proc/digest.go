package proc

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
)

// CmdDigest identifies WHAT this process serves, beyond its model name: a
// SHA-256 of the command it ran (after ${tool:} expansion, so the tool
// build's path, and with it the build, is part of it) and of the path, size
// and modification time of every file on that command line, such as the
// model's weights. "" for a process with no command (a remote upstream).
//
// Files are identified by path, size and mtime, not by their contents:
// hashing a 45 GB pack would take minutes per load. A file replaced in place
// keeping its size and mtime is not told apart. Files not readable from this
// host (a backend on a host corrallm reaches through its agent) contribute
// nothing, leaving the command.
//
// Computed once, on first use, and kept for the process's life: what it
// serves was loaded when it started.
func (p *Process) CmdDigest() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmdDigest == "" && p.spawnedCmd != "" {
		p.cmdDigest = CmdDigest(p.spawnedCmd)
	}
	return p.cmdDigest
}

// CmdDigest is Process.CmdDigest for a command string:
// "sha256:<16 hex digits>".
func CmdDigest(cmd string) string {
	if cmd == "" {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "cmd\x00%s", cmd)
	seen := map[string]bool{}
	for _, tok := range strings.Fields(cmd) {
		// --model=/path and /path alike; quotes a shell would strip.
		if _, v, ok := strings.Cut(tok, "="); ok {
			tok = v
		}
		tok = strings.Trim(tok, `"'`)
		if !strings.HasPrefix(tok, "/") || seen[tok] {
			continue
		}
		seen[tok] = true
		st, err := os.Stat(tok)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		fmt.Fprintf(h, "\x00file\x00%s\x00%d\x00%d", tok, st.Size(), st.ModTime().UnixNano())
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// UpstreamDigest identifies a remote upstream the same way: its URL and the
// model name corrallm asks it for. What the upstream itself ran is its own
// to say (OpenRouter's body `model` and `provider`, passed through).
func UpstreamDigest(url, model string) string {
	if url == "" && model == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("upstream\x00" + url + "\x00" + model))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}
