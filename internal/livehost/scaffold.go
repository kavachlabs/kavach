package livehost

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed template
var template embed.FS

// Scaffold writes the template to dir/.kavach and returns the paths written. It
// never replaces a file: if any is there already, it writes nothing.
func Scaffold(dir string) ([]string, error) {
	files := map[string][]byte{}
	var paths []string
	err := fs.WalkDir(template, "template", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := template.ReadFile(p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, ".kavach", filepath.FromSlash(strings.TrimPrefix(p, "template/")))
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("%s already exists", dst)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		files[dst] = data
		paths = append(paths, dst)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(p, files[p], mode); err != nil {
			return nil, err
		}
	}
	return paths, nil
}
