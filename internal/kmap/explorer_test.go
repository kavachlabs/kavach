package kmap

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestBuildWithFSSourceRootAndVisualInvariantExplorerHTML(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte("module github.com/acme/ledger\n\ngo 1.23\n")},
		"handler.go": &fstest.MapFile{Data: []byte(`package main

import "context"

func ProcessOrder(ctx context.Context) error {
	// emit before redis lookup
	return nil
}
`)},
	}

	spec, err := AutoSpecFromFS(fsys, AutoOptions{
		CodeBase: "https://github.com/acme/ledger/blob/deadbeef",
		Findings: []ExtractedFinding{
			{
				Kind:       "transport",
				RuleID:     "async_emit_before_fallible_call",
				File:       "handler.go",
				Line:       6,
				Confidence: "high",
				Summary:    "[async_emit_before_fallible_call] Architectural ambiguity (not an automatic bug): async emit (kafka:orders) precedes fallible call (redis.Get) in ProcessOrder",
			},
		},
	})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}

	m, err := Build(Input{
		Spec:    spec,
		Sources: []SourceRoot{{FS: fsys}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(m.Evidence) == 0 {
		t.Fatal("expected inline Evidence excerpts from fs.FS SourceRoot in Build")
	}

	var buf bytes.Buffer
	if err := RenderHTML(&buf, m); err != nil {
		t.Fatalf("RenderHTML: %v", err)
	}
	html := buf.String()
	for _, want := range []string{
		"at_most_once_emit",
		"fault-hypothesis-box",
		"inv-rail",
		"kind-exposed",
		"buildInvariantsYAML",
		"computeInvariantSlice",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered HTML missing %q", want)
		}
	}
}

func TestMapJSSyntaxCheckNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	mapJS, err := filepath.Abs(filepath.Join("assets", "map.js"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, "--check", mapJS).CombinedOutput()
	if err != nil {
		t.Fatalf("node --check map.js failed: %v\n%s", err, out)
	}
}
