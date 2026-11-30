package onboard

import (
	"path/filepath"
	"strings"
	"testing"
)

func assertValidFindings(t *testing.T, rep *RulesScanReport) {
	t.Helper()
	if rep == nil {
		t.Fatal("expected non-nil RulesScanReport")
	}
	if rep.Findings == nil {
		t.Fatal("expected non-nil Findings slice")
	}
	for i, f := range rep.Findings {
		if f.Kind == "" {
			t.Errorf("finding[%d]: empty Kind", i)
		}
		if f.File == "" {
			t.Errorf("finding[%d]: empty File", i)
		}
		if f.Line <= 0 {
			t.Errorf("finding[%d] (%s:%s): invalid Line=%d", i, f.File, f.Kind, f.Line)
		}
		switch f.Confidence {
		case ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
		default:
			t.Errorf("finding[%d] (%s:%d): invalid Confidence %q", i, f.File, f.Line, f.Confidence)
		}
		if strings.TrimSpace(f.Summary) == "" {
			t.Errorf("finding[%d] (%s:%d): empty Summary", i, f.File, f.Line)
		}
		if strings.TrimSpace(f.Quote) == "" {
			t.Errorf("finding[%d] (%s:%d): empty Quote", i, f.File, f.Line)
		}
		if strings.TrimSpace(f.SuggestedRule) == "" {
			t.Errorf("finding[%d] (%s:%d): empty SuggestedRule", i, f.File, f.Line)
		}
	}
}

func hasFinding(rep *RulesScanReport, kind, fileSubstr, summarySubstr string) bool {
	for _, f := range rep.Findings {
		if kind != "" && f.Kind != kind {
			continue
		}
		if fileSubstr != "" && !strings.Contains(f.File, fileSubstr) {
			continue
		}
		if summarySubstr != "" && !strings.Contains(strings.ToLower(f.Summary), strings.ToLower(summarySubstr)) &&
			!strings.Contains(strings.ToLower(f.Quote), strings.ToLower(summarySubstr)) {
			continue
		}
		return true
	}
	return false
}

func TestScanRulesGoASTAndClockHazards(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "internal/orders/handler.go", `package orders

import (
	"database/sql"
	"log"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-chi/chi/v5"
	"github.com/labstack/echo/v4"
)

// CreateOrder must never charge the same idempotency key twice.
type OrderStatus string

const (
	StatusPending OrderStatus = "pending"
	StatusPaid    OrderStatus = "paid"
)

var validTransitions = map[OrderStatus][]OrderStatus{
	StatusPending: {StatusPaid},
}

type Order struct {
	ID        string      `+"`"+`gorm:"uniqueIndex"`+"`"+`
	Amount    int64       `+"`"+`gorm:"check:amount >= 0"`+"`"+`
	Status    OrderStatus
	CreatedAt time.Time
}

func RegisterRoutes(mux *http.ServeMux, g *gin.Engine, c chi.Router, e *echo.Echo) {
	mux.HandleFunc("POST /v1/orders", handleCreate)
	g.PUT("/v1/orders/:id", handleUpdate)
	c.Patch("/v1/orders/{id}", handlePatch)
	e.DELETE("/v1/orders/:id", handleDelete)
}

func handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		return
	}
	idem := r.Header.Get("Idempotency-Key")
	if idem == "" {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}

	// Mere logging timestamps MUST NOT be flagged as clock hazards.
	log.Printf("creating order at %s", time.Now())
	slog.Info("order request", "ts", time.Now().Format(time.RFC3339))
	rec := Order{CreatedAt: time.Now()}
	_ = rec

	// Real wall-clock hazards:
	nowSec := time.Now().Unix()
	expiry := nowSec + 30
	_ = expiry
	elapsed := time.Now().Sub(rec.CreatedAt)
	_ = elapsed
	leaseDeadline := time.Now().Add(15 * time.Second)
	if time.Until(leaseDeadline) <= 0 {
		w.WriteHeader(http.StatusConflict)
		return
	}

	switch rec.Status {
	case StatusPending:
	}

	var db *sql.DB
	_, _ = db.Exec("INSERT INTO orders (id) VALUES ($1) ON CONFLICT (id) DO NOTHING", idem)
	_, _ = db.Exec("SELECT * FROM leases WHERE expires_at < NOW() FOR UPDATE")
}
`)

	writeFixtureFile(t, dir, "internal/orders/handler_test.go", `package orders

import (
	"net/http"
	"testing"
)

func TestCreateOrderDuplicateConflict(t *testing.T) {
	code := http.StatusConflict
	if code != 409 {
		t.Fatal("expected 409")
	}
	var err error
	if err == nil {
		t.Fatal("expected duplicate conflict error")
	}
}
`)

	rep, err := ScanRules(dir, nil)
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	// Schema
	if !hasFinding(rep, RuleKindSchema, "handler.go", "unique") {
		t.Errorf("expected GORM unique schema finding")
	}
	if !hasFinding(rep, RuleKindSchema, "handler.go", "check") {
		t.Errorf("expected GORM check schema finding")
	}

	// State
	if !hasFinding(rep, RuleKindState, "handler.go", "OrderStatus") {
		t.Errorf("expected OrderStatus state enum finding")
	}
	if !hasFinding(rep, RuleKindState, "handler.go", "validTransitions") {
		t.Errorf("expected validTransitions state finding")
	}
	if !hasFinding(rep, RuleKindState, "handler.go", "switch") {
		t.Errorf("expected state switch finding")
	}

	// API routes across net/http, gin, chi, echo
	for _, route := range []string{"POST /v1/orders", "PUT /v1/orders/:id", "PATCH /v1/orders/{id}", "DELETE /v1/orders/:id"} {
		if !hasFinding(rep, RuleKindAPI, "handler.go", route) {
			t.Errorf("expected API write route finding for %s", route)
		}
	}

	// Writes
	if !hasFinding(rep, RuleKindWrites, "handler.go", "Idempotency-Key") {
		t.Errorf("expected Idempotency-Key writes finding")
	}
	if !hasFinding(rep, RuleKindWrites, "handler.go", "StatusConflict") {
		t.Errorf("expected StatusConflict writes finding")
	}
	if !hasFinding(rep, RuleKindWrites, "handler.go", "StatusUnprocessableEntity") {
		t.Errorf("expected StatusUnprocessableEntity writes finding")
	}
	if !hasFinding(rep, RuleKindWrites, "handler.go", "ON CONFLICT") {
		t.Errorf("expected ON CONFLICT writes finding")
	}
	if !hasFinding(rep, RuleKindWrites, "handler.go", "FOR UPDATE") {
		t.Errorf("expected FOR UPDATE writes finding")
	}

	// Docs
	if !hasFinding(rep, RuleKindDocs, "handler.go", "never") {
		t.Errorf("expected Go comment promise finding")
	}

	// Tests
	if !hasFinding(rep, RuleKindTests, "handler_test.go", "TestCreateOrderDuplicateConflict") {
		t.Errorf("expected Go negative test name finding")
	}
	if !hasFinding(rep, RuleKindTests, "handler_test.go", "StatusConflict") {
		t.Errorf("expected Go conflict assertion finding")
	}

	// Clock hazards vs logging timestamps
	if !hasFinding(rep, RuleKindClock, "handler.go", "Unix") {
		t.Errorf("expected time.Now().Unix() clock hazard")
	}
	if !hasFinding(rep, RuleKindClock, "handler.go", "Sub") {
		t.Errorf("expected time.Now().Sub(...) clock hazard")
	}
	if !hasFinding(rep, RuleKindClock, "handler.go", "Add") {
		t.Errorf("expected time.Now().Add(...) lease deadline clock hazard")
	}
	if !hasFinding(rep, RuleKindClock, "handler.go", "Until") {
		t.Errorf("expected time.Until(...) clock hazard")
	}
	if !hasFinding(rep, RuleKindClock, "handler.go", "NOW()") {
		t.Errorf("expected embedded SQL NOW() comparison clock hazard")
	}
	for _, f := range rep.Findings {
		if f.Kind == RuleKindClock {
			if strings.Contains(f.Quote, "log.Printf") || strings.Contains(f.Quote, "slog.Info") || strings.Contains(f.Quote, "CreatedAt: time.Now()") {
				t.Errorf("mere logging/audit timestamp should NOT be flagged as clock hazard: %+v", f)
			}
		}
	}
}

func TestScanRulesTypeScriptAndTests(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "src/payments.ts", `import express from "express";

// Payments must be idempotent and never double-charge.
export enum PaymentStatus {
  Pending = "pending",
  Captured = "captured",
}

@Unique(["idempotencyKey"])
export class PaymentEntity {
  id!: string;
}

const app = express();
app.post("/v1/payments", async (req, res) => {
  const key = req.headers["idempotency-key"];
  const start = Date.now();
  console.log("starting at", new Date().toISOString());
  const elapsed = Date.now() - start;
  const expiresAt = Date.now() + 5000;
  if (elapsed < 0 || Date.now() > expiresAt) {
    return res.status(409).json({ error: "conflict" });
  }
  switch (req.body.status) {
    case PaymentStatus.Pending:
      break;
  }
  await db.query("INSERT INTO payments (id) VALUES ($1) ON CONFLICT (id) DO NOTHING", [key]);
});

fastify.route({ method: "PATCH", url: "/v1/payments/:id", handler: async () => {} });
`)

	writeFixtureFile(t, dir, "__tests__/payments.test.ts", `describe("payments", () => {
  it("rejects duplicate payment with 409 conflict", async () => {
    expect(res.status).toBe(409);
    await expect(charge()).rejects.toThrow("duplicate");
  });
});
`)

	rep, err := ScanRules(dir, nil)
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	if !hasFinding(rep, RuleKindSchema, "payments.ts", "schema") {
		t.Errorf("expected TS schema @Unique finding")
	}
	if !hasFinding(rep, RuleKindState, "payments.ts", "PaymentStatus") {
		t.Errorf("expected TS PaymentStatus enum finding")
	}
	if !hasFinding(rep, RuleKindAPI, "payments.ts", "POST /v1/payments") {
		t.Errorf("expected express POST route finding")
	}
	if !hasFinding(rep, RuleKindAPI, "payments.ts", "PATCH") {
		t.Errorf("expected fastify PATCH route finding")
	}
	if !hasFinding(rep, RuleKindWrites, "payments.ts", "Idempotency") {
		t.Errorf("expected TS idempotency key finding")
	}
	if !hasFinding(rep, RuleKindWrites, "payments.ts", "409") {
		t.Errorf("expected TS 409 conflict response finding")
	}
	if !hasFinding(rep, RuleKindWrites, "payments.ts", "ON CONFLICT") {
		t.Errorf("expected TS SQL ON CONFLICT finding")
	}
	if !hasFinding(rep, RuleKindDocs, "payments.ts", "idempotent") {
		t.Errorf("expected TS comment promise finding")
	}
	if !hasFinding(rep, RuleKindClock, "payments.ts", "Date.now()") {
		t.Errorf("expected TS Date.now() hazard")
	}
	for _, f := range rep.Findings {
		if f.Kind == RuleKindClock && strings.Contains(f.Quote, "console.log") {
			t.Errorf("console.log timestamp should not be flagged as clock hazard: %+v", f)
		}
	}
	if !hasFinding(rep, RuleKindTests, "__tests__/payments.test.ts", "rejects duplicate") {
		t.Errorf("expected __tests__/payments.test.ts to be scanned for tests findings")
	}
}

func TestScanRulesRustPythonRuby(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "src/lease.rs", `use std::time::SystemTime;
use axum::{Router, routing::post, http::StatusCode};

// Leases must never overlap and acquire is atomic.
pub enum LeaseStatus {
    Held,
    Released,
}

pub fn router() -> Router {
    Router::new().route("/v1/leases", post(acquire_lease))
}

#[delete("/v1/leases/{id}")]
async fn release_lease() -> StatusCode {
    StatusCode::CONFLICT
}

pub fn check_lease(acquired_at: SystemTime) -> bool {
    tracing::info!(ts = ?SystemTime::now());
    let elapsed = SystemTime::now().duration_since(acquired_at).unwrap();
    elapsed.as_secs() > 10
}

#[cfg(test)]
mod tests {
    #[test]
    fn test_reject_expired_lease() {
        assert_eq!(StatusCode::CONFLICT, 409);
    }
}
`)

	writeFixtureFile(t, dir, "app/routes.py", `from enum import Enum
from datetime import datetime
import time, logging

class TransferState(str, Enum):
    INIT = "init"
    SETTLED = "settled"

class TransferModel:
    __table_args__ = (UniqueConstraint("idempotency_key"), CheckConstraint("amount > 0"))

@app.post("/v1/transfers")
def create_transfer(idempotency_key: str):
    logging.info("transfer at %s", datetime.now())
    if time.time() - start > 5.0:
        raise HTTPException(status_code=409)
`)

	writeFixtureFile(t, dir, "app/models/user.rb", `class User < ApplicationRecord
  validates :email, uniqueness: true
end
`)

	rep, err := ScanRules(dir, nil)
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	// Rust checks
	if !hasFinding(rep, RuleKindAPI, "lease.rs", "POST /v1/leases") {
		t.Errorf("expected Rust axum POST route finding")
	}
	if !hasFinding(rep, RuleKindAPI, "lease.rs", "DELETE /v1/leases/{id}") {
		t.Errorf("expected Rust actix DELETE route finding")
	}
	if !hasFinding(rep, RuleKindState, "lease.rs", "LeaseStatus") {
		t.Errorf("expected Rust LeaseStatus enum finding")
	}
	if !hasFinding(rep, RuleKindWrites, "lease.rs", "CONFLICT") {
		t.Errorf("expected Rust StatusCode::CONFLICT finding")
	}
	if !hasFinding(rep, RuleKindClock, "lease.rs", "SystemTime::now()") {
		t.Errorf("expected Rust SystemTime::now() clock hazard")
	}
	for _, f := range rep.Findings {
		if f.Kind == RuleKindClock && strings.Contains(f.Quote, "tracing::info") {
			t.Errorf("tracing::info timestamp should not be flagged as clock hazard: %+v", f)
		}
	}
	if !hasFinding(rep, RuleKindTests, "lease.rs", "test_reject_expired_lease") {
		t.Errorf("expected Rust #[cfg(test)] negative test finding")
	}

	// Python checks
	if !hasFinding(rep, RuleKindAPI, "routes.py", "POST /v1/transfers") {
		t.Errorf("expected FastAPI POST route finding")
	}
	if !hasFinding(rep, RuleKindSchema, "routes.py", "UniqueConstraint") {
		t.Errorf("expected Python UniqueConstraint schema finding")
	}
	if !hasFinding(rep, RuleKindState, "routes.py", "TransferState") {
		t.Errorf("expected Python TransferState enum finding")
	}
	if !hasFinding(rep, RuleKindWrites, "routes.py", "409") {
		t.Errorf("expected Python 409 conflict finding")
	}
	if !hasFinding(rep, RuleKindClock, "routes.py", "time.time()") {
		t.Errorf("expected Python time.time() clock hazard")
	}
	for _, f := range rep.Findings {
		if f.Kind == RuleKindClock && strings.Contains(f.Quote, "logging.info") {
			t.Errorf("logging.info timestamp should not be flagged as clock hazard: %+v", f)
		}
	}

	// Ruby checks
	if !hasFinding(rep, RuleKindSchema, "user.rb", "uniqueness") {
		t.Errorf("expected Ruby validates uniqueness finding")
	}
}

func TestScanRulesSQLOpenAPIProtoMarkdownAndSkips(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "migrations/001_init.sql", `-- Balance must never go negative.
CREATE TYPE subscription_status AS ENUM ('trial', 'active', 'canceled');

CREATE TABLE accounts (
    id UUID PRIMARY KEY,
    balance BIGINT NOT NULL CHECK (balance >= 0),
    email TEXT UNIQUE,
    org_id UUID REFERENCES orgs(id),
    status subscription_status NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX idx_one_active_sub
    ON subscriptions (account_id)
    WHERE status = 'active';

SELECT * FROM leases WHERE expires_at < NOW();
UPDATE accounts SET updated_at = NOW() WHERE id = $1;
`)

	writeFixtureFile(t, dir, "api/openapi.yaml", `openapi: 3.0.3
info:
  title: Billing API
  version: 1.0.0
paths:
  /v1/charges:
    post:
      summary: Create a charge (idempotent via header)
      parameters:
        - name: Idempotency-Key
          in: header
      responses:
        '409':
          description: Duplicate charge conflict
        '422':
          description: Validation error
components:
  schemas:
    Charge:
      properties:
        status:
          type: string
          enum: [pending, succeeded, failed]
        tags:
          type: array
          uniqueItems: true
`)

	writeFixtureFile(t, dir, "api/openapi.json", `{
  "openapi": "3.0.0",
  "paths": {
    "/v1/refunds": {
      "put": {
        "description": "Refunds are at most once.",
        "responses": {
          "409": { "description": "Conflict" }
        }
      }
    }
  }
}`)

	// Non-OpenAPI json should not yield API findings.
	writeFixtureFile(t, dir, "package.json", `{"name": "billing", "dependencies": {"express": "4.0.0"}}`)

	writeFixtureFile(t, dir, "proto/ledger.proto", `syntax = "proto3";
// Transfers are executed exactly once.
enum TransferStatus {
  TRANSFER_STATUS_UNSPECIFIED = 0;
}
service LedgerService {
  rpc CommitTransfer (CommitRequest) returns (CommitResponse);
}
`)

	writeFixtureFile(t, dir, "SPEC.md", `# Ledger Guarantees
- Balances must never become negative.
- Webhook processing is idempotent and atomic.
- Requests are processed at most once; callers must not bypass locks.

`+"```go\n// never inside a code fence should be ignored\n```"+`
`)

	// Ignored directories must be skipped completely.
	writeFixtureFile(t, dir, ".git/ignored.sql", "CREATE TABLE bad (x INT CHECK (x > 0));")
	writeFixtureFile(t, dir, "node_modules/pkg/index.ts", "app.post('/ignored', () => {});")
	writeFixtureFile(t, dir, "vendor/lib/lib.go", "package lib\nimport \"time\"\nvar _ = time.Now().Unix()\n")
	writeFixtureFile(t, dir, "dist/bundle.js", "Date.now() - 1")
	writeFixtureFile(t, dir, "build/out.sql", "SELECT * FROM x WHERE t < NOW();")
	writeFixtureFile(t, dir, "target/debug/x.rs", "SystemTime::now().elapsed()")
	writeFixtureFile(t, dir, ".kavach/notes.md", "must never appear")

	rep, err := ScanRules(dir, []string{"all"})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	// Ensure skipped dirs produced zero findings.
	for _, f := range rep.Findings {
		for _, skipped := range []string{".git/", "node_modules/", "vendor/", "dist/", "build/", "target/", ".kavach/"} {
			if strings.HasPrefix(f.File, skipped) || strings.Contains(f.File, "/"+skipped) {
				t.Errorf("finding leaked from skipped dir %s: %+v", skipped, f)
			}
		}
	}

	// SQL assertions
	if !hasFinding(rep, RuleKindSchema, "001_init.sql", "partial unique index") {
		t.Errorf("expected SQL partial unique index finding")
	}
	if !hasFinding(rep, RuleKindSchema, "001_init.sql", "CHECK") {
		t.Errorf("expected SQL CHECK constraint finding")
	}
	if !hasFinding(rep, RuleKindSchema, "001_init.sql", "UNIQUE constraint") {
		t.Errorf("expected SQL UNIQUE constraint finding")
	}
	if !hasFinding(rep, RuleKindSchema, "001_init.sql", "foreign key") {
		t.Errorf("expected SQL FOREIGN KEY/REFERENCES finding")
	}
	if !hasFinding(rep, RuleKindState, "001_init.sql", "subscription_status") {
		t.Errorf("expected SQL CREATE TYPE AS ENUM finding")
	}
	if !hasFinding(rep, RuleKindClock, "001_init.sql", "expires_at < NOW()") {
		t.Errorf("expected SQL WHERE expires_at < NOW() clock hazard")
	}
	for _, f := range rep.Findings {
		if f.Kind == RuleKindClock && f.File == "migrations/001_init.sql" {
			if strings.Contains(f.Quote, "DEFAULT NOW()") || strings.Contains(f.Quote, "updated_at = NOW()") {
				t.Errorf("SQL DEFAULT NOW() / updated_at = NOW() must not be flagged as clock hazard: %+v", f)
			}
		}
	}

	// OpenAPI YAML & JSON
	if !hasFinding(rep, RuleKindAPI, "openapi.yaml", "POST /v1/charges") {
		t.Errorf("expected OpenAPI YAML POST route finding")
	}
	if !hasFinding(rep, RuleKindWrites, "openapi.yaml", "409") {
		t.Errorf("expected OpenAPI YAML 409 finding")
	}
	if !hasFinding(rep, RuleKindWrites, "openapi.yaml", "Idempotency-Key") {
		t.Errorf("expected OpenAPI YAML Idempotency-Key finding")
	}
	if !hasFinding(rep, RuleKindState, "openapi.yaml", "enum") {
		t.Errorf("expected OpenAPI YAML state enum finding")
	}
	if !hasFinding(rep, RuleKindSchema, "openapi.yaml", "uniqueItems") {
		t.Errorf("expected OpenAPI YAML uniqueItems finding")
	}
	if !hasFinding(rep, RuleKindAPI, "openapi.json", "PUT /v1/refunds") {
		t.Errorf("expected OpenAPI JSON PUT route finding")
	}
	if !hasFinding(rep, RuleKindWrites, "openapi.json", "409") {
		t.Errorf("expected OpenAPI JSON 409 finding")
	}
	if !hasFinding(rep, RuleKindDocs, "openapi.json", "at most once") {
		t.Errorf("expected OpenAPI JSON docs promise finding")
	}

	// Protobuf
	if !hasFinding(rep, RuleKindAPI, "ledger.proto", "LedgerService.CommitTransfer") {
		t.Errorf("expected proto RPC finding")
	}
	if !hasFinding(rep, RuleKindState, "ledger.proto", "TransferStatus") {
		t.Errorf("expected proto enum finding")
	}
	if !hasFinding(rep, RuleKindDocs, "ledger.proto", "exactly once") {
		t.Errorf("expected proto comment promise finding")
	}

	// Markdown
	if !hasFinding(rep, RuleKindDocs, "SPEC.md", "never") {
		t.Errorf("expected Markdown never promise finding")
	}
	if !hasFinding(rep, RuleKindDocs, "SPEC.md", "idempotent") {
		t.Errorf("expected Markdown idempotent promise finding")
	}
	for _, f := range rep.Findings {
		if f.File == "SPEC.md" && strings.Contains(f.Quote, "code fence") {
			t.Errorf("fenced code block in Markdown should be ignored: %+v", f)
		}
	}
}

func TestScanRulesKindFilteringAndErrors(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "main.go", `package main
import "time"
func f() int64 { return time.Now().Unix() }
`)
	writeFixtureFile(t, dir, "schema.sql", `CREATE TABLE t (x INT CHECK (x >= 0));`)

	rep, err := ScanRules(dir, []string{"clock"})
	if err != nil {
		t.Fatalf("ScanRules clock only: %v", err)
	}
	if len(rep.Kinds) != 1 || rep.Kinds[0] != RuleKindClock {
		t.Fatalf("unexpected Kinds: %v", rep.Kinds)
	}
	if len(rep.Findings) == 0 {
		t.Fatalf("expected clock finding")
	}
	for _, f := range rep.Findings {
		if f.Kind != RuleKindClock {
			t.Errorf("unexpected kind %q when filtering to clock", f.Kind)
		}
	}

	if _, err := ScanRules(dir, []string{"unknown_kind"}); err == nil {
		t.Fatalf("expected error for unknown kind")
	}
	if _, err := ScanRules(filepath.Join(dir, "does-not-exist"), nil); err == nil {
		t.Fatalf("expected error for missing directory")
	}
}

func TestScanRulesClockFalsePositiveGuards(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "cache.go", `package cache
import (
	"log/slog"
	"time"
)

func load(logger *slog.Logger) {
	start := time.Now()
	duration := time.Since(start)
	logger.Info("done", slog.Int64("duration_ms", duration.Milliseconds()))
}
`)

	writeFixtureFile(t, dir, "auth.rs", `use std::time::Instant;

pub fn check(expiry: Instant) -> bool {
	if Instant::now() >= expiry {
		return false;
	}
	true
}

pub fn sql_check() -> &'static str {
	"SELECT * FROM leases WHERE expires_at < NOW()"
}
`)

	rep, err := ScanRules(dir, []string{RuleKindClock})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	for _, f := range rep.Findings {
		if f.File == "cache.go" {
			t.Errorf("telemetry time.Since(start) should not be flagged as clock hazard: %+v", f)
		}
		if f.File == "auth.rs" && strings.Contains(f.Quote, "Instant::now()") {
			t.Errorf("Instant::now() should not be flagged as SQL NOW() hazard: %+v", f)
		}
	}
	if !hasFinding(rep, RuleKindClock, "auth.rs", "expires_at < NOW()") {
		t.Errorf("expected real embedded SQL NOW() comparison in auth.rs to still be flagged, got %+v", rep.Findings)
	}
}
