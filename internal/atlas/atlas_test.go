package atlas

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"

	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
)

func sampleMonorepoFiles() fstest.MapFS {
	return fstest.MapFS{
		"apps/web/package.json": &fstest.MapFile{
			Data: []byte(`{
  "name": "web-ui",
  "dependencies": {
    "next": "16.0.0",
    "react": "19.0.0"
  },
  "devDependencies": {
    "pg": "8.11.0",
    "express": "4.18.0"
  }
}`),
		},
		"apps/web/app/page.tsx": &fstest.MapFile{
			Data: []byte(`type UiStatus = "idle" | "loading" | "error";
export function Page() {
  const now = Date.now();
  return String(now);
}
`),
		},
		"events-processor/go.mod": &fstest.MapFile{
			Data: []byte(`module github.com/acme/lago/events-processor

go 1.23

require (
	github.com/jackc/pgx/v5 v5.7.0
	github.com/redis/go-redis/v9 v9.7.0
	github.com/twmb/franz-go v1.18.0
)
`),
		},
		"events-processor/schema.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	balance_cents BIGINT NOT NULL CHECK (balance_cents >= 0)
);
CREATE UNIQUE INDEX idx_events_tx ON events (org_id, transaction_id);
`),
		},
		"events-processor/processor.go": &fstest.MapFile{
			Data: []byte(`package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
)

type Processor struct {
	pool *pgxpool.Pool
	rdb  *redis.Client
	kgo  *kgo.Client
}

func (p *Processor) ProcessEvent(ctx context.Context, rec *kgo.Record) error {
	if err := p.kgo.ProduceSync(ctx, &kgo.Record{Topic: "events_charged"}).FirstErr(); err != nil {
		return err
	}
	if _, err := p.rdb.Get(ctx, string(rec.Key)).Result(); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, "INSERT INTO events (org_id, transaction_id) VALUES ($1, $2)", "o1", "tx1")
	return err
}
`),
		},
	}
}

func TestAnalyzeFS_MonorepoAndEvidence(t *testing.T) {
	fsys := sampleMonorepoFiles()
	bundle, err := AnalyzeFS(fsys, AnalyzeOptions{
		Repo:          "getlago/lago",
		HeadSHA:       "1a30b73",
		DefaultBranch: "main",
		Stars:         7500,
		Description:   "Open source metering & billing",
		License:       "AGPL-3.0",
	})
	if err != nil {
		t.Fatalf("AnalyzeFS: %v", err)
	}

	if bundle.SchemaVersion != "2.0" || bundle.AnalyzerVersion != AnalyzerVersion {
		t.Fatalf("unexpected versions: %s %s", bundle.SchemaVersion, bundle.AnalyzerVersion)
	}
	if bundle.SelectedSubpath != "events-processor" {
		t.Fatalf("SelectedSubpath = %q, want events-processor", bundle.SelectedSubpath)
	}
	if !bundle.StatefulSupported {
		t.Fatalf("expected StatefulSupported=true")
	}
	if bundle.ProofTier != ProofTierASTMapped {
		t.Fatalf("ProofTier = %q, want %s", bundle.ProofTier, ProofTierASTMapped)
	}
	if len(bundle.Services) < 2 {
		t.Fatalf("expected >=2 discovered services, got %+v", bundle.Services)
	}
	if bundle.Services[0].Subpath != "events-processor" || bundle.Services[0].InvariantsCount == 0 {
		t.Fatalf("unexpected top service: %+v", bundle.Services[0])
	}
	if len(bundle.Summary.Drivers) < 3 {
		t.Fatalf("expected >=3 drivers, got %+v", bundle.Summary.Drivers)
	}
	if bundle.SuggestedSnippet == "" || bundle.StarterInvariantsYAML == "" || bundle.AgentSetupPrompt == "" {
		t.Fatalf("missing generated snippets/prompts")
	}

	model, ok := bundle.MapModel.(*kmapcore.Model)
	if !ok || model == nil {
		t.Fatalf("MapModel type = %T", bundle.MapModel)
	}
	if len(model.Evidence) == 0 {
		t.Fatalf("expected inline Model.Evidence excerpts")
	}
	if len(model.Flows) == 0 {
		t.Fatalf("expected synthesized Flows")
	}

	invs := ListInvariants(model)
	if len(invs) == 0 {
		t.Fatalf("expected Column-5 invariants")
	}
	foundGitHubLink := false
	for _, n := range model.Nodes {
		for _, l := range n.Links {
			if strings.Contains(l.URL, "https://github.com/getlago/lago/blob/1a30b73/events-processor/") && strings.Contains(l.URL, "#L") {
				foundGitHubLink = true
			}
		}
	}
	if !foundGitHubLink {
		t.Fatalf("expected GitHub #L links with subpath in model nodes")
	}

	trace, err := TraceInvariantSubgraph(model, invs[0].ID)
	if err != nil {
		t.Fatalf("TraceInvariantSubgraph: %v", err)
	}
	if len(trace.Nodes) == 0 {
		t.Fatalf("expected non-empty trace nodes")
	}

	yamlText, count, err := ExportContract(bundle, []string{invs[0].ID})
	if err != nil || count != 1 || !strings.Contains(yamlText, "invariants:") {
		t.Fatalf("ExportContract: count=%d err=%v yaml=%s", count, err, yamlText)
	}

	rawJSON, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	for _, reqKey := range []string{
		"schema_version", "analyzer_version", "generated_at", "scan_duration_ms",
		"repo", "selected_subpath", "services", "stateful_supported", "proof_tier",
		"summary", "map_model", "suggested_snippet", "starter_invariants_yaml", "agent_setup_prompt",
	} {
		if _, exists := decoded[reqKey]; !exists {
			t.Fatalf("BundleV2 JSON missing key %q", reqKey)
		}
	}
}

func TestAnalyzeFS_FrontendNonStateful(t *testing.T) {
	fsys := sampleMonorepoFiles()
	bundle, err := AnalyzeFS(fsys, AnalyzeOptions{
		Repo:    "acme/web",
		Subpath: "apps/web",
	})
	if err != nil {
		t.Fatalf("AnalyzeFS apps/web: %v", err)
	}
	if bundle.StatefulSupported {
		t.Fatalf("expected StatefulSupported=false for Next.js frontend with devDependencies-only pg, got true (drivers=%+v, summary=%+v)",
			bundle.Summary.Drivers, bundle.Summary)
	}
	if bundle.StarterInvariantsYAML != "" || len(bundle.Summary.InvariantsByCategory) != 0 ||
		bundle.Summary.InvariantsByProofState != (ProofStateCounts{}) {
		t.Fatalf("expected empty invariants on non-stateful repo, got yaml=%q summary=%+v",
			bundle.StarterInvariantsYAML, bundle.Summary)
	}
}

func TestAnalyzeFS_TarballStreamingParity(t *testing.T) {
	raw := buildTestTarGz(t, []tarSpecEntry{
		{name: "acme-billing-deadbeef/", typeflag: '5'},
		{name: "acme-billing-deadbeef/go.mod", body: "module github.com/acme/billing\ngo 1.23\nrequire github.com/jackc/pgx/v5 v5.7.0\n"},
		{name: "acme-billing-deadbeef/schema.sql", body: "CREATE TABLE wallets (id TEXT PRIMARY KEY, balance BIGINT CHECK (balance >= 0));\n"},
		{name: "acme-billing-deadbeef/main.go", body: "package main\nfunc Debit() {}\n"},
	})

	tarRes, err := ReadTarball(context.Background(), bytes.NewReader(raw), TarballOptions{})
	if err != nil {
		t.Fatalf("ReadTarball: %v", err)
	}
	bundle, err := AnalyzeFS(tarRes.FS, AnalyzeOptions{
		Repo:    "acme/billing",
		HeadSHA: "deadbeef",
	})
	if err != nil {
		t.Fatalf("AnalyzeFS: %v", err)
	}
	if !bundle.StatefulSupported || bundle.Summary.InvariantsByProofState.Enforced == 0 {
		t.Fatalf("unexpected bundle from streamed tarball: stateful=%v summary=%+v", bundle.StatefulSupported, bundle.Summary)
	}
}
