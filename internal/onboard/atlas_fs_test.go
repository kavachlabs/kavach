package onboard

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func TestFSParityDetectScanRules(t *testing.T) {
	files := map[string]string{
		"go.mod": `module github.com/acme/ledger

go 1.23

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/twmb/franz-go v1.18.0
)
`,
		"handlers/order.go": `package handlers

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
)

type OrderMap map[string]string

func HandleOrder(w http.ResponseWriter, r *http.Request) {
	_ = time.Now()
	_ = context.Background()
	m := make(OrderMap)
	for k := range m {
		_ = kgo.Record{Topic: "orders_out", Key: []byte(k)}
		_, _ = (*pgxpool.Pool)(nil).Exec(r.Context(), "INSERT INTO orders (id) VALUES ($1) ON CONFLICT DO NOTHING", k)
	}
	w.WriteHeader(http.StatusOK)
}
`,
		"migrations/001_init.sql": `CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	balance BIGINT NOT NULL CHECK (balance >= 0),
	tx_id TEXT NOT NULL UNIQUE
);
`,
	}

	memFS := fstest.MapFS{}
	diskDir := t.TempDir()
	for p, content := range files {
		memFS[p] = &fstest.MapFile{Data: []byte(content)}
		writeFixtureFile(t, diskDir, p, content)
	}

	detFS, err := DetectRepoFS(memFS, "acme/ledger")
	if err != nil {
		t.Fatalf("DetectRepoFS: %v", err)
	}
	detDisk, err := DetectRepo(diskDir)
	if err != nil {
		t.Fatalf("DetectRepo: %v", err)
	}
	if detFS.Service != detDisk.Service || detFS.Language != detDisk.Language || !reflect.DeepEqual(detFS.Drivers, detDisk.Drivers) {
		t.Fatalf("DetectRepoFS vs DetectRepo mismatch:\nFS:   %+v\nDisk: %+v", detFS, detDisk)
	}
	if detFS.Dir != "acme/ledger" {
		t.Fatalf("DetectRepoFS Dir = %q, want acme/ledger", detFS.Dir)
	}

	repFS, err := ScanRepoFS(memFS, "acme/ledger")
	if err != nil {
		t.Fatalf("ScanRepoFS: %v", err)
	}
	repDisk, err := ScanRepo(diskDir)
	if err != nil {
		t.Fatalf("ScanRepo: %v", err)
	}
	if repFS.FilesScanned != repDisk.FilesScanned ||
		!reflect.DeepEqual(repFS.Drivers, repDisk.Drivers) ||
		!reflect.DeepEqual(repFS.Handlers, repDisk.Handlers) ||
		!reflect.DeepEqual(repFS.ClockCalls, repDisk.ClockCalls) ||
		!reflect.DeepEqual(repFS.DetachedContexts, repDisk.DetachedContexts) ||
		!reflect.DeepEqual(repFS.ConcurrencyHazards, repDisk.ConcurrencyHazards) ||
		!reflect.DeepEqual(repFS.Topics, repDisk.Topics) {
		t.Fatalf("ScanRepoFS vs ScanRepo mismatch:\nFS:   %+v\nDisk: %+v", repFS, repDisk)
	}

	rulesFS, err := ScanRulesFS(memFS, nil)
	if err != nil {
		t.Fatalf("ScanRulesFS: %v", err)
	}
	rulesDisk, err := ScanRules(diskDir, nil)
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	if rulesFS.FilesScanned != rulesDisk.FilesScanned ||
		!reflect.DeepEqual(rulesFS.Counts, rulesDisk.Counts) ||
		!reflect.DeepEqual(rulesFS.Findings, rulesDisk.Findings) {
		t.Fatalf("ScanRulesFS vs ScanRules mismatch:\nFS:   %+v\nDisk: %+v", rulesFS, rulesDisk)
	}

	// Nil filesystem guards.
	if _, err := DetectRepoFS(nil, ""); err == nil {
		t.Errorf("expected error for nil DetectRepoFS")
	}
	if _, err := ScanRepoFS(nil, ""); err == nil {
		t.Errorf("expected error for nil ScanRepoFS")
	}
	if _, err := ScanRulesFS(nil, nil); err == nil {
		t.Errorf("expected error for nil ScanRulesFS")
	}
	if _, err := DiscoverServicesFS(nil); err == nil {
		t.Errorf("expected error for nil DiscoverServicesFS")
	}
}

func TestDevDependenciesExclusionAndNextJSNonStateful(t *testing.T) {
	t.Run("nextjs_with_dev_deps_not_stateful", func(t *testing.T) {
		fsys := fstest.MapFS{
			"package.json": &fstest.MapFile{Data: []byte(`{
  "name": "marketing-site",
  "dependencies": {
    "next": "^16.0.0",
    "react": "^19.0.0",
    "stripe": "^14.0.0"
  },
  "devDependencies": {
    "pg": "^8.12.0",
    "express": "^4.19.0",
    "ioredis": "^5.4.0",
    "kafkajs": "^2.2.4",
    "bullmq": "^5.0.0"
  }
}`)},
			"app/api/health/route.ts": &fstest.MapFile{Data: []byte(`export async function GET() {
  return Response.json({ ok: true });
}
`)},
		}

		det, err := DetectRepoFS(fsys, "acme/marketing-site")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if HasStatefulDrivers(det.Drivers) {
			t.Fatalf("expected HasStatefulDrivers=false for Next.js + stripe + devDependencies, got %+v", det.Drivers)
		}
		for _, d := range det.Drivers {
			if d.Name == "pg" || d.Name == "express" || d.Name == "ioredis" || d.Name == "kafkajs" || d.Name == "bullmq" {
				t.Errorf("devDependency %q should not be detected as production driver", d.Name)
			}
		}

		rep, err := ScanRepoFS(fsys, "acme/marketing-site")
		if err != nil {
			t.Fatalf("ScanRepoFS: %v", err)
		}
		if HasStatefulDrivers(rep.Drivers) {
			t.Fatalf("expected ScanRepoFS HasStatefulDrivers=false, got %+v", rep.Drivers)
		}
	})

	t.Run("nextjs_with_prod_pg_is_stateful", func(t *testing.T) {
		fsys := fstest.MapFS{
			"package.json": &fstest.MapFile{Data: []byte(`{
  "name": "saas-app",
  "dependencies": {
    "next": "^16.0.0",
    "pg": "^8.12.0"
  }
}`)},
		}
		det, err := DetectRepoFS(fsys, "acme/saas-app")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if !HasStatefulDrivers(det.Drivers) {
			t.Fatalf("expected HasStatefulDrivers=true when pg is in production dependencies")
		}
	})

	t.Run("rust_dev_dependencies_excluded", func(t *testing.T) {
		fsys := fstest.MapFS{
			"Cargo.toml": &fstest.MapFile{Data: []byte(`[package]
name = "web-edge"
version = "0.1.0"

[dependencies]
axum = "0.7"
tonic = "0.12"

[dev-dependencies]
sqlx = "0.8"
redis = "0.27"
`)},
		}
		det, err := DetectRepoFS(fsys, "acme/web-edge")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if HasStatefulDrivers(det.Drivers) {
			t.Fatalf("expected HasStatefulDrivers=false for axum+tonic with dev-dependencies only, got %+v", det.Drivers)
		}
	})

	t.Run("is_stateful_driver_categories", func(t *testing.T) {
		cases := []struct {
			cat  string
			want bool
		}{
			{"database", true},
			{"cache", true},
			{"queue", true},
			{"http", false},
			{"rpc", false},
			{"", false},
		}
		for _, tc := range cases {
			if got := IsStatefulDriver(Driver{Category: tc.cat}); got != tc.want {
				t.Errorf("IsStatefulDriver(%q) = %v, want %v", tc.cat, got, tc.want)
			}
		}
	})
}

func TestExpandedDriverCatalogs(t *testing.T) {
	t.Run("go_new_drivers", func(t *testing.T) {
		fsys := fstest.MapFS{
			"go.mod": &fstest.MapFile{Data: []byte(`module github.com/acme/platform

go 1.23

require (
	entgo.io/ent v0.14.1
	github.com/jmoiron/sqlx v1.4.0
	github.com/nats-io/nats.go v1.37.0
	github.com/rabbitmq/amqp091-go v1.10.0
	github.com/riverqueue/river v0.14.0
	go.temporal.io/sdk v1.29.0
	github.com/ClickHouse/clickhouse-go/v2 v2.30.0
	github.com/gofiber/fiber/v2 v2.52.5
	connectrpc.com/connect v1.17.0
)
`)},
		}
		det, err := DetectRepoFS(fsys, "")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		got := driverNamesSet(det.Drivers)
		for _, want := range []string{"ent", "sqlx", "nats", "amqp091-go", "river", "temporal", "clickhouse-go", "fiber", "connectrpc"} {
			if !got[want] {
				t.Errorf("missing Go driver %q in %v", want, got)
			}
		}
		if !HasStatefulDrivers(det.Drivers) {
			t.Errorf("expected HasStatefulDrivers=true")
		}
	})

	t.Run("ts_new_drivers", func(t *testing.T) {
		fsys := fstest.MapFS{
			"package.json": &fstest.MapFile{Data: []byte(`{
  "name": "payments-svc",
  "dependencies": {
    "bullmq": "^5.10.0",
    "@mikro-orm/core": "^6.3.0",
    "typeorm": "^0.3.20",
    "sequelize": "^6.37.0",
    "knex": "^3.1.0",
    "@nestjs/core": "^10.4.0",
    "amqplib": "^0.10.4",
    "stripe": "^16.0.0"
  }
}`)},
		}
		det, err := DetectRepoFS(fsys, "")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		got := driverNamesSet(det.Drivers)
		for _, want := range []string{"bullmq", "mikro-orm", "typeorm", "sequelize", "knex", "@nestjs/core", "amqplib", "stripe"} {
			if !got[want] {
				t.Errorf("missing TS driver %q in %v", want, got)
			}
		}
		if !HasStatefulDrivers(det.Drivers) {
			t.Errorf("expected HasStatefulDrivers=true")
		}
	})

	t.Run("rust_new_drivers", func(t *testing.T) {
		fsys := fstest.MapFS{
			"Cargo.toml": &fstest.MapFile{Data: []byte(`[package]
name = "hyperswitch_router"
version = "0.2.0"

[dependencies]
actix-web = "4.9"
diesel = { version = "2.2", features = ["postgres"] }
sea_orm = "1.0"
tokio-postgres = "0.7"
tonic = "0.12"
lapin = "2.5"

[dependencies.deadpool-redis]
version = "0.18"
`)},
		}
		det, err := DetectRepoFS(fsys, "")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if det.Language != LangRust {
			t.Fatalf("Language = %q, want rust", det.Language)
		}
		got := driverNamesSet(det.Drivers)
		for _, want := range []string{"actix-web", "diesel", "sea-orm", "tokio-postgres", "tonic", "lapin", "deadpool-redis"} {
			if !got[want] {
				t.Errorf("missing Rust driver %q in %v", want, got)
			}
		}
		if !HasStatefulDrivers(det.Drivers) {
			t.Errorf("expected HasStatefulDrivers=true")
		}
	})

	t.Run("python_pyproject_and_requirements", func(t *testing.T) {
		fsys := fstest.MapFS{
			"pyproject.toml": &fstest.MapFile{Data: []byte(`[project]
name = "billing_worker"
dependencies = [
  "fastapi>=0.111.0",
  "sqlalchemy[asyncio]>=2.0.30",
  "asyncpg>=0.29.0",
  "celery>=5.4.0",
]

[project.optional-dependencies]
dev = ["redis>=5.0.0"]

[tool.poetry.dependencies]
aiokafka = "^0.11.0"
`)},
			"requirements.txt": &fstest.MapFile{Data: []byte(`# core deps
Django>=5.0
psycopg2-binary==2.9.9
redis~=5.0.8
`)},
		}
		det, err := DetectRepoFS(fsys, "")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if det.Language != LangPython || det.Service != "billing_worker" {
			t.Fatalf("got lang=%q service=%q, want python/billing_worker", det.Language, det.Service)
		}
		got := driverNamesSet(det.Drivers)
		for _, want := range []string{"sqlalchemy", "asyncpg", "psycopg", "django", "fastapi", "celery", "redis", "aiokafka"} {
			if !got[want] {
				t.Errorf("missing Python driver %q in %v", want, got)
			}
		}
		if !HasStatefulDrivers(det.Drivers) {
			t.Errorf("expected HasStatefulDrivers=true")
		}
	})

	t.Run("ruby_gemfile", func(t *testing.T) {
		fsys := fstest.MapFS{
			"Gemfile": &fstest.MapFile{Data: []byte(`source 'https://rubygems.org'

gem 'activerecord', '~> 7.2'
gem 'sidekiq', '>= 7.2'
gem 'karafka', '~> 2.4'
gem 'pg', '~> 1.5'

group :development, :test do
  gem 'redis', '~> 5.0'
end
`)},
			"production/Gemfile": &fstest.MapFile{Data: []byte(`gem 'redis', '~> 5.0'`)},
		}
		det, err := DetectRepoFS(fsys, "lago-api")
		if err != nil {
			t.Fatalf("DetectRepoFS: %v", err)
		}
		if det.Language != LangRuby || det.Service != "lago-api" {
			t.Fatalf("got lang=%q service=%q, want ruby/lago-api", det.Language, det.Service)
		}
		got := driverNamesSet(det.Drivers)
		for _, want := range []string{"activerecord", "sidekiq", "karafka", "pg"} {
			if !got[want] {
				t.Errorf("missing Ruby driver %q in %v", want, got)
			}
		}
		if got["redis"] {
			t.Errorf("redis inside group :development, :test should be excluded")
		}

		// Also verify redis in top-level Gemfile is detected.
		fsys2 := fstest.MapFS{
			"Gemfile": &fstest.MapFile{Data: []byte("gem 'redis', '~> 5.0'\n")},
		}
		det2, err := DetectRepoFS(fsys2, "cache-app")
		if err != nil {
			t.Fatalf("DetectRepoFS(redis): %v", err)
		}
		if !driverNamesSet(det2.Drivers)["redis"] {
			t.Errorf("expected top-level redis gem to be detected")
		}
	})
}

func TestDiscoverServicesFSMonorepo(t *testing.T) {
	fsys := fstest.MapFS{
		"package.json": &fstest.MapFile{Data: []byte(`{
  "name": "lago-monorepo",
  "private": true,
  "devDependencies": { "pg": "^8.12.0" }
}`)},
		"front/package.json": &fstest.MapFile{Data: []byte(`{
  "name": "lago-front",
  "dependencies": { "next": "^15.0.0" }
}`)},
		"front/app/api/ping/route.ts": &fstest.MapFile{Data: []byte(`export async function GET() { return Response.json({ ok: true }); }`)},
		"events-processor/go.mod": &fstest.MapFile{Data: []byte(`module github.com/getlago/lago/events-processor

go 1.23

require (
	github.com/twmb/franz-go v1.18.0
	github.com/redis/go-redis/v9 v9.7.0
)
`)},
		"events-processor/processor.go": &fstest.MapFile{Data: []byte(`package main

import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)

func ProcessEvent(ctx context.Context, rec *kgo.Record) error { return nil }
`)},
		"services/billing/go.mod": &fstest.MapFile{Data: []byte(`module github.com/getlago/lago/services/billing

go 1.23

require (
	github.com/jackc/pgx/v5 v5.7.0
	github.com/redis/go-redis/v9 v9.7.0
	github.com/twmb/franz-go v1.18.0
)
`)},
		"services/billing/handler.go": &fstest.MapFile{Data: []byte(`package billing

import (
	"context"
	"net/http"
	"github.com/twmb/franz-go/pkg/kgo"
)

func HandleCharge(w http.ResponseWriter, r *http.Request) {}
func ConsumeUsage(ctx context.Context, rec *kgo.Record) error { return nil }
`)},
		// Depth 3: should be included.
		"apps/workers/audit/pyproject.toml": &fstest.MapFile{Data: []byte(`[project]
name = "audit-worker"
dependencies = ["sqlalchemy>=2.0"]
`)},
		// Depth 4: must be skipped.
		"apps/workers/audit/nested/go.mod": &fstest.MapFile{Data: []byte(`module github.com/acme/too-deep`)},
		// Ignored directories: must be skipped.
		"examples/demo/go.mod":         &fstest.MapFile{Data: []byte(`module github.com/acme/demo`)},
		"docs/portal/package.json":     &fstest.MapFile{Data: []byte(`{"name": "docs"}`)},
		"vendor/dep/go.mod":            &fstest.MapFile{Data: []byte(`module github.com/acme/vendor`)},
		"node_modules/x/package.json":  &fstest.MapFile{Data: []byte(`{"name": "x"}`)},
		"testdata/fixture/go.mod":      &fstest.MapFile{Data: []byte(`module github.com/acme/fixture`)},
		"bench/runner/Cargo.toml":      &fstest.MapFile{Data: []byte("[package]\nname = \"bench\"\n")},
		"dist/bundle/package.json":     &fstest.MapFile{Data: []byte(`{"name": "dist"}`)},
		"build/out/package.json":       &fstest.MapFile{Data: []byte(`{"name": "build"}`)},
		"target/debug/Cargo.toml":      &fstest.MapFile{Data: []byte("[package]\nname = \"target\"\n")},
	}

	services, err := DiscoverServicesFS(fsys)
	if err != nil {
		t.Fatalf("DiscoverServicesFS: %v", err)
	}

	// Expected services: services/billing, events-processor, apps/workers/audit, front, "".
	if len(services) != 5 {
		t.Fatalf("discovered %d services, want 5: %+v", len(services), services)
	}

	if services[0].Subpath != "services/billing" || services[0].StatefulDriversCount != 3 || services[0].HandlersCount != 2 {
		t.Errorf("rank 0 = %+v, want services/billing (3 stateful, 2 handlers)", services[0])
	}
	if services[1].Subpath != "events-processor" || services[1].StatefulDriversCount != 2 || services[1].HandlersCount != 1 {
		t.Errorf("rank 1 = %+v, want events-processor (2 stateful, 1 handler)", services[1])
	}
	if services[2].Subpath != "apps/workers/audit" || services[2].StatefulDriversCount != 1 || services[2].Language != LangPython {
		t.Errorf("rank 2 = %+v, want apps/workers/audit (1 stateful, python)", services[2])
	}
	if services[3].Subpath != "front" || services[3].StatefulDriversCount != 0 || services[3].HandlersCount != 1 {
		t.Errorf("rank 3 = %+v, want front (0 stateful, 1 handler)", services[3])
	}
	if services[4].Subpath != "" || services[4].StatefulDriversCount != 0 || services[4].HandlersCount != 0 {
		t.Errorf("rank 4 = %+v, want root \"\" (0 stateful, 0 handlers — no handler leakage from children)", services[4])
	}

	// Verify disk wrapper matches.
	diskDir := t.TempDir()
	for p, mf := range fsys {
		writeFixtureFile(t, diskDir, p, string(mf.Data))
	}
	diskSvcs, err := DiscoverServices(diskDir)
	if err != nil {
		t.Fatalf("DiscoverServices: %v", err)
	}
	if !reflect.DeepEqual(services, diskSvcs) {
		t.Fatalf("DiscoverServices vs DiscoverServicesFS mismatch:\nFS:   %+v\nDisk: %+v", services, diskSvcs)
	}
}

func TestPerPackageConcurrencyLintMultiPackage(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte(`module github.com/acme/multipkg

go 1.23

require github.com/redis/go-redis/v9 v9.7.0
`)},
		"pkg/a/types.go": &fstest.MapFile{Data: []byte(`package a
type ShardMap map[string]string
`)},
		"pkg/a/handler.go": &fstest.MapFile{Data: []byte(`package a
import (
	"context"
	"github.com/redis/go-redis/v9"
)
func SyncA(ctx context.Context, rdb *redis.Client, shards ShardMap) {
	for k := range shards {
		_ = rdb.Get(ctx, k)
	}
}
`)},
		"pkg/b/handler.go": &fstest.MapFile{Data: []byte(`package b
import (
	"context"
	"github.com/redis/go-redis/v9"
)
// ShardMap is not defined in pkg/b; only local slice here so no false positive.
func SyncB(ctx context.Context, rdb *redis.Client, items []string) {
	for _, k := range items {
		_ = rdb.Get(ctx, k)
	}
}
`)},
	}

	rep, err := ScanRepoFS(fsys, "acme/multipkg")
	if err != nil {
		t.Fatalf("ScanRepoFS: %v", err)
	}
	if len(rep.ConcurrencyHazards) != 1 {
		t.Fatalf("expected exactly 1 concurrency hazard in pkg/a, got %+v", rep.ConcurrencyHazards)
	}
	if rep.ConcurrencyHazards[0].File != "pkg/a/handler.go" {
		t.Errorf("hazard file = %q, want pkg/a/handler.go", rep.ConcurrencyHazards[0].File)
	}
}

func driverNamesSet(drivers []Driver) map[string]bool {
	out := make(map[string]bool, len(drivers))
	for _, d := range drivers {
		out[d.Name] = true
	}
	return out
}

func TestDiscoverServicesFSRiverAndMonorepos(t *testing.T) {
	t.Run("riverqueue_multi_module_selects_root", func(t *testing.T) {
		fsys := fstest.MapFS{
			"go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river/riverdriver v0.14.0
)
`)},
			"client.go": &fstest.MapFile{Data: []byte(`package river
import "context"
func NewClient(ctx context.Context) error { return nil }
`)},
			"producer.go": &fstest.MapFile{Data: []byte(`package river
import "context"
type ProducerState string
func (p *ProducerState) Start(ctx context.Context) error { return nil }
`)},
			"rivertest/worker.go": &fstest.MapFile{Data: []byte(`package rivertest
import "context"
type TestWorker struct{}
func (t *TestWorker) HandleError(ctx context.Context) {}
`)},
			"rivershared/go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river/rivershared

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
			"rivershared/baseservice/base.go": &fstest.MapFile{Data: []byte(`package baseservice
type BaseService struct{}
`)},
			"rivershared/riversharedtest/riversharedtest.go": &fstest.MapFile{Data: []byte(`package riversharedtest
import (
	"database/sql"
	"time"
)
func NewDB() *sql.DB { _ = time.Now().Add(time.Second); return nil }
`)},
			"rivershared/slogtest/slog_test_handler.go": &fstest.MapFile{Data: []byte(`package slogtest
import (
	"context"
	"log/slog"
)
type slogTestHandler struct{}
func (h *slogTestHandler) Handle(ctx context.Context, rec slog.Record) error { return nil }
`)},
			"cmd/river/go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river/cmd/river

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
			"cmd/river/main.go": &fstest.MapFile{Data: []byte(`package main
import _ "database/sql"
func main() {}
`)},
			"riverdriver/riverdatabasesql/go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river/riverdriver/riverdatabasesql

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
			"riverdriver/riverdatabasesql/driver.go": &fstest.MapFile{Data: []byte(`package riverdatabasesql
import _ "database/sql"
type Driver struct{}
`)},
			"riverdriver/riverdrivertest/go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river/riverdriver/riverdrivertest

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
			"riverdriver/riverdrivertest/suite.go": &fstest.MapFile{Data: []byte(`package riverdrivertest
import _ "database/sql"
`)},
			"common/go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river/common

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
			"common/util.go": &fstest.MapFile{Data: []byte(`package common
import _ "database/sql"
`)},
		}

		services, err := DiscoverServicesFS(fsys)
		if err != nil {
			t.Fatalf("DiscoverServicesFS: %v", err)
		}
		if len(services) == 0 {
			t.Fatal("expected discovered services")
		}
		if services[0].Subpath != "" || services[0].Service != "river" {
			t.Fatalf("rank 0 = %+v, want root river (subpath \"\")", services[0])
		}
		for _, svc := range services {
			if svc.Subpath == "riverdriver/riverdrivertest" {
				t.Errorf("test-only sub-module %q should be skipped", svc.Subpath)
			}
			if svc.Subpath == "rivershared" && svc.HandlersCount != 0 {
				t.Errorf("rivershared should have 0 handlers after slogtest exclusion, got %d", svc.HandlersCount)
			}
		}

		var hasPGX, hasRiver bool
		for _, d := range services[0].Drivers {
			if d.Name == "pgx/v5" && d.Category == "database" && d.Adapter == "kavachpgx" {
				hasPGX = true
			}
			if d.Name == "river" && d.Category == "queue" && d.Adapter == "kavach-river" {
				hasRiver = true
			}
			if strings.Contains(strings.ToLower(d.Name), "kafka") || strings.Contains(strings.ToLower(d.Adapter), "kgo") {
				t.Errorf("unexpected kafka misclassification on river repo: %+v", d)
			}
		}
		if !hasPGX || !hasRiver {
			t.Fatalf("expected pgx/v5 and river drivers on root service, got %+v", services[0].Drivers)
		}
	})

	t.Run("lago_events_processor_still_wins", func(t *testing.T) {
		fsys := fstest.MapFS{
			"package.json": &fstest.MapFile{Data: []byte(`{"name": "lago-root", "private": true}`)},
			"front/package.json": &fstest.MapFile{Data: []byte(`{"name": "lago-front", "dependencies": {"next": "^15.0.0"}}`)},
			"events-processor/go.mod": &fstest.MapFile{Data: []byte(`module github.com/getlago/lago/events-processor

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/redis/go-redis/v9 v9.7.0
	github.com/twmb/franz-go v1.18.0
)
`)},
			"events-processor/processor.go": &fstest.MapFile{Data: []byte(`package main
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func ProcessEvent(ctx context.Context, rec *kgo.Record) error { return nil }
`)},
		}
		services, err := DiscoverServicesFS(fsys)
		if err != nil {
			t.Fatalf("DiscoverServicesFS: %v", err)
		}
		if len(services) == 0 || services[0].Subpath != "events-processor" {
			t.Fatalf("rank 0 = %+v, want events-processor", services)
		}
	})

	t.Run("hyperswitch_crates_router_still_wins", func(t *testing.T) {
		fsys := fstest.MapFS{
			"Cargo.toml": &fstest.MapFile{Data: []byte(`[workspace]
resolver = "2"
members = ["crates/*"]

[workspace.dependencies]
tracing = "0.1"
`)},
			"crates/router/Cargo.toml": &fstest.MapFile{Data: []byte(`[package]
name = "router"
version = "0.1.0"

[dependencies]
actix-web = "4.9"
diesel = "2.2"
redis = "0.27"
`)},
			"crates/common_utils/Cargo.toml": &fstest.MapFile{Data: []byte(`[package]
name = "common_utils"
version = "0.1.0"

[dependencies]
sqlx = "0.8"
`)},
			"loadtest/console/package.json": &fstest.MapFile{Data: []byte(`{"name": "loadtest-console", "dependencies": {"pg": "^8.12.0"}}`)},
		}
		services, err := DiscoverServicesFS(fsys)
		if err != nil {
			t.Fatalf("DiscoverServicesFS: %v", err)
		}
		if len(services) == 0 || services[0].Subpath != "crates/router" {
			t.Fatalf("rank 0 = %+v, want crates/router", services)
		}
		for _, svc := range services {
			if svc.Subpath == "loadtest/console" {
				t.Errorf("loadtest directory should be skipped during service discovery")
			}
		}
	})
}

func TestTestHelperExclusionInDoctorAndRules(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte(`module github.com/acme/queue

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river v0.14.0
)
`)},
		"handlers/webhook.go": &fstest.MapFile{Data: []byte(`package handlers
import "net/http"
func HandleWebhook(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}
`)},
		"worker/job_processor.go": &fstest.MapFile{Data: []byte(`package worker
import "context"
// ProcessJob processes background Postgres jobs (no Kafka).
func ProcessJob(ctx context.Context) error { return nil }
`)},
		"handlers/test_handler_helpers.go": &fstest.MapFile{Data: []byte(`package handlers
import "net/http"
type MockHandler struct{}
func (m *MockHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {}
type FakeHandler struct{}
func (f *FakeHandler) Handle(w http.ResponseWriter, r *http.Request) {}
func NewTestHandler(w http.ResponseWriter, r *http.Request) {}
`)},
		"handlers/custom_test_symbols.go": &fstest.MapFile{Data: []byte(`package handlers
import (
	"context"
	"log/slog"
	"net/http"
)
type CustomTestHandler struct{}
func (h *CustomTestHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {}
type AnotherMockHandler struct{}
func (h *AnotherMockHandler) HandleRequest(w http.ResponseWriter, r *http.Request) {}
type StubFakeHandler struct{}
func (h *StubFakeHandler) HandleEvent(w http.ResponseWriter, r *http.Request) {}
type slogTestAdapter struct{}
func (s *slogTestAdapter) Handle(ctx context.Context, rec slog.Record) error { return nil }
`)},
		"handlers/store_mock.go": &fstest.MapFile{Data: []byte(`package handlers
import (
	"database/sql"
	"net/http"
)
func HandleMockStore(w http.ResponseWriter, r *http.Request) { _ = (*sql.DB)(nil) }
`)},
		"handlers/mock_repo.go": &fstest.MapFile{Data: []byte(`package handlers
import "net/http"
func HandleRepoStub(w http.ResponseWriter, r *http.Request) {}
`)},
		"handlers/queue_fake.go": &fstest.MapFile{Data: []byte(`package handlers
import "net/http"
func HandleFakeQueue(w http.ResponseWriter, r *http.Request) {}
`)},
		"riversharedtest/riversharedtest.go": &fstest.MapFile{Data: []byte(`package riversharedtest
import (
	"database/sql"
	"time"
)
func WaitExpiry() bool {
	deadline := time.Now().Add(5 * time.Second)
	_ = (*sql.DB)(nil)
	return time.Until(deadline) <= 0
}
`)},
		"testfactory/test_factory.go": &fstest.MapFile{Data: []byte(`package testfactory
type JobState string
type JobOpts struct {
	State *JobState
}
`)},
		"slogtest/slog_test_handler.go": &fstest.MapFile{Data: []byte(`package slogtest
import (
	"context"
	"log/slog"
)
type slogTestHandler struct{}
func (h *slogTestHandler) Handle(ctx context.Context, rec slog.Record) error { return nil }
`)},
		"testutil/db.go": &fstest.MapFile{Data: []byte(`package testutil
import "time"
func ExpireAt() time.Time { return time.Now().Add(time.Minute) }
`)},
		"mocks/handler.go": &fstest.MapFile{Data: []byte(`package mocks
import "net/http"
func HandleMocked(w http.ResponseWriter, r *http.Request) {}
`)},
		"fakes/handler.go": &fstest.MapFile{Data: []byte(`package fakes
import "net/http"
func HandleFaked(w http.ResponseWriter, r *http.Request) {}
`)},
		"e2e/runner.go": &fstest.MapFile{Data: []byte(`package e2e
import "time"
func CheckTimeout() int64 { return time.Now().Unix() }
`)},
		"tests/helper.go": &fstest.MapFile{Data: []byte(`package tests
import "time"
func HelperClock() int64 { return time.Now().Unix() }
`)},
		"tests/schema.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE test_only (id TEXT PRIMARY KEY, bal INT CHECK (bal >= 0));`)},
		"tests/conflict_test.go": &fstest.MapFile{Data: []byte(`package tests
import (
	"net/http"
	"testing"
)
func TestDuplicateJobConflict(t *testing.T) {
	if http.StatusConflict != 409 {
		t.Fatal("duplicate conflict")
	}
}
`)},
		"src/app.ts": &fstest.MapFile{Data: []byte(`import express from "express";
const app = express();
app.post("/v1/jobs", handleJob);
app.post("/v1/mock", MockHandler);
`)},
		"src/client.mock.ts": &fstest.MapFile{Data: []byte(`import express from "express";
const app = express();
app.post("/v1/ignored-mock", () => {});
const now = Date.now() + 1000;
`)},
	}

	rep, err := ScanRepoFS(fsys, "acme/queue")
	if err != nil {
		t.Fatalf("ScanRepoFS: %v", err)
	}

	if drv := driverNamesSet(rep.Drivers); drv["database/sql"] {
		t.Errorf("database/sql from riversharedtest/store_mock should not be in Drivers: %+v", rep.Drivers)
	}
	for _, d := range rep.Drivers {
		if d.Name == "river" && (d.Category != "queue" || d.Adapter != "kavach-river") {
			t.Errorf("unexpected river driver metadata: %+v", d)
		}
		if strings.Contains(strings.ToLower(d.Name), "kafka") || strings.Contains(strings.ToLower(d.Adapter), "kgo") {
			t.Errorf("river/pgx repo misclassified as kafka: %+v", d)
		}
	}

	gotHandlers := map[string]HandlerSite{}
	for _, h := range rep.Handlers {
		gotHandlers[h.Name] = h
		for _, badDir := range []string{"riversharedtest/", "testfactory/", "slogtest/", "testutil/", "mocks/", "fakes/", "e2e/", "tests/"} {
			if strings.Contains(h.File, badDir) {
				t.Errorf("test-helper directory handler leaked into DoctorReport.Handlers: %+v", h)
			}
		}
		for _, badFile := range []string{"test_handler_helpers.go", "store_mock.go", "mock_repo.go", "queue_fake.go", "client.mock.ts"} {
			if strings.HasSuffix(h.File, badFile) {
				t.Errorf("test-helper file handler leaked into DoctorReport.Handlers: %+v", h)
			}
		}
		lowerName := strings.ToLower(h.Name)
		for _, badSym := range []string{"testhandler", "mockhandler", "fakehandler", "slogtest"} {
			if strings.Contains(lowerName, badSym) {
				t.Errorf("test handler symbol %q leaked into DoctorReport.Handlers: %+v", h.Name, h)
			}
		}
	}
	if _, ok := gotHandlers["HandleWebhook"]; !ok {
		t.Errorf("expected production HandleWebhook in Handlers, got %+v", rep.Handlers)
	}
	if proc, ok := gotHandlers["ProcessJob"]; !ok {
		t.Errorf("expected production ProcessJob in Handlers, got %+v", rep.Handlers)
	} else if proc.Kind == "kafka" {
		t.Errorf("ProcessJob without Kafka imports should not be Kind=kafka, got %+v", proc)
	}
	if _, ok := gotHandlers["handleJob"]; !ok {
		t.Errorf("expected production TS handleJob in Handlers, got %+v", rep.Handlers)
	}

	// ScanRulesFS with all kinds (including RuleKindTests) must still exclude test-helper
	// directories and helper files from production rules, while harvesting real *_test.go cases.
	rulesAll, err := ScanRulesFS(fsys, nil)
	if err != nil {
		t.Fatalf("ScanRulesFS(nil): %v", err)
	}
	for _, f := range rulesAll.Findings {
		for _, excluded := range []string{
			"riversharedtest/", "testfactory/", "slogtest/", "testutil/",
			"mocks/", "fakes/", "e2e/", "test_handler_helpers.go",
			"store_mock.go", "mock_repo.go", "queue_fake.go",
			"client.mock.ts", "tests/helper.go", "tests/schema.sql",
		} {
			if strings.Contains(f.File, excluded) {
				t.Errorf("excluded test-helper %q leaked into ScanRulesFS findings: %+v", excluded, f)
			}
		}
	}
	if !hasFinding(rulesAll, RuleKindTests, "tests/conflict_test.go", "TestDuplicateJobConflict") {
		t.Errorf("expected RuleKindTests finding from tests/conflict_test.go when tests kind is active, got %+v", rulesAll.Findings)
	}

	// Production-only rule scan (without RuleKindTests) must also skip tests/ completely.
	rulesProd, err := ScanRulesFS(fsys, []string{RuleKindSchema, RuleKindState, RuleKindWrites, RuleKindClock, RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRulesFS(prod): %v", err)
	}
	for _, f := range rulesProd.Findings {
		if strings.Contains(f.File, "tests/") {
			t.Errorf("tests/ should be excluded when RuleKindTests is not requested: %+v", f)
		}
	}
}

func TestRiverPrecisionStateFiltersSQLFixturesAndQueueHandlers(t *testing.T) {
	fsys := fstest.MapFS{
		"go.mod": &fstest.MapFile{Data: []byte(`module github.com/riverqueue/river

go 1.24

require (
	github.com/jackc/pgx/v5 v5.7.1
	github.com/riverqueue/river/riverdriver v0.14.0
)
`)},
		"error.go": &fstest.MapFile{Data: []byte(`package river
import "github.com/riverqueue/river/rivertype"
func JobCancel(err error) error {
	return rivertype.JobCancel(err)
}
`)},
		"client.go": &fstest.MapFile{Data: []byte(`package river
import "context"
type Client struct{}
func (c *Client) Insert(ctx context.Context) error {
	return c.insertMany(ctx)
}
func (c *Client) JobGet(ctx context.Context, id int64) error {
	return c.getJob(ctx, id)
}
func (c *Client) insertMany(ctx context.Context) error { return nil }
func (c *Client) getJob(ctx context.Context, id int64) error { return nil }
`)},
		"internal/jobcompleter/job_completer.go": &fstest.MapFile{Data: []byte(`package jobcompleter
import (
	"context"
	"sync"
)
type JobState string
type BatchCompleter struct {
	setStateParamsMu sync.RWMutex
	JobState         JobState
}
func (c *BatchCompleter) JobSetStateIfRunning(ctx context.Context) error {
	return c.handleBatch(ctx)
}
func (c *BatchCompleter) handleBatch(ctx context.Context) error { return nil }
`)},
		"job_list_params.go": &fstest.MapFile{Data: []byte(`package river
import (
	"context"
	"sync"
	"sync/atomic"
)
type JobListParams struct {
	States        []string
	overrodeState bool
	stateMu       sync.Mutex
	stateFlag     atomic.Bool
	stateCh       chan struct{}
	onState       func()
	stateCancel   context.CancelFunc
}
`)},
		"producer.go": &fstest.MapFile{Data: []byte(`package river
type producerTestSignals struct {
	ReportedProducerStatus testsignal.TestSignal[struct{}]
	ReportedQueueStatus    testsignal.TestSignal[struct{}]
}
`)},
		"rivermigrate/migration/commit_required/001_first.up.sql": &fstest.MapFile{Data: []byte(`-- create a foobar enum with values foo, bar:
CREATE TYPE /* TEMPLATE: schema */foobar AS ENUM ('foo', 'bar');
`)},
		"migrations/002_initial.up.sql": &fstest.MapFile{Data: []byte(`CREATE TYPE river_job_state AS ENUM ('available', 'running', 'completed');
`)},
	}

	rep, err := ScanRepoFS(fsys, "riverqueue/river")
	if err != nil {
		t.Fatalf("ScanRepoFS: %v", err)
	}
	handlerByName := map[string]HandlerSite{}
	for _, h := range rep.Handlers {
		handlerByName[h.Name] = h
		if h.File == "error.go" {
			t.Errorf("error.go helper should not be detected as handler: %+v", h)
		}
		if strings.Contains(h.Name, "JobGet") {
			t.Errorf("read-only JobGet should not be detected as handler: %+v", h)
		}
		if h.Kind == "kafka" {
			t.Errorf("river handler should never be classified as kafka: %+v", h)
		}
	}
	if _, ok := handlerByName["Client.Insert"]; !ok {
		t.Errorf("expected Client.Insert in DoctorReport.Handlers, got %+v", rep.Handlers)
	}
	if _, ok := handlerByName["BatchCompleter.JobSetStateIfRunning"]; !ok {
		t.Errorf("expected BatchCompleter.JobSetStateIfRunning in DoctorReport.Handlers, got %+v", rep.Handlers)
	}

	rules, err := ScanRulesFS(fsys, nil)
	if err != nil {
		t.Fatalf("ScanRulesFS: %v", err)
	}
	for _, f := range rules.Findings {
		for _, bad := range []string{
			"setStateParamsMu", "overrodeState", "stateMu", "stateFlag",
			"stateCh", "onState", "stateCancel", "ReportedProducerStatus",
			"ReportedQueueStatus", "foobar",
		} {
			if strings.Contains(f.Summary, bad) || strings.Contains(f.Quote, bad) {
				t.Errorf("non-state/placeholder finding %q leaked into ScanRulesFS: %+v", bad, f)
			}
		}
		if strings.Contains(f.File, "rivermigrate/migration/commit_required/") {
			t.Errorf("test-only migration fixture leaked into ScanRulesFS: %+v", f)
		}
	}
	if !hasFinding(rules, RuleKindState, "job_completer.go", "JobState") {
		t.Errorf("expected real JobState finding in job_completer.go, got %+v", rules.Findings)
	}
	if !hasFinding(rules, RuleKindState, "job_list_params.go", "States") {
		t.Errorf("expected real States finding in job_list_params.go, got %+v", rules.Findings)
	}
	if !hasFinding(rules, RuleKindState, "002_initial.up.sql", "river_job_state") {
		t.Errorf("expected real river_job_state SQL enum finding, got %+v", rules.Findings)
	}
}
