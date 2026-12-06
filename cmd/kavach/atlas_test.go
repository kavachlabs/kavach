package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/atlas"
	"github.com/kavachlabs/kavach/internal/kmap"
)

func TestCmdAtlasDirAndHTML(t *testing.T) {
	dir := makeSampleGoRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "schema.sql"), []byte("CREATE TABLE wallets (id TEXT PRIMARY KEY, balance_cents BIGINT CHECK (balance_cents >= 0));\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outHTML := filepath.Join(t.TempDir(), "atlas.html")
	code, out, errb := runCLI(t, "atlas", dir, "--repo", "acme/events-processor", "--sha", "abc1234", "--html", outHTML, "--json")
	if code != exitPass {
		t.Fatalf("kavach atlas exit %d stderr=%s\nout=%s", code, errb, out)
	}

	var bundle atlas.BundleV2
	if err := json.Unmarshal([]byte(out), &bundle); err != nil {
		t.Fatalf("decode atlas json: %v\n%s", err, out)
	}
	if bundle.SchemaVersion != "2.0" || !bundle.StatefulSupported || bundle.Repo.Owner != "acme" || bundle.Repo.HeadSHA != "abc1234" {
		t.Fatalf("unexpected bundle: %+v", bundle)
	}
	if bundle.Summary.InvariantsByProofState.Enforced+bundle.Summary.InvariantsByProofState.Implied == 0 {
		t.Fatalf("expected extracted invariants, got %+v", bundle.Summary.InvariantsByProofState)
	}

	htmlBytes, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatalf("read html: %v", err)
	}
	if !strings.Contains(string(htmlBytes), `id="kavach-map-data"`) {
		t.Fatalf("atlas html missing kavach-map-data")
	}
}

func TestCmdAtlasTarballStdin(t *testing.T) {
	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"acme-ledger-112233/go.mod":     "module github.com/acme/ledger\ngo 1.23\nrequire github.com/jackc/pgx/v5 v5.7.0\n",
		"acme-ledger-112233/schema.sql": "CREATE TABLE entries (id TEXT PRIMARY KEY, amount BIGINT CHECK (amount > 0));\n",
		"acme-ledger-112233/main.go":    "package main\nfunc PostEntry() {}\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	u := newUI(&stdout, true)
	code := cmdAtlas(u, []string{"--tarball", "-", "--repo", "acme/ledger", "--sha", "112233", "--json"}, &tarBuf, &stdout, &stderr)
	if code != exitPass {
		t.Fatalf("cmdAtlas tarball exit %d stderr=%s", code, stderr.String())
	}
	var bundle atlas.BundleV2
	if err := json.Unmarshal(stdout.Bytes(), &bundle); err != nil {
		t.Fatalf("decode tarball atlas json: %v\n%s", err, stdout.String())
	}
	if !bundle.StatefulSupported || bundle.Summary.InvariantsByProofState.Enforced == 0 {
		t.Fatalf("unexpected bundle from tarball: %+v", bundle.Summary)
	}
}

func TestCmdMapAutoExtractsVisualInvariants(t *testing.T) {
	dir := makeSampleGoRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "schema.sql"), []byte("CREATE TABLE accounts (id TEXT PRIMARY KEY, balance_cents BIGINT CHECK (balance_cents >= 0));\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errb := runCLI(t, "map", "--auto", "--dir", dir, "--json")
	if code != exitPass {
		t.Fatalf("map --auto --json exit %d stderr=%s", code, errb)
	}
	var m kmap.Model
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("decode map json: %v\n%s", err, out)
	}
	invCount := 0
	for _, n := range m.Nodes {
		if n.Kind == "invariant" {
			invCount++
		}
	}
	if invCount == 0 {
		t.Fatalf("expected kavach map --auto to extract visual Column-5 invariants from ScanRules, got 0")
	}
	if len(m.Evidence) == 0 {
		t.Fatalf("expected kavach map --auto to attach inline Model.Evidence")
	}
}

func TestCmdInstallMCPAtlasTargets(t *testing.T) {
	tmp := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	t.Setenv("HOME", tmp)

	cases := []struct {
		target   string
		path     string
		rootKey  string
		urlField string
	}{
		{target: ".mcp.json", path: filepath.Join(tmp, ".mcp.json"), rootKey: "mcpServers", urlField: "url"},
		{target: "cursor", path: filepath.Join(tmp, ".cursor", "mcp.json"), rootKey: "mcpServers", urlField: "url"},
		{target: "vscode", path: filepath.Join(tmp, ".vscode", "mcp.json"), rootKey: "servers", urlField: "url"},
		{target: "antigravity", path: filepath.Join(tmp, ".gemini", "config", "mcp_config.json"), rootKey: "mcpServers", urlField: "serverUrl"},
	}

	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		u := newUI(&stdout, true)
		code := cmdInstallMCP(u, []string{"--atlas", "--target", tc.target, "--json"}, &stdout, &stderr)
		if code != exitPass {
			t.Fatalf("install-mcp --atlas --target %s exit %d stderr=%s", tc.target, code, stderr.String())
		}
		raw, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("read %s: %v", tc.path, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", tc.path, err)
		}
		servers, ok := doc[tc.rootKey].(map[string]any)
		if !ok {
			t.Fatalf("%s missing root key %q: %s", tc.path, tc.rootKey, string(raw))
		}
		entry, ok := servers["kavach-atlas"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing kavach-atlas entry: %s", tc.path, string(raw))
		}
		if got, _ := entry[tc.urlField].(string); got != "https://mcp.kavachlabs.dev/mcp" {
			t.Fatalf("%s %s = %q, want https://mcp.kavachlabs.dev/mcp", tc.target, tc.urlField, got)
		}
	}
}
