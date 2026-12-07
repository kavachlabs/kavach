package atlas

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
)

type tarSpecEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
}

func buildTestTarGz(t *testing.T, entries []tarSpecEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %s: %v", e.name, err)
		}
		if tf == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write body %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestReadTarball_GitHubPrefixAndAllowlist(t *testing.T) {
	raw := buildTestTarGz(t, []tarSpecEntry{
		{name: "getlago-lago-1a30b73/", typeflag: tar.TypeDir},
		{name: "getlago-lago-1a30b73/README.md", body: "# ignored markdown"},
		{name: "getlago-lago-1a30b73/logo.png", body: "pngbytes"},
		{name: "getlago-lago-1a30b73/events-processor/go.mod", body: "module github.com/getlago/lago/events-processor\n"},
		{name: "getlago-lago-1a30b73/events-processor/main.go", body: "package main\nfunc main() {}\n"},
		{name: "getlago-lago-1a30b73/api/package.json", body: `{"name":"api"}`},
		{name: "getlago-lago-1a30b73/api/Gemfile", body: "source 'https://rubygems.org'\n"},
		{name: "getlago-lago-1a30b73/worker/requirements.txt", body: "sqlalchemy==2.0.0\n"},
		{name: "getlago-lago-1a30b73/db/schema.sql", body: "CREATE TABLE t (id int);"},
		{name: "getlago-lago-1a30b73/node_modules/pkg/index.js", body: "ignored"},
		{name: "getlago-lago-1a30b73/vendor/lib/a.go", body: "ignored"},
		{name: "getlago-lago-1a30b73/.git/config", body: "ignored"},
		{name: "getlago-lago-1a30b73/dist/app.js", body: "ignored"},
		{name: "getlago-lago-1a30b73/build/out.go", body: "ignored"},
		{name: "getlago-lago-1a30b73/target/main.rs", body: "ignored"},
		{name: "getlago-lago-1a30b73/testdata/fix.go", body: "ignored"},
		{name: "getlago-lago-1a30b73/__snapshots__/snap.ts", body: "ignored"},
		{name: "getlago-lago-1a30b73/.next/server.js", body: "ignored"},
		{name: "getlago-lago-1a30b73/coverage/cov.ts", body: "ignored"},
	})

	res, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{})
	if err != nil {
		t.Fatalf("ReadTarball: %v", err)
	}
	if res.StrippedPrefix != "getlago-lago-1a30b73" {
		t.Fatalf("StrippedPrefix = %q, want getlago-lago-1a30b73", res.StrippedPrefix)
	}
	if res.Truncated {
		t.Fatalf("unexpected truncation: %+v", res)
	}
	wantLoaded := []string{
		"events-processor/go.mod",
		"events-processor/main.go",
		"api/package.json",
		"api/Gemfile",
		"worker/requirements.txt",
		"db/schema.sql",
	}
	if res.FilesLoaded != len(wantLoaded) {
		t.Fatalf("FilesLoaded = %d, want %d; got map keys: %v", res.FilesLoaded, len(wantLoaded), mapKeys(res.FS))
	}
	for _, p := range wantLoaded {
		if _, err := fs.Stat(res.FS, p); err != nil {
			t.Errorf("missing expected file %q: %v", p, err)
		}
	}
	for _, bad := range []string{"README.md", "logo.png", "node_modules/pkg/index.js", "vendor/lib/a.go", "testdata/fix.go", ".next/server.js", "coverage/cov.ts"} {
		if _, err := fs.Stat(res.FS, bad); err == nil {
			t.Errorf("unexpected file %q in MapFS", bad)
		}
	}
}

func TestReadTarball_RejectsSpecialEntriesAndTraversal(t *testing.T) {
	raw := buildTestTarGz(t, []tarSpecEntry{
		{name: "repo-sha/main.go", body: "package main\n"},
		{name: "repo-sha/symlink.go", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		{name: "repo-sha/hardlink.go", typeflag: tar.TypeLink, linkname: "repo-sha/main.go"},
		{name: "repo-sha/dev.go", typeflag: tar.TypeChar},
		{name: "repo-sha/blk.go", typeflag: tar.TypeBlock},
		{name: "repo-sha/fifo.go", typeflag: tar.TypeFifo},
		{name: "repo-sha/../../etc/evil.go", body: "evil"},
		{name: "../outside.go", body: "evil"},
		{name: "/abs/evil.go", body: "evil"},
	})

	res, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{})
	if err != nil {
		t.Fatalf("ReadTarball: %v", err)
	}
	if res.SkippedSpecial != 5 {
		t.Fatalf("SkippedSpecial = %d, want 5", res.SkippedSpecial)
	}
	if res.SkippedTraversal != 2 {
		t.Fatalf("SkippedTraversal = %d, want 2", res.SkippedTraversal)
	}
	// Only repo-sha/main.go and abs/evil.go (if leading slash stripped — wait: /abs/evil.go has no .. so cleaned to abs/evil.go, which prevents host fs escape, and only repo-sha/ has prefix? Note /abs/evil.go had top segment "abs" alongside "repo-sha" so prefix wasn't stripped).
	if _, err := fs.Stat(res.FS, "etc/evil.go"); err == nil {
		t.Fatalf("traversal entry leaked into MapFS")
	}
	if _, err := fs.Stat(res.FS, "outside.go"); err == nil {
		t.Fatalf("outside.go leaked into MapFS")
	}
}

func TestReadTarball_BoundsAndTruncation(t *testing.T) {
	t.Run("skips > MaxFileBytes and sets truncated", func(t *testing.T) {
		raw := buildTestTarGz(t, []tarSpecEntry{
			{name: "repo/small.go", body: "package main\n"},
			{name: "repo/huge.go", body: strings.Repeat("a", 2048)},
		})
		res, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{
			MaxFileBytes: 1024,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Truncated || res.SkippedLargeFiles != 1 || res.FilesLoaded != 1 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("caps MaxUncompressedBytes and MaxFiles cleanly", func(t *testing.T) {
		raw := buildTestTarGz(t, []tarSpecEntry{
			{name: "repo/a.go", body: strings.Repeat("a", 500)},
			{name: "repo/b.go", body: strings.Repeat("b", 500)},
			{name: "repo/c.go", body: strings.Repeat("c", 500)},
		})
		res, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{
			MaxUncompressedBytes: 1050,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Truncated || res.FilesLoaded != 2 {
			t.Fatalf("expected truncated at 2 files, got %+v", res)
		}

		res2, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{
			MaxFiles: 1,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res2.Truncated || res2.FilesLoaded != 1 {
			t.Fatalf("expected truncated at 1 file, got %+v", res2)
		}
	})

	t.Run("aborts when compressed stream exceeds MaxCompressedBytes", func(t *testing.T) {
		raw := buildTestTarGz(t, []tarSpecEntry{
			{name: "repo/a.go", body: strings.Repeat("abcdefghij1234567890", 500)},
		})
		_, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{
			MaxCompressedBytes: 32,
		})
		if !errors.Is(err, ErrCompressedLimitExceeded) {
			t.Fatalf("got err=%v, want ErrCompressedLimitExceeded", err)
		}
	})

	t.Run("truncates cleanly when compressed stream exceeds MaxCompressedBytes after loading files", func(t *testing.T) {
		// Build a 256 KiB incompressible payload deterministically so gzip cannot shrink it.
		var noise bytes.Buffer
		var counter [8]byte
		for i := uint64(0); noise.Len() < 256*1024; i++ {
			binary.LittleEndian.PutUint64(counter[:], i)
			sum := sha256.Sum256(counter[:])
			noise.Write(sum[:])
		}
		raw := buildTestTarGz(t, []tarSpecEntry{
			{name: "repo/a.go", body: "package main\nfunc main() {}\n"},
			{name: "repo/blob.bin", body: noise.String()},
		})
		res, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{
			MaxCompressedBytes: int64(len(raw) / 2),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Truncated || res.FilesLoaded < 1 {
			t.Fatalf("expected clean truncation with >= 1 loaded file, got %+v", res)
		}
		if _, err := fs.Stat(res.FS, "a.go"); err != nil {
			t.Fatalf("expected a.go in truncated MapFS: %v", err)
		}
	})

	t.Run("aborts on timeout", func(t *testing.T) {
		slow := &slowReader{delay: 50 * time.Millisecond}
		_, err := ReadTarball(context.Background(), slow, TarballOptions{
			Timeout: 10 * time.Millisecond,
		})
		if !errors.Is(err, ErrTarballTimeout) {
			t.Fatalf("got err=%v, want ErrTarballTimeout", err)
		}
	})
}

type slowReader struct {
	delay time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.delay)
	return 0, errors.New("eof")
}

func mapKeys(m fs.FS) []string {
	var out []string
	_ = fs.WalkDir(m, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}
