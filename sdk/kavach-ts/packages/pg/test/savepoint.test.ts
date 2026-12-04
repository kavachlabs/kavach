import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { FrameDecoder, Ring, decodeRecord, init } from "@kavachlabs/core";
import {
  type PGliteCompatibleExecutor,
  type PgDatabaseError,
  type PgHydrationBundle,
  type PgPoolLike,
  ProxyFaultInjector,
  SavepointWorker,
  SeedCollector,
  TxRewriter,
  computeSchemaHash,
  createSavepointPool,
  extractSeedFromRecords,
  unmarshalHydrationBundle,
  wrapPool,
  writeSeedSnapshot,
} from "@kavachlabs/pg";

async function acquireTmpfsPostgresDSN(): Promise<{ dsn: string; cleanup?: () => void } | null> {
  if (process.env.KAVACH_PG_TEST_DSN?.trim()) {
    return { dsn: process.env.KAVACH_PG_TEST_DSN.trim() };
  }
  try {
    const out = execFileSync("docker", ["port", "kavach-pg-tmpfs", "5432"], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    });
    const addr = out.trim().split("\n")[0]?.trim();
    if (addr) {
      return { dsn: `postgres://postgres:kavach@${addr}/kavach?sslmode=disable` };
    }
  } catch {
    // Spawn an ephemeral tmpfs container for this test run.
  }

  const name = `kavach-pg-ts-test-${Date.now()}`;
  try {
    execFileSync(
      "docker",
      [
        "run",
        "--rm",
        "-d",
        "--name",
        name,
        "--tmpfs",
        "/var/lib/postgresql/data:rw,size=256m",
        "-e",
        "POSTGRES_PASSWORD=kavach",
        "-e",
        "POSTGRES_DB=kavach",
        "-p",
        "127.0.0.1:0:5432",
        "postgres:16-alpine",
        "postgres",
        "-c",
        "fsync=off",
        "-c",
        "synchronous_commit=off",
        "-c",
        "full_page_writes=off",
        "-c",
        "wal_level=minimal",
        "-c",
        "max_wal_senders=0",
      ],
      { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] },
    );
    const out = execFileSync("docker", ["port", name, "5432"], { encoding: "utf8" });
    const addr = out.trim().split("\n")[0]?.trim();
    if (!addr) {
      execFileSync("docker", ["rm", "-f", name], { stdio: "ignore" });
      return null;
    }
    const dsn = `postgres://postgres:kavach@${addr}/kavach?sslmode=disable`;
    const pgModName = "pg";
    const pgMod = (await import(pgModName)) as unknown as {
      Client: new (cfg: { connectionString: string }) => { connect(): Promise<void>; end(): Promise<void> };
    };
    const deadline = Date.now() + 15_000;
    while (Date.now() < deadline) {
      const c = new pgMod.Client({ connectionString: dsn });
      try {
        await c.connect();
        await c.end();
        return {
          dsn,
          cleanup: () => {
            try {
              execFileSync("docker", ["rm", "-f", name], { stdio: "ignore" });
            } catch {
              // ignore
            }
          },
        };
      } catch {
        try {
          await c.end();
        } catch {
          // ignore
        }
        await new Promise((r) => setTimeout(r, 100));
      }
    }
    execFileSync("docker", ["rm", "-f", name], { stdio: "ignore" });
  } catch {
    // Docker unavailable.
  }
  return null;
}

test("@kavachlabs/pg TxRewriter rewrites nested BEGIN/COMMIT/ROLLBACK into SAVEPOINT kv_app_<depth>", () => {
  const rw = new TxRewriter();

  assert.equal(rw.rewrite("COMMIT").action, "commit_local");
  assert.equal(rw.rewrite("ROLLBACK").action, "rollback_local");

  const b1 = rw.rewrite("BEGIN");
  assert.equal(b1.action, "rewrite");
  assert.equal(b1.sql, "SAVEPOINT kv_app_1");
  assert.equal(rw.depth(), 1);

  const b2 = rw.rewrite("START TRANSACTION");
  assert.equal(b2.action, "rewrite");
  assert.equal(b2.sql, "SAVEPOINT kv_app_2");
  assert.equal(rw.depth(), 2);

  const userSp = rw.rewrite("ROLLBACK TO SAVEPOINT user_sp");
  assert.equal(userSp.action, "forward");
  assert.equal(rw.depth(), 2);

  const r2 = rw.rewrite("ROLLBACK");
  assert.equal(r2.action, "rewrite");
  assert.equal(r2.sql, "ROLLBACK TO SAVEPOINT kv_app_2");
  assert.equal(rw.depth(), 1);

  const c1 = rw.rewrite("COMMIT");
  assert.equal(c1.action, "rewrite");
  assert.equal(c1.sql, "RELEASE SAVEPOINT kv_app_1");
  assert.equal(rw.depth(), 0);
});

test("@kavachlabs/pg SavepointWorker supports embedded PGlite-compatible { query(sql, params) } executor & proxy faults", async () => {
  const executed: Array<{ sql: string; params?: unknown[] }> = [];
  let ddlExecs = 0;

  // Minimal PGlite-compatible in-memory executor verifying DDL hash-caching,
  // savepoint rewriting, reset, and pre-Postgres proxy fault injection.
  const pgliteLike: PGliteCompatibleExecutor = {
    async exec(sql: string) {
      ddlExecs++;
      executed.push({ sql });
    },
    async query<R>(sql: string, params?: unknown[]) {
      executed.push({ sql, params });
      if (sql.startsWith("SELECT balance")) {
        return {
          rows: [{ balance: 1000 }] as unknown as R[],
          fields: [{ name: "balance" }],
          affectedRows: 1,
        };
      }
      return { rows: [], fields: [], affectedRows: 1 };
    },
  };

  const kv = init({ service: "pglite-svc", mode: "replay" });
  const inj = new ProxyFaultInjector();
  const worker = new SavepointWorker({ kv, executor: pgliteLike, faultInjector: inj });
  const pool = createSavepointPool(kv, worker);

  const ddl = "CREATE TABLE accounts (id TEXT PRIMARY KEY, balance BIGINT NOT NULL);";
  const bundle: PgHydrationBundle = {
    version: 1,
    schema_hash: computeSchemaHash(ddl),
    schema_ddl: ddl,
    tables: [
      {
        schema: "public",
        table: "accounts",
        primary_key: ["id"],
        columns: ["id", "balance"],
        rows: [[{ t: "string", v: "acct-1" }, { t: "int64", v: "1000" }]],
      },
    ],
  };

  // First hydrate applies DDL + BEGIN + seed + SAVEPOINT kv_0
  await pool.hydrate(bundle);
  assert.equal(ddlExecs, 1);
  assert.ok(executed.some((e) => e.sql === "BEGIN"));
  assert.ok(executed.some((e) => e.sql === "SAVEPOINT kv_0"));

  // Hydrate with same schema_hash & different row skips DDL!
  const bundle2: PgHydrationBundle = {
    ...bundle,
    tables: [
      {
        ...bundle.tables[0],
        rows: [[{ t: "string", v: "acct-1" }, { t: "int64", v: "2000" }]],
      },
    ],
  };
  await pool.hydrate(bundle2);
  assert.equal(ddlExecs, 1, "schema_hash hit must skip DDL");

  // Proxy-layer 40001, 25006, ECONNRESET must throw BEFORE touching PGlite executor!
  const beforeCount = executed.length;
  inj.add({ code: "40001", sqlContains: "UPDATE accounts", once: true });
  await assert.rejects(
    () => pool.query("UPDATE accounts SET balance = 1 WHERE id = $1", ["acct-1"]),
    (err: PgDatabaseError) => err.code === "40001",
  );
  assert.equal(executed.length, beforeCount, "40001 must not hit executor");

  inj.add({ code: "25006", sqlContains: "UPDATE accounts", once: true });
  await assert.rejects(
    () => pool.query("UPDATE accounts SET balance = 1 WHERE id = $1", ["acct-1"]),
    (err: PgDatabaseError) => err.code === "25006",
  );
  assert.equal(executed.length, beforeCount, "25006 must not hit executor");

  inj.add({ code: "ECONNRESET", sqlContains: "UPDATE accounts", once: true });
  await assert.rejects(
    () => pool.query("UPDATE accounts SET balance = 1 WHERE id = $1", ["acct-1"]),
    (err: PgDatabaseError) => err.code === "ECONNRESET",
  );
  assert.equal(executed.length, beforeCount, "ECONNRESET drop must not hit executor");

  // Nested app transactions inside kv_0 rewrite cleanly and emit pg:exec only on commit.
  await kv.runStep({ source: "test", data: Buffer.from("{}") }, async (step) => {
    const c = await pool.connect();
    await c.query("BEGIN");
    await c.query("UPDATE accounts SET balance = 900 WHERE id = $1", ["acct-1"]);
    await c.query("BEGIN");
    await c.query("UPDATE accounts SET balance = 0 WHERE id = $1", ["acct-1"]);
    await c.query("ROLLBACK");
    await c.query("COMMIT");
    assert.equal(step.outputs().length, 1, "only committed outer write emits pg:exec");
    c.release?.();
  });

  assert.ok(executed.some((e) => e.sql === "SAVEPOINT kv_app_1"));
  assert.ok(executed.some((e) => e.sql === "SAVEPOINT kv_app_2"));
  assert.ok(executed.some((e) => e.sql === "ROLLBACK TO SAVEPOINT kv_app_2"));
  assert.ok(executed.some((e) => e.sql === "RELEASE SAVEPOINT kv_app_1"));

  await pool.reset();
  assert.equal(executed[executed.length - 1].sql, "ROLLBACK TO SAVEPOINT kv_0");
  await pool.end();
});

test("@kavachlabs/pg real tmpfs postgres:16-alpine seed capture, savepoint replay, PR evolution, and reset latency", async (t) => {
  const pgTarget = await acquireTmpfsPostgresDSN();
  if (!pgTarget) {
    t.skip("no tmpfs postgres:16-alpine container detected");
    return;
  }
  const dsn = pgTarget.dsn;
  if (pgTarget.cleanup) {
    t.after(pgTarget.cleanup);
  }

  const pgModName = "pg";
  const pgMod = (await import(pgModName)) as unknown as {
    Pool: new (cfg: { connectionString: string }) => PgPoolLike & { end(): Promise<void> };
    Client: new (cfg: { connectionString: string }) => PGliteCompatibleExecutor & {
      connect(): Promise<void>;
      end(): Promise<void>;
    };
  };

  const setupClient = new pgMod.Client({ connectionString: dsn });
  await setupClient.connect();
  await setupClient.query(`
    DROP TABLE IF EXISTS ts_sp_jobs CASCADE;
    DROP TABLE IF EXISTS ts_sp_accounts CASCADE;
    CREATE TABLE ts_sp_accounts (
      id TEXT PRIMARY KEY,
      balance BIGINT NOT NULL,
      currency TEXT NOT NULL DEFAULT 'USD',
      meta JSONB NOT NULL DEFAULT '{}'::jsonb
    );
    CREATE TABLE ts_sp_jobs (
      id TEXT PRIMARY KEY,
      status TEXT NOT NULL,
      payload JSONB NOT NULL DEFAULT '{}'::jsonb
    );
    INSERT INTO ts_sp_accounts (id, balance, currency, meta) VALUES
      ('acct-1', 1000, 'USD', '{"tier":"pro","flags":{"vip":true}}'::jsonb),
      ('acct-2', 500, 'EUR', '{"tier":"std","flags":{"vip":false}}'::jsonb),
      ('acct-untouched', 9999, 'GBP', '{"tier":"archive"}'::jsonb);
    INSERT INTO ts_sp_jobs (id, status, payload) VALUES
      ('job-1', 'queued', '{"kind":"charge"}'::jsonb),
      ('job-2', 'queued', '{"kind":"refund"}'::jsonb);
  `);

  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "kavach-ts-sp-"));
  const ringPath = path.join(dir, "sp.shm");
  const rawPool = new pgMod.Pool({ connectionString: dsn });

  try {
    // 1. Record-time Seed Capture
    const kvRec = init({ service: "ts-billing", ringPath, mode: "record" });
    const collector = new SeedCollector({ maxRows: 25 });
    await collector.introspect(setupClient);
    const recPool = wrapPool(kvRec, rawPool, { seedCollector: collector });

    await kvRec.runStep({ source: "cmd:debit", data: Buffer.from("{}") }, async () => {
      const sel = await recPool.query<{ id: string; balance: string }>(
        "SELECT id, balance FROM ts_sp_accounts WHERE id = $1",
        ["acct-1"],
      );
      assert.equal(Number(sel.rows[0].balance), 1000);
      await recPool.query("UPDATE ts_sp_accounts SET balance = balance - $1 WHERE id = $2", [200, "acct-1"]);
      await recPool.query("UPDATE ts_sp_accounts SET balance = balance + $1 WHERE id = $2", [50, "acct-2"]);
    });

    const recordedBundle = collector.bundle();
    assert.equal(recordedBundle.schema_hash.length, 64);
    writeSeedSnapshot(kvRec, recordedBundle);
    await kvRec.close();

    // Decode FrameSnapshot from ring
    const ringReader = Ring.open(ringPath);
    const bytes = ringReader.pollOnce();
    ringReader.close();
    assert.ok(bytes);
    const dec = new FrameDecoder();
    dec.feed(bytes);
    const drained = dec.finishEOF();
    const snapFrame = drained.frames.find((f) => f.kind === 0x05);
    assert.ok(snapFrame, "expected FrameSnapshot in ring");
    const snapRecord = decodeRecord(Buffer.concat([Buffer.from([0x06, 0x00]), snapFrame.payload]));
    const hydratedBundle = extractSeedFromRecords([snapRecord]) ?? unmarshalHydrationBundle(recordedBundle ? JSON.stringify(recordedBundle) : "");
    assert.equal(hydratedBundle.tables.length, 1);
    assert.equal(hydratedBundle.tables[0].rows.length, 2, "only 2 touched pre-image rows captured");

    // Add ts_sp_jobs rows to bundle for SKIP LOCKED test
    hydratedBundle.tables.push({
      schema: "public",
      table: "ts_sp_jobs",
      primary_key: ["id"],
      columns: ["id", "status", "payload"],
      rows: [
        [{ t: "string", v: "job-1" }, { t: "string", v: "queued" }, { t: "json", v: { kind: "charge" } }],
        [{ t: "string", v: "job-2" }, { t: "string", v: "queued" }, { t: "json", v: { kind: "refund" } }],
      ],
    });

    // 2. Drop tables & hydrate on schema_hash miss via SavepointPool
    await setupClient.query("DROP TABLE IF EXISTS ts_sp_jobs, ts_sp_accounts CASCADE");

    const kvRep = init({ service: "ts-billing", mode: "replay" });
    const spPool = createSavepointPool(kvRep, { dsn });
    await spPool.hydrate(hydratedBundle);

    // Simulated PR: added column (`currency`, `meta`), batched `ANY($1)`, `ON CONFLICT`,
    // `FOR UPDATE SKIP LOCKED`, JSONB `@>` / `||`, and nested app transactions.
    const addedColRes = await spPool.query<{ id: string; balance: string; currency: string; meta: { tier: string } }>(
      "SELECT id, balance, currency, meta FROM ts_sp_accounts WHERE id = $1",
      ["acct-1"],
    );
    assert.equal(Number(addedColRes.rows[0].balance), 1000);
    assert.equal(addedColRes.rows[0].currency, "USD");
    assert.equal(addedColRes.rows[0].meta.tier, "pro");

    const batchRes = await spPool.query<{ id: string }>(
      "SELECT id, balance FROM ts_sp_accounts WHERE id = ANY($1) ORDER BY id",
      [["acct-1", "acct-2"]],
    );
    assert.equal(batchRes.rows.length, 2);

    await spPool.query("BEGIN");
    await spPool.query(
      `INSERT INTO ts_sp_accounts (id, balance, currency, meta) VALUES ($1, $2, $3, $4::jsonb)
       ON CONFLICT (id) DO UPDATE SET balance = ts_sp_accounts.balance + EXCLUDED.balance,
       meta = ts_sp_accounts.meta || '{"redelivered":true}'::jsonb`,
      ["acct-1", 50, "USD", JSON.stringify({ source: "upsert" })],
    );
    const jobRes = await spPool.query<{ id: string }>(
      "SELECT id FROM ts_sp_jobs WHERE status = $1 ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1",
      ["queued"],
    );
    assert.equal(jobRes.rows[0].id, "job-1");
    const jsonbRes = await spPool.query<{ c: string }>(
      `SELECT count(*)::text AS c FROM ts_sp_accounts WHERE meta @> '{"flags":{"vip":true},"redelivered":true}'::jsonb`,
    );
    assert.equal(Number(jsonbRes.rows[0].c), 1);
    await spPool.query("COMMIT");

    // Reset via ROLLBACK TO SAVEPOINT kv_0 & measure 100 iterations
    const latenciesUs: number[] = [];
    for (let i = 0; i < 100; i++) {
      await spPool.query("UPDATE ts_sp_accounts SET balance = balance + 1 WHERE id = $1", ["acct-1"]);
      const t0 = performance.now();
      await spPool.reset();
      latenciesUs.push((performance.now() - t0) * 1000);
    }
    latenciesUs.sort((a, b) => a - b);
    const p50 = latenciesUs[Math.floor(latenciesUs.length / 2)];
    const p95 = latenciesUs[Math.floor(latenciesUs.length * 0.95)];
    const mean = latenciesUs.reduce((a, b) => a + b, 0) / latenciesUs.length;
    console.log(
      `[TS SavepointReset 100 iters] p50=${p50.toFixed(1)}us mean=${mean.toFixed(1)}us p95=${p95.toFixed(1)}us`,
    );

    // Pre-image restored to 1000!
    const restored = await spPool.query<{ balance: string }>(
      "SELECT balance FROM ts_sp_accounts WHERE id = $1",
      ["acct-1"],
    );
    assert.equal(Number(restored.rows[0].balance), 1000);

    await spPool.end();
  } finally {
    await rawPool.end();
    await setupClient.end();
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
