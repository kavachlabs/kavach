package atlas

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"testing/fstest"
	"time"
)

// Streaming safety bounds from §8.3.
const (
	DefaultMaxCompressedBytes   int64         = 64 << 20 // 64 MiB
	DefaultMaxUncompressedBytes int64         = 30 << 20 // 30 MiB
	DefaultMaxFiles                           = 5000
	DefaultMaxFileBytes         int64         = 1 << 20 // 1 MiB
	DefaultTarballTimeout       time.Duration = 14 * time.Second
)

var (
	// ErrCompressedLimitExceeded is returned when the gzipped stream exceeds MaxCompressedBytes.
	ErrCompressedLimitExceeded = errors.New("tarball compressed size exceeds limit")
	// ErrTarballTimeout is returned when streaming/decoding exceeds Timeout.
	ErrTarballTimeout = errors.New("tarball stream timed out")
)

var ignoredTarDirs = map[string]bool{
	"node_modules":  true,
	"vendor":        true,
	".git":          true,
	"dist":          true,
	"build":         true,
	"target":        true,
	"testdata":      true,
	"__snapshots__": true,
	".next":         true,
	"coverage":      true,
}

var allowlistedExtensions = map[string]bool{
	".go":     true,
	".mod":    true,
	".ts":     true,
	".tsx":    true,
	".mts":    true,
	".cts":    true,
	".js":     true,
	".jsx":    true,
	".mjs":    true,
	".cjs":    true,
	".rs":     true,
	".py":     true,
	".rb":     true,
	".rake":   true,
	".sql":    true,
	".proto":  true,
	".java":   true,
	".kt":     true,
	".kts":    true,
	".cs":     true,
	".php":    true,
	".ex":     true,
	".exs":    true,
	".c":      true,
	".h":      true,
	".cc":     true,
	".cpp":    true,
	".hpp":    true,
	".yaml":   true,
	".yml":    true,
	".toml":   true,
	".csproj": true,
}

var allowlistedBasenames = map[string]bool{
	"package.json":     true,
	"Gemfile":          true,
	"requirements.txt": true,
	"pom.xml":          true,
	"build.gradle":     true,
	"build.gradle.kts": true,
	"composer.json":    true,
	"mix.exs":          true,
}

// TarballOptions configures bounded in-memory tarball extraction.
type TarballOptions struct {
	MaxCompressedBytes   int64
	MaxUncompressedBytes int64
	MaxFiles             int
	MaxFileBytes         int64
	Timeout              time.Duration
}

// TarballResult holds the in-memory fs.FS and truncation/skip telemetry.
type TarballResult struct {
	FS                fstest.MapFS
	CompressedBytes   int64
	UncompressedBytes int64
	FilesLoaded       int
	Truncated         bool
	StrippedPrefix    string
	SkippedSpecial    int
	SkippedTraversal  int
	SkippedIgnored    int
	SkippedLargeFiles int
	SkippedDisallowed int
}

type boundedContextReader struct {
	ctx   context.Context
	r     io.Reader
	limit int64
	read  int64
}

func (b *boundedContextReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
		}
		return 0, err
	}
	if b.read >= b.limit {
		// Peek 1 byte to check if stream actually continues past the limit.
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w (%d bytes)", ErrCompressedLimitExceeded, b.limit)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	rem := b.limit - b.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if err := b.ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return n, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
		}
		return n, err
	}
	return n, err
}

// ReadTarball streams a gzip-compressed tar archive from r into an in-memory
// fstest.MapFS without touching disk, enforcing all §8.3 safety bounds.
func ReadTarball(ctx context.Context, r io.Reader, opts TarballOptions) (*TarballResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.MaxCompressedBytes <= 0 {
		opts.MaxCompressedBytes = DefaultMaxCompressedBytes
	}
	if opts.MaxUncompressedBytes <= 0 {
		opts.MaxUncompressedBytes = DefaultMaxUncompressedBytes
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = DefaultMaxFiles
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = DefaultMaxFileBytes
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTarballTimeout
	}

	tctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	br := &boundedContextReader{
		ctx:   tctx,
		r:     r,
		limit: opts.MaxCompressedBytes,
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(tctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
		}
		return nil, fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	res := &TarballResult{
		FS: fstest.MapFS{},
	}

	type rawEntry struct {
		path string
		mode fs.FileMode
		data []byte
	}
	var entries []rawEntry
	topSegments := map[string]struct{}{}
	hasRootFile := false

	for {
		if err := tctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
			}
			return nil, err
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errors.Is(err, ErrCompressedLimitExceeded) && len(entries) > 0 {
				res.Truncated = true
				break
			}
			if errors.Is(tctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
			}
			return nil, fmt.Errorf("read tar header: %w", err)
		}

		switch hdr.Typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			res.SkippedSpecial++
			continue
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			res.SkippedSpecial++
			continue
		}

		cleanPath, hasTraversal := sanitizeTarPath(hdr.Name)
		if hasTraversal {
			res.SkippedTraversal++
			continue
		}
		if cleanPath == "" || cleanPath == "." {
			continue
		}
		if strings.HasPrefix(path.Base(cleanPath), "._") {
			continue
		}

		segs := strings.Split(cleanPath, "/")
		topSegments[segs[0]] = struct{}{}
		if len(segs) == 1 && hdr.Typeflag != tar.TypeDir {
			hasRootFile = true
		}

		if hdr.Typeflag == tar.TypeDir {
			continue
		}

		// Skip ignored subdirectories early during streaming (check segs[1:] so a
		// top-level GitHub prefix directory name never accidentally collides, and
		// also reject segment 0 after prefix resolution below).
		if hasIgnoredDirSegment(segs[1:]) {
			res.SkippedIgnored++
			continue
		}

		if !isAllowlistedTarFile(path.Base(cleanPath)) {
			res.SkippedDisallowed++
			continue
		}

		if hdr.Size < 0 || hdr.Size > opts.MaxFileBytes {
			res.SkippedLargeFiles++
			res.Truncated = true
			continue
		}

		if len(entries) >= opts.MaxFiles {
			res.Truncated = true
			break
		}

		data, tooBig, err := readBoundedFile(tctx, tr, opts.MaxFileBytes)
		if err != nil {
			if errors.Is(err, ErrCompressedLimitExceeded) && len(entries) > 0 {
				res.Truncated = true
				break
			}
			return nil, err
		}
		if tooBig {
			res.SkippedLargeFiles++
			res.Truncated = true
			continue
		}

		if res.UncompressedBytes+int64(len(data)) > opts.MaxUncompressedBytes {
			res.Truncated = true
			break
		}
		res.UncompressedBytes += int64(len(data))

		mode := fs.FileMode(hdr.Mode) & fs.ModePerm
		if mode == 0 {
			mode = 0o644
		}
		entries = append(entries, rawEntry{
			path: cleanPath,
			mode: mode,
			data: data,
		})
	}

	res.CompressedBytes = br.read

	var stripPrefix string
	if !hasRootFile && len(topSegments) == 1 {
		for k := range topSegments {
			stripPrefix = k
		}
	}
	res.StrippedPrefix = stripPrefix

	for _, e := range entries {
		p := e.path
		if stripPrefix != "" {
			if p == stripPrefix {
				continue
			}
			p = strings.TrimPrefix(p, stripPrefix+"/")
		}
		if p == "" || p == "." || !fs.ValidPath(p) {
			res.SkippedTraversal++
			continue
		}
		if hasIgnoredDirSegment(strings.Split(p, "/")) {
			res.SkippedIgnored++
			continue
		}
		res.FS[p] = &fstest.MapFile{
			Data: e.data,
			Mode: e.mode,
		}
		res.FilesLoaded++
	}

	return res, nil
}

func readBoundedFile(ctx context.Context, r io.Reader, maxBytes int64) ([]byte, bool, error) {
	lr := &io.LimitedReader{R: r, N: maxBytes + 1}
	var buf []byte
	tmp := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, false, fmt.Errorf("%w: %v", ErrTarballTimeout, err)
			}
			return nil, false, err
		}
		n, err := lr.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if int64(len(buf)) > maxBytes {
				return nil, true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, fmt.Errorf("read tar file body: %w", err)
		}
	}
	return buf, false, nil
}

func sanitizeTarPath(raw string) (string, bool) {
	norm := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", true
		}
	}
	norm = strings.TrimLeft(norm, "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	norm = strings.TrimSuffix(norm, "/")
	if norm == "" || norm == "." {
		return ".", false
	}
	cleaned := path.Clean(norm)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", true
	}
	return cleaned, false
}

func hasIgnoredDirSegment(segs []string) bool {
	// Only directory segments (all segments except the final file basename)
	// should be tested against ignoredTarDirs, unless there's >1 segment.
	if len(segs) <= 1 {
		return false
	}
	for _, seg := range segs[:len(segs)-1] {
		if ignoredTarDirs[seg] {
			return true
		}
	}
	return false
}

func isAllowlistedTarFile(base string) bool {
	if allowlistedBasenames[base] {
		return true
	}
	ext := strings.ToLower(path.Ext(base))
	return allowlistedExtensions[ext]
}
