// hatrack-hashimport fills openface seed-hf-cache's hash cache from the .torrent files an
// earlier (stock) run wrote, so the first start on the hash-reuse build does not re-read data.
//
// For every scanned snapshot whose <torrents>/<CanonicalRepoName>.openface.torrent lists exactly
// the snapshot's files, it rebuilds each file's cache entry from the torrent (size, v2 pieces
// root, piece layer, v1 piece hashes) plus the file's SHA-256: the HF blob name or the
// `hf download` metadata etag when that is a 64-hex SHA-256, otherwise it hashes the file
// (only small non-LFS files). Entries are written to a staging cache and kept only if packing
// the snapshot from them alone, with every Open() refused, reproduces the torrent's v1 and v2
// infohashes. Files changed after -before are skipped (their repo is left to hash normally).
package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/openface-ai/openface/pkg/hfclient"
	"github.com/openface-ai/openface/pkg/torrentpack"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// Must match torrentpack.hashCacheKey (v1). The round-trip check catches any drift.
func cacheKey(cacheID string, pieceLen int64, pad bool) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("openface-hashcache-v%d\x00%s\x00%d\x00%t", 1, cacheID, pieceLen, pad)))
	return hex.EncodeToString(sum[:])
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// knownSHA256 returns the file's SHA-256 without reading it when the HF layout records it.
func knownSHA256(realPath string) string {
	base := filepath.Base(realPath)
	if filepath.Base(filepath.Dir(realPath)) == "blobs" && isHex(base, 64) {
		return strings.ToLower(base)
	}
	// hf download --local-dir: <root>/.cache/huggingface/download/<rel>.metadata, line 2 = etag.
	for dir := filepath.Dir(realPath); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		rel, err := filepath.Rel(dir, realPath)
		if err != nil {
			break
		}
		f, err := os.Open(filepath.Join(dir, ".cache", "huggingface", "download", rel+".metadata"))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		var lines []string
		for sc.Scan() && len(lines) < 2 {
			lines = append(lines, strings.TrimSpace(sc.Text()))
		}
		f.Close()
		if len(lines) == 2 && isHex(lines[1], 64) {
			return strings.ToLower(lines[1])
		}
		return ""
	}
	return ""
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func main() {
	var cacheDirs multi
	flag.Var(&cacheDirs, "cache-dir", "HF hub cache dir (repeatable), as given to seed-hf-cache")
	torrents := flag.String("torrents", "", "seed-hf-cache --out dir holding <name>.openface.torrent files")
	hashCache := flag.String("hash-cache", "", "hash cache to fill (default <torrents>/hash-cache)")
	beforeStr := flag.String("before", "", "only import files whose ctime and mtime are before this RFC3339 time (the stock run's start)")
	maxSmall := flag.Int64("max-hash-bytes", 256<<20, "largest file to hash when no SHA-256 is recorded; bigger ones skip the repo")
	dryRun := flag.Bool("dry-run", false, "validate only, write nothing to the real cache")
	flag.Parse()
	if *torrents == "" || *beforeStr == "" || len(cacheDirs) == 0 {
		flag.Usage()
		os.Exit(2)
	}
	before, err := time.Parse(time.RFC3339, *beforeStr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad -before:", err)
		os.Exit(2)
	}
	if *hashCache == "" {
		*hashCache = filepath.Join(*torrents, "hash-cache")
	}
	stagingDir, err := os.MkdirTemp(filepath.Dir(*hashCache), ".hashimport-staging-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(stagingDir)
	staging, _ := torrentpack.NewDirHashCache(stagingDir)
	var real *torrentpack.DirHashCache
	if !*dryRun {
		if real, err = torrentpack.NewDirHashCache(*hashCache); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	snaps, err := hfclient.ScanLocalCaches(hfclient.ExpandCacheDirs(cacheDirs))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var okRepos, okFiles, hashedSmall int
	var okBytes, hashedBytes int64
	for _, s := range snaps {
		name := torrentpack.CanonicalRepoName(s.RepoID, s.Revision)
		label := s.RepoID + "@" + s.Revision[:min(8, len(s.Revision))]
		res, err := importRepo(s.SnapshotPath, filepath.Join(*torrents, name+".openface.torrent"), staging, before, *maxSmall)
		if err != nil {
			fmt.Printf("SKIP %-60s %v\n", label, err)
			continue
		}
		if real != nil {
			for k, v := range res.entries {
				if err := real.Put(k, v); err != nil {
					fmt.Fprintln(os.Stderr, "write:", err)
					os.Exit(1)
				}
			}
		}
		okRepos++
		okFiles += len(res.entries)
		okBytes += res.bytes
		hashedSmall += res.hashedFiles
		hashedBytes += res.hashedBytes
		fmt.Printf("OK   %-60s %4d files %8.1f GB  infohash_v2 %s (hashed %d small files)\n", label, len(res.entries), float64(res.bytes)/1e9, res.ihv2[:16], res.hashedFiles)
	}
	mode := "imported"
	if *dryRun {
		mode = "validated (dry run, nothing written)"
	}
	fmt.Printf("\n%s %d/%d repos, %d files, %.2f TB; hashed %d small files (%.1f MB)\n",
		mode, okRepos, len(snaps), okFiles, float64(okBytes)/1e12, hashedSmall, float64(hashedBytes)/1e6)
}

type repoImport struct {
	entries     map[string]torrentpack.FileHashResult
	bytes       int64
	hashedFiles int
	hashedBytes int64
	ihv2        string
}

func importRepo(snapPath, torrentPath string, staging *torrentpack.DirHashCache, before time.Time, maxSmall int64) (*repoImport, error) {
	raw, err := os.ReadFile(torrentPath)
	if err != nil {
		return nil, fmt.Errorf("no torrent from the earlier run")
	}
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, err
	}
	if !info.HasV2() || !info.HasV1() {
		return nil, fmt.Errorf("not a hybrid torrent")
	}
	wantV1 := mi.HashInfoBytes().HexString()
	v2sum := sha256.Sum256(mi.InfoBytes)
	wantV2 := hex.EncodeToString(v2sum[:])
	pieceLen := info.PieceLength

	// Torrent files by path (v2 tree: no pad files).
	type tf struct {
		size int64
		root []byte
	}
	tfiles := map[string]tf{}
	for fi := range info.UpvertedFilesIter() {
		var root []byte
		if fi.PiecesRoot.Ok {
			r := fi.PiecesRoot.Value
			root = r[:]
		}
		tfiles[strings.Join(fi.BestPath(), "/")] = tf{fi.Length, root}
	}

	specs, err := torrentpack.CollectDirectoryFiles(snapPath)
	if err != nil {
		return nil, err
	}
	if len(specs) != len(tfiles) {
		return nil, fmt.Errorf("torrent lists %d files, snapshot has %d (partial or cross-revision match)", len(tfiles), len(specs))
	}
	lastNonEmpty := -1
	for i, s := range specs {
		t, ok := tfiles[s.RelPath]
		if !ok || t.size != s.Size {
			return nil, fmt.Errorf("file %s not in torrent with the same size (partial or cross-revision match)", s.RelPath)
		}
		if s.Size > 0 {
			lastNonEmpty = i
		}
		if s.CacheID == "" {
			return nil, fmt.Errorf("no cache identity for %s", s.RelPath)
		}
	}

	out := &repoImport{entries: map[string]torrentpack.FileHashResult{}, ihv2: wantV2}
	var piece int64
	for i, s := range specs {
		realPath, err := filepath.EvalSymlinks(filepath.Join(snapPath, filepath.FromSlash(s.RelPath)))
		if err != nil {
			return nil, err
		}
		var st syscall.Stat_t
		if err := syscall.Stat(realPath, &st); err != nil {
			return nil, err
		}
		if !time.Unix(st.Ctim.Sec, st.Ctim.Nsec).Before(before) || !time.Unix(st.Mtim.Sec, st.Mtim.Nsec).Before(before) {
			return nil, fmt.Errorf("%s changed after the earlier run started", s.RelPath)
		}
		res := torrentpack.FileHashResult{SizeBytes: s.Size}
		sha := knownSHA256(realPath)
		if sha == "" {
			if s.Size > maxSmall {
				return nil, fmt.Errorf("%s: no recorded SHA-256 and %d MB is too big to hash here", s.RelPath, s.Size>>20)
			}
			if sha, err = hashFile(realPath); err != nil {
				return nil, err
			}
			out.hashedFiles++
			out.hashedBytes += s.Size
		}
		res.SHA256Hex = sha
		if s.Size > 0 {
			n := (s.Size + pieceLen - 1) / pieceLen
			if (piece+n)*20 > int64(len(info.Pieces)) {
				return nil, fmt.Errorf("v1 pieces run out at %s", s.RelPath)
			}
			res.V1PieceSHA1 = append([]byte(nil), info.Pieces[piece*20:(piece+n)*20]...)
			piece += n
			res.PiecesRoot = tfiles[s.RelPath].root
			if s.Size > pieceLen {
				layer, ok := mi.PieceLayers[string(res.PiecesRoot)]
				if !ok {
					return nil, fmt.Errorf("no piece layer for %s", s.RelPath)
				}
				res.PieceLayer = []byte(layer)
			}
		}
		key := cacheKey(s.CacheID, pieceLen, i < lastNonEmpty)
		if err := staging.Put(key, res); err != nil {
			return nil, err
		}
		out.entries[key] = res
		out.bytes += s.Size
	}
	if piece*20 != int64(len(info.Pieces)) {
		return nil, fmt.Errorf("v1 piece count mismatch (%d vs %d)", piece, len(info.Pieces)/20)
	}

	// Round trip: packing from the staged entries alone must reproduce the torrent exactly.
	noRead := make([]torrentpack.FileSpec, len(specs))
	copy(noRead, specs)
	for i := range noRead {
		rel := noRead[i].RelPath
		noRead[i].Open = func() (io.ReadCloser, error) { return nil, fmt.Errorf("round trip tried to read %s", rel) }
	}
	got, err := torrentpack.PackStream(noRead, torrentpack.PackOptions{Name: info.Name, PieceLength: pieceLen, HashCache: staging})
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}
	if got.InfoHashV1 != wantV1 || got.InfoHashV2 != wantV2 || got.ReusedFiles != len(specs) {
		return nil, fmt.Errorf("round trip mismatch: v1 %s/%s v2 %s/%s reused %d/%d",
			got.InfoHashV1[:12], wantV1[:12], got.InfoHashV2[:12], wantV2[:12], got.ReusedFiles, len(specs))
	}

	// The round trip proves the entries reproduce the torrent; this proves the torrent matches
	// the bytes on disk: re-hash a few v1 pieces per repo straight from the files.
	if err := spotCheck(snapPath, specs, out.entries, pieceLen, lastNonEmpty, wantV2); err != nil {
		return nil, err
	}
	return out, nil
}

func spotCheck(snapPath string, specs []torrentpack.FileSpec, entries map[string]torrentpack.FileHashResult, pieceLen int64, lastNonEmpty int, seed string) error {
	type pick struct{ file, piece int }
	var picks []pick
	var nonEmpty []int
	for i, s := range specs {
		if s.Size > 0 {
			nonEmpty = append(nonEmpty, i)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	pieces := func(i int) int { return int((specs[i].Size + pieceLen - 1) / pieceLen) }
	first, last := nonEmpty[0], nonEmpty[len(nonEmpty)-1]
	picks = append(picks, pick{first, 0}, pick{last, pieces(last) - 1})
	h := sha256.Sum256([]byte(seed))
	for k := 0; k < 3; k++ {
		f := nonEmpty[int(h[k])%len(nonEmpty)]
		picks = append(picks, pick{f, int(uint32(h[8+k])<<8|uint32(h[16+k])) % pieces(f)})
	}
	for _, p := range picks {
		s := specs[p.file]
		res := entries[cacheKey(s.CacheID, pieceLen, p.file < lastNonEmpty)]
		f, err := os.Open(filepath.Join(snapPath, filepath.FromSlash(s.RelPath)))
		if err != nil {
			return err
		}
		off := int64(p.piece) * pieceLen
		n := min(pieceLen, s.Size-off)
		buf := make([]byte, n, pieceLen)
		_, err = f.ReadAt(buf, off)
		f.Close()
		if err != nil {
			return fmt.Errorf("spot check read %s: %w", s.RelPath, err)
		}
		if p.file < lastNonEmpty && n < pieceLen { // padded final piece, as StreamHashFile does
			buf = buf[:pieceLen]
		}
		sum := sha1.Sum(buf)
		if !bytes.Equal(sum[:], res.V1PieceSHA1[p.piece*20:(p.piece+1)*20]) {
			return fmt.Errorf("spot check: piece %d of %s does not match the data on disk", p.piece, s.RelPath)
		}
	}
	return nil
}
