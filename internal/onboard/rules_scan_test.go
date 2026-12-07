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

func hasRuleFinding(rep *RulesScanReport, kind, ruleID, fileSubstr string) *RuleFinding {
	for i := range rep.Findings {
		f := &rep.Findings[i]
		if kind != "" && f.Kind != kind {
			continue
		}
		if ruleID != "" && f.RuleID != ruleID {
			continue
		}
		if fileSubstr != "" && !strings.Contains(f.File, fileSubstr) {
			continue
		}
		return f
	}
	return nil
}

func TestScanRulesTransportDefaultEnabledAndFilter(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "consumer.go", `package kafka
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func process(ctx context.Context, cl *kgo.Client, records []*kgo.Record) {
	var ok []*kgo.Record
	for _, r := range records {
		if r == nil {
			continue
		}
		if err := handle(r); err != nil {
			continue
		}
		ok = append(ok, r)
	}
	if len(ok) != len(records) && len(ok) == 0 {
		return
	}
	_ = cl.CommitRecords(ctx, ok...)
}
func handle(*kgo.Record) error { return nil }
`)

	// Default (nil kinds) MUST include transport.
	rep, err := ScanRules(dir, nil)
	if err != nil {
		t.Fatalf("ScanRules default: %v", err)
	}
	assertValidFindings(t, rep)
	foundTransportKind := false
	for _, k := range rep.Kinds {
		if k == RuleKindTransport {
			foundTransportKind = true
		}
	}
	if !foundTransportKind {
		t.Fatalf("expected default ScanRules kinds to include %q, got %v", RuleKindTransport, rep.Kinds)
	}
	if hasRuleFinding(rep, RuleKindTransport, RuleIDCommitWithoutCursorRewind, "consumer.go") == nil {
		t.Fatalf("expected default scan to report %s, got %+v", RuleIDCommitWithoutCursorRewind, rep.Findings)
	}

	// Filtering to transport only MUST return only transport findings.
	repOnly, err := ScanRules(dir, []string{RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRules transport only: %v", err)
	}
	if len(repOnly.Kinds) != 1 || repOnly.Kinds[0] != RuleKindTransport {
		t.Fatalf("unexpected Kinds: %v", repOnly.Kinds)
	}
	for _, f := range repOnly.Findings {
		if f.Kind != RuleKindTransport {
			t.Errorf("unexpected kind %q when filtering to transport", f.Kind)
		}
	}
}

func TestScanRulesCommitWithoutCursorRewindGoLagoAndLibraries(t *testing.T) {
	dir := t.TempDir()

	// 1. Lago pre-#894 pattern: findMaxCommitableRecord + CommitRecords without SetOffsets or PauseFetchPartitions -> MUST FLAG.
	writeFixtureFile(t, dir, "lago_pre894/consumer.go", `package kafka

import (
	"context"
	"log/slog"
	"github.com/twmb/franz-go/pkg/kgo"
)

type PartitionConsumer struct {
	client         *kgo.Client
	logger         *slog.Logger
	topic          string
	partition      int32
	records        chan []*kgo.Record
	quit           chan struct{}
	processRecords func(context.Context, []*kgo.Record) []*kgo.Record
}

func (pc *PartitionConsumer) consume(ctx context.Context) {
	for {
		select {
		case <-pc.quit:
			return
		case <-ctx.Done():
			return
		case records := <-pc.records:
			pc.processRecordsAndCommit(records)
		}
	}
}

func (pc *PartitionConsumer) processRecordsAndCommit(records []*kgo.Record) {
	ctx := context.Background()
	processedRecords := pc.processRecords(ctx, records)
	commitableRecords := records

	if len(processedRecords) != len(records) {
		record, ok := findMaxCommitableRecord(processedRecords, records)
		if !ok {
			pc.logger.Warn("no commitable record, skipping commit")
			return
		}
		commitableRecords = []*kgo.Record{record}
	}

	if err := pc.client.CommitRecords(ctx, commitableRecords...); err != nil {
		pc.logger.Error("commit error", "err", err)
	}
}

func findMaxCommitableRecord(processed []*kgo.Record, all []*kgo.Record) (*kgo.Record, bool) {
	return nil, false
}
`)

	// 2. Lago #894 pattern: PauseFetchPartitions + ResumeFetchPartitions + in-place retry loop -> MUST CLEANLY CLEAR.
	writeFixtureFile(t, dir, "lago_pr894/consumer.go", `package kafka

import (
	"context"
	"time"
	"github.com/twmb/franz-go/pkg/kgo"
)

type PartitionConsumer struct {
	client         *kgo.Client
	topic          string
	partition      int32
	quit           chan struct{}
	processRecords func(context.Context, []*kgo.Record) []*kgo.Record
}

func (pc *PartitionConsumer) processRecordsAndCommit(ctx context.Context, records []*kgo.Record) {
	paused := false
	defer func() {
		if paused {
			pc.client.ResumeFetchPartitions(map[string][]int32{pc.topic: {pc.partition}})
		}
	}()

	pending := records
	backoff := 100 * time.Millisecond
	for len(pending) > 0 {
		processed := pc.processRecords(ctx, pending)
		if len(processed) != len(pending) {
			if rec, ok := lastRecordBefore(processed, pending); ok {
				_ = pc.client.CommitRecords(ctx, rec)
			}
			if !paused {
				pc.client.PauseFetchPartitions(map[string][]int32{pc.topic: {pc.partition}})
				paused = true
			}
			select {
			case <-pc.quit:
				return
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}
		_ = pc.client.CommitRecords(ctx, pending...)
		return
	}
}

func lastRecordBefore(processed, all []*kgo.Record) (*kgo.Record, bool) { return nil, false }
`)

	// 3. Explicit SetOffsets cursor rewind in sibling package file -> MUST CLEANLY CLEAR.
	writeFixtureFile(t, dir, "franz_rewind/consumer.go", `package kafka
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func handleBatch(ctx context.Context, cl *kgo.Client, records []*kgo.Record) {
	var ok []*kgo.Record
	for _, r := range records {
		if err := process(r); err != nil {
			rewind(cl, r)
			break
		}
		ok = append(ok, r)
	}
	if len(ok) > 0 {
		_ = cl.CommitRecords(ctx, ok...)
	}
}
func process(*kgo.Record) error { return nil }
`)
	writeFixtureFile(t, dir, "franz_rewind/rewind.go", `package kafka
import "github.com/twmb/franz-go/pkg/kgo"
func rewind(cl *kgo.Client, r *kgo.Record) {
	cl.SetOffsets(map[string]map[int32]kgo.EpochOffset{r.Topic: {r.Partition: {Offset: r.Offset}}})
}
`)

	// 4. PauseFetchPartitions used ONLY for backpressure (no retry loop) -> MUST STILL FLAG.
	writeFixtureFile(t, dir, "pause_no_retry/consumer.go", `package kafka
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func poll(cl *kgo.Client, ch chan []*kgo.Record) {
	if len(ch) > 100 {
		cl.PauseFetchPartitions(map[string][]int32{"events": {0}})
	}
}
func processBatch(ctx context.Context, cl *kgo.Client, records []*kgo.Record) {
	var ok []*kgo.Record
	for _, r := range records {
		if err := doWork(r); err != nil {
			continue
		}
		ok = append(ok, r)
	}
	if len(ok) != len(records) && len(ok) == 0 {
		return
	}
	_ = cl.CommitRecords(ctx, ok...)
}
func doWork(*kgo.Record) error { return nil }
`)

	// 5. Go sarama vulnerable vs safe.
	writeFixtureFile(t, dir, "sarama_bad/consumer.go", `package saramabad
import "github.com/IBM/sarama"
func consume(sess sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for msg := range claim.Messages() {
		if err := handle(msg); err != nil {
			continue
		}
		sess.MarkMessage(msg, "")
	}
	return nil
}
func handle(*sarama.ConsumerMessage) error { return nil }
`)
	writeFixtureFile(t, dir, "sarama_ok/consumer.go", `package saramaok
import "github.com/IBM/sarama"
func consume(sess sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for msg := range claim.Messages() {
		if err := handle(msg); err != nil {
			sess.ResetOffset(msg.Topic, msg.Partition, msg.Offset, "")
			break
		}
		sess.MarkMessage(msg, "")
	}
	return nil
}
func handle(*sarama.ConsumerMessage) error { return nil }
`)

	// 6. Go kafka-go vulnerable vs safe.
	writeFixtureFile(t, dir, "kafkago_bad/consumer.go", `package kafkagobad
import (
	"context"
	"github.com/segmentio/kafka-go"
)
func consume(ctx context.Context, r *kafka.Reader, msgs []kafka.Message) {
	var ok []kafka.Message
	for _, m := range msgs {
		if err := handle(m); err != nil {
			continue
		}
		ok = append(ok, m)
	}
	if len(ok) > 0 {
		_ = r.CommitMessages(ctx, ok...)
	}
}
func handle(kafka.Message) error { return nil }
`)
	writeFixtureFile(t, dir, "kafkago_ok/consumer.go", `package kafkagook
import (
	"context"
	"github.com/segmentio/kafka-go"
)
func consume(ctx context.Context, r *kafka.Reader, msgs []kafka.Message) {
	var ok []kafka.Message
	for _, m := range msgs {
		if err := handle(m); err != nil {
			_ = r.SetOffset(m.Offset)
			break
		}
		ok = append(ok, m)
	}
	if len(ok) > 0 {
		_ = r.CommitMessages(ctx, ok...)
	}
}
func handle(kafka.Message) error { return nil }
`)

	// 7. Go nats.go vulnerable vs safe (NakWithDelay).
	writeFixtureFile(t, dir, "nats_bad/consumer.go", `package natsbad
import "github.com/nats-io/nats.go"
func consume(msgs []*nats.Msg) {
	for _, m := range msgs {
		if err := handle(m); err != nil {
			continue
		}
		_ = m.AckSync()
	}
}
func handle(*nats.Msg) error { return nil }
`)
	writeFixtureFile(t, dir, "nats_ok/consumer.go", `package natsok
import (
	"time"
	"github.com/nats-io/nats.go"
)
func consume(msgs []*nats.Msg) {
	for _, m := range msgs {
		if err := handle(m); err != nil {
			_ = m.NakWithDelay(time.Second)
			continue
		}
		_ = m.AckSync()
	}
}
func handle(*nats.Msg) error { return nil }
`)

	// 8. Negative guard: SQL tx.Commit() and DLQ-all-committed consumer MUST NOT flag.
	writeFixtureFile(t, dir, "sql_tx/repo.go", `package sqltx
import "database/sql"
func saveAll(tx *sql.Tx, items []string) error {
	for _, it := range items {
		if _, err := tx.Exec("INSERT INTO items VALUES ($1)", it); err != nil {
			continue
		}
	}
	return tx.Commit()
}
`)
	writeFixtureFile(t, dir, "dlq_all/consumer.go", `package dlqall
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func consumeAllWithDLQ(ctx context.Context, cl *kgo.Client, records []*kgo.Record) error {
	for _, r := range records {
		if err := handle(r); err != nil {
			sendDLQ(r)
		}
	}
	return cl.CommitRecords(ctx, records...)
}
func handle(*kgo.Record) error { return nil }
func sendDLQ(*kgo.Record)      {}
`)

	rep, err := ScanRules(dir, []string{RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	// Must flag:
	for _, wantFile := range []string{
		"lago_pre894/consumer.go",
		"pause_no_retry/consumer.go",
		"sarama_bad/consumer.go",
		"kafkago_bad/consumer.go",
		"nats_bad/consumer.go",
	} {
		f := hasRuleFinding(rep, RuleKindTransport, RuleIDCommitWithoutCursorRewind, wantFile)
		if f == nil {
			t.Errorf("expected %s finding in %s; got findings: %+v", RuleIDCommitWithoutCursorRewind, wantFile, rep.Findings)
			continue
		}
		if !strings.Contains(f.SuggestedRule, "offset_safety") ||
			!strings.Contains(f.SuggestedRule, "retry_containment: rewind_or_pause") ||
			!strings.Contains(f.SuggestedRule, "WrapCommitLoop") {
			t.Errorf("expected SuggestedRule to mention offset_safety, retry_containment: rewind_or_pause, and WrapCommitLoop; got %q", f.SuggestedRule)
		}
	}

	// Must cleanly clear:
	for _, cleanFile := range []string{
		"lago_pr894/consumer.go",
		"franz_rewind/consumer.go",
		"sarama_ok/consumer.go",
		"kafkago_ok/consumer.go",
		"nats_ok/consumer.go",
		"sql_tx/repo.go",
		"dlq_all/consumer.go",
	} {
		if f := hasRuleFinding(rep, RuleKindTransport, RuleIDCommitWithoutCursorRewind, cleanFile); f != nil {
			t.Errorf("expected NO %s finding in %s, but got: %+v", RuleIDCommitWithoutCursorRewind, cleanFile, f)
		}
	}
}

func TestScanRulesCommitWithoutCursorRewindRustTSPython(t *testing.T) {
	dir := t.TempDir()

	// Rust rdkafka: bad vs rewind vs pause+retry
	writeFixtureFile(t, dir, "rust/rdkafka_bad.rs", `use rdkafka::consumer::{Consumer, StreamConsumer, CommitMode};

async fn consume_batch(consumer: &StreamConsumer, batch: Vec<BorrowedMessage<'_>>) {
    for msg in batch {
        if let Err(_) = handle(&msg).await {
            continue;
        }
        let _ = consumer.commit_message(&msg, CommitMode::Async);
    }
}
`)
	writeFixtureFile(t, dir, "rust/rdkafka_seek.rs", `use rdkafka::consumer::{Consumer, StreamConsumer, CommitMode};

async fn consume_batch(consumer: &StreamConsumer, batch: Vec<BorrowedMessage<'_>>) {
    for msg in batch {
        if let Err(_) = handle(&msg).await {
            let _ = consumer.seek(msg.topic(), msg.partition(), Offset::Offset(msg.offset()), Duration::from_secs(5));
            break;
        }
        let _ = consumer.commit_message(&msg, CommitMode::Async);
    }
}
`)
	writeFixtureFile(t, dir, "rust/rdkafka_pause_retry.rs", `use rdkafka::consumer::{Consumer, StreamConsumer, CommitMode};

async fn consume_batch(consumer: &StreamConsumer, mut pending: Vec<BorrowedMessage<'_>>) {
    consumer.pause(&tpl).unwrap();
    loop {
        if pending.is_empty() {
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
        let _ = consumer.commit_consumer_state(CommitMode::Async);
    }
}
`)
	// Rust async-nats: bad vs nak
	writeFixtureFile(t, dir, "rust/nats_bad.rs", `use async_nats::jetstream;

async fn consume_nats(msgs: Vec<jetstream::Message>) {
    for msg in msgs {
        if let Err(_) = process(&msg).await {
            continue;
        }
        let _ = msg.ack().await;
    }
}
`)
	writeFixtureFile(t, dir, "rust/nats_ok.rs", `use async_nats::jetstream;

async fn consume_nats(msgs: Vec<jetstream::Message>) {
    for msg in msgs {
        if let Err(_) = process(&msg).await {
            let _ = msg.ack_with(jetstream::AckKind::Nak(None)).await;
            continue;
        }
        let _ = msg.ack().await;
    }
}
`)

	// TypeScript kafkajs: bad vs seek vs pause+retry
	writeFixtureFile(t, dir, "ts/kafkajs_bad.ts", `import { Kafka } from "kafkajs";

export async function startConsumer(consumer: any) {
  await consumer.run({
    eachBatch: async ({ batch, resolveOffset, commitOffsetsIfNecessary }) => {
      for (const msg of batch.messages) {
        try {
          await processMessage(msg);
        } catch (err) {
          continue;
        }
        resolveOffset(msg.offset);
      }
      await commitOffsetsIfNecessary();
    },
  });
}
`)
	writeFixtureFile(t, dir, "ts/kafkajs_seek.ts", `import { Kafka } from "kafkajs";

export async function startConsumer(consumer: any) {
  await consumer.run({
    eachBatch: async ({ batch, resolveOffset }) => {
      for (const msg of batch.messages) {
        try {
          await processMessage(msg);
        } catch (err) {
          consumer.seek({ topic: batch.topic, partition: batch.partition, offset: msg.offset });
          break;
        }
        resolveOffset(msg.offset);
      }
    },
  });
}
`)
	writeFixtureFile(t, dir, "ts/kafkajs_pause.ts", `import { Kafka } from "kafkajs";

export async function startConsumer(consumer: any) {
  await consumer.run({
    eachBatch: async ({ batch, resolveOffset }) => {
      let pending = [...batch.messages];
      consumer.pause([{ topic: batch.topic, partitions: [batch.partition] }]);
      while (pending.length > 0) {
        await sleep(100);
        pending = await retryPending(pending);
        resolveOffset(batch.lastOffset());
      }
    },
  });
}
`)

	// Python confluent-kafka & aiokafka: bad vs seek vs pause+retry vs SQLAlchemy session.commit
	writeFixtureFile(t, dir, "py/confluent_bad.py", `from confluent_kafka import Consumer

def consume_batch(consumer: Consumer, batch):
    processed = []
    for msg in batch:
        try:
            handle(msg)
        except Exception:
            continue
        processed.append(msg)
    if len(processed) != len(batch) and not processed:
        return
    consumer.commit(message=processed[-1])
`)
	writeFixtureFile(t, dir, "py/aiokafka_bad.py", `from aiokafka import AIOKafkaConsumer

async def consume_batch(consumer: AIOKafkaConsumer, msgs):
    for msg in msgs:
        try:
            await handle(msg)
        except RuntimeError:
            continue
        await consumer.commit()
`)
	writeFixtureFile(t, dir, "py/confluent_seek.py", `from confluent_kafka import Consumer, TopicPartition

def consume_batch(consumer: Consumer, batch):
    for msg in batch:
        try:
            handle(msg)
        except Exception:
            consumer.seek(TopicPartition(msg.topic(), msg.partition(), msg.offset()))
            break
        consumer.commit(message=msg)
`)
	writeFixtureFile(t, dir, "py/aiokafka_pause.py", `from aiokafka import AIOKafkaConsumer
import asyncio

async def consume_batch(consumer: AIOKafkaConsumer, pending):
    consumer.pause(*consumer.assignment())
    while pending:
        await asyncio.sleep(0.1)
        pending = await retry_pending(pending)
        await consumer.commit()
`)
	writeFixtureFile(t, dir, "py/sqlalchemy_ok.py", `def save_items(session, items):
    for item in items:
        try:
            session.add(item)
        except ValueError:
            continue
    session.commit()
`)

	rep, err := ScanRules(dir, []string{RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	for _, wantFile := range []string{
		"rust/rdkafka_bad.rs",
		"rust/nats_bad.rs",
		"ts/kafkajs_bad.ts",
		"py/confluent_bad.py",
		"py/aiokafka_bad.py",
	} {
		if f := hasRuleFinding(rep, RuleKindTransport, RuleIDCommitWithoutCursorRewind, wantFile); f == nil {
			t.Errorf("expected %s in %s; got findings: %+v", RuleIDCommitWithoutCursorRewind, wantFile, rep.Findings)
		}
	}

	for _, cleanFile := range []string{
		"rust/rdkafka_seek.rs",
		"rust/rdkafka_pause_retry.rs",
		"rust/nats_ok.rs",
		"ts/kafkajs_seek.ts",
		"ts/kafkajs_pause.ts",
		"py/confluent_seek.py",
		"py/aiokafka_pause.py",
		"py/sqlalchemy_ok.py",
	} {
		if f := hasRuleFinding(rep, RuleKindTransport, RuleIDCommitWithoutCursorRewind, cleanFile); f != nil {
			t.Errorf("expected NO %s in %s, got: %+v", RuleIDCommitWithoutCursorRewind, cleanFile, f)
		}
	}
}

func TestScanRulesAsyncEmitBeforeFallibleCall(t *testing.T) {
	dir := t.TempDir()

	// Go positive: Lago errgroup.Go + fire-and-forget go producer/nats/http before fallible calls.
	writeFixtureFile(t, dir, "go_bad/processor.go", `package processor

import (
	"context"
	"database/sql"
	"net/http"

	"golang.org/x/sync/errgroup"
)

type Result interface {
	Failure() bool
}

type Producer interface {
	ProduceEnrichedEvent(context.Context, string)
	Publish(context.Context, string) error
}

type RefreshSvc interface {
	FlagSubscriptionRefresh(context.Context, string) Result
}

func processEvent(ctx context.Context, prod Producer, refresh RefreshSvc, ev string) Result {
	g := errgroup.Group{}
	defer g.Wait()

	g.Go(func() error {
		prod.ProduceEnrichedEvent(ctx, ev)
		return nil
	})

	flagRes := refresh.FlagSubscriptionRefresh(ctx, ev)
	if flagRes.Failure() {
		return flagRes
	}
	return nil
}

func handleWebhook(ctx context.Context, db *sql.DB, natsProducer Producer, ev string) error {
	go natsProducer.Publish(ctx, ev)
	if _, err := db.ExecContext(ctx, "INSERT INTO events VALUES ($1)", ev); err != nil {
		return err
	}
	return nil
}

func notifyHTTP(ctx context.Context, db *sql.DB, httpClient *http.Client, req *http.Request) error {
	go httpClient.Do(req)
	if _, err := db.ExecContext(ctx, "UPDATE orders SET notified = true"); err != nil {
		return err
	}
	return nil
}
`)

	// Go negative: emit after fallible calls, logging goroutine, mutually exclusive if/else, shutdown errgroup.
	writeFixtureFile(t, dir, "go_ok/processor.go", `package processorok

import (
	"context"
	"database/sql"
	"log/slog"

	"golang.org/x/sync/errgroup"
)

type Producer interface {
	ProduceEnrichedEvent(context.Context, string)
}

func safeAfterDB(ctx context.Context, db *sql.DB, prod Producer, ev string) error {
	if _, err := db.ExecContext(ctx, "INSERT INTO events VALUES ($1)", ev); err != nil {
		return err
	}
	go prod.ProduceEnrichedEvent(ctx, ev)
	return nil
}

func safeLogGoroutine(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	go logger.Info("starting write")
	if _, err := db.ExecContext(ctx, "INSERT INTO audit VALUES (1)"); err != nil {
		return err
	}
	return nil
}

func safeMutuallyExclusive(ctx context.Context, db *sql.DB, prod Producer, dryRun bool, ev string) error {
	if dryRun {
		go prod.ProduceEnrichedEvent(ctx, ev)
	} else {
		if _, err := db.ExecContext(ctx, "INSERT INTO events VALUES ($1)", ev); err != nil {
			return err
		}
	}
	return nil
}

func safeShutdown(done chan struct{}) {
	g := errgroup.Group{}
	g.Go(func() error {
		<-done
		return nil
	})
	_ = g.Wait()
}
`)

	// Rust positive vs negative
	writeFixtureFile(t, dir, "rust/bad_async_emit.rs", `pub async fn process_event(producer: Producer, pool: PgPool, ev: Event) -> Result<(), Error> {
    tokio::spawn(async move {
        let _ = producer.send(&ev).await;
    });
    sqlx::query("INSERT INTO events (id) VALUES ($1)")
        .bind(&ev.id)
        .execute(&pool)
        .await?;
    Ok(())
}
`)
	writeFixtureFile(t, dir, "rust/ok_async_emit.rs", `pub async fn process_event(producer: Producer, pool: PgPool, ev: Event) -> Result<(), Error> {
    sqlx::query("INSERT INTO events (id) VALUES ($1)")
        .bind(&ev.id)
        .execute(&pool)
        .await?;
    tokio::spawn(async move {
        let _ = producer.send(&ev).await;
    });
    Ok(())
}
`)

	// TypeScript positive vs negative
	writeFixtureFile(t, dir, "ts/bad_async_emit.ts", `export async function handleEvent(producer: any, redis: any, event: any) {
  void producer.send({ topic: "events_enriched", messages: [{ value: event.id }] });
  await redis.zadd("subscription_refresh", Date.now(), event.id);
}
`)
	writeFixtureFile(t, dir, "ts/ok_async_emit.ts", `export async function handleEventAfter(producer: any, redis: any, event: any) {
  await redis.zadd("subscription_refresh", Date.now(), event.id);
  void producer.send({ topic: "events_enriched", messages: [{ value: event.id }] });
}

export async function handleEventAwaited(producer: any, db: any, event: any) {
  await producer.send({ topic: "events_enriched", messages: [{ value: event.id }] });
  await db.query("INSERT INTO events VALUES ($1)", [event.id]);
}
`)

	rep, err := ScanRules(dir, []string{RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	for _, wantFile := range []string{
		"go_bad/processor.go",
		"rust/bad_async_emit.rs",
		"ts/bad_async_emit.ts",
	} {
		f := hasRuleFinding(rep, RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, wantFile)
		if f == nil {
			t.Errorf("expected %s in %s; got findings: %+v", RuleIDAsyncEmitBeforeFallibleCall, wantFile, rep.Findings)
			continue
		}
		if f.Confidence != ConfidenceMedium {
			t.Errorf("expected medium confidence for architectural ambiguity %s, got %q", wantFile, f.Confidence)
		}
		lowerSummary := strings.ToLower(f.Summary)
		if !strings.Contains(lowerSummary, "architectural ambiguity") {
			t.Errorf("expected architectural ambiguity framing in summary, got %q", f.Summary)
		}
		for _, tok := range []string{"sinks:", "at_least_once", "idempotent", "retry_scope: in_process", "causal_order"} {
			if !strings.Contains(f.SuggestedRule, tok) {
				t.Errorf("expected SuggestedRule to contain %q, got %q", tok, f.SuggestedRule)
			}
		}
	}

	// Verify all 3 Go positive functions in go_bad/processor.go were caught.
	goBadCount := 0
	for _, f := range rep.Findings {
		if f.File == "go_bad/processor.go" && f.RuleID == RuleIDAsyncEmitBeforeFallibleCall {
			goBadCount++
		}
	}
	if goBadCount != 3 {
		t.Errorf("expected 3 async_emit_before_fallible_call findings in go_bad/processor.go, got %d (%+v)", goBadCount, rep.Findings)
	}

	for _, cleanFile := range []string{
		"go_ok/processor.go",
		"rust/ok_async_emit.rs",
		"ts/ok_async_emit.ts",
	} {
		if f := hasRuleFinding(rep, RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, cleanFile); f != nil {
			t.Errorf("expected NO %s in %s, got: %+v", RuleIDAsyncEmitBeforeFallibleCall, cleanFile, f)
		}
	}
}

func TestScanRulesWallClockExpiryConditionMultiLang(t *testing.T) {
	dir := t.TempDir()

	// Go: Lago pipeline/records.go payload TTL patterns vs bare telemetry time.Since(start).
	writeFixtureFile(t, dir, "go/pipeline_records.go", `package pipeline

import (
	"log/slog"
	"time"
)

type Event struct{ CreatedAt time.Time }
func (e *Event) IngestedTime() time.Time { return e.CreatedAt }

type Batch struct{ maxRetryAge time.Duration }
type Result struct{ retryable bool }
func (r Result) IsRetryable() bool { return r.retryable }
type Metrics interface{ Observe(float64) }

func (b *Batch) shouldRetry(res Result, event *Event) bool {
	if res.IsRetryable() && time.Since(event.IngestedTime()) < b.maxRetryAge {
		return true
	}
	return false
}

func isExpired(rec *Event, ttl time.Duration) bool {
	if time.Since(rec.CreatedAt) > ttl {
		return true
	}
	return false
}

func retryTwoLine(event *Event, maxAge time.Duration) bool {
	age := time.Since(event.IngestedTime())
	if age < maxAge {
		return true
	}
	return false
}

func retryGeneric[E any, P interface {
	*E
	IngestedTime() time.Time
}](event E) bool {
	return time.Since(P(&event).IngestedTime()) < 12*time.Hour
}

func bareTelemetry(logger *slog.Logger, metrics Metrics, event *Event) {
	start := time.Now()
	elapsed := time.Since(start)
	logger.Info("processed", slog.Duration("elapsed", elapsed))
	metrics.Observe(time.Since(event.IngestedTime()).Seconds())
	if time.Since(start) > time.Second {
		logger.Warn("slow handler")
	}
}
`)

	// Rust: wall-clock payload expiry vs Instant::now() bare telemetry.
	writeFixtureFile(t, dir, "rust/records.rs", `use std::time::{Duration, Instant, SystemTime};
use chrono::Utc;

pub fn should_retry(event: &Event, max_retry_age: Duration) -> bool {
    if SystemTime::now().duration_since(event.ingested_at).unwrap_or_default() < max_retry_age {
        return true;
    }
    if Utc::now() - event.created_at < chrono::Duration::hours(12) {
        return true;
    }
    if event.ingested_at.elapsed().unwrap_or_default() > max_retry_age {
        return false;
    }
    false
}

pub fn telemetry_only() {
    let start = Instant::now();
    let elapsed = start.elapsed();
    tracing::info!(?elapsed, "done");
}
`)

	// TypeScript: payload TTL vs bare elapsed telemetry.
	writeFixtureFile(t, dir, "ts/records.ts", `export function shouldRetry(event: { ingestedAt: number }, maxRetryAgeMs: number): boolean {
  if (Date.now() - event.ingestedAt < maxRetryAgeMs) {
    return true;
  }
  return false;
}

export function telemetryOnly(logger: any) {
  const start = Date.now();
  const duration = Date.now() - start;
  logger.info("done", { duration });
}
`)

	// Python: payload TTL vs bare elapsed telemetry.
	writeFixtureFile(t, dir, "py/records.py", `import time
import logging
from datetime import datetime, timedelta, timezone

def should_retry(event, max_retry_age):
    if time.time() - event.ingested_at < max_retry_age:
        return True
    if datetime.now(timezone.utc) - event.ingested_at < timedelta(hours=12):
        return True
    return False

def telemetry_only():
    start = time.time()
    elapsed = time.time() - start
    logging.info("took %.3fs", elapsed)
`)

	rep, err := ScanRules(dir, []string{RuleKindClock})
	if err != nil {
		t.Fatalf("ScanRules: %v", err)
	}
	assertValidFindings(t, rep)

	for _, wantFile := range []string{
		"go/pipeline_records.go",
		"rust/records.rs",
		"ts/records.ts",
		"py/records.py",
	} {
		if f := hasRuleFinding(rep, RuleKindClock, RuleIDWallClockExpiryCondition, wantFile); f == nil {
			t.Errorf("expected %s in %s; got findings: %+v", RuleIDWallClockExpiryCondition, wantFile, rep.Findings)
		}
	}

	// Verify exact counts and that bare telemetry produced zero findings across all 4 languages.
	goExpiryCount, rustExpiryCount, tsExpiryCount, pyExpiryCount := 0, 0, 0, 0
	for _, f := range rep.Findings {
		if f.File == "go/pipeline_records.go" {
			if strings.Contains(f.Quote, "elapsed := time.Since(start)") ||
				strings.Contains(f.Quote, "metrics.Observe") ||
				strings.Contains(f.Quote, "time.Since(start) > time.Second") {
				t.Errorf("bare telemetry in Go should NOT be flagged: %+v", f)
			}
			if f.RuleID == RuleIDWallClockExpiryCondition {
				goExpiryCount++
			}
		}
		if f.File == "rust/records.rs" {
			if strings.Contains(f.Quote, "start.elapsed()") {
				t.Errorf("bare telemetry in Rust should NOT be flagged: %+v", f)
			}
			if f.RuleID == RuleIDWallClockExpiryCondition {
				rustExpiryCount++
			}
		}
		if f.File == "ts/records.ts" {
			if strings.Contains(f.Quote, "Date.now() - start") {
				t.Errorf("bare telemetry in TS should NOT be flagged: %+v", f)
			}
			if f.RuleID == RuleIDWallClockExpiryCondition {
				tsExpiryCount++
			}
		}
		if f.File == "py/records.py" {
			if strings.Contains(f.Quote, "time.time() - start") {
				t.Errorf("bare telemetry in Python should NOT be flagged: %+v", f)
			}
			if f.RuleID == RuleIDWallClockExpiryCondition {
				pyExpiryCount++
			}
		}
	}
	if goExpiryCount != 4 {
		t.Errorf("expected 4 wall_clock_expiry_condition findings in go/pipeline_records.go, got %d (%+v)", goExpiryCount, rep.Findings)
	}
	if rustExpiryCount != 3 {
		t.Errorf("expected 3 wall_clock_expiry_condition findings in rust/records.rs, got %d (%+v)", rustExpiryCount, rep.Findings)
	}
	if tsExpiryCount != 1 {
		t.Errorf("expected 1 wall_clock_expiry_condition finding in ts/records.ts, got %d (%+v)", tsExpiryCount, rep.Findings)
	}
	if pyExpiryCount != 2 {
		t.Errorf("expected 2 wall_clock_expiry_condition findings in py/records.py, got %d (%+v)", pyExpiryCount, rep.Findings)
	}
}

func TestScanRulesBatchFramingEquivalenceTransportSuggestion(t *testing.T) {
	dir := t.TempDir()

	writeFixtureFile(t, dir, "go_batch/consumer.go", `package kafka

import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)

func consumeBatch(ctx context.Context, cl *kgo.Client) {
	fetches := cl.PollFetches(ctx)
	fetches.EachRecord(func(r *kgo.Record) {
		_ = r.Value
	})
}
`)
	writeFixtureFile(t, dir, "go_batch/consumer_test.go", `package kafka

import "github.com/twmb/franz-go/pkg/kgo"

func TestBatchHelper(recs []*kgo.Record) {
	_ = len(recs)
}
`)
	writeFixtureFile(t, dir, "go_single/consumer.go", `package kafka

import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)

func handleSingle(ctx context.Context, r *kgo.Record) error {
	_ = ctx
	return nil
}
`)
	writeFixtureFile(t, dir, "ts_batch/consumer.ts", `import { Kafka } from "kafkajs";

export async function run(consumer: any) {
  await consumer.run({
    eachBatch: async ({ batch }: any) => {
      for (const msg of batch.messages) {
        void msg;
      }
    },
  });
}
`)
	writeFixtureFile(t, dir, "ts_single/consumer.ts", `import { Kafka } from "kafkajs";

export async function run(consumer: any) {
  await consumer.run({
    eachMessage: async ({ message }: any) => {
      void message;
    },
  });
}
`)
	writeFixtureFile(t, dir, "rust_batch/consumer.rs", `use rdkafka::consumer::Consumer;
use rdkafka::message::BorrowedMessage;

pub fn handle_batch(msgs: Vec<BorrowedMessage<'_>>) {
    let _ = msgs.len();
}
`)
	writeFixtureFile(t, dir, "py_batch/consumer.py", `from confluent_kafka import Consumer

def poll_batch(c: Consumer):
    msgs = c.consume(num_messages=50, timeout=1.0)
    return msgs
`)

	rep, err := ScanRules(dir, []string{RuleKindTransport})
	if err != nil {
		t.Fatalf("ScanRules transport: %v", err)
	}
	assertValidFindings(t, rep)

	for _, want := range []string{
		"go_batch/consumer.go",
		"ts_batch/consumer.ts",
		"rust_batch/consumer.rs",
		"py_batch/consumer.py",
	} {
		f := hasRuleFinding(rep, RuleKindTransport, RuleIDBatchFramingEquivalence, want)
		if f == nil {
			t.Errorf("expected %s suggestion in %s, got findings: %+v", RuleIDBatchFramingEquivalence, want, rep.Findings)
		} else if !strings.Contains(f.SuggestedRule, "batch_framing_equivalence") {
			t.Errorf("expected suggested contract to mention batch_framing_equivalence, got %+v", f)
		}
	}
	for _, unwanted := range []string{
		"go_batch/consumer_test.go",
		"go_single/consumer.go",
		"ts_single/consumer.ts",
	} {
		if f := hasRuleFinding(rep, RuleKindTransport, RuleIDBatchFramingEquivalence, unwanted); f != nil {
			t.Errorf("unexpected %s suggestion in %s: %+v", RuleIDBatchFramingEquivalence, unwanted, f)
		}
	}
}
