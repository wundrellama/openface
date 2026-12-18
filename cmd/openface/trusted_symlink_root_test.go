package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openface-ai/openface/pkg/torrentpack"
)

// A hub-layout symlink view of a read-only archive (snapshots/<rev>/file -> /archive/org/repo/file)
// stages only when the archive is an operator-approved --trusted-symlink-root; anything else is
// still refused.
func TestStageZeroCopySymlinkTreeTrustedRoot(t *testing.T) {
	archive := t.TempDir()
	other := t.TempDir()
	weights := filepath.Join(archive, "org", "repo", "model.safetensors")
	if err := os.MkdirAll(filepath.Dir(weights), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(weights, []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(other, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(t.TempDir(), "models--org--repo", "snapshots", "rev1")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(weights, filepath.Join(snap, "model.safetensors")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(snap, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	good := []torrentpack.PackedFile{{Path: "model.safetensors", SizeBytes: 7}}
	leak := []torrentpack.PackedFile{{Path: "leak.txt", SizeBytes: 6}}

	if err := stageZeroCopySymlinkTree(snap, filepath.Join(t.TempDir(), "s0"), good); err == nil {
		t.Fatal("staging outside the HF cache root without a trusted root must fail")
	}
	roots, err := resolveTrustedSymlinkRoots([]string{archive})
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "s1")
	if err := stageZeroCopySymlinkTree(snap, dst, good, roots...); err != nil {
		t.Fatalf("trusted root staging failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "model.safetensors")); err != nil || string(b) != "weights" {
		t.Fatalf("staged file unreadable: %q %v", b, err)
	}
	if err := stageZeroCopySymlinkTree(snap, filepath.Join(t.TempDir(), "s2"), leak, roots...); err == nil {
		t.Fatal("SECURITY: symlink outside every trusted root must still be refused")
	}
	// A sibling directory sharing the root's name prefix is not inside the root.
	if pathWithinAnyRoot(archive+"-evil/x", roots) {
		t.Fatal("prefix sibling treated as inside trusted root")
	}
	if _, err := resolveTrustedSymlinkRoots([]string{"/"}); err == nil {
		t.Fatal("filesystem root must be refused as a trusted symlink root")
	}
	if _, err := resolveTrustedSymlinkRoots([]string{filepath.Join(archive, "missing")}); err == nil {
		t.Fatal("missing trusted root must be refused")
	}
}
