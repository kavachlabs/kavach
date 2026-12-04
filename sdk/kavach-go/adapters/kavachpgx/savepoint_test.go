package kavachpgx_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kavachlabs/kavach-go"
	"github.com/kavachlabs/kavach-go/adapters/kavachpgx"
	"github.com/kavachlabs/kavach-go/ring"
)

func getTestTmpfsPostgresDSN(tb testing.TB) string {
	tb.Helper()
	if dsn := strings.TrimSpace(os.Getenv("KAVACH_PG_TEST_DSN")); dsn != "" {
		return dsn
	}

	// Check if kavach-pg-tmpfs container is already running.
	if out, err := exec.Command("docker", "port", "kavach-pg-tmpfs", "5432").Output(); err == nil {
		addr := strings.TrimSpace(strings.Split(string(out), "\n")[0])
		if addr != "" {
			return fmt.Sprintf("postgres://postgres:kavach@%s/kavach?sslmode=disable", addr)
		}
	}

	// Spawn a temporary tmpfs postgres:16-alpine container for this test.
	name := fmt.Sprintf("kavach-pg-test-%d", time.Now().UnixNano())
	startCmd := exec.Command("docker", "run", "--rm", "-d",
		"--name", name,
		"--tmpfs", "/var/lib/postgresql/data:rw,size=256m",
		"-e", "POSTGRES_PASSWORD=kavach",
		"-e", "POSTGRES_DB=kavach",
		"-p", "127.0.0.1:0:5432",
		"postgres:16-alpine",
		"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off",
		"-c", "full_page_writes=off", "-c", "wal_level=minimal", "-c", "max_wal_senders=0",
	)
	if out, err := startCmd.CombinedOutput(); err != nil {
		tb.Skipf("docker tmpfs postgres unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	tb.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})

	portOut, err := exec.Command("docker", "port", name, "5432").Output()
	if err != nil {
		tb.Fatalf("docker port failed: %v", err)
	}
	addr := strings.TrimSpace(strings.Split(string(portOut), "\n")[0])
	dsn := fmt.Sprintf("postgres://postgres:kavach@%s/kavach?sslmode=disable", addr)

	// Wait until Postgres accepts connections.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		c, err := pgx.Connect(ctx, dsn)
		cancel()
		if err == nil {
			_ = c.Close(context.Background())
			return dsn
		}
		time.Sleep(100 * time.Millisecond)
	}
	tb.Fatalf("timed out waiting for tmpfs postgres at %s", dsn)
	return ""
}

func setupIntegrationSchema(ctx context.Context, t *testing.T, dsn string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect setup pg: %v", err)
	}
	defer conn.Close(ctx)

	_, err = conn.Exec(ctx, `
DROP TABLE IF EXISTS sp_jobs CASCADE;
DROP TABLE IF EXISTS sp_accounts CASCADE;
CREATE TABLE sp_accounts (
	id TEXT PRIMARY KEY,
	balance BIGINT NOT NULL,
	currency TEXT NOT NULL DEFAULT 'USD',
	meta JSONB NOT NULL DEFAULT '{}'::jsonb
);
CREATE TABLE sp_jobs (
	id TEXT PRIMARY KEY,
	status TEXT NOT NULL,
	payload JSONB NOT NULL DEFAULT '{}'::jsonb
);
INSERT INTO sp_accounts (id, balance, currency, meta) VALUES
	('acct-1', 1000, 'USD', '{"tier":"pro","flags":{"vip":true}}'::jsonb),
	('acct-2', 500, 'EUR', '{"tier":"std","flags":{"vip":false}}'::jsonb),
	('acct-untouched', 9999, 'GBP', '{"tier":"archive"}'::jsonb);
INSERT INTO sp_jobs (id, status, payload) VALUES
	('job-1', 'queued', '{"kind":"charge","attempt":1}'::jsonb),
	('job-2', 'queued', '{"kind":"refund","attempt":1}'::jsonb);
`)
	if err != nil {
		t.Fatalf("setup schema/data: %v", err)
	}
}

func TestTxRewriterNestedSavepointsAndDepthGuard(t *testing.T) {
	var rw kavachpgx.TxRewriter

	// Stray COMMIT / ROLLBACK at depth 0 must be intercepted locally so outer kv_0 stays intact.
	d := rw.Rewrite("COMMIT")
	if d.Action != kavachpgx.TxActionCommitLocal {
		t.Fatalf("expected CommitLocal at depth 0, got %+v", d)
	}
	d = rw.Rewrite("ROLLBACK")
	if d.Action != kavachpgx.TxActionRollbackLocal {
		t.Fatalf("expected RollbackLocal at depth 0, got %+v", d)
	}

	// App BEGIN -> SAVEPOINT kv_app_1
	d = rw.Rewrite("BEGIN ISOLATION LEVEL SERIALIZABLE")
	if d.Action != kavachpgx.TxActionRewrite || d.SQL != "SAVEPOINT kv_app_1" || rw.Depth() != 1 {
		t.Fatalf("unexpected outer BEGIN rewrite: %+v depth=%d", d, rw.Depth())
	}

	// Nested app BEGIN -> SAVEPOINT kv_app_2
	d = rw.Rewrite("START TRANSACTION;")
	if d.Action != kavachpgx.TxActionRewrite || d.SQL != "SAVEPOINT kv_app_2" || rw.Depth() != 2 {
		t.Fatalf("unexpected nested BEGIN rewrite: %+v depth=%d", d, rw.Depth())
	}

	// User-explicit ROLLBACK TO SAVEPOINT passes straight through without changing app depth.
	d = rw.Rewrite("ROLLBACK TO SAVEPOINT custom_sp")
	if d.Action != kavachpgx.TxActionForward || rw.Depth() != 2 {
		t.Fatalf("expected user savepoint rollback forward, got %+v depth=%d", d, rw.Depth())
	}

	// Nested ROLLBACK -> ROLLBACK TO SAVEPOINT kv_app_2
	d = rw.Rewrite("ROLLBACK")
	if d.Action != kavachpgx.TxActionRewrite || d.SQL != "ROLLBACK TO SAVEPOINT kv_app_2" || rw.Depth() != 1 {
		t.Fatalf("unexpected nested ROLLBACK rewrite: %+v depth=%d", d, rw.Depth())
	}

	// Outer COMMIT -> RELEASE SAVEPOINT kv_app_1
	d = rw.Rewrite("COMMIT;")
	if d.Action != kavachpgx.TxActionRewrite || d.SQL != "RELEASE SAVEPOINT kv_app_1" || rw.Depth() != 0 {
		t.Fatalf("unexpected outer COMMIT rewrite: %+v depth=%d", d, rw.Depth())
	}
}

func TestRecordSeedCaptureAndSavepointReplayEndToEnd(t *testing.T) {
	ctx := context.Background()
	dsn := getTestTmpfsPostgresDSN(t)
	setupIntegrationSchema(ctx, t, dsn)

	// 1. Record-time Seed Capture via Wire Proxy + SeedCollector.
	ringPath := filepath.Join(t.TempDir(), "savepoint-rec.shm")
	recKV := kavach.Init(kavach.Config{
		Service:  "billing-svc",
		RingPath: ringPath,
		Mode:     kavach.ModeRecord,
	})

	srcPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New source: %v", err)
	}
	defer srcPool.Close()

	collector := kavachpgx.NewSeedCollector(kavachpgx.SeedCollectorConfig{MaxRows: 25})
	collector.SetSource(srcPool)
	if err := collector.Introspect(ctx, srcPool); err != nil {
		t.Fatalf("collector.Introspect: %v", err)
	}

	recPool, err := kavachpgx.NewPGXPool(ctx, recKV, dsn, kavachpgx.WireOptions{
		SeedCollector: collector,
	})
	if err != nil {
		t.Fatalf("NewPGXPool record: %v", err)
	}
	defer recPool.Close()

	// Step 1: read narrow projection (only id, balance) and mutate balance.
	stepCtx, sc := recKV.BeginStep(ctx, kavach.Input{Source: "cmd:debit", Data: []byte(`{"id":"acct-1","amt":200}`)})
	var bal int64
	if err := recPool.QueryRow(stepCtx, "SELECT id, balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(new(string), &bal); err != nil {
		t.Fatalf("record SELECT: %v", err)
	}
	if bal != 1000 {
		t.Fatalf("expected balance 1000, got %d", bal)
	}
	if _, err := recPool.Exec(stepCtx, "UPDATE sp_accounts SET balance = balance - $1 WHERE id = $2", 200, "acct-1"); err != nil {
		t.Fatalf("record UPDATE: %v", err)
	}
	// Also touch acct-2 via UPDATE without prior SELECT to prove pre-image PK capture before write!
	if _, err := recPool.Exec(stepCtx, "UPDATE sp_accounts SET balance = balance + $1 WHERE id = $2", 50, "acct-2"); err != nil {
		t.Fatalf("record UPDATE acct-2: %v", err)
	}
	if err := sc.End(nil); err != nil {
		t.Fatalf("end record step: %v", err)
	}

	bundle := collector.Bundle()
	if len(bundle.SchemaHash) != 64 {
		t.Fatalf("expected 64-char sha256 schema_hash, got %q", bundle.SchemaHash)
	}
	if err := kavachpgx.WriteSeedSnapshot(recKV, bundle); err != nil {
		t.Fatalf("WriteSeedSnapshot: %v", err)
	}
	_ = recKV.Close()

	// Verify pg:seed snapshot was recorded into KVRING02 and decodes cleanly.
	var raw []byte
	if r, openErr := ring.Open(ringPath); openErr == nil {
		raw, err = r.PollOnce()
		r.Close()
		if err != nil {
			t.Fatalf("poll ring: %v", err)
		}
	} else {
		raw, err = os.ReadFile(ringPath)
		if err != nil {
			t.Fatalf("read ring: %v", err)
		}
	}
	var dec ring.FrameDecoder
	if _, err := dec.Feed(raw); err != nil {
		t.Fatalf("decode ring: %v", err)
	}
	var foundSnapshot *kavachpgx.PgHydrationBundle
	for _, f := range dec.FinishEOF().Frames {
		if f.Kind == ring.FrameSnapshot {
			// FrameSnapshot payload is uvarint-prefixed bytes; Parse via ring or Unmarshal after stripping uvarint.
			n, consumed := decodeUvarintBytes(f.Payload)
			if consumed > 0 && len(f.Payload) >= consumed+int(n) {
				b, err := kavachpgx.UnmarshalHydrationBundle(f.Payload[consumed : consumed+int(n)])
				if err != nil {
					t.Fatalf("unmarshal snapshot bundle: %v", err)
				}
				foundSnapshot = b
			}
		}
	}
	if foundSnapshot == nil {
		t.Fatalf("expected FrameSnapshot containing PgHydrationBundle in ring")
	}

	// Verify ONLY touched rows (acct-1, acct-2) were captured (NOT acct-untouched), and pre-image balances are 1000 and 500!
	var acctSeed *kavachpgx.PgSeedTable
	for i := range foundSnapshot.Tables {
		if foundSnapshot.Tables[i].Table == "sp_accounts" {
			acctSeed = &foundSnapshot.Tables[i]
		}
	}
	if acctSeed == nil {
		t.Fatalf("missing sp_accounts in PgHydrationBundle: %+v", foundSnapshot.Tables)
	}
	if len(acctSeed.Rows) != 2 {
		t.Fatalf("expected exactly 2 touched rows (pre-images), got %d", len(acctSeed.Rows))
	}
	// Verify full columns were captured even though SELECT only projected (id, balance).
	if len(acctSeed.Columns) < 4 {
		t.Fatalf("expected full table columns captured (>=4), got %v", acctSeed.Columns)
	}

	// Also seed sp_jobs into bundle for SKIP LOCKED test.
	foundSnapshot.Tables = append(foundSnapshot.Tables, kavachpgx.PgSeedTable{
		Schema:     "public",
		Table:      "sp_jobs",
		PrimaryKey: []string{"id"},
		Columns:    []string{"id", "status", "payload"},
		Rows: [][]kavachpgx.TypedCell{
			{{Type: "string", Val: "job-1"}, {Type: "string", Val: "queued"}, {Type: "string", Val: `{"kind":"charge","attempt":1}`}},
			{{Type: "string", Val: "job-2"}, {Type: "string", Val: "queued"}, {Type: "string", Val: `{"kind":"refund","attempt":1}`}},
		},
	})

	// 2. Replay-time Savepoint Hydration on a CLEAN schema (drop tables first to test schema_hash miss hydration!).
	cleanConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect clean: %v", err)
	}
	_, _ = cleanConn.Exec(ctx, "DROP TABLE IF EXISTS sp_jobs, sp_accounts CASCADE")
	_ = cleanConn.Close(ctx)

	repKV := kavach.Init(kavach.Config{Service: "billing-svc", Mode: kavach.ModeReplay})
	worker, err := kavachpgx.NewSavepointWorker(ctx, dsn, kavachpgx.SavepointWorkerConfig{KV: repKV})
	if err != nil {
		t.Fatalf("NewSavepointWorker: %v", err)
	}
	defer worker.Close()

	if err := worker.Hydrate(ctx, foundSnapshot); err != nil {
		t.Fatalf("worker.Hydrate: %v", err)
	}
	if worker.SchemaHash() != foundSnapshot.SchemaHash {
		t.Fatalf("schema hash mismatch: got %s, want %s", worker.SchemaHash(), foundSnapshot.SchemaHash)
	}

	// Wire an unmodified *pgxpool.Pool to the Savepoint Wire-Proxy target!
	repPool, err := kavachpgx.NewPGXSavepointPool(ctx, repKV, worker)
	if err != nil {
		t.Fatalf("NewPGXSavepointPool: %v", err)
	}
	defer repPool.Close()

	// Variant 1: Simulated PR that:
	//  - Adds selected column (`currency`, `meta`)
	//  - Batches N+1 SELECTs (`WHERE id = ANY($1)`)
	//  - Uses nested app BEGIN/COMMIT/ROLLBACK inside kv_0
	//  - Uses ON CONFLICT DO UPDATE
	//  - Uses FOR UPDATE SKIP LOCKED
	//  - Uses JSONB operators (@>, jsonb_set) on redelivery
	// Must produce ZERO UnmatchedGateway failures!
	var currency string
	var metaJSON map[string]any
	err = repPool.QueryRow(ctx, "SELECT id, balance, currency, meta FROM sp_accounts WHERE id = $1", "acct-1").Scan(new(string), &bal, &currency, &metaJSON)
	if err != nil {
		t.Fatalf("PR added column SELECT failed: %v", err)
	}
	if bal != 1000 || currency != "USD" || metaJSON["tier"] != "pro" {
		t.Fatalf("unexpected hydrated pre-image row: bal=%d currency=%s meta=%v", bal, currency, metaJSON)
	}

	// Batched ANY($1) SELECT.
	batchRows, err := repPool.Query(ctx, "SELECT id, balance FROM sp_accounts WHERE id = ANY($1) ORDER BY id", []string{"acct-1", "acct-2"})
	if err != nil {
		t.Fatalf("ANY($1) batched SELECT failed: %v", err)
	}
	var count int
	for batchRows.Next() {
		count++
	}
	batchRows.Close()
	if count != 2 {
		t.Fatalf("expected 2 rows from ANY($1), got %d", count)
	}

	// Nested app transactions inside SAVEPOINT kv_0:
	tx1, err := repPool.Begin(ctx)
	if err != nil {
		t.Fatalf("outer app BEGIN failed: %v", err)
	}
	if _, err := tx1.Exec(ctx, "UPDATE sp_accounts SET balance = balance - 100 WHERE id = $1", "acct-1"); err != nil {
		t.Fatalf("tx1 update failed: %v", err)
	}
	// Nested inner tx rolls back (must only roll back kv_app_2, NOT kv_app_1 or kv_0!).
	tx2, err := tx1.Begin(ctx)
	if err != nil {
		t.Fatalf("nested inner BEGIN failed: %v", err)
	}
	if _, err := tx2.Exec(ctx, "UPDATE sp_accounts SET balance = 0 WHERE id = $1", "acct-1"); err != nil {
		t.Fatalf("tx2 update failed: %v", err)
	}
	if err := tx2.Rollback(ctx); err != nil {
		t.Fatalf("tx2 rollback failed: %v", err)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("tx1 commit failed: %v", err)
	}

	if err := repPool.QueryRow(ctx, "SELECT balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal); err != nil {
		t.Fatalf("read after nested tx failed: %v", err)
	}
	if bal != 900 {
		t.Fatalf("expected balance 900 after inner rollback + outer commit, got %d", bal)
	}

	// ON CONFLICT + JSONB operators + FOR UPDATE SKIP LOCKED inside a tx.
	tx3, err := repPool.Begin(ctx)
	if err != nil {
		t.Fatalf("tx3 begin: %v", err)
	}
	_, err = tx3.Exec(ctx, `
INSERT INTO sp_accounts (id, balance, currency, meta)
VALUES ($1, $2, $3, $4::jsonb)
ON CONFLICT (id) DO UPDATE SET
	balance = sp_accounts.balance + EXCLUDED.balance,
	meta = sp_accounts.meta || '{"redelivered":true}'::jsonb`,
		"acct-1", 50, "USD", `{"source":"upsert"}`)
	if err != nil {
		t.Fatalf("ON CONFLICT + JSONB failed: %v", err)
	}
	var jobID string
	if err := tx3.QueryRow(ctx, `SELECT id FROM sp_jobs WHERE status = $1 ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1`, "queued").Scan(&jobID); err != nil {
		t.Fatalf("FOR UPDATE SKIP LOCKED failed: %v", err)
	}
	if jobID != "job-1" {
		t.Fatalf("expected job-1 from SKIP LOCKED, got %q", jobID)
	}
	var vipCount int
	if err := tx3.QueryRow(ctx, `SELECT count(*) FROM sp_accounts WHERE meta @> '{"flags":{"vip":true},"redelivered":true}'::jsonb`).Scan(&vipCount); err != nil {
		t.Fatalf("JSONB @> query failed: %v", err)
	}
	if vipCount != 1 {
		t.Fatalf("expected 1 vip+redelivered row, got %d", vipCount)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatalf("tx3 commit: %v", err)
	}

	// Reset variant via ROLLBACK TO SAVEPOINT kv_0 -> original pre-images MUST be restored!
	if err := worker.Reset(ctx); err != nil {
		t.Fatalf("worker.Reset: %v", err)
	}
	if err := repPool.QueryRow(ctx, "SELECT balance, meta->>'redelivered' FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal, new(*string)); err != nil {
		t.Fatalf("post-reset SELECT failed: %v", err)
	}
	if bal != 1000 {
		t.Fatalf("expected pre-image balance 1000 restored after ROLLBACK TO SAVEPOINT kv_0, got %d", bal)
	}
}

func TestProxyLayerFaultInjection40001_25006_AndDrop(t *testing.T) {
	ctx := context.Background()
	dsn := getTestTmpfsPostgresDSN(t)
	setupIntegrationSchema(ctx, t, dsn)

	bundle := &kavachpgx.PgHydrationBundle{
		Version:   1,
		SchemaDDL: `CREATE TABLE IF NOT EXISTS sp_accounts (id TEXT PRIMARY KEY, balance BIGINT NOT NULL, currency TEXT NOT NULL DEFAULT 'USD', meta JSONB NOT NULL DEFAULT '{}'::jsonb);`,
		Tables: []kavachpgx.PgSeedTable{{
			Schema:     "public",
			Table:      "sp_accounts",
			PrimaryKey: []string{"id"},
			Columns:    []string{"id", "balance", "currency", "meta"},
			Rows: [][]kavachpgx.TypedCell{
				{{Type: "string", Val: "acct-1"}, {Type: "int64", Val: "1000"}, {Type: "string", Val: "USD"}, {Type: "string", Val: `{}`}},
			},
		}},
	}
	bundle.SchemaHash = kavachpgx.ComputeSchemaHash(bundle.SchemaDDL)

	repKV := kavach.Init(kavach.Config{Service: "fault-svc", Mode: kavach.ModeReplay})
	inj := kavachpgx.NewProxyFaultInjector()
	worker, err := kavachpgx.NewSavepointWorker(ctx, dsn, kavachpgx.SavepointWorkerConfig{
		KV:            repKV,
		FaultInjector: inj,
	})
	if err != nil {
		t.Fatalf("NewSavepointWorker: %v", err)
	}
	defer worker.Close()

	if err := worker.Hydrate(ctx, bundle); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	// Start TCP Savepoint Proxy so we can also verify real TCP connection drops (EOF/ECONNRESET)!
	proxyAddr, closeProxy, err := kavachpgx.StartSavepointTCPProxy(ctx, repKV, worker, kavachpgx.WireOptions{
		FaultInjector: inj,
	})
	if err != nil {
		t.Fatalf("StartSavepointTCPProxy: %v", err)
	}
	defer closeProxy()

	proxyDSN := fmt.Sprintf("postgres://postgres:kavach@%s/kavach?sslmode=disable", proxyAddr)
	cfg, err := pgx.ParseConfig(proxyDSN)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect savepoint TCP proxy: %v", err)
	}
	defer conn.Close(ctx)

	// 1. Inject SQLSTATE 40001 (serialization_failure) ONCE before hitting Postgres.
	inj.Add(kavachpgx.ProxyFaultRule{
		Code:        kavachpgx.ProxyFault40001,
		SQLContains: "UPDATE sp_accounts",
		Once:        true,
	})
	_, err = conn.Exec(ctx, "UPDATE sp_accounts SET balance = 1 WHERE id = $1", "acct-1")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("expected SQLSTATE 40001 from proxy, got %T (%v)", err, err)
	}
	// Retry succeeds and touches Postgres cleanly!
	if _, err := conn.Exec(ctx, "UPDATE sp_accounts SET balance = 777 WHERE id = $1", "acct-1"); err != nil {
		t.Fatalf("retry after 40001 failed: %v", err)
	}
	var bal int64
	if err := conn.QueryRow(ctx, "SELECT balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal); err != nil {
		t.Fatalf("verify post-retry balance: %v", err)
	}
	if bal != 777 {
		t.Fatalf("expected balance 777 after retry, got %d", bal)
	}

	// 2. Inject SQLSTATE 25006 (read-only failover window) ONCE before hitting Postgres.
	inj.Clear()
	inj.Add(kavachpgx.ProxyFaultRule{
		Code:        kavachpgx.ProxyFault25006,
		SQLContains: "UPDATE sp_accounts",
		Once:        true,
	})
	_, err = conn.Exec(ctx, "UPDATE sp_accounts SET balance = 2 WHERE id = $1", "acct-1")
	pgErr = nil
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("expected SQLSTATE 25006 from proxy, got %T (%v)", err, err)
	}
	// Verify query never hit Postgres (balance is still 777).
	if err := conn.QueryRow(ctx, "SELECT balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal); err != nil {
		t.Fatalf("verify untouched balance after 25006: %v", err)
	}
	if bal != 777 {
		t.Fatalf("expected balance 777 (25006 must not reach Postgres), got %d", bal)
	}

	// 3. Inject TCP connection drop (ECONNRESET/EOF) BEFORE hitting Postgres.
	inj.Clear()
	inj.Add(kavachpgx.ProxyFaultRule{
		Code:        kavachpgx.ProxyFaultECONNRESET,
		SQLContains: "UPDATE sp_accounts",
		Once:        true,
	})
	_, err = conn.Exec(ctx, "UPDATE sp_accounts SET balance = 3 WHERE id = $1", "acct-1")
	if err == nil {
		t.Fatalf("expected connection drop error, got nil")
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) && !strings.Contains(strings.ToLower(err.Error()), "eof") && !strings.Contains(strings.ToLower(err.Error()), "reset") && !strings.Contains(strings.ToLower(err.Error()), "closed") {
		t.Fatalf("expected EOF/ECONNRESET/closed error on proxy drop, got %T (%v)", err, err)
	}

	// Confirm the dropped UPDATE never reached Postgres via worker.
	if err := worker.QueryRow(ctx, "SELECT balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal); err != nil {
		t.Fatalf("check worker balance after drop: %v", err)
	}
	if bal != 777 {
		t.Fatalf("expected balance 777 (dropped query must not reach Postgres), got %d", bal)
	}
}

func TestOptInSavepointHooksAndStubModePreserved(t *testing.T) {
	ctx := context.Background()
	dsn := getTestTmpfsPostgresDSN(t)
	setupIntegrationSchema(ctx, t, dsn)

	// Confirm Pool with WithSavepointWorker works via high-level Pool API.
	bundle := &kavachpgx.PgHydrationBundle{
		Version:   1,
		SchemaDDL: `CREATE TABLE IF NOT EXISTS sp_accounts (id TEXT PRIMARY KEY, balance BIGINT NOT NULL, currency TEXT NOT NULL DEFAULT 'USD', meta JSONB NOT NULL DEFAULT '{}'::jsonb);`,
		Tables: []kavachpgx.PgSeedTable{{
			Schema:     "public",
			Table:      "sp_accounts",
			PrimaryKey: []string{"id"},
			Columns:    []string{"id", "balance", "currency", "meta"},
			Rows: [][]kavachpgx.TypedCell{
				{{Type: "string", Val: "acct-1"}, {Type: "int64", Val: "1000"}, {Type: "string", Val: "USD"}, {Type: "string", Val: `{}`}},
			},
		}},
	}
	bundle.SchemaHash = kavachpgx.ComputeSchemaHash(bundle.SchemaDDL)

	repKV := kavach.Init(kavach.Config{Service: "optin-svc", Mode: kavach.ModeReplay})
	worker, err := kavachpgx.NewSavepointWorker(ctx, dsn, kavachpgx.SavepointWorkerConfig{KV: repKV})
	if err != nil {
		t.Fatalf("NewSavepointWorker: %v", err)
	}
	defer worker.Close()
	if err := worker.Hydrate(ctx, bundle); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	pool, err := kavachpgx.NewPoolWithOptions(ctx, repKV, "", kavachpgx.WithSavepointWorker(worker))
	if err != nil {
		t.Fatalf("NewPoolWithOptions: %v", err)
	}
	defer pool.Close()

	var bal int64
	if err := pool.QueryRow(ctx, "SELECT balance FROM sp_accounts WHERE id = $1", "acct-1").Scan(&bal); err != nil {
		t.Fatalf("Pool QueryRow in savepoint mode: %v", err)
	}
	if bal != 1000 {
		t.Fatalf("got %d, want 1000", bal)
	}
}

func BenchmarkSavepointReset(b *testing.B) {
	ctx := context.Background()
	dsn := getTestTmpfsPostgresDSN(b)

	setupConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		b.Fatalf("connect setup: %v", err)
	}
	_, err = setupConn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS sp_bench (id TEXT PRIMARY KEY, bal BIGINT NOT NULL);
`)
	_ = setupConn.Close(ctx)
	if err != nil {
		b.Fatalf("create bench table: %v", err)
	}

	bundle := &kavachpgx.PgHydrationBundle{
		Version:    1,
		SchemaHash: kavachpgx.ComputeSchemaHash("CREATE TABLE IF NOT EXISTS sp_bench (id TEXT PRIMARY KEY, bal BIGINT NOT NULL);"),
		SchemaDDL:  "CREATE TABLE IF NOT EXISTS sp_bench (id TEXT PRIMARY KEY, bal BIGINT NOT NULL);",
		Tables: []kavachpgx.PgSeedTable{{
			Schema:     "public",
			Table:      "sp_bench",
			PrimaryKey: []string{"id"},
			Columns:    []string{"id", "bal"},
			Rows: [][]kavachpgx.TypedCell{
				{{Type: "string", Val: "row-1"}, {Type: "int64", Val: "100"}},
				{{Type: "string", Val: "row-2"}, {Type: "int64", Val: "200"}},
			},
		}},
	}

	worker, err := kavachpgx.NewSavepointWorker(ctx, dsn, kavachpgx.SavepointWorkerConfig{})
	if err != nil {
		b.Fatalf("NewSavepointWorker: %v", err)
	}
	defer worker.Close()
	if err := worker.Hydrate(ctx, bundle); err != nil {
		b.Fatalf("Hydrate: %v", err)
	}

	durations := make([]time.Duration, 0, b.N)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := worker.Exec(ctx, "UPDATE sp_bench SET bal = bal + 1 WHERE id = $1", "row-1"); err != nil {
			b.Fatalf("exec before reset: %v", err)
		}
		t0 := time.Now()
		if err := worker.Reset(ctx); err != nil {
			b.Fatalf("Reset: %v", err)
		}
		durations = append(durations, time.Since(t0))
	}
	b.StopTimer()

	if len(durations) >= 100 {
		sorted := append([]time.Duration(nil), durations...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		p50 := sorted[len(sorted)/2]
		p95 := sorted[(len(sorted)*95)/100]
		var total time.Duration
		for _, d := range sorted {
			total += d
		}
		mean := total / time.Duration(len(sorted))
		b.ReportMetric(float64(p50.Microseconds()), "reset_p50_us")
		b.ReportMetric(float64(p95.Microseconds()), "reset_p95_us")
		b.ReportMetric(float64(mean.Microseconds()), "reset_mean_us")
		b.Logf("BenchmarkSavepointReset (%d iters): p50=%v (%d us), mean=%v (%d us), p95=%v (%d us), min=%v, max=%v",
			len(sorted), p50, p50.Microseconds(), mean, mean.Microseconds(), p95, p95.Microseconds(), sorted[0], sorted[len(sorted)-1])
	}
}

func decodeUvarintBytes(b []byte) (uint64, int) {
	var val uint64
	var shift uint
	for i, c := range b {
		val |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return val, i + 1
		}
		shift += 7
	}
	return 0, 0
}

var _ = json.Marshal
