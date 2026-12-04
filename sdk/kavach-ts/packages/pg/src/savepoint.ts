import crypto from "node:crypto";
import type { Kavach, RingRecord } from "@kavachlabs/core";
import { RecordType } from "@kavachlabs/core";
import {
  type PgDatabaseError,
  type RecordedExec,
  type TypedCell,
  decodeCell,
  defaultCommand,
  defaultCommandTag,
  encodeCell,
  formatPgArgs,
  sqlClassify,
} from "./codec.js";
import type { PgFieldDef, PgQueryConfig, PgQueryResult } from "./pg.js";

export const SEED_BUNDLE_VERSION = 1;
export const SEED_SINK = "pg:seed";
export const OUTER_SAVEPOINT_NAME = "kv_0";
export const DEFAULT_SEED_MAX_ROWS = 50;

export interface PgSeedTable {
  schema: string;
  table: string;
  primary_key: string[];
  columns: string[];
  rows: Array<Array<TypedCell | unknown>>;
}

export interface PgHydrationBundle {
  version: number;
  schema_hash: string;
  schema_ddl: string;
  tables: PgSeedTable[];
}

export interface ColumnMeta {
  name: string;
  typeSQL: string;
  notNull: boolean;
  defaultSQL: string;
}

export interface TableMeta {
  schema: string;
  table: string;
  columns: ColumnMeta[];
  primaryKey: string[];
  createDDL: string;
  indexDDLs: string[];
}

/**
 * Structural interface compatible with both `pg` (`Client` / `PoolClient`) AND
 * `@electric-sql/pglite` (`PGlite.query(sql, params)`), keeping `@kavachlabs/pg`
 * zero-required-dep.
 */
export interface PGliteQueryResult<R = Record<string, unknown>> {
  rows: R[];
  fields?: Array<{ name: string; dataTypeID?: number }>;
  affectedRows?: number;
  rowCount?: number | null;
  command?: string;
}

export interface PGliteCompatibleExecutor {
  query<R = Record<string, unknown>>(sql: string, params?: unknown[]): Promise<PGliteQueryResult<R>>;
  exec?(sql: string): Promise<unknown>;
  close?(): Promise<void>;
  end?(): Promise<void>;
}

/**
 * Computes the deterministic SHA-256 hex digest of schemaDDL and optional
 * migration identifiers, matching Go's `ComputeSchemaHash`.
 */
export function computeSchemaHash(schemaDDL: string, ...migrations: string[]): string {
  const norm = schemaDDL
    .replace(/\r\n/g, "\n")
    .split("\n")
    .map((line) => line.replace(/[ \t]+$/, ""))
    .join("\n")
    .trim();

  const h = crypto.createHash("sha256");
  h.update(norm, "utf8");
  if (migrations.length > 0) {
    const sorted = [...migrations].sort();
    for (const m of sorted) {
      h.update("\n--migration:", "utf8");
      h.update(m.trim(), "utf8");
    }
  }
  return h.digest("hex");
}

export function marshalHydrationBundle(bundle: PgHydrationBundle): Uint8Array {
  const normalized: PgHydrationBundle = {
    version: bundle.version || SEED_BUNDLE_VERSION,
    schema_hash: bundle.schema_hash || (bundle.schema_ddl ? computeSchemaHash(bundle.schema_ddl) : ""),
    schema_ddl: bundle.schema_ddl ?? "",
    tables: bundle.tables ?? [],
  };
  return new Uint8Array(Buffer.from(JSON.stringify(normalized), "utf8"));
}

export function unmarshalHydrationBundle(data: Uint8Array | string): PgHydrationBundle {
  const raw = typeof data === "string" ? data : Buffer.from(data).toString("utf8");
  if (!raw.trim()) {
    throw new Error("kavach-pg: empty pg:seed payload");
  }
  const parsed = JSON.parse(raw) as { kind?: string; bundle?: PgHydrationBundle } & Partial<PgHydrationBundle>;
  const target = parsed.bundle ? parsed.bundle : parsed;
  return {
    version: target.version || SEED_BUNDLE_VERSION,
    schema_hash: target.schema_hash ?? "",
    schema_ddl: target.schema_ddl ?? "",
    tables: Array.isArray(target.tables) ? target.tables : [],
  };
}

/**
 * Writes `bundle` as a FrameSnapshot into `kv.ringWriter()` when active.
 */
export function writeSeedSnapshot(kv: Kavach, bundle: PgHydrationBundle): void {
  if (kv.isOff()) return;
  const writer = kv.ringWriter();
  if (writer) {
    writer.writeSnapshot(marshalHydrationBundle(bundle));
  }
}

/**
 * Emits `bundle` as a `pg:seed` record: inside an active step it records a
 * GatewayCall (`pg:seed`), and outside a step it writes a FrameSnapshot.
 */
export function recordSeed(kv: Kavach, bundle: PgHydrationBundle): void {
  if (!kv.isRecord()) return;
  const data = marshalHydrationBundle(bundle);
  if (kv.activeStep()) {
    kv.recordGateway({
      driver: "pg",
      gateway: SEED_SINK,
      op: SEED_SINK,
      normalizedOp: SEED_SINK,
      keyArgs: [bundle.schema_hash || computeSchemaHash(bundle.schema_ddl)],
      response: data,
      scope: 1,
    });
    return;
  }
  const writer = kv.ringWriter();
  if (writer) {
    writer.writeSnapshot(data);
  }
}

/**
 * Extracts the latest `PgHydrationBundle` from decoded KVRING02 records.
 */
export function extractSeedFromRecords(records: RingRecord[]): PgHydrationBundle | undefined {
  for (let i = records.length - 1; i >= 0; i--) {
    const r = records[i];
    let raw: Uint8Array | undefined;
    if (r.type === RecordType.Snapshot && r.data) {
      raw = r.data;
    } else if (r.type === RecordType.Gateway && r.gateway === SEED_SINK && r.response) {
      raw = r.response;
    } else if (r.type === RecordType.Output && r.sink === SEED_SINK && r.data) {
      raw = r.data;
    }
    if (raw && raw.length > 0) {
      return unmarshalHydrationBundle(raw);
    }
  }
  return undefined;
}

export async function introspectSchema(executor: PGliteCompatibleExecutor): Promise<{
  schemaHash: string;
  schemaDDL: string;
  metas: Map<string, TableMeta>;
}> {
  const colQuery = `
SELECT
  n.nspname AS schema_name,
  c.relname AS table_name,
  a.attname AS column_name,
  pg_catalog.format_type(a.atttypid, a.atttypmod) AS type_sql,
  a.attnotnull AS not_null,
  COALESCE(pg_catalog.pg_get_expr(d.adbin, d.adrelid), '') AS default_sql
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
WHERE c.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
  AND a.attnum > 0
  AND NOT a.attisdropped
ORDER BY n.nspname, c.relname, a.attnum`;

  const colRes = await executor.query<{
    schema_name: string;
    table_name: string;
    column_name: string;
    type_sql: string;
    not_null: boolean;
    default_sql: string;
  }>(colQuery);

  const metas = new Map<string, TableMeta>();
  for (const row of colRes.rows) {
    const key = qualifiedTableKey(row.schema_name, row.table_name);
    let tm = metas.get(key);
    if (!tm) {
      tm = {
        schema: row.schema_name,
        table: row.table_name,
        columns: [],
        primaryKey: [],
        createDDL: "",
        indexDDLs: [],
      };
      metas.set(key, tm);
    }
    tm.columns.push({
      name: row.column_name,
      typeSQL: row.type_sql,
      notNull: Boolean(row.not_null),
      defaultSQL: row.default_sql ?? "",
    });
  }

  try {
    const pkRes = await executor.query<{
      schema_name: string;
      table_name: string;
      column_name: string;
    }>(`
SELECT
  n.nspname AS schema_name,
  c.relname AS table_name,
  a.attname AS column_name
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
WHERE con.contype = 'p'
  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
ORDER BY n.nspname, c.relname, k.ord`);

    for (const row of pkRes.rows) {
      const tm = metas.get(qualifiedTableKey(row.schema_name, row.table_name));
      if (tm) tm.primaryKey.push(row.column_name);
    }
  } catch {
    // Best-effort PK discovery.
  }

  try {
    const idxRes = await executor.query<{
      schemaname: string;
      tablename: string;
      indexdef: string;
    }>(`
SELECT schemaname, tablename, indexdef
FROM pg_catalog.pg_indexes
WHERE schemaname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
ORDER BY schemaname, tablename, indexname`);

    for (const row of idxRes.rows) {
      const tm = metas.get(qualifiedTableKey(row.schemaname, row.tablename));
      if (tm && !row.indexdef.toLowerCase().includes("_pkey ")) {
        tm.indexDDLs.push(makeIndexIfNotExists(row.indexdef));
      }
    }
  } catch {
    // Best-effort index discovery.
  }

  const migrations = await introspectMigrations(executor, metas);
  const keys = [...metas.keys()].sort();
  const schemasSeen = new Set<string>();
  const ddlParts: string[] = [];

  for (const k of keys) {
    const tm = metas.get(k)!;
    if (tm.schema && tm.schema !== "public" && !schemasSeen.has(tm.schema)) {
      schemasSeen.add(tm.schema);
      ddlParts.push(`CREATE SCHEMA IF NOT EXISTS ${quoteIdent(tm.schema)};`);
    }
    tm.createDDL = buildCreateTableDDL(tm);
    ddlParts.push(tm.createDDL, ...tm.indexDDLs);
  }

  const schemaDDL = ddlParts.join("\n");
  const schemaHash = computeSchemaHash(schemaDDL, ...migrations);
  return { schemaHash, schemaDDL, metas };
}

async function introspectMigrations(
  executor: PGliteCompatibleExecutor,
  metas: Map<string, TableMeta>,
): Promise<string[]> {
  const candidates = [
    { schema: "public", table: "schema_migrations", sql: "SELECT version::text AS v FROM public.schema_migrations ORDER BY 1" },
    { schema: "public", table: "goose_db_version", sql: "SELECT version_id::text AS v FROM public.goose_db_version WHERE is_applied ORDER BY 1" },
    { schema: "public", table: "_prisma_migrations", sql: "SELECT migration_name::text AS v FROM public._prisma_migrations WHERE finished_at IS NOT NULL ORDER BY 1" },
    { schema: "drizzle", table: "__drizzle_migrations", sql: "SELECT hash::text AS v FROM drizzle.__drizzle_migrations ORDER BY 1" },
  ];
  const out: string[] = [];
  for (const c of candidates) {
    if (!metas.has(qualifiedTableKey(c.schema, c.table))) continue;
    try {
      const res = await executor.query<{ v: string }>(c.sql);
      for (const r of res.rows) {
        if (r.v !== undefined && r.v !== null) out.push(`${c.table}:${r.v}`);
      }
    } catch {
      // Ignore missing migration columns.
    }
  }
  return out;
}

function buildCreateTableDDL(tm: TableMeta): string {
  const lines: string[] = [];
  for (const col of tm.columns) {
    let line = `  ${quoteIdent(col.name)} ${col.typeSQL}`;
    if (col.notNull) line += " NOT NULL";
    if (col.defaultSQL && !col.defaultSQL.toLowerCase().includes("nextval(")) {
      line += ` DEFAULT ${col.defaultSQL}`;
    }
    lines.push(line);
  }
  if (tm.primaryKey.length > 0) {
    lines.push(`  PRIMARY KEY (${tm.primaryKey.map(quoteIdent).join(", ")})`);
  }
  return `CREATE TABLE IF NOT EXISTS ${quoteTable(tm.schema, tm.table)} (\n${lines.join(",\n")}\n);`;
}

function makeIndexIfNotExists(def: string): string {
  let trimmed = def.trim();
  const upper = trimmed.toUpperCase();
  if (upper.startsWith("CREATE UNIQUE INDEX ") && !upper.startsWith("CREATE UNIQUE INDEX IF NOT EXISTS ")) {
    trimmed = "CREATE UNIQUE INDEX IF NOT EXISTS " + trimmed.slice("CREATE UNIQUE INDEX ".length);
  } else if (upper.startsWith("CREATE INDEX ") && !upper.startsWith("CREATE INDEX IF NOT EXISTS ")) {
    trimmed = "CREATE INDEX IF NOT EXISTS " + trimmed.slice("CREATE INDEX ".length);
  }
  return trimmed.endsWith(";") ? trimmed : `${trimmed};`;
}

export interface SeedCollectorOptions {
  maxRows?: number;
  maxRowsPerTable?: number;
  extraDDL?: string;
  defaultSchema?: string;
}

interface CapturedTable {
  schema: string;
  table: string;
  pk: string[];
  columns: string[];
  rows: TypedCell[][];
  seenPK: Set<string>;
}

/**
 * Captures schema metadata (schema_hash + DDL) and touched row PKs/pre-images
 * (~10-50 rows per capsule) during recording.
 */
export class SeedCollector {
  private readonly maxRows: number;
  private readonly maxRowsPerTable: number;
  private readonly extraDDL: string;
  private readonly defaultSchema: string;
  private source?: PGliteCompatibleExecutor;
  private schemaHash = "";
  private schemaDDL = "";
  private metas = new Map<string, TableMeta>();
  private tables = new Map<string, CapturedTable>();
  private totalRows = 0;
  private introspected = false;

  constructor(opts: SeedCollectorOptions = {}) {
    this.maxRows = opts.maxRows && opts.maxRows > 0 ? opts.maxRows : DEFAULT_SEED_MAX_ROWS;
    this.maxRowsPerTable = opts.maxRowsPerTable ?? 0;
    this.extraDDL = opts.extraDDL ?? "";
    this.defaultSchema = opts.defaultSchema ?? "public";
  }

  setSource(executor: PGliteCompatibleExecutor): void {
    this.source = executor;
  }

  setSchema(ddl: string, ...migrations: string[]): void {
    this.schemaDDL = ddl;
    this.schemaHash = computeSchemaHash(ddl, ...migrations);
  }

  rowCount(): number {
    return this.totalRows;
  }

  async introspect(executor?: PGliteCompatibleExecutor): Promise<void> {
    const src = executor ?? this.source;
    if (!src) throw new Error("kavach-pg: no executor configured for SeedCollector");
    const res = await introspectSchema(src);
    this.source = src;
    this.metas = res.metas;
    if (this.extraDDL) {
      this.schemaDDL = res.schemaDDL ? `${this.extraDDL}\n${res.schemaDDL}` : this.extraDDL;
      this.schemaHash = computeSchemaHash(this.schemaDDL);
    } else {
      this.schemaDDL = res.schemaDDL;
      this.schemaHash = res.schemaHash;
    }
    this.introspected = true;
  }

  private async ensureIntrospected(executor?: PGliteCompatibleExecutor): Promise<PGliteCompatibleExecutor | undefined> {
    const src = executor ?? this.source;
    if (!this.introspected && src) {
      try {
        await this.introspect(src);
      } catch {
        // Ignore introspection failure on minimal mock executors.
      }
    }
    return src;
  }

  addTableRows(
    schema: string,
    table: string,
    primaryKey: string[],
    columns: string[],
    rows: unknown[][],
  ): void {
    const typed = rows.map((row) => row.map((v) => encodeCell(v)));
    this.addTypedRows(schema, table, primaryKey, columns, typed);
  }

  private addTypedRows(
    schema: string,
    table: string,
    primaryKey: string[],
    columns: string[],
    rows: TypedCell[][],
  ): void {
    if (!table || columns.length === 0 || rows.length === 0) return;
    const effSchema = schema || this.defaultSchema;
    const key = qualifiedTableKey(effSchema, table);
    const meta = this.metas.get(key);
    const pk = primaryKey.length > 0 ? primaryKey : (meta?.primaryKey ?? []);
    let ct = this.tables.get(key);
    if (!ct) {
      ct = {
        schema: effSchema,
        table,
        pk: [...pk],
        columns: [...columns],
        rows: [],
        seenPK: new Set(),
      };
      this.tables.set(key, ct);
    }
    if (ct.pk.length === 0 && pk.length > 0) {
      ct.pk = [...pk];
    }

    const colIdx = new Map<string, number>();
    columns.forEach((c, i) => colIdx.set(c, i));
    const pkIdx: number[] = [];
    for (const pkCol of ct.pk) {
      const idx = colIdx.get(pkCol);
      if (idx !== undefined) pkIdx.push(idx);
    }

    for (const row of rows) {
      if (this.totalRows >= this.maxRows) return;
      if (this.maxRowsPerTable > 0 && ct.rows.length >= this.maxRowsPerTable) return;
      const pkKey = buildPKFingerprint(pkIdx, row);
      if (ct.seenPK.has(pkKey)) continue;
      ct.seenPK.add(pkKey);
      const aligned = ct.columns.map((col) => {
        const srcIdx = colIdx.get(col);
        return srcIdx !== undefined && srcIdx < row.length ? row[srcIdx] : ({ t: "null" } as TypedCell);
      });
      ct.rows.push(aligned);
      this.totalRows++;
    }
  }

  async captureBeforeWrite(
    executor: PGliteCompatibleExecutor | undefined,
    sqlStr: string,
    params: unknown[],
  ): Promise<void> {
    const src = await this.ensureIntrospected(executor);
    if (!src) return;
    const remaining = this.maxRows - this.totalRows;
    if (remaining <= 0) return;

    const target = parseSQLTarget(sqlStr, this.defaultSchema);
    if (!target.table) return;

    if (target.kind === "insert") {
      if (!target.rawSQL.toUpperCase().includes("ON CONFLICT")) return;
      const meta = this.metas.get(qualifiedTableKey(target.schema, target.table));
      if (!meta || meta.primaryKey.length === 0) return;
      const pkVals = extractInsertPKValues(target.rawSQL, meta.primaryKey[0], params);
      if (pkVals.length > 0) {
        await this.fetchRowsByPK(src, target.schema, target.table, meta.primaryKey[0], pkVals.slice(0, remaining));
      }
      return;
    }

    if ((target.kind !== "update" && target.kind !== "delete") || !target.whereClause) return;
    const { whereSQL, whereArgs } = remapWhereParams(target.whereClause, params);
    const aliasSelect = target.alias ? `${quoteIdent(target.alias)}.*` : "*";
    const tableRef = target.alias
      ? `${quoteTable(target.schema, target.table)} AS ${quoteIdent(target.alias)}`
      : quoteTable(target.schema, target.table);
    const preSQL = `SELECT ${aliasSelect} FROM ${tableRef} WHERE ${whereSQL} LIMIT ${remaining}`;
    try {
      const res = await src.query(preSQL, whereArgs);
      if (res.rows.length === 0) return;
      const cols = extractResultColumns(res);
      const typedRows = res.rows.map((r) => cols.map((c) => encodeCell((r as Record<string, unknown>)[c])));
      this.addTypedRows(target.schema, target.table, [], cols, typedRows);
    } catch {
      // Non-fatal capture fallback.
    }
  }

  async captureFromSelect(
    executor: PGliteCompatibleExecutor | undefined,
    sqlStr: string,
    res: PGliteQueryResult,
  ): Promise<void> {
    if (!res || res.rows.length === 0) return;
    const src = await this.ensureIntrospected(executor);
    const remaining = this.maxRows - this.totalRows;
    if (remaining <= 0) return;

    const target = parseSQLTarget(sqlStr, this.defaultSchema);
    if (!target.table) return;

    const cols = extractResultColumns(res);
    if (cols.length === 0) return;

    const meta = this.metas.get(qualifiedTableKey(target.schema, target.table));
    if (meta && meta.primaryKey.length === 1 && cols.length < meta.columns.length && src) {
      const pkCol = meta.primaryKey[0];
      const matchedCol = cols.find((c) => c.toLowerCase() === pkCol.toLowerCase());
      if (matchedCol) {
        const pkVals: unknown[] = [];
        const seen = new Set<string>();
        for (const r of res.rows) {
          const val = (r as Record<string, unknown>)[matchedCol];
          if (val !== undefined && val !== null) {
            const k = String(val);
            if (!seen.has(k)) {
              seen.add(k);
              pkVals.push(val);
              if (pkVals.length >= remaining) break;
            }
          }
        }
        if (pkVals.length > 0 && (await this.fetchRowsByPK(src, target.schema, target.table, pkCol, pkVals))) {
          return;
        }
      }
    }

    const typedRows = res.rows.map((r) => cols.map((c) => encodeCell((r as Record<string, unknown>)[c])));
    this.addTypedRows(target.schema, target.table, meta?.primaryKey ?? [], cols, typedRows);
  }

  private async fetchRowsByPK(
    src: PGliteCompatibleExecutor,
    schema: string,
    table: string,
    pkCol: string,
    pkVals: unknown[],
  ): Promise<boolean> {
    if (pkVals.length === 0) return false;
    const placeholders = pkVals.map((_, i) => `$${i + 1}`).join(", ");
    const sql = `SELECT * FROM ${quoteTable(schema, table)} WHERE ${quoteIdent(pkCol)} IN (${placeholders})`;
    try {
      const res = await src.query(sql, pkVals);
      if (res.rows.length === 0) return false;
      const cols = extractResultColumns(res);
      const typedRows = res.rows.map((r) => cols.map((c) => encodeCell((r as Record<string, unknown>)[c])));
      this.addTypedRows(schema, table, [pkCol], cols, typedRows);
      return true;
    } catch {
      return false;
    }
  }

  bundle(): PgHydrationBundle {
    const keys = [...this.tables.keys()].sort();
    const tables: PgSeedTable[] = [];
    for (const k of keys) {
      const ct = this.tables.get(k)!;
      if (ct.rows.length === 0) continue;
      tables.push({
        schema: ct.schema,
        table: ct.table,
        primary_key: [...ct.pk],
        columns: [...ct.columns],
        rows: ct.rows.map((r) => r.map((c) => ({ ...c }))),
      });
    }
    const hash = this.schemaHash || (this.schemaDDL ? computeSchemaHash(this.schemaDDL) : "");
    return {
      version: SEED_BUNDLE_VERSION,
      schema_hash: hash,
      schema_ddl: this.schemaDDL,
      tables,
    };
  }
}

// --- Nested Transaction Rewriter (SAVEPOINT kv_app_<depth>) ---

export type TxAction = "forward" | "rewrite" | "commit_local" | "rollback_local";

export interface TxDecision {
  action: TxAction;
  sql: string;
  command: string;
  isBegin?: boolean;
  isCommit?: boolean;
  isRollback?: boolean;
}

/**
 * Rewrites app-level BEGIN/COMMIT/ROLLBACK into `SAVEPOINT kv_app_<depth>` /
 * `RELEASE SAVEPOINT kv_app_<depth>` / `ROLLBACK TO SAVEPOINT kv_app_<depth>`
 * so forwarding COMMIT never closes the outer transaction holding `kv_0`.
 */
export class TxRewriter {
  private _depth = 0;

  depth(): number {
    return this._depth;
  }

  reset(): void {
    this._depth = 0;
  }

  rewrite(sqlStr: string): TxDecision {
    let cleaned = stripSQLCommentsAndSpaces(sqlStr).replace(/;+$/, "").trim();
    if (!cleaned) {
      return { action: "forward", sql: sqlStr, command: defaultCommand(sqlStr) };
    }
    const fields = cleaned.split(/\s+/);
    const verb = fields[0].toUpperCase();

    switch (verb) {
      case "BEGIN":
      case "START": {
        if (verb === "START" && fields[1]?.toUpperCase() !== "TRANSACTION") {
          return { action: "forward", sql: sqlStr, command: defaultCommand(sqlStr) };
        }
        this._depth++;
        return {
          action: "rewrite",
          sql: `SAVEPOINT kv_app_${this._depth}`,
          command: "BEGIN",
          isBegin: true,
        };
      }
      case "COMMIT":
      case "END": {
        if (verb === "END" && fields[1] && !["TRANSACTION", "WORK"].includes(fields[1].toUpperCase())) {
          return { action: "forward", sql: sqlStr, command: defaultCommand(sqlStr) };
        }
        if (this._depth <= 0) {
          return { action: "commit_local", sql: "", command: "COMMIT", isCommit: true };
        }
        const sp = `kv_app_${this._depth}`;
        this._depth--;
        return {
          action: "rewrite",
          sql: `RELEASE SAVEPOINT ${sp}`,
          command: "COMMIT",
          isCommit: true,
        };
      }
      case "ROLLBACK": {
        const sub = fields[1]?.toUpperCase();
        if (sub === "TO" || sub === "PREPARED") {
          return { action: "forward", sql: sqlStr, command: "ROLLBACK" };
        }
        if (this._depth <= 0) {
          return { action: "rollback_local", sql: "", command: "ROLLBACK", isRollback: true };
        }
        const sp = `kv_app_${this._depth}`;
        this._depth--;
        return {
          action: "rewrite",
          sql: `ROLLBACK TO SAVEPOINT ${sp}`,
          command: "ROLLBACK",
          isRollback: true,
        };
      }
      default:
        return { action: "forward", sql: sqlStr, command: defaultCommand(sqlStr) };
    }
  }
}

// --- Proxy-Layer Fault Injection ---

export type ProxyFaultCode = "40001" | "25006" | "drop" | "EOF" | "ECONNRESET";

export interface ProxyFaultRule {
  code: ProxyFaultCode | string;
  sqlContains?: string;
  message?: string;
  once?: boolean;
  nth?: number;
}

interface InternalFaultRule extends ProxyFaultRule {
  hits: number;
  fired: boolean;
}

export class ProxyFaultInjector {
  private rules: InternalFaultRule[] = [];

  constructor(...rules: ProxyFaultRule[]) {
    for (const r of rules) this.add(r);
  }

  add(rule: ProxyFaultRule): void {
    this.rules.push({ ...rule, hits: 0, fired: false });
  }

  reset(): void {
    for (const r of this.rules) {
      r.hits = 0;
      r.fired = false;
    }
  }

  clear(): void {
    this.rules = [];
  }

  checkAndThrow(sqlStr: string): void {
    const cls = sqlClassify(sqlStr);
    const lowerSQL = sqlStr.toLowerCase();

    for (const r of this.rules) {
      if (r.once && r.fired) continue;
      if (!r.sqlContains && cls.isTxControl) continue;
      if (r.sqlContains && !lowerSQL.includes(r.sqlContains.toLowerCase())) continue;
      r.hits++;
      if (r.nth && r.nth > 0 && r.hits !== r.nth) continue;
      if (r.once) r.fired = true;

      const code = normalizeFaultCode(r.code);
      if (code === "drop" || code === "EOF" || code === "ECONNRESET") {
        const err = new Error(r.message ?? `kavach-pg: injected proxy connection drop (${code})`) as PgDatabaseError;
        err.code = code === "EOF" ? "EOF" : "ECONNRESET";
        throw err;
      }
      const err = new Error(r.message ?? defaultFaultMessage(code)) as PgDatabaseError;
      err.name = "error";
      err.code = code;
      err.severity = "ERROR";
      throw err;
    }
  }
}

function normalizeFaultCode(code: string): string {
  const upper = code.trim().toUpperCase();
  if (upper === "40001" || upper === "PG_40001") return "40001";
  if (upper === "25006" || upper === "PG_25006") return "25006";
  if (upper === "DROP") return "drop";
  if (upper === "EOF") return "EOF";
  if (upper === "ECONNRESET" || upper === "CONNRESET") return "ECONNRESET";
  return code.trim();
}

function defaultFaultMessage(code: string): string {
  if (code === "40001") return "could not serialize access due to concurrent update";
  if (code === "25006") return "cannot execute statement in a read-only transaction";
  return "injected proxy fault";
}

// --- SavepointWorker (Tmpfs Postgres pg Client AND Embedded PGlite Executor) ---

export interface SavepointWorkerOptions {
  kv?: Kavach;
  executor?: PGliteCompatibleExecutor;
  dsn?: string;
  faultInjector?: ProxyFaultInjector;
  argNormalizer?: (sql: string, args: string[]) => string[];
  writeSink?: (sql: string, args: string[]) => string;
}

interface PendingOutput {
  sink: string;
  sql: string;
  normSQL: string;
  args: string[];
  tag: string;
  affected: number;
}

export class SavepointWorker {
  private kv?: Kavach;
  private executor?: PGliteCompatibleExecutor;
  private readonly dsn?: string;
  private ownsExecutor = false;
  private readonly _faultInjector: ProxyFaultInjector;
  private readonly argNormalizer?: (sql: string, args: string[]) => string[];
  private readonly writeSink?: (sql: string, args: string[]) => string;
  private readonly tx = new TxRewriter();
  private schemaHash = "";
  private bundleHash = "";
  private hydrated = false;
  private inOuterTx = false;
  private pendingOutputs: PendingOutput[][] = [];
  private _lastResetDurationMs = 0;
  private opChain: Promise<unknown> = Promise.resolve();

  constructor(opts: SavepointWorkerOptions = {}) {
    this.kv = opts.kv;
    this.executor = opts.executor;
    this.dsn = opts.dsn;
    this._faultInjector = opts.faultInjector ?? new ProxyFaultInjector();
    this.argNormalizer = opts.argNormalizer;
    this.writeSink = opts.writeSink;
  }

  faultInjector(): ProxyFaultInjector {
    return this._faultInjector;
  }

  setKavach(kv: Kavach): void {
    this.kv = kv;
  }

  currentSchemaHash(): string {
    return this.schemaHash;
  }

  lastResetDurationMs(): number {
    return this._lastResetDurationMs;
  }

  private enqueue<T>(fn: () => Promise<T>): Promise<T> {
    const next = this.opChain.then(fn, fn);
    this.opChain = next.then(
      () => undefined,
      () => undefined,
    );
    return next;
  }

  private async ensureConnected(): Promise<PGliteCompatibleExecutor> {
    if (this.executor) return this.executor;
    if (!this.dsn) {
      throw new Error("kavach-pg: SavepointWorker requires either executor or dsn");
    }
    const pgModuleName = "pg";
    const pgMod = (await import(pgModuleName)) as unknown as {
      Client: new (cfg: { connectionString: string }) => PGliteCompatibleExecutor & { connect(): Promise<void> };
    };
    const client = new pgMod.Client({ connectionString: this.dsn });
    await client.connect();
    this.executor = client;
    this.ownsExecutor = true;
    return client;
  }

  private async execDDL(exec: PGliteCompatibleExecutor, ddl: string): Promise<void> {
    if (!ddl.trim()) return;
    if (typeof exec.exec === "function") {
      await exec.exec(ddl);
      return;
    }
    // `pg` simple query supports multi-statement DDL when no params are passed.
    await exec.query(ddl);
  }

  async hydrate(bundle: PgHydrationBundle): Promise<void> {
    return this.enqueue(async () => {
      const exec = await this.ensureConnected();
      const bBytes = marshalHydrationBundle(bundle);
      const bHash = crypto.createHash("sha256").update(bBytes).digest("hex");

      if (this.hydrated && this.inOuterTx && this.bundleHash === bHash) {
        await this.resetInternal(exec);
        return;
      }

      if (this.inOuterTx) {
        try {
          await exec.query("ROLLBACK");
        } catch {
          // Ignore rollback errors on dirty state.
        }
        this.inOuterTx = false;
        this.tx.reset();
        this.pendingOutputs = [];
      }

      const targetHash = bundle.schema_hash || (bundle.schema_ddl ? computeSchemaHash(bundle.schema_ddl) : "");
      if (targetHash && this.schemaHash !== targetHash && bundle.schema_ddl.trim()) {
        await this.execDDL(exec, bundle.schema_ddl);
        this.schemaHash = targetHash;
      }

      await exec.query("BEGIN");
      this.inOuterTx = true;
      try {
        await this.seedTables(exec, bundle.tables);
        await exec.query(`SAVEPOINT ${OUTER_SAVEPOINT_NAME}`);
      } catch (e) {
        try {
          await exec.query("ROLLBACK");
        } catch {
          // ignore
        }
        this.inOuterTx = false;
        throw e;
      }
      this.hydrated = true;
      this.bundleHash = bHash;
      this.tx.reset();
      this.pendingOutputs = [];
    });
  }

  private async seedTables(exec: PGliteCompatibleExecutor, tables: PgSeedTable[]): Promise<void> {
    const refs = tables.filter((t) => t.table).map((t) => quoteTable(t.schema || "public", t.table));
    if (refs.length > 0) {
      try {
        await exec.query(`TRUNCATE TABLE ${refs.join(", ")} RESTART IDENTITY CASCADE`);
      } catch {
        for (const ref of refs) {
          await exec.query(`DELETE FROM ${ref}`);
        }
      }
    }

    for (const tbl of tables) {
      if (!tbl.table || tbl.columns.length === 0 || tbl.rows.length === 0) continue;
      const colIdents = tbl.columns.map(quoteIdent).join(", ");
      const params: unknown[] = [];
      let pIdx = 1;
      const valueTuples: string[] = [];
      for (const row of tbl.rows) {
        const phs: string[] = [];
        for (let c = 0; c < tbl.columns.length; c++) {
          phs.push(`$${pIdx++}`);
          const rawCell = c < row.length ? row[c] : null;
          params.push(decodeSeedValue(rawCell));
        }
        valueTuples.push(`(${phs.join(", ")})`);
      }

      let sql = `INSERT INTO ${quoteTable(tbl.schema || "public", tbl.table)} (${colIdents}) OVERRIDING SYSTEM VALUE VALUES ${valueTuples.join(", ")}`;
      if (tbl.primary_key && tbl.primary_key.length > 0) {
        const pkList = tbl.primary_key.map(quoteIdent).join(", ");
        const updates = tbl.columns.map((c) => `${quoteIdent(c)} = EXCLUDED.${quoteIdent(c)}`).join(", ");
        sql += ` ON CONFLICT (${pkList}) DO UPDATE SET ${updates}`;
      }
      await exec.query(sql, params);
    }
  }

  async reset(): Promise<void> {
    return this.enqueue(async () => {
      const exec = await this.ensureConnected();
      await this.resetInternal(exec);
    });
  }

  private async resetInternal(exec: PGliteCompatibleExecutor): Promise<void> {
    if (!this.inOuterTx) {
      throw new Error("kavach-pg: SavepointWorker not hydrated (no outer transaction)");
    }
    const t0 = performance.now();
    await exec.query(`ROLLBACK TO SAVEPOINT ${OUTER_SAVEPOINT_NAME}`);
    this._lastResetDurationMs = performance.now() - t0;
    this.tx.reset();
    this.pendingOutputs = [];
    this._faultInjector.reset();
  }

  async query<R = Record<string, unknown>>(
    textOrConfig: string | PgQueryConfig,
    values?: unknown[],
  ): Promise<PgQueryResult<R>> {
    return this.enqueue(async () => {
      const exec = await this.ensureConnected();
      const sqlStr = typeof textOrConfig === "string" ? textOrConfig : textOrConfig.text;
      const params = typeof textOrConfig === "string" ? (values ?? []) : (textOrConfig.values ?? []);
      const rowMode = typeof textOrConfig === "string" ? undefined : textOrConfig.rowMode;

      this._faultInjector.checkAndThrow(sqlStr);

      const dec = this.tx.rewrite(sqlStr);
      if (dec.action === "commit_local") {
        this.handleTxCommitOutputs();
        return { command: dec.command, rowCount: null, oid: null, rows: [], fields: [] };
      }
      if (dec.action === "rollback_local") {
        this.handleTxRollbackOutputs();
        return { command: dec.command, rowCount: null, oid: null, rows: [], fields: [] };
      }
      if (dec.action === "rewrite") {
        await exec.query(dec.sql);
        if (dec.isCommit) this.handleTxCommitOutputs();
        else if (dec.isRollback) this.handleTxRollbackOutputs();
        return { command: dec.command, rowCount: null, oid: null, rows: [], fields: [] };
      }

      const rawRes = await exec.query<R>(sqlStr, params);
      const cls = sqlClassify(sqlStr);
      const count = rawRes.rowCount ?? rawRes.affectedRows ?? rawRes.rows.length;
      if (cls.isWrite && !cls.isTxControl) {
        const argStrs = formatPgArgs(params);
        this.recordOrBufferOutput(sqlStr, cls.normSQL, argStrs, defaultCommandTag(sqlStr, count), count);
      }

      const fields: PgFieldDef[] = (rawRes.fields ?? []).map((f) => ({
        name: f.name,
        dataTypeID: f.dataTypeID,
      }));
      let rows = rawRes.rows;
      if (rowMode === "array" && rows.length > 0 && !Array.isArray(rows[0])) {
        const cols = fields.length > 0 ? fields.map((f) => f.name) : Object.keys(rows[0] as Record<string, unknown>);
        rows = rows.map((r) => cols.map((c) => (r as Record<string, unknown>)[c]) as unknown as R);
      }
      return {
        command: rawRes.command ?? defaultCommand(sqlStr),
        rowCount: count,
        oid: null,
        rows,
        fields,
      };
    });
  }

  private recordOrBufferOutput(
    sql: string,
    normSQL: string,
    args: string[],
    tag: string,
    affected: number,
  ): void {
    if (!this.kv || !this.kv.isReplay() || !this.kv.activeStep()) return;
    const sink = this.writeSink ? this.writeSink(sql, args) : "pg:exec";
    if (!sink) return;
    const finalArgs = this.argNormalizer ? this.argNormalizer(sql, args) : args;
    const item: PendingOutput = { sink, sql, normSQL, args: finalArgs, tag, affected };
    const depth = this.tx.depth();
    if (depth > 0) {
      while (this.pendingOutputs.length < depth) {
        this.pendingOutputs.push([]);
      }
      this.pendingOutputs[depth - 1].push(item);
      return;
    }
    this.emitOutput(item);
  }

  private handleTxCommitOutputs(): void {
    if (this.pendingOutputs.length === 0) return;
    const top = this.pendingOutputs.pop()!;
    if (this.pendingOutputs.length > 0) {
      this.pendingOutputs[this.pendingOutputs.length - 1].push(...top);
      return;
    }
    for (const item of top) this.emitOutput(item);
  }

  private handleTxRollbackOutputs(): void {
    if (this.pendingOutputs.length > 0) {
      this.pendingOutputs.pop();
    }
  }

  private emitOutput(item: PendingOutput): void {
    if (!this.kv) return;
    const rec: RecordedExec = {
      sql: item.sql,
      normalized_sql: item.normSQL,
    };
    if (item.args.length > 0) rec.args = item.args;
    if (item.tag) rec.command_tag = item.tag;
    if (item.affected) rec.rows_affected = item.affected;
    this.kv.recordOutput({
      sink: item.sink,
      key: item.normSQL,
      data: new Uint8Array(Buffer.from(JSON.stringify(rec), "utf8")),
    });
  }

  async close(): Promise<void> {
    await this.enqueue(async () => {
      if (this.executor && this.inOuterTx) {
        try {
          await this.executor.query("ROLLBACK");
        } catch {
          // ignore
        }
      }
      this.inOuterTx = false;
      this.hydrated = false;
      if (this.ownsExecutor && this.executor) {
        if (typeof this.executor.end === "function") await this.executor.end();
        else if (typeof this.executor.close === "function") await this.executor.close();
      }
    });
  }
}

// --- Helpers ---

function decodeSeedValue(cell: unknown): unknown {
  if (cell && typeof cell === "object" && "t" in (cell as Record<string, unknown>)) {
    const tc = cell as TypedCell;
    if (tc.t === "json") {
      return tc.v === undefined || tc.v === null ? null : typeof tc.v === "string" ? tc.v : JSON.stringify(tc.v);
    }
    return decodeCell(tc);
  }
  return cell;
}

function extractResultColumns(res: PGliteQueryResult): string[] {
  if (res.fields && res.fields.length > 0) {
    return res.fields.map((f) => f.name);
  }
  if (res.rows.length > 0 && res.rows[0] && typeof res.rows[0] === "object" && !Array.isArray(res.rows[0])) {
    return Object.keys(res.rows[0] as Record<string, unknown>);
  }
  return [];
}

function qualifiedTableKey(schema: string, table: string): string {
  return `${(schema || "public").toLowerCase()}.${table.toLowerCase()}`;
}

function quoteIdent(ident: string): string {
  return `"${ident.replace(/"/g, '""')}"`;
}

function quoteTable(schema: string, table: string): string {
  return `${quoteIdent(schema || "public")}.${quoteIdent(table)}`;
}

function buildPKFingerprint(pkIdx: number[], row: TypedCell[]): string {
  if (pkIdx.length === 0) {
    return crypto.createHash("sha256").update(JSON.stringify(row)).digest("hex");
  }
  return pkIdx.map((idx) => (idx < row.length ? `${row[idx].t}:${String(row[idx].v)}` : "")).join("|");
}

function stripSQLCommentsAndSpaces(s: string): string {
  let out = "";
  let inSingle = false;
  let inDouble = false;
  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (!inSingle && !inDouble) {
      if (ch === "-" && s[i + 1] === "-") {
        while (i < s.length && s[i] !== "\n") i++;
        out += " ";
        continue;
      }
      if (ch === "/" && s[i + 1] === "*") {
        i += 2;
        while (i + 1 < s.length && !(s[i] === "*" && s[i + 1] === "/")) i++;
        i++;
        out += " ";
        continue;
      }
    }
    if (ch === "'" && !inDouble) inSingle = !inSingle;
    else if (ch === '"' && !inSingle) inDouble = !inDouble;
    out += ch;
  }
  return out.trim();
}

function unquoteIdent(s: string): string {
  const trimmed = s.trim();
  if (trimmed.length >= 2 && trimmed.startsWith('"') && trimmed.endsWith('"')) {
    return trimmed.slice(1, -1).replace(/""/g, '"');
  }
  return trimmed;
}

function splitQualifiedName(raw: string, defaultSchema: string): { schema: string; table: string } {
  const parts = raw.split(".");
  if (parts.length >= 2) {
    return { schema: unquoteIdent(parts[0]), table: unquoteIdent(parts[1]) };
  }
  return { schema: defaultSchema, table: unquoteIdent(parts[0]) };
}

const RE_FROM_TABLE = /\bFROM\s+((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)/is;
const RE_UPDATE_TABLE = /^\s*UPDATE\s+(?:ONLY\s+)?((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?\s+SET\b/is;
const RE_DELETE_TABLE = /^\s*DELETE\s+FROM\s+(?:ONLY\s+)?((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?/is;
const RE_INSERT_TABLE = /^\s*INSERT\s+INTO\s+((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)/is;
const RE_WHERE_CLAUSE = /\bWHERE\s+(.+?)(?:\s+\b(?:RETURNING|ORDER\s+BY|GROUP\s+BY|HAVING|LIMIT|OFFSET|FOR\s+UPDATE|FOR\s+SHARE|FOR\s+NO\s+KEY\s+UPDATE|FOR\s+KEY\s+SHARE)\b|;?\s*$)/is;
const RE_INSERT_COLS_VALS = /INSERT\s+INTO\s+\S+\s*\(([^)]+)\)\s*VALUES\s*\(([^)]+)\)/is;

function parseSQLTarget(sqlStr: string, defaultSchema: string): {
  kind: string;
  schema: string;
  table: string;
  alias: string;
  whereClause: string;
  rawSQL: string;
} {
  const cleaned = stripSQLCommentsAndSpaces(sqlStr);
  const upper = cleaned.toUpperCase();
  let kind = "";
  let schema = defaultSchema;
  let table = "";
  let alias = "";

  if (upper.startsWith("UPDATE")) {
    kind = "update";
    const m = RE_UPDATE_TABLE.exec(cleaned);
    if (m) {
      ({ schema, table } = splitQualifiedName(m[1], defaultSchema));
      if (m[2] && m[2].toUpperCase() !== "SET") alias = m[2];
    }
  } else if (upper.startsWith("DELETE")) {
    kind = "delete";
    const m = RE_DELETE_TABLE.exec(cleaned);
    if (m) {
      ({ schema, table } = splitQualifiedName(m[1], defaultSchema));
      if (m[2] && !["WHERE", "RETURNING", "USING"].includes(m[2].toUpperCase())) alias = m[2];
    }
  } else if (upper.startsWith("INSERT")) {
    kind = "insert";
    const m = RE_INSERT_TABLE.exec(cleaned);
    if (m) ({ schema, table } = splitQualifiedName(m[1], defaultSchema));
  } else if (upper.startsWith("SELECT")) {
    kind = "select";
    const m = RE_FROM_TABLE.exec(cleaned);
    if (m) ({ schema, table } = splitQualifiedName(m[1], defaultSchema));
  }

  const wm = RE_WHERE_CLAUSE.exec(cleaned);
  return {
    kind,
    schema,
    table,
    alias,
    whereClause: wm ? wm[1].trim() : "",
    rawSQL: cleaned,
  };
}

function remapWhereParams(whereClause: string, origArgs: unknown[]): { whereSQL: string; whereArgs: unknown[] } {
  if (!whereClause || origArgs.length === 0) return { whereSQL: whereClause, whereArgs: [] };
  const mapping = new Map<number, number>();
  const whereArgs: unknown[] = [];
  let out = "";
  let inSingle = false;
  let inDouble = false;

  for (let i = 0; i < whereClause.length; i++) {
    const ch = whereClause[i];
    if (ch === "'" && !inDouble) {
      out += ch;
      if (inSingle && whereClause[i + 1] === "'") {
        i++;
        out += "'";
        continue;
      }
      inSingle = !inSingle;
      continue;
    }
    if (ch === '"' && !inSingle) {
      inDouble = !inDouble;
      out += ch;
      continue;
    }
    if (!inSingle && !inDouble && ch === "$" && whereClause[i + 1] >= "1" && whereClause[i + 1] <= "9") {
      let j = i + 1;
      while (j < whereClause.length && whereClause[j] >= "0" && whereClause[j] <= "9") j++;
      const idx = Number(whereClause.slice(i + 1, j));
      if (idx >= 1 && idx <= origArgs.length) {
        let newIdx = mapping.get(idx);
        if (newIdx === undefined) {
          whereArgs.push(origArgs[idx - 1]);
          newIdx = whereArgs.length;
          mapping.set(idx, newIdx);
        }
        out += `$${newIdx}`;
        i = j - 1;
        continue;
      }
    }
    out += ch;
  }
  return { whereSQL: out, whereArgs };
}

function extractInsertPKValues(sqlStr: string, pkCol: string, args: unknown[]): unknown[] {
  const m = RE_INSERT_COLS_VALS.exec(sqlStr);
  if (!m) return [];
  const cols = m[1].split(",").map((c) => unquoteIdent(c.trim()));
  const vals = m[2].split(",").map((v) => v.trim());
  const pkIdx = cols.findIndex((c) => c.toLowerCase() === pkCol.toLowerCase());
  if (pkIdx < 0 || pkIdx >= vals.length) return [];
  const tok = vals[pkIdx];
  if (tok.startsWith("$")) {
    const idx = Number(tok.slice(1));
    if (idx >= 1 && idx <= args.length) return [args[idx - 1]];
  } else if (tok.startsWith("'") && tok.endsWith("'")) {
    return [tok.slice(1, -1)];
  } else if (/^-?\d+$/.test(tok)) {
    return [Number(tok)];
  }
  return [];
}
