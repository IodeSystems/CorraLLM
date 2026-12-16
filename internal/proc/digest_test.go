package proc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCmdDigestFollowsTheCommandAndItsFiles(t *testing.T) {
	dir := t.TempDir()
	w := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(w, []byte("weights v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := "/opt/tool/builds/b1/bin/serve --model " + w + " --port 1"
	d1 := CmdDigest(cmd)
	if !strings.HasPrefix(d1, "sha256:") || len(d1) != 23 {
		t.Fatalf("digest %q, want sha256:<16 hex>", d1)
	}
	if CmdDigest(cmd) != d1 {
		t.Error("the same command and files gave two digests")
	}
	if CmdDigest(strings.Replace(cmd, "b1", "b2", 1)) == d1 {
		t.Error("another tool build gave the same digest")
	}
	if CmdDigest(strings.Replace(cmd, "--model "+w, "--model="+w, 1)) == CmdDigest(strings.Replace(cmd, "--model "+w, "--model=/nope", 1)) {
		t.Error("a --flag=/path file is not part of the digest")
	}
	// Replacing the weights (another size, another mtime) changes it.
	if err := os.WriteFile(w, []byte("weights v2, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	_ = os.Chtimes(w, later, later)
	if CmdDigest(cmd) == d1 {
		t.Error("new weights under the same path gave the same digest")
	}
	if CmdDigest("") != "" || UpstreamDigest("", "") != "" {
		t.Error("nothing to identify should be no digest")
	}
}
