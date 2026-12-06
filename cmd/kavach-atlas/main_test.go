package main

import (
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestZeroOSExecReachability(t *testing.T) {
	moduleName := "github.com/kavachlabs/kavach"
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at %s: %v", repoRoot, err)
	}

	forbidden := map[string]bool{
		"os/exec":                        true,
		moduleName + "/replay":           true,
		moduleName + "/internal/compose": true,
		moduleName + "/internal/kmap":    true, // only internal/kmap/core is allowed in slim binary
	}

	ctx := build.Default
	ctx.Dir = repoRoot

	// 1. Walk build-tag-accurate transitive imports (module + stdlib) via go/build.
	visitedBuild := map[string]bool{}
	var walkBuild func(pkgPath, srcDir string, chain []string)
	walkBuild = func(pkgPath, srcDir string, chain []string) {
		if visitedBuild[pkgPath] {
			return
		}
		visitedBuild[pkgPath] = true

		pkg, err := ctx.Import(pkgPath, srcDir, 0)
		if err != nil {
			t.Fatalf("go/build import %q (via %v): %v", pkgPath, chain, err)
		}
		for _, imp := range pkg.Imports {
			if imp == "C" || imp == "unsafe" {
				continue
			}
			nextChain := append(append([]string{}, chain...), imp)
			if forbidden[imp] {
				t.Fatalf("forbidden import %q reachable from cmd/kavach-atlas via %s", imp, strings.Join(nextChain, " -> "))
			}
			walkBuild(imp, pkg.Dir, nextChain)
		}
	}
	walkBuild(".", filepath.Join(repoRoot, "cmd/kavach-atlas"), []string{"cmd/kavach-atlas"})

	// 2. Also inspect every non-test .go file (all GOOS/GOARCH tags) in every
	// reachable module package via go/parser so platform-gated files cannot hide os/exec.
	visitedAST := map[string]bool{}
	fset := token.NewFileSet()
	var walkModuleAST func(pkgPath, dir string, chain []string)
	walkModuleAST = func(pkgPath, dir string, chain []string) {
		if visitedAST[pkgPath] {
			return
		}
		visitedAST[pkgPath] = true

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			filePath := filepath.Join(dir, name)
			f, err := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", filePath, err)
			}
			for _, imp := range f.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("unquote import in %s: %v", filePath, err)
				}
				nextChain := append(append([]string{}, chain...), impPath)
				if forbidden[impPath] {
					t.Fatalf("forbidden import %q found in %s via %s", impPath, filePath, strings.Join(nextChain, " -> "))
				}
				if strings.HasPrefix(impPath, moduleName+"/") {
					rel := strings.TrimPrefix(impPath, moduleName+"/")
					walkModuleAST(impPath, filepath.Join(repoRoot, filepath.FromSlash(rel)), nextChain)
				}
			}
		}
	}
	walkModuleAST(moduleName+"/cmd/kavach-atlas", filepath.Join(repoRoot, "cmd/kavach-atlas"), []string{"cmd/kavach-atlas"})
}
