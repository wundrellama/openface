package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openface-ai/openface/pkg/crossseed"
	"github.com/openface-ai/openface/pkg/hfclient"
	"github.com/openface-ai/openface/pkg/p2p"
	"github.com/openface-ai/openface/pkg/torrentpack"
)

func hfSnapForTest(snap string) hfclient.CachedSnapshot {
	return hfclient.CachedSnapshot{RepoType: "model", RepoID: "org/demo", Revision: "rev1", SnapshotPath: snap}
}

// --also-pack: a v1.0 catalog torrent and our own v1.1 pack of the same snapshot share one
// torrent name, so they must share one staging dir. Merging the second must keep the first's
// links and .pad files, and both torrents' file lists must resolve under it.
func TestAlsoPackMergeStagingKeepsPrimary(t *testing.T) {
	snap := filepath.Join(t.TempDir(), "models--org--demo", "snapshots", "rev1")
	if err := os.MkdirAll(filepath.Join(snap, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 300000)
	for i := range big {
		big[i] = byte(i * 7)
	}
	for p, b := range map[string][]byte{"a.bin": big, "sub/b.txt": []byte("hello"), "c.bin": big[:70000]} {
		if err := os.WriteFile(filepath.Join(snap, p), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	name := torrentpack.CanonicalRepoName("org/demo", "rev1")
	pack := func(profile string) *torrentpack.PackResult {
		res, err := torrentpack.PackDirectory(snap, torrentpack.PackOptions{Name: name, Profile: profile})
		if err != nil {
			t.Fatalf("pack %s: %v", profile, err)
		}
		return res
	}
	v10, v11 := pack(torrentpack.PackProfileV1), pack(torrentpack.PackProfileV1_1)
	if v10.InfoHashV2 == v11.InfoHashV2 {
		t.Fatal("expected different infohashes for 1.0 and 1.1 packs")
	}
	if v10.Name != v11.Name {
		t.Fatalf("expected equal torrent names, got %q vs %q", v10.Name, v11.Name)
	}

	seedRoot := t.TempDir()
	primary := defaultCacheSeedCandidate(hfSnapForTest(snap), v10)
	primary.matchedSwarm = true
	root, err := stageCacheSeedCandidate(seedRoot, primary)
	if err != nil {
		t.Fatalf("stage primary: %v", err)
	}
	extra := defaultCacheSeedCandidate(hfSnapForTest(snap), v11)
	extra.alsoPackOf = primary
	if _, err := stageCacheSeedCandidate(seedRoot, extra); err != nil {
		t.Fatalf("merge-stage also-pack: %v", err)
	}
	// Re-merging is idempotent.
	if _, err := stageCacheSeedCandidate(seedRoot, extra); err != nil {
		t.Fatalf("re-merge: %v", err)
	}
	for _, res := range []*torrentpack.PackResult{v10, v11} {
		for _, f := range res.Files {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.Path))); err != nil {
				t.Fatalf("%s: staged file %s missing after merge: %v", res.InfoHashV2[:8], f.Path, err)
			}
		}
		if err := crossseed.StagePadFilesFromTorrent(root, res.TorrentBytes); err != nil {
			t.Fatalf("pad files for %s: %v", res.InfoHashV2[:8], err)
		}
	}
	// Both torrents seed fully from the one shared dir: every piece verifies from scratch.
	eng, err := p2p.NewEngine(p2p.Config{DataDir: seedRoot, ListenPort: 0, Seed: true})
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	for _, res := range []*torrentpack.PackResult{v10, v11} {
		tor, err := eng.SeedExistingLocalWith(res.TorrentBytes, p2p.SeedLocalOptions{})
		if err != nil {
			t.Fatalf("seed %s: %v", res.InfoHashV2[:8], err)
		}
		if tor.BytesCompleted() != tor.Length() {
			t.Fatalf("seed %s: %d/%d bytes verified", res.InfoHashV2[:8], tor.BytesCompleted(), tor.Length())
		}
	}
	eng.Close()

	// A conflicting pre-existing entry is refused, not overwritten.
	if err := os.Remove(filepath.Join(root, "sub", "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "b.txt"), []byte("tampered!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mergeZeroCopySymlinkTree(snap, root, v11.Files); err == nil {
		t.Fatal("merge staging must refuse an entry that does not match the source")
	}
}
