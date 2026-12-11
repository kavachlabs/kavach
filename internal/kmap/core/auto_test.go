package core

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCorePackageZeroReplayOrEmbedOrExec(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p == "os/exec" || p == "embed" || strings.Contains(p, "/replay") || strings.Contains(p, "/journal") {
				t.Errorf("%s imports forbidden package %q (must stay replay/embed/exec-free)", name, p)
			}
		}
	}
}

func TestVisualInvariantExtractorFiveSourcesDedupRankAndExclusions(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte("module github.com/acme/billing\n\ngo 1.23\n\nrequire (\n\tgithub.com/jackc/pgx/v5 v5.7.0\n\tgithub.com/redis/go-redis/v9 v9.7.0\n\tgithub.com/twmb/franz-go v1.18.0\n)\n")},
		"processors/events.go": &fstest.MapFile{Data: []byte(`package processors

import (
	"context"
	"time"
	"github.com/twmb/franz-go/pkg/kgo"
)

type Status string
const (
	StatusPending Status = "pending"
	StatusDone    Status = "done"
)

func ProcessEvent(ctx context.Context, rec *kgo.Record, rdb interface{ Get(context.Context, string) string }, p interface{ ProduceSync(context.Context, ...*kgo.Record) }, ttl time.Time) {
	p.ProduceSync(ctx, &kgo.Record{Topic: "events_charged_in_advance"})
	_ = rdb.Get(ctx, "k")
	if time.Since(ttl) > time.Second {
		return
	}
}
`)},
		"schema.sql": &fstest.MapFile{Data: []byte("CREATE TABLE ledger (id TEXT UNIQUE, balance BIGINT CHECK (balance >= 0));\n")},
	}

	findings := []ExtractedFinding{
		// Docs and tests MUST be hard-excluded as standalone invariants.
		{Kind: "docs", File: "README.md", Line: 10, Confidence: "high", Summary: "Documented promise (never): never double charge"},
		{Kind: "tests", File: "processors/events_test.go", Line: 15, Confidence: "high", Summary: "Conflict status assertion (409)"},
		// 1. Schema
		{Kind: "schema", File: "schema.sql", Line: 1, Confidence: "high", Summary: "SQL CHECK constraint", Quote: "balance BIGINT CHECK (balance >= 0)"},
		{Kind: "schema", File: "schema.sql", Line: 1, Confidence: "high", Summary: "SQL UNIQUE constraint", Quote: "id TEXT UNIQUE"},
		// 2. State (unguarded enum -> implied, then guarded switch in same file -> upgraded to enforced)
		{Kind: "state", File: "processors/events.go", Line: 9, Confidence: "high", Summary: "State/status enum type Status", Quote: "type Status string"},
		{Kind: "state", File: "processors/events.go", Line: 10, Confidence: "high", Summary: "State transition switch on Status", Quote: "switch status {"},
		// 3. Writes (domain guard -> enforced + corroborated by events_test.go)
		{Kind: "writes", File: "processors/events.go", Line: 18, Confidence: "high", Summary: "Conflict/validation rejection response (409)", Quote: "w.WriteHeader(409)"},
		// 4. Transport
		{Kind: "transport", RuleID: "async_emit_before_fallible_call", File: "processors/events.go", Line: 16, Confidence: "medium", Summary: "[async_emit_before_fallible_call] Architectural ambiguity (not an automatic bug): async emit (events_charged_in_advance) precedes fallible call (rdb.Get) in ProcessEvent"},
		{Kind: "transport", RuleID: "commit_without_cursor_rewind", File: "processors/events.go", Line: 19, Confidence: "high", Summary: "[commit_without_cursor_rewind] Partial-batch or error-skipping commit via CommitRecords without cursor rewind"},
		// 5. Clock
		{Kind: "clock", RuleID: "wall_clock_expiry_condition", File: "processors/events.go", Line: 18, Confidence: "high", Summary: "[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Since(...)"},
	}

	spec, err := AutoSpecFromFS(fsys, AutoOptions{
		CodeBase: "https://github.com/acme/billing/blob/abc123",
		Findings: findings,
	})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}
	if err := spec.NormalizeAndValidate(); err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}

	// Verify CodeBase produced exact GitHub #L links.
	var sawGitHubLink bool
	for _, n := range spec.Nodes {
		for _, lk := range n.Links {
			if strings.HasPrefix(lk.URL, "https://github.com/acme/billing/blob/abc123/") && strings.Contains(lk.URL, "#L") {
				sawGitHubLink = true
			}
		}
	}
	if !sawGitHubLink {
		t.Error("expected GitHub #L permalinks from Group.CodeBase")
	}

	// Collect invariant nodes.
	var invNodes []Node
	for _, n := range spec.Nodes {
		if n.Kind == "invariant" {
			invNodes = append(invNodes, n)
			if strings.Contains(strings.ToLower(n.Title), "readme") || strings.Contains(strings.ToLower(n.Title), "documented") {
				t.Errorf("docs finding leaked as standalone invariant: %+v", n)
			}
			if strings.Contains(strings.ToLower(n.ID), "test") {
				t.Errorf("tests finding leaked as standalone invariant: %+v", n)
			}
		}
	}
	if len(invNodes) < 6 {
		t.Fatalf("expected >= 6 deduplicated invariants across 5 sources, got %d", len(invNodes))
	}

	// Check ranking: implied transport/clock should appear before enforced schema/state/conservation.
	firstExposedIdx, firstEnforcedIdx := -1, -1
	var sawStateEnforced, sawExposedEdge, sawChecksEdge, sawCorroboratedTest bool
	for i, n := range invNodes {
		if n.ProofState == "implied" && firstExposedIdx < 0 {
			firstExposedIdx = i
		}
		if n.ProofState == "enforced" && firstEnforcedIdx < 0 {
			firstEnforcedIdx = i
		}
		if n.RuleKind == "state_machine" {
			if n.ProofState != "enforced" {
				t.Errorf("state_machine should merge guard into enforced, got %q", n.ProofState)
			}
			if len(n.Code) < 2 {
				t.Errorf("deduplicated state_machine should carry multiple code refs, got %v", n.Code)
			}
			sawStateEnforced = true
		}
		if n.YAMLRule == "" {
			t.Errorf("invariant %s missing YAMLRule", n.ID)
		}
		if n.ProofState == "implied" && n.FaultHypothesis == "" {
			t.Errorf("implied invariant %s missing FaultHypothesis", n.ID)
		}
		if strings.Contains(n.Detail, "Test evidence:") {
			sawCorroboratedTest = true
		}
	}
	if firstExposedIdx < 0 || firstEnforcedIdx < 0 || firstExposedIdx > firstEnforcedIdx {
		t.Errorf("expected implied transport/clock ranked before enforced schema/state (exposed=%d, enforced=%d)", firstExposedIdx, firstEnforcedIdx)
	}
	if !sawStateEnforced {
		t.Error("missing merged state_machine invariant")
	}
	if !sawCorroboratedTest {
		t.Error("expected matching test finding attached as corroborating detail on enforced guard")
	}

	for _, e := range spec.Edges {
		if e.Kind == "exposed" {
			sawExposedEdge = true
		}
		if e.Kind == "checks" {
			sawChecksEdge = true
		}
	}
	if !sawExposedEdge || !sawChecksEdge {
		t.Errorf("expected both exposed (%v) and checks (%v) edges", sawExposedEdge, sawChecksEdge)
	}

	// Auto-synthesized guided flows (up to 8, one per top invariant).
	if len(spec.Flows) == 0 || len(spec.Flows) > 8 {
		t.Fatalf("expected 1..8 auto-synthesized flows, got %d", len(spec.Flows))
	}
	for _, fl := range spec.Flows {
		if len(fl.Steps) < 3 {
			t.Errorf("flow %s has too few steps (%d)", fl.ID, len(fl.Steps))
		}
	}

	// Test fs.FS Evidence extraction via BuildStatic.
	model, err := BuildStatic(StaticInput{
		Spec:    spec,
		Sources: []SourceRoot{{FS: fsys}},
	})
	if err != nil {
		t.Fatalf("BuildStatic: %v", err)
	}
	if len(model.Evidence) == 0 {
		t.Fatal("expected inline Model.Evidence excerpts from fs.FS SourceRoot")
	}
}

func TestHandlerPruningStripsHooksAndCapsAt18(t *testing.T) {
	var src strings.Builder
	src.WriteString("package handlers\n\nimport \"net/http\"\n\n")
	// Telemetry / hook / middleware noise that MUST be stripped.
	for _, noise := range []string{
		"datadogConsumeHook",
		"otelTracer",
		"prometheusMetrics",
		"requestLogger",
		"OnFetchRecordBuffered",
		"OnProduceRecordUnbuffered",
		"authMiddleware",
	} {
		fmt.Fprintf(&src, "func %s(w http.ResponseWriter, r *http.Request) {}\n", noise)
	}
	// 24 domain handlers.
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&src, "func HandleDomain%02d(w http.ResponseWriter, r *http.Request) {}\n", i)
	}

	fsys := fstest.MapFS{
		"go.mod":              &fstest.MapFile{Data: []byte("module github.com/acme/svc\n\ngo 1.23\n")},
		"handlers/service.go": &fstest.MapFile{Data: []byte(src.String())},
	}

	// Also synthesize > 12 invariants to verify top-12 invariant cap & max-8 flow cap.
	var findings []ExtractedFinding
	for i := 0; i < 16; i++ {
		findings = append(findings, ExtractedFinding{
			Kind:       "schema",
			File:       fmt.Sprintf("migrations/%02d.sql", i),
			Line:       1,
			Confidence: "high",
			Summary:    "SQL CHECK constraint",
			Quote:      fmt.Sprintf("col_%02d BIGINT CHECK (col_%02d >= 0)", i, i),
		})
	}

	spec, err := AutoSpecFromFS(fsys, AutoOptions{Findings: findings})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}

	var handlerCount, invCount int
	for _, n := range spec.Nodes {
		if n.Group == "handlers" {
			handlerCount++
			lower := strings.ToLower(n.Title)
			if strings.Contains(lower, "hook") || strings.Contains(lower, "tracer") ||
				strings.Contains(lower, "metrics") || strings.Contains(lower, "logger") ||
				strings.Contains(lower, "middleware") || strings.Contains(lower, "onfetchrecord") ||
				strings.Contains(lower, "onproducerecord") {
				t.Errorf("noise handler leaked into Column 2: %q", n.Title)
			}
		}
		if n.Kind == "invariant" {
			invCount++
		}
	}
	if handlerCount > 18 {
		t.Errorf("Column 2 handlers = %d, want <= 18", handlerCount)
	}
	if invCount != 12 {
		t.Errorf("Column 5 invariants = %d, want 12 (top-12 legibility cap)", invCount)
	}
	if len(spec.Flows) != 8 {
		t.Errorf("Spec.Flows = %d, want 8", len(spec.Flows))
	}
}

func TestMultiLangRustPythonRubyAutoSpecFromFS(t *testing.T) {
	cases := []struct {
		name  string
		files fstest.MapFS
	}{
		{
			name: "rust",
			files: fstest.MapFS{
				"Cargo.toml": &fstest.MapFile{Data: []byte("[package]\nname = \"payments-rs\"\n[dependencies]\nactix-web = \"4\"\nsqlx = \"0.8\"\nrdkafka = \"0.36\"\n")},
				"src/main.rs": &fstest.MapFile{Data: []byte(`
#[post("/v1/charges")]
pub async fn create_charge(pool: &PgPool) {
    sqlx::query("INSERT INTO charges VALUES ($1)").execute(pool).await.unwrap();
    producer.send(FutureRecord::to("charges_created"), Timeout::Never).await;
}
`)},
			},
		},
		{
			name: "python",
			files: fstest.MapFS{
				"pyproject.toml": &fstest.MapFile{Data: []byte("[project]\nname = \"billing-py\"\ndependencies = [\"fastapi\", \"sqlalchemy\", \"redis\", \"aiokafka\"]\n")},
				"app/routes.py": &fstest.MapFile{Data: []byte(`
@router.post("/v1/invoices")
async def create_invoice(session):
    session.add(inv)
    session.commit()
    redis.set("inv:1", "ok")
    await producer.send("invoices_issued", b"{}")
`)},
			},
		},
		{
			name: "ruby",
			files: fstest.MapFS{
				"Gemfile": &fstest.MapFile{Data: []byte("source 'https://rubygems.org'\ngem 'rails'\ngem 'activerecord'\ngem 'sidekiq'\ngem 'karafka'\n")},
				"app/workers/charge_job.rb": &fstest.MapFile{Data: []byte(`
class ChargeJob < ApplicationController
  post '/v1/refunds'
  def perform(id)
    ActiveRecord::Base.transaction do
      Charge.create!(id: id)
    end
    Karafka.producer.produce_sync(topic: 'refunds', payload: '{}')
  end
end
`)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := AutoSpecFromFS(tc.files, AutoOptions{
				Findings: []ExtractedFinding{
					{Kind: "schema", File: "schema.sql", Line: 1, Confidence: "high", Summary: "SQL CHECK constraint", Quote: "amount BIGINT CHECK (amount >= 0)"},
				},
			})
			if err != nil {
				t.Fatalf("AutoSpecFromFS(%s): %v", tc.name, err)
			}
			if err := spec.NormalizeAndValidate(); err != nil {
				t.Fatalf("NormalizeAndValidate(%s): %v", tc.name, err)
			}
			groups := map[string]int{}
			for _, n := range spec.Nodes {
				groups[n.Group]++
			}
			for _, col := range []string{"entries", "handlers", "gateways", "sinks", "invariants"} {
				if groups[col] == 0 {
					t.Errorf("%s: missing nodes in column %q (counts=%v)", tc.name, col, groups)
				}
			}
			if len(spec.Edges) == 0 || len(spec.Flows) == 0 {
				t.Errorf("%s: expected edges and flows, got edges=%d flows=%d", tc.name, len(spec.Edges), len(spec.Flows))
			}
		})
	}
}

func TestSpecBackwardsCompatibilityExposedAndOptionalFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "map.json")
	spec := &Spec{
		Version: 1,
		Title:   "Compat",
		Groups: []Group{
			{ID: "handlers", Title: "Handlers", CodeBase: "https://github.com/acme/repo/blob/sha123"},
			{ID: "invariants", Title: "Invariants", CodeBase: "https://github.com/acme/repo/blob/sha123"},
		},
		Nodes: []Node{
			{ID: "fn_a", Group: "handlers", Kind: "function", Title: "Process", Code: []string{"proc.go:10"}},
			{
				ID:              "inv_a",
				Group:           "invariants",
				Kind:            "invariant",
				Title:           "at_most_once_emit(kafka:out)",
				Invariant:       "at_most_once_emit_kafka_out",
				ProofState:      "implied",
				Category:        "transport",
				RuleKind:        "at_most_once_emit",
				FaultHypothesis: "Inject Redis fault after emit",
				YAMLRule:        "  - name: at_most_once_emit_kafka_out\n    kind: at_most_once_emit",
				DefaultSelected: true,
			},
		},
		Edges: []Edge{
			{From: "fn_a", To: "inv_a", Kind: "exposed", Label: "at_most_once_emit (exposed)"},
		},
	}
	if err := WriteSpecFile(path, spec); err != nil {
		t.Fatalf("WriteSpecFile: %v", err)
	}
	loaded, err := LoadSpec(path)
	if err != nil {
		t.Fatalf("LoadSpec: %v", err)
	}
	if loaded.Edges[0].Kind != "exposed" {
		t.Errorf("edge kind = %q, want exposed", loaded.Edges[0].Kind)
	}
	if loaded.Nodes[1].ProofState != "implied" || !loaded.Nodes[1].DefaultSelected {
		t.Errorf("invariant metadata lost on round-trip: %+v", loaded.Nodes[1])
	}
}

func TestClockFindingsDoNotCrowdOutOtherInvariantCategories(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod":  &fstest.MapFile{Data: []byte("module github.com/acme/ledger\n\ngo 1.23\n")},
		"main.go": &fstest.MapFile{Data: []byte("package main\nfunc main() {}\n")},
	}
	var findings []ExtractedFinding
	// 20 high-confidence clock findings across distinct files.
	for i := 0; i < 20; i++ {
		findings = append(findings, ExtractedFinding{
			Kind:       "clock",
			RuleID:     "wall_clock_expiry_condition",
			File:       fmt.Sprintf("pkg/job_%02d.go", i),
			Line:       10,
			Confidence: "high",
			Summary:    "[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Since(...)",
		})
	}
	// Plus schema, state, writes, and medium-confidence transport findings.
	findings = append(findings,
		ExtractedFinding{Kind: "schema", File: "migrations/01.sql", Line: 2, Confidence: "high", Summary: "SQL CHECK constraint", Quote: "balance BIGINT CHECK (balance >= 0)"},
		ExtractedFinding{Kind: "state", File: "order.go", Line: 5, Confidence: "high", Summary: "State transition switch on OrderStatus", Quote: "switch order.Status {"},
		ExtractedFinding{Kind: "writes", File: "ledger.go", Line: 12, Confidence: "high", Summary: "Conflict/validation rejection response (409)", Quote: "w.WriteHeader(409)"},
		ExtractedFinding{Kind: "transport", RuleID: "async_emit_before_fallible_call", File: "consumer.go", Line: 30, Confidence: "medium", Summary: "[async_emit_before_fallible_call] Architectural ambiguity (not an automatic bug): async emit (kafka:events) precedes fallible call (redis.Get) in Process"},
	)

	spec, err := AutoSpecFromFS(fsys, AutoOptions{Findings: findings})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}
	byCat := map[string]int{}
	for _, n := range spec.Nodes {
		if n.Kind == "invariant" {
			byCat[n.Category]++
		}
	}
	for _, wantCat := range []string{"schema", "state", "conservation", "transport", "clock"} {
		if byCat[wantCat] == 0 {
			t.Errorf("missing category %q in top-12 canvas (counts=%v)", wantCat, byCat)
		}
	}
	if byCat["clock"] > 2 {
		t.Errorf("clock invariants = %d, want <= 2 when other categories are available (counts=%v)", byCat["clock"], byCat)
	}
}

func TestPostgresQueueRiverNoFalseKafkaAndTestHelperPruning(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte("module github.com/riverqueue/river\n\ngo 1.23\n\nrequire (\n\tgithub.com/jackc/pgx/v5 v5.7.0\n)\n")},
		"error.go": &fstest.MapFile{Data: []byte(`package river

import "github.com/riverqueue/river/rivertype"

func JobCancel(err error) error {
	return rivertype.JobCancel(err)
}
`)},
		"client.go": &fstest.MapFile{Data: []byte(`package river

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver"
)

type Client[TTx any] struct {
	pool  *pgxpool.Pool
	pilot riverdriver.Pilot
}

func (c *Client[TTx]) Insert(ctx context.Context) error {
	return c.insertMany(ctx)
}

func (c *Client[TTx]) insertMany(ctx context.Context) error {
	_, err := c.pool.Exec(ctx, "INSERT INTO river_job (state) VALUES ('available')")
	return err
}

func (c *Client[TTx]) JobCancel(ctx context.Context, id int64) error {
	return c.jobCancel(ctx, id)
}

func (c *Client[TTx]) jobCancel(ctx context.Context, id int64) error {
	return c.pilot.JobCancel(ctx, id)
}
`)},
		"internal/jobexecutor/job_executor.go": &fstest.MapFile{Data: []byte(`package jobexecutor

import (
	"context"
)

type JobExecutor struct {
	completer any
}

func (e *JobExecutor) Execute(ctx context.Context) error {
	return e.reportResult(ctx)
}

func (e *JobExecutor) reportResult(ctx context.Context) error {
	return e.completer.(interface{ JobSetStateIfRunning(context.Context) error }).JobSetStateIfRunning(ctx)
}
`)},
		"internal/jobcompleter/job_completer.go": &fstest.MapFile{Data: []byte(`package jobcompleter

import "context"

type BatchCompleter struct {
	pilot any
}

func (c *BatchCompleter) Start(ctx context.Context) error {
	return c.handleBatch(ctx)
}

func (c *BatchCompleter) handleBatch(ctx context.Context) error {
	return c.pilot.(interface{ JobSetStateIfRunningMany(context.Context) error }).JobSetStateIfRunningMany(ctx)
}
`)},
		"internal/maintenance/job_rescuer.go": &fstest.MapFile{Data: []byte(`package maintenance

import "context"

type JobRescuer struct {
	exec any
}

func (s *JobRescuer) rescueMany(ctx context.Context) error {
	return s.exec.(interface{ JobRescueMany(context.Context) error }).JobRescueMany(ctx)
}
`)},
		"riverlog/river_log.go": &fstest.MapFile{Data: []byte(`package riverlog

import "context"

type Middleware struct{}

func (m *Middleware) Work(ctx context.Context) error {
	return nil
}
`)},
		"pkg/handler_helpers.go": &fstest.MapFile{Data: []byte(`package handler

import "context"

type slogTestHandler struct{}
func (h *slogTestHandler) Handle(ctx context.Context) error { return nil }

type CustomMockHandler struct{}
func (h *CustomMockHandler) Handle(ctx context.Context) error { return nil }

type StubFakeHandler struct{}
func (h *StubFakeHandler) Handle(ctx context.Context) error { return nil }

type MyTestHandler struct{}
func (h *MyTestHandler) Handle(ctx context.Context) error { return nil }
`)},
		// Test-helper directories that MUST be completely skipped by autoSkipDir.
		"riversharedtest/handler.go": &fstest.MapFile{Data: []byte(`package riversharedtest
func HandleTestEvent() {}
type FakeNotifier struct{}
func (n *FakeNotifier) SendMessage() {}
`)},
		"internal/testfactory/job_handler.go": &fstest.MapFile{Data: []byte(`package testfactory
func HandleJobFactory() {}
`)},
		"rivershared/util/slogutil/slogtest/slog_test_handler.go": &fstest.MapFile{Data: []byte(`package slogtest
type slogTestHandler struct{}
func (h *slogTestHandler) Handle() {}
`)},
		"riverdriver/riverdrivertest/driver_handler.go": &fstest.MapFile{Data: []byte(`package riverdrivertest
func HandleDriverContract() {}
`)},
		"testutil/db_handler.go": &fstest.MapFile{Data: []byte(`package testutil
func HandleDBTest() {}
`)},
		"mocks/store_handler.go": &fstest.MapFile{Data: []byte(`package mocks
func HandleMockStore() {}
`)},
		"fakes/queue_handler.go": &fstest.MapFile{Data: []byte(`package fakes
func HandleFakeQueue() {}
`)},
		"e2e/suite_handler.go": &fstest.MapFile{Data: []byte(`package e2e
func HandleE2E() {}
`)},
		"schema.sql": &fstest.MapFile{Data: []byte("CREATE TABLE river_job (id BIGINT PRIMARY KEY, attempt SMALLINT CHECK (attempt >= 0));\n")},
	}

	findings := []ExtractedFinding{
		// Production invariants that MUST remain.
		{Kind: "schema", File: "schema.sql", Line: 1, Confidence: "high", Summary: "SQL CHECK constraint", Quote: "attempt SMALLINT CHECK (attempt >= 0)"},
		{Kind: "state", File: "client.go", Line: 12, Confidence: "high", Summary: "State transition switch on JobState", Quote: "switch job.State {"},
		// Test-helper findings that MUST NEVER become Column-5 invariants.
		{Kind: "state", File: "riversharedtest/helper.go", Line: 5, Confidence: "high", Summary: "State/status enum type TestStatus", Quote: "type TestStatus string"},
		{Kind: "writes", File: "internal/testfactory/job.go", Line: 9, Confidence: "high", Summary: "Idempotency key insert", Quote: "INSERT INTO river_job"},
		{Kind: "clock", RuleID: "wall_clock_expiry_condition", File: "rivershared/util/slogutil/slogtest/slog_test_handler.go", Line: 14, Confidence: "high", Summary: "Wall-clock check"},
		{Kind: "state", File: "testutil/db.go", Line: 8, Confidence: "high", Summary: "State/status enum type UtilState", Quote: "type UtilState string"},
		{Kind: "writes", File: "mocks/store.go", Line: 11, Confidence: "high", Summary: "Mock DB write"},
		{Kind: "state", File: "client_test.go", Line: 20, Confidence: "high", Summary: "State/status enum type ClientTestState", Quote: "type ClientTestState string"},
		{Kind: "transport", RuleID: "async_emit_before_fallible_call", File: "client.go", Line: 13, Confidence: "medium", Summary: "[async_emit_before_fallible_call] Architectural ambiguity: async emit (river.Insert) precedes fallible call (pool.Exec) in Insert"},
	}

	spec, err := AutoSpecFromFS(fsys, AutoOptions{
		Service: "river",
		Drivers: []ExtractedDriver{
			{Name: "pgx/v5", Language: "go", Category: "database", Adapter: "kavachpgx"},
			{Name: "river", Language: "go", Category: "queue", Adapter: "kavach-river"},
		},
		Findings: findings,
	})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}
	if err := spec.NormalizeAndValidate(); err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}

	nodesByID := map[string]Node{}
	for _, n := range spec.Nodes {
		nodesByID[n.ID] = n
		lowerID := strings.ToLower(n.ID)
		lowerTitle := strings.ToLower(n.Title)
		lowerPlain := strings.ToLower(n.Plain)
		if lowerID == "gw_kafka" || strings.Contains(lowerTitle, "kafka") || strings.Contains(lowerPlain, "kafka") {
			t.Errorf("unexpected Kafka node rendered for Postgres-queue repo: %+v", n)
		}
		if n.Group == "handlers" {
			for _, bad := range []string{"testhandler", "mockhandler", "fakehandler", "slogtest", "riversharedtest", "testfactory", "riverdrivertest", "testutil", "mocks", "fakes", "e2e"} {
				if strings.Contains(strings.ToLower(n.Title), bad) || strings.Contains(strings.ToLower(strings.Join(n.Code, ",")), bad) {
					t.Errorf("test-helper handler leaked into Column 2: %+v", n)
				}
			}
		}
		if n.Group == "invariants" {
			joinedRefs := strings.ToLower(strings.Join(n.Code, ",") + " " + n.Title + " " + n.Detail)
			for _, bad := range []string{"riversharedtest", "testfactory", "slogtest", "testutil", "mocks", "_test.go", "teststatus", "utilstate", "clientteststate"} {
				if strings.Contains(joinedRefs, bad) {
					t.Errorf("test-helper finding leaked into Column 5 invariant: %+v", n)
				}
			}
		}
	}

	if _, ok := nodesByID["gw_postgres"]; !ok {
		t.Errorf("missing gw_postgres node")
	}
	if gwQ, ok := nodesByID["gw_queue"]; !ok || !strings.Contains(gwQ.Title, "River") {
		t.Errorf("expected gw_queue for River, got %+v (exists=%v)", gwQ, ok)
	}
	entry, ok := nodesByID["in_primary"]
	if !ok || entry.Title != "queue:jobs" {
		t.Errorf("expected primary entry queue:jobs, got %+v (exists=%v)", entry, ok)
	}
	if sk, ok := nodesByID["sink_queue_enqueue"]; !ok {
		t.Errorf("missing sink_queue_enqueue node")
	} else {
		for _, ref := range sk.Code {
			if strings.HasPrefix(ref, "error.go") {
				t.Errorf("error wrapper leaked into sink_queue_enqueue: %+v", sk)
			}
		}
	}
	if _, ok := nodesByID["sink_pg_exec"]; !ok {
		t.Errorf("missing sink_pg_exec node")
	}
	if bad, ok := nodesByID["fn_jobcancel"]; ok {
		t.Errorf("error wrapper leaked as Column-2 handler fn_jobcancel: %+v", bad)
	}
	if bad, ok := nodesByID["fn_middleware_work"]; ok {
		t.Errorf("middleware leaked as Column-2 handler: %+v", bad)
	}
	for _, wantHandlerID := range []string{
		"fn_client_insert",
		"fn_client_jobcancel",
		"fn_jobexecutor_execute",
		"fn_batchcompleter_handlebatch",
		"fn_jobrescuer_rescuemany",
	} {
		if _, ok := nodesByID[wantHandlerID]; !ok {
			t.Errorf("expected real production handler %q in Column 2, nodes=%v", wantHandlerID, nodesByID)
		}
	}
}

func TestNonKafkaQueueAndStackEntrypointFallbacks(t *testing.T) {
	cases := []struct {
		name        string
		files       fstest.MapFS
		drivers     []ExtractedDriver
		wantEntry   string
		wantGW      string
		wantSink    string
		forbidKafka bool
	}{
		{
			name: "nats_go",
			files: fstest.MapFS{
				"go.mod":  &fstest.MapFile{Data: []byte("module github.com/acme/natsworker\n\ngo 1.23\n\nrequire github.com/nats-io/nats.go v1.37.0\n")},
				"main.go": &fstest.MapFile{Data: []byte("package main\nfunc SendMessage() {}\n")},
			},
			drivers:     []ExtractedDriver{{Name: "nats", Language: "go", Category: "queue", Adapter: "kavach-nats"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_nats",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "rabbitmq_amqp",
			files: fstest.MapFS{
				"go.mod":  &fstest.MapFile{Data: []byte("module github.com/acme/rmqworker\n\ngo 1.23\n\nrequire github.com/rabbitmq/amqp091-go v1.10.0\n")},
				"main.go": &fstest.MapFile{Data: []byte("package main\nfunc main() {}\n")},
			},
			drivers:     []ExtractedDriver{{Name: "amqp091-go", Language: "go", Category: "queue", Adapter: "kavach-amqp"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_rabbitmq",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "bullmq_ts_with_res_send",
			files: fstest.MapFS{
				"package.json": &fstest.MapFile{Data: []byte(`{"name":"bull-worker","dependencies":{"bullmq":"^5.0.0","ioredis":"^5.4.0"}}`)},
				"src/worker.ts": &fstest.MapFile{Data: []byte(`
import { Queue, Worker } from "bullmq";
const q = new Queue("emails");
export async function sendMail(res: any, obs: any) {
  obs.subscribe(() => {});
  res.send("ok");
}
`)},
			},
			drivers:     []ExtractedDriver{{Name: "bullmq", Language: "typescript", Category: "queue", Adapter: "@kavachlabs/bullmq"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_queue",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "temporal_go",
			files: fstest.MapFS{
				"go.mod":  &fstest.MapFile{Data: []byte("module github.com/acme/wf\n\ngo 1.23\n\nrequire go.temporal.io/sdk v1.29.0\n")},
				"main.go": &fstest.MapFile{Data: []byte("package main\nfunc main() {}\n")},
			},
			drivers:     []ExtractedDriver{{Name: "temporal", Language: "go", Category: "queue", Adapter: "kavach-temporal"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_queue",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "sidekiq_ruby",
			files: fstest.MapFS{
				"Gemfile":              &fstest.MapFile{Data: []byte("source 'https://rubygems.org'\ngem 'sidekiq'\n")},
				"app/jobs/mail_job.rb": &fstest.MapFile{Data: []byte("class MailJob < ApplicationJob\n  def perform(id)\n  end\nend\n")},
			},
			drivers:     []ExtractedDriver{{Name: "sidekiq", Language: "ruby", Category: "queue", Adapter: "kavach-sidekiq"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_queue",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "celery_python",
			files: fstest.MapFS{
				"pyproject.toml": &fstest.MapFile{Data: []byte("[project]\nname = \"pyworker\"\ndependencies = [\"celery\", \"redis\"]\n")},
				"tasks.py":       &fstest.MapFile{Data: []byte("from celery import shared_task\n@shared_task\ndef run_job():\n    pass\n")},
			},
			drivers:     []ExtractedDriver{{Name: "celery", Language: "python", Category: "queue", Adapter: "kavach-celery"}},
			wantEntry:   "queue:jobs",
			wantGW:      "gw_queue",
			wantSink:    "sink_queue_enqueue",
			forbidKafka: true,
		},
		{
			name: "grpc_service",
			files: fstest.MapFS{
				"go.mod":  &fstest.MapFile{Data: []byte("module github.com/acme/rpcsvc\n\ngo 1.23\n\nrequire google.golang.org/grpc v1.67.0\n")},
				"main.go": &fstest.MapFile{Data: []byte("package main\nfunc main() {}\n")},
			},
			drivers:     []ExtractedDriver{{Name: "grpc", Language: "go", Category: "rpc", Adapter: "kavachgrpc"}},
			wantEntry:   "rpc:service",
			wantGW:      "gw_grpc",
			forbidKafka: true,
		},
		{
			name: "pgx_only_sql_library_with_sendmessage_and_topic_env",
			files: fstest.MapFS{
				"go.mod": &fstest.MapFile{Data: []byte("module github.com/acme/sqlstore\n\ngo 1.23\n\nrequire github.com/jackc/pgx/v5 v5.7.0\n")},
				"store.go": &fstest.MapFile{Data: []byte(`package store

import (
	"context"
	"os"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct { pool *pgxpool.Pool }
type Slack struct{}
func (Slack) SendMessage(string) {}

func (s *Store) Save(ctx context.Context) error {
	_ = os.Getenv("ALERT_TOPIC")
	Slack{}.SendMessage("saved")
	_, err := s.pool.Exec(ctx, "INSERT INTO items VALUES (1)")
	return err
}
`)},
			},
			drivers:     []ExtractedDriver{{Name: "pgx/v5", Language: "go", Category: "database", Adapter: "kavachpgx"}},
			wantEntry:   "db:operations",
			wantGW:      "gw_postgres",
			wantSink:    "sink_pg_exec",
			forbidKafka: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := AutoSpecFromFS(tc.files, AutoOptions{Drivers: tc.drivers})
			if err != nil {
				t.Fatalf("AutoSpecFromFS: %v", err)
			}
			if err := spec.NormalizeAndValidate(); err != nil {
				t.Fatalf("NormalizeAndValidate: %v", err)
			}
			byID := map[string]Node{}
			for _, n := range spec.Nodes {
				byID[n.ID] = n
				if tc.forbidKafka {
					if n.ID == "gw_kafka" || strings.Contains(strings.ToLower(n.Title), "kafka") {
						t.Errorf("%s: unexpected Kafka node %+v", tc.name, n)
					}
				}
			}
			if entry := byID["in_primary"]; entry.Title != tc.wantEntry {
				t.Errorf("%s: in_primary = %q, want %q", tc.name, entry.Title, tc.wantEntry)
			}
			if tc.wantGW != "" {
				if _, ok := byID[tc.wantGW]; !ok {
					t.Errorf("%s: missing expected gateway %q", tc.name, tc.wantGW)
				}
			}
			if tc.wantSink != "" {
				if _, ok := byID[tc.wantSink]; !ok {
					t.Errorf("%s: missing expected sink %q", tc.name, tc.wantSink)
				}
			}
		})
	}
}

func TestRealKafkaFranzGoRendersKafkaBrokerAndKafkaEvents(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte("module github.com/acme/consumer\n\ngo 1.23\n\nrequire (\n\tgithub.com/jackc/pgx/v5 v5.7.0\n\tgithub.com/twmb/franz-go v1.18.0\n)\n")},
		"processor/worker.go": &fstest.MapFile{Data: []byte(`package processor

import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)

func ProcessEvent(ctx context.Context, client *kgo.Client, rec *kgo.Record) {
	client.ProduceSync(ctx, rec)
}
`)},
	}

	spec, err := AutoSpecFromFS(fsys, AutoOptions{
		Drivers: []ExtractedDriver{
			{Name: "pgx/v5", Language: "go", Category: "database", Adapter: "kavachpgx"},
			{Name: "franz-go", Language: "go", Category: "queue", Adapter: "kavachkgo"},
		},
	})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}
	if err := spec.NormalizeAndValidate(); err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}

	byID := map[string]Node{}
	for _, n := range spec.Nodes {
		byID[n.ID] = n
	}
	gw, ok := byID["gw_kafka"]
	if !ok || gw.Title != "Kafka Broker" {
		t.Fatalf("expected gw_kafka with title Kafka Broker, got %+v (exists=%v)", gw, ok)
	}
	entry, ok := byID["in_primary"]
	if !ok || entry.Title != "kafka:events" {
		t.Fatalf("expected in_primary with title kafka:events, got %+v (exists=%v)", entry, ok)
	}
	if _, ok := byID["sink_kafka_produce"]; !ok {
		t.Fatalf("expected sink_kafka_produce for real franz-go producer")
	}
}

func TestAutoSpecFromDirExplicitInvariantsAndPkgCalls(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module github.com/acme/pay\n\ngo 1.23\n\nrequire (\n\tgithub.com/redis/go-redis/v9 v9.5.0\n\tgithub.com/twmb/franz-go v1.18.0\n)\n")
	write("main.go", `package main

import (
	"database/sql"
	"net/http"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
)

func main() {
	_, _ = sql.Open("pgx", "dsn")
	_ = redis.NewClient(nil)
	_ = kgo.ConsumeTopics("orders_in")
	_ = kgo.DefaultProduceTopic("orders_out")
	_, _ = http.Get("https://example.com")
}
`)
	write("web/api.ts", `
export async function load(pool: any) {
  await pool.query("SELECT * FROM orders");
  await fetch("https://example.com/hook");
}
`)
	invPath := filepath.Join(dir, ".kavach", "invariants.yaml")
	write(".kavach/invariants.yaml", `service: pay
invariants:
  - name: single_emit
    kind: at_most_once_emit
    sink: kafka:orders_out
    key: $.order_id
    on_error_emit_count: 0
  - name: no_drop
    kind: anti_lobotomy
    sinks: [kafka:orders_out, pg:exec]
    min_ratio_vs_baseline: 1.0
  - name: balance_non_neg
    kind: non_negative
    sink: pg:exec
    field: $.balance
`)

	spec, err := AutoSpecFromDir(dir, AutoOptions{InvariantsPath: invPath})
	if err != nil {
		t.Fatalf("AutoSpecFromDir: %v", err)
	}
	if err := spec.NormalizeAndValidate(); err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}
	byID := map[string]Node{}
	for _, n := range spec.Nodes {
		byID[n.ID] = n
	}
	for _, id := range []string{"gw_postgres", "gw_redis", "gw_kafka", "gw_http", "inv_single_emit", "inv_no_drop", "inv_balance_non_neg"} {
		if _, ok := byID[id]; !ok {
			t.Errorf("missing expected node %q", id)
		}
	}

	// Also exercise fs.FS invariants.yaml loading and additional AutoInvariant kinds.
	specFS, err := AutoSpecFromFS(os.DirFS(dir), AutoOptions{
		InvariantsPath: ".kavach/invariants.yaml",
	})
	if err != nil {
		t.Fatalf("AutoSpecFromFS: %v", err)
	}
	if len(specFS.Nodes) == 0 {
		t.Fatal("expected nodes from AutoSpecFromFS")
	}
	specExtra, err := AutoSpecFromFS(os.DirFS(dir), AutoOptions{
		Invariants: []AutoInvariant{
			{Name: "keep_status", Kind: "value_keep", Field: "$.status"},
			{Name: "eventual_emit", Kind: "eventually", Sink: "kafka:orders_out", ProofState: "implied"},
		},
	})
	if err != nil || len(specExtra.Nodes) == 0 {
		t.Fatalf("AutoSpecFromFS(extra): %v", err)
	}
}
