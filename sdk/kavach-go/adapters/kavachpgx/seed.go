package kavachpgx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kavachlabs/kavach-go"
	"github.com/kavachlabs/kavach-go/ring"
)

const (
	// SeedBundleVersion is the current PgHydrationBundle schema version.
	SeedBundleVersion = 1
	// SeedSink is the canonical record/snapshot tag for PgHydrationBundle payloads.
	SeedSink = "pg:seed"
	// OuterSavepointName is the baseline savepoint reset between replay variants.
	OuterSavepointName = "kv_0"
	// DefaultSeedMaxRows bounds pre-image rows captured per capsule.
	DefaultSeedMaxRows = 50
)

// PgHydrationBundle stores the schema fingerprint, DDL, and minimal pre-image
// row seed (~10-50 touched rows) captured during recording for Postgres
// savepoint-based replay hydration.
type PgHydrationBundle struct {
	Version    int           `json:"version"`
	SchemaHash string        `json:"schema_hash"`
	SchemaDDL  string        `json:"schema_ddl"`
	Tables     []PgSeedTable `json:"tables"`
}

// PgSeedTable holds the primary key, columns, and pre-image rows for one table.
type PgSeedTable struct {
	Schema     string        `json:"schema"`
	Table      string        `json:"table"`
	PrimaryKey []string      `json:"primary_key"`
	Columns    []string      `json:"columns"`
	Rows       [][]TypedCell `json:"rows"`
}

// TableMeta describes a discovered PostgreSQL table from information_schema / pg_catalog.
type TableMeta struct {
	Schema     string
	Table      string
	Columns    []ColumnMeta
	PrimaryKey []string
	CreateDDL  string
	IndexDDLs  []string
}

// ColumnMeta describes one column of a PostgreSQL table.
type ColumnMeta struct {
	Name       string
	TypeSQL    string
	NotNull    bool
	DefaultSQL string
}

// QueryExecer is the minimal query/exec interface needed by SeedCollector and
// schema introspection (*pgx.Conn, *pgxpool.Pool, or *Pool).
type QueryExecer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ComputeSchemaHash returns the deterministic SHA-256 hex digest of schemaDDL
// combined with optional migration version strings.
func ComputeSchemaHash(schemaDDL string, migrations ...string) string {
	norm := strings.ReplaceAll(schemaDDL, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	canonical := strings.TrimSpace(strings.Join(lines, "\n"))

	h := sha256.New()
	h.Write([]byte(canonical))
	if len(migrations) > 0 {
		cp := append([]string(nil), migrations...)
		sort.Strings(cp)
		for _, m := range cp {
			h.Write([]byte("\n--migration:"))
			h.Write([]byte(strings.TrimSpace(m)))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type seedEnvelope struct {
	Kind   string             `json:"kind,omitempty"`
	Bundle *PgHydrationBundle `json:"bundle,omitempty"`
}

// MarshalHydrationBundle serializes bundle into JSON bytes.
func MarshalHydrationBundle(b *PgHydrationBundle) ([]byte, error) {
	if b == nil {
		return nil, errors.New("kavachpgx: nil PgHydrationBundle")
	}
	cp := *b
	if cp.Version == 0 {
		cp.Version = SeedBundleVersion
	}
	if cp.SchemaHash == "" && cp.SchemaDDL != "" {
		cp.SchemaHash = ComputeSchemaHash(cp.SchemaDDL)
	}
	return json.Marshal(&cp)
}

// UnmarshalHydrationBundle decodes a PgHydrationBundle from either raw bundle JSON
// or a pg:seed envelope.
func UnmarshalHydrationBundle(data []byte) (*PgHydrationBundle, error) {
	if len(data) == 0 {
		return nil, errors.New("kavachpgx: empty pg:seed payload")
	}
	var out *PgHydrationBundle
	var env seedEnvelope
	if err := json.Unmarshal(data, &env); err == nil && env.Bundle != nil {
		out = env.Bundle
	} else {
		var b PgHydrationBundle
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, fmt.Errorf("kavachpgx: decode PgHydrationBundle: %w", err)
		}
		out = &b
	}
	if out.Version == 0 {
		out.Version = SeedBundleVersion
	}
	return out, nil
}

// WriteSeedSnapshot writes bundle as a FrameSnapshot into kv's RingWriter (when active).
// Must be called outside an active step for KVRING02 FrameSnapshot ordering.
func WriteSeedSnapshot(kv *kavach.Kavach, bundle *PgHydrationBundle) error {
	if kv == nil || kv.IsOff() || bundle == nil {
		return nil
	}
	data, err := MarshalHydrationBundle(bundle)
	if err != nil {
		return err
	}
	if w := kv.RingWriter(); w != nil {
		return w.WriteSnapshot(data)
	}
	return nil
}

// RecordSeed emits bundle as a pg:seed record: inside an active step it records
// a GatewayCall ("pg:seed"), and outside a step it writes a FrameSnapshot.
func RecordSeed(ctx context.Context, kv *kavach.Kavach, bundle *PgHydrationBundle) error {
	if kv == nil || !kv.IsRecord() || bundle == nil {
		return nil
	}
	data, err := MarshalHydrationBundle(bundle)
	if err != nil {
		return err
	}
	if _, ok := kv.ActiveStep(ctx); ok {
		kv.RecordGateway(ctx, kavach.GatewayCall{
			Driver:       "pg",
			Gateway:      SeedSink,
			Op:           SeedSink,
			NormalizedOp: SeedSink,
			KeyArgs:      []string{bundle.SchemaHash},
			Response:     data,
			Scope:        ring.ScopeLocal,
		})
		return nil
	}
	if w := kv.RingWriter(); w != nil {
		return w.WriteSnapshot(data)
	}
	return nil
}

// ExtractSeedFromRecords finds and decodes the latest PgHydrationBundle stored in
// a slice of KVRING02 records (matching RecordSnapshot, pg:seed Gateway, or pg:seed Output).
func ExtractSeedFromRecords(recs []ring.Record) (*PgHydrationBundle, bool, error) {
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		var raw []byte
		switch r.Type {
		case ring.RecordSnapshot:
			raw = r.Data
		case ring.RecordGateway:
			if r.Gateway == SeedSink {
				raw = r.Response
			}
		case ring.RecordOutput:
			if r.Sink == SeedSink {
				raw = r.Data
			}
		}
		if len(raw) > 0 {
			b, err := UnmarshalHydrationBundle(raw)
			if err != nil {
				return nil, true, err
			}
			return b, true, nil
		}
	}
	return nil, false, nil
}

// IntrospectSchema inspects user tables, primary keys, indexes, and common
// migration tables via pg_catalog / information_schema to synthesize deterministic
// DDL and compute its SHA-256 schema_hash.
func IntrospectSchema(ctx context.Context, q QueryExecer) (schemaHash string, schemaDDL string, metas map[string]*TableMeta, err error) {
	if q == nil {
		return "", "", nil, errors.New("kavachpgx: nil query execer for schema introspection")
	}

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
ORDER BY n.nspname, c.relname, a.attnum`

	rows, err := q.Query(ctx, colQuery)
	if err != nil {
		return "", "", nil, fmt.Errorf("kavachpgx: introspect columns: %w", err)
	}
	metas = make(map[string]*TableMeta)
	for rows.Next() {
		var schemaName, tableName, colName, typeSQL, defaultSQL string
		var notNull bool
		if err := rows.Scan(&schemaName, &tableName, &colName, &typeSQL, &notNull, &defaultSQL); err != nil {
			rows.Close()
			return "", "", nil, err
		}
		key := qualifiedTableKey(schemaName, tableName)
		tm := metas[key]
		if tm == nil {
			tm = &TableMeta{Schema: schemaName, Table: tableName}
			metas[key] = tm
		}
		tm.Columns = append(tm.Columns, ColumnMeta{
			Name:       colName,
			TypeSQL:    typeSQL,
			NotNull:    notNull,
			DefaultSQL: defaultSQL,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", "", nil, err
	}
	rows.Close()

	// Discover primary keys.
	const pkQuery = `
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
ORDER BY n.nspname, c.relname, k.ord`

	if pkRows, err := q.Query(ctx, pkQuery); err == nil {
		for pkRows.Next() {
			var schemaName, tableName, colName string
			if pkRows.Scan(&schemaName, &tableName, &colName) == nil {
				if tm := metas[qualifiedTableKey(schemaName, tableName)]; tm != nil {
					tm.PrimaryKey = append(tm.PrimaryKey, colName)
				}
			}
		}
		pkRows.Close()
	}

	// Discover non-PK indexes (including UNIQUE constraints needed for ON CONFLICT).
	const idxQuery = `
SELECT schemaname, tablename, indexdef
FROM pg_catalog.pg_indexes
WHERE schemaname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
ORDER BY schemaname, tablename, indexname`

	if idxRows, err := q.Query(ctx, idxQuery); err == nil {
		for idxRows.Next() {
			var schemaName, tableName, indexDef string
			if idxRows.Scan(&schemaName, &tableName, &indexDef) == nil {
				if tm := metas[qualifiedTableKey(schemaName, tableName)]; tm != nil && !strings.Contains(strings.ToLower(indexDef), "_pkey ") {
					tm.IndexDDLs = append(tm.IndexDDLs, makeIndexIfNotExists(indexDef))
				}
			}
		}
		idxRows.Close()
	}

	migrations := introspectMigrations(ctx, q, metas)

	keys := make([]string, 0, len(metas))
	for k := range metas {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	schemasSeen := make(map[string]bool)
	var ddlParts []string
	for _, k := range keys {
		tm := metas[k]
		if tm.Schema != "" && tm.Schema != "public" && !schemasSeen[tm.Schema] {
			schemasSeen[tm.Schema] = true
			ddlParts = append(ddlParts, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", quoteIdent(tm.Schema)))
		}
		tm.CreateDDL = buildCreateTableDDL(tm)
		ddlParts = append(ddlParts, tm.CreateDDL)
		ddlParts = append(ddlParts, tm.IndexDDLs...)
	}

	schemaDDL = strings.Join(ddlParts, "\n")
	schemaHash = ComputeSchemaHash(schemaDDL, migrations...)
	return schemaHash, schemaDDL, metas, nil
}

func introspectMigrations(ctx context.Context, q QueryExecer, metas map[string]*TableMeta) []string {
	candidates := []struct {
		schema, table, query string
	}{
		{"public", "schema_migrations", "SELECT version::text FROM public.schema_migrations ORDER BY 1"},
		{"public", "goose_db_version", "SELECT version_id::text FROM public.goose_db_version WHERE is_applied ORDER BY 1"},
		{"public", "_prisma_migrations", "SELECT migration_name::text FROM public._prisma_migrations WHERE finished_at IS NOT NULL ORDER BY 1"},
		{"drizzle", "__drizzle_migrations", "SELECT hash::text FROM drizzle.__drizzle_migrations ORDER BY 1"},
	}
	var out []string
	for _, c := range candidates {
		if metas[qualifiedTableKey(c.schema, c.table)] == nil {
			continue
		}
		rows, err := q.Query(ctx, c.query)
		if err != nil {
			continue
		}
		for rows.Next() {
			var v string
			if rows.Scan(&v) == nil {
				out = append(out, c.table+":"+v)
			}
		}
		rows.Close()
	}
	return out
}

func buildCreateTableDDL(tm *TableMeta) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS ")
	b.WriteString(quoteTable(tm.Schema, tm.Table))
	b.WriteString(" (\n")
	for i, col := range tm.Columns {
		b.WriteString("  ")
		b.WriteString(quoteIdent(col.Name))
		b.WriteByte(' ')
		// Keep plain type without nextval(...) defaults so hydrated pre-images + explicit IDs
		// work without missing sequence errors.
		b.WriteString(col.TypeSQL)
		if col.NotNull {
			b.WriteString(" NOT NULL")
		}
		if col.DefaultSQL != "" && !strings.Contains(strings.ToLower(col.DefaultSQL), "nextval(") {
			b.WriteString(" DEFAULT ")
			b.WriteString(col.DefaultSQL)
		}
		if i < len(tm.Columns)-1 || len(tm.PrimaryKey) > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	if len(tm.PrimaryKey) > 0 {
		b.WriteString("  PRIMARY KEY (")
		b.WriteString(quoteIdents(tm.PrimaryKey))
		b.WriteString(")\n")
	}
	b.WriteString(");")
	return b.String()
}

func makeIndexIfNotExists(def string) string {
	trimmed := strings.TrimSpace(def)
	upper := strings.ToUpper(trimmed)
	for _, pfx := range []string{"CREATE UNIQUE INDEX ", "CREATE INDEX "} {
		if strings.HasPrefix(upper, pfx) && !strings.HasPrefix(upper, pfx+"IF NOT EXISTS ") {
			trimmed = pfx + "IF NOT EXISTS " + trimmed[len(pfx):]
			break
		}
	}
	if !strings.HasSuffix(trimmed, ";") {
		trimmed += ";"
	}
	return trimmed
}

// SeedCollectorConfig configures record-time schema + pre-image row capture.
type SeedCollectorConfig struct {
	MaxRows         int
	MaxRowsPerTable int
	ExtraDDL        string
	DefaultSchema   string
}

type capturedTable struct {
	schema  string
	table   string
	pk      []string
	columns []string
	rows    [][]TypedCell
	seenPK  map[string]struct{}
}

// SeedCollector captures schema metadata (schema_hash + DDL) and minimal touched
// row pre-images (~10-50 rows per capsule) during recording.
type SeedCollector struct {
	mu           sync.Mutex
	cfg          SeedCollectorConfig
	source       QueryExecer
	schemaHash   string
	schemaDDL    string
	metas        map[string]*TableMeta
	tables       map[string]*capturedTable
	totalRows    int
	introspected bool
}

// NewSeedCollector constructs a SeedCollector with bounded capsule row capture (default 50).
func NewSeedCollector(cfg SeedCollectorConfig) *SeedCollector {
	if cfg.MaxRows <= 0 {
		cfg.MaxRows = DefaultSeedMaxRows
	}
	if cfg.DefaultSchema == "" {
		cfg.DefaultSchema = "public"
	}
	return &SeedCollector{
		cfg:    cfg,
		metas:  make(map[string]*TableMeta),
		tables: make(map[string]*capturedTable),
	}
}

// SetSource attaches a live QueryExecer (such as *pgxpool.Pool or *pgx.Conn)
// used for schema introspection and pre-image lookups.
func (c *SeedCollector) SetSource(q QueryExecer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.source = q
}

// SetSchema sets explicit DDL and computes schema_hash without requiring live introspection.
func (c *SeedCollector) SetSchema(ddl string, migrations ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.schemaDDL = ddl
	c.schemaHash = ComputeSchemaHash(ddl, migrations...)
}

// Introspect discovers schema DDL, primary keys, and schema_hash from q.
func (c *SeedCollector) Introspect(ctx context.Context, q QueryExecer) error {
	if q == nil {
		c.mu.Lock()
		q = c.source
		c.mu.Unlock()
	}
	if q == nil {
		return errors.New("kavachpgx: no QueryExecer configured for SeedCollector")
	}
	hash, ddl, metas, err := IntrospectSchema(ctx, q)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.source = q
	c.metas = metas
	if c.cfg.ExtraDDL != "" {
		if ddl != "" {
			c.schemaDDL = c.cfg.ExtraDDL + "\n" + ddl
		} else {
			c.schemaDDL = c.cfg.ExtraDDL
		}
		c.schemaHash = ComputeSchemaHash(c.schemaDDL)
	} else {
		c.schemaDDL = ddl
		c.schemaHash = hash
	}
	c.introspected = true
	return nil
}

func (c *SeedCollector) ensureIntrospected(ctx context.Context, q QueryExecer) QueryExecer {
	c.mu.Lock()
	src := q
	if src == nil {
		src = c.source
	}
	need := !c.introspected && src != nil
	c.mu.Unlock()
	if need {
		_ = c.Introspect(ctx, src)
	}
	return src
}

// RowCount returns the total number of pre-image rows captured so far.
func (c *SeedCollector) RowCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalRows
}

// AddTableRows records pre-image rows directly for a table (first-seen PK wins).
func (c *SeedCollector) AddTableRows(schema, table string, pk, cols []string, rows [][]any) {
	typed := make([][]TypedCell, len(rows))
	for i, r := range rows {
		cells := make([]TypedCell, len(r))
		for j, v := range r {
			cells[j] = encodeCell(v)
		}
		typed[i] = cells
	}
	c.addTypedRows(schema, table, pk, cols, typed)
}

func (c *SeedCollector) addTypedRows(schema, table string, pk, cols []string, rows [][]TypedCell) {
	if table == "" || len(cols) == 0 || len(rows) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if schema == "" {
		schema = c.cfg.DefaultSchema
	}
	key := qualifiedTableKey(schema, table)
	if len(pk) == 0 {
		if meta := c.metas[key]; meta != nil && len(meta.PrimaryKey) > 0 {
			pk = meta.PrimaryKey
		}
	}
	ct := c.tables[key]
	if ct == nil {
		ct = &capturedTable{
			schema:  schema,
			table:   table,
			pk:      append([]string(nil), pk...),
			columns: append([]string(nil), cols...),
			seenPK:  make(map[string]struct{}),
		}
		c.tables[key] = ct
	}
	if len(ct.pk) == 0 && len(pk) > 0 {
		ct.pk = append([]string(nil), pk...)
	}

	colIdx := make(map[string]int, len(cols))
	for i, col := range cols {
		colIdx[col] = i
	}
	pkIdx := make([]int, 0, len(ct.pk))
	for _, pkCol := range ct.pk {
		if idx, ok := colIdx[pkCol]; ok {
			pkIdx = append(pkIdx, idx)
		}
	}

	for _, row := range rows {
		if c.totalRows >= c.cfg.MaxRows || (c.cfg.MaxRowsPerTable > 0 && len(ct.rows) >= c.cfg.MaxRowsPerTable) {
			return
		}
		pkKey := buildPKFingerprint(pkIdx, row)
		if _, exists := ct.seenPK[pkKey]; exists {
			continue // first-seen pre-image wins
		}
		ct.seenPK[pkKey] = struct{}{}
		aligned := make([]TypedCell, len(ct.columns))
		for i, col := range ct.columns {
			if srcIdx, ok := colIdx[col]; ok && srcIdx < len(row) {
				aligned[i] = row[srcIdx]
			} else {
				aligned[i] = TypedCell{Type: "null"}
			}
		}
		ct.rows = append(ct.rows, aligned)
		c.totalRows++
	}
}

// CaptureBeforeWrite captures pre-image rows touched by an UPDATE, DELETE, or
// INSERT ... ON CONFLICT BEFORE the mutation runs against live Postgres.
func (c *SeedCollector) CaptureBeforeWrite(ctx context.Context, q QueryExecer, sqlStr string, args []any) {
	if c == nil {
		return
	}
	src := c.ensureIntrospected(ctx, q)
	if src == nil {
		return
	}
	c.mu.Lock()
	remaining := c.cfg.MaxRows - c.totalRows
	defSchema := c.cfg.DefaultSchema
	c.mu.Unlock()
	if remaining <= 0 {
		return
	}

	target := parseSQLTarget(sqlStr, defSchema)
	if target.table == "" {
		return
	}
	if target.kind == "insert" {
		c.captureInsertConflictPreImage(ctx, src, target, args, remaining)
		return
	}
	if (target.kind != "update" && target.kind != "delete") || target.whereClause == "" {
		return
	}

	remappedWhere, whereArgs := remapWhereParams(target.whereClause, args)
	aliasSelect := "*"
	tableRef := quoteTable(target.schema, target.table)
	if target.alias != "" {
		aliasSelect = quoteIdent(target.alias) + ".*"
		tableRef += " AS " + quoteIdent(target.alias)
	}
	preSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s LIMIT %d", aliasSelect, tableRef, remappedWhere, remaining)
	rows, err := src.Query(ctx, preSQL, whereArgs...)
	if err != nil {
		return
	}
	rs, err := materializeRows(rows, true)
	if err != nil || len(rs.Rows) == 0 {
		return
	}
	c.addTypedRows(target.schema, target.table, nil, rs.Columns, rs.Rows)
}

func (c *SeedCollector) captureInsertConflictPreImage(ctx context.Context, src QueryExecer, target sqlTargetInfo, args []any, remaining int) {
	if !strings.Contains(strings.ToUpper(target.rawSQL), "ON CONFLICT") {
		return
	}
	c.mu.Lock()
	meta := c.metas[qualifiedTableKey(target.schema, target.table)]
	c.mu.Unlock()
	if meta == nil || len(meta.PrimaryKey) == 0 {
		return
	}
	pkVals := extractInsertPKValues(target.rawSQL, meta.PrimaryKey[0], args)
	if len(pkVals) == 0 {
		return
	}
	if len(pkVals) > remaining {
		pkVals = pkVals[:remaining]
	}
	c.fetchRowsByPK(ctx, src, target.schema, target.table, meta.PrimaryKey[0], pkVals)
}

// CaptureFromSelect captures touched rows returned by a SELECT (or RETURNING)
// query. If the SELECT projected only a subset of columns and a live QueryExecer
// is available, full pre-image rows are fetched by primary key so later PRs that
// add selected columns work with zero UnmatchedGateway errors.
func (c *SeedCollector) CaptureFromSelect(ctx context.Context, q QueryExecer, sqlStr string, _ []any, cols []string, rows [][]TypedCell) {
	if c == nil || len(cols) == 0 || len(rows) == 0 {
		return
	}
	src := c.ensureIntrospected(ctx, q)
	c.mu.Lock()
	remaining := c.cfg.MaxRows - c.totalRows
	defSchema := c.cfg.DefaultSchema
	c.mu.Unlock()
	if remaining <= 0 {
		return
	}

	target := parseSQLTarget(sqlStr, defSchema)
	if target.table == "" {
		return
	}
	c.mu.Lock()
	meta := c.metas[qualifiedTableKey(target.schema, target.table)]
	c.mu.Unlock()

	if meta != nil && len(meta.PrimaryKey) == 1 && len(cols) < len(meta.Columns) && src != nil {
		pkCol := meta.PrimaryKey[0]
		pkIdx := -1
		for i, col := range cols {
			if strings.EqualFold(col, pkCol) {
				pkIdx = i
				break
			}
		}
		if pkIdx >= 0 {
			var pkVals []any
			seen := make(map[string]struct{})
			for _, r := range rows {
				if pkIdx >= len(r) {
					continue
				}
				v, err := decodeCell(r[pkIdx])
				if err != nil || v == nil {
					continue
				}
				k := fmt.Sprint(v)
				if _, ok := seen[k]; !ok {
					seen[k] = struct{}{}
					pkVals = append(pkVals, v)
					if len(pkVals) >= remaining {
						break
					}
				}
			}
			if len(pkVals) > 0 && c.fetchRowsByPK(ctx, src, target.schema, target.table, pkCol, pkVals) {
				return
			}
		}
	}

	var pk []string
	if meta != nil {
		pk = meta.PrimaryKey
	}
	c.addTypedRows(target.schema, target.table, pk, cols, rows)
}

func (c *SeedCollector) fetchRowsByPK(ctx context.Context, src QueryExecer, schema, table, pkCol string, pkVals []any) bool {
	if len(pkVals) == 0 {
		return false
	}
	placeholders := make([]string, len(pkVals))
	for i := range pkVals {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	query := fmt.Sprintf("SELECT * FROM %s WHERE %s IN (%s)",
		quoteTable(schema, table), quoteIdent(pkCol), strings.Join(placeholders, ", "))
	rows, err := src.Query(ctx, query, pkVals...)
	if err != nil {
		return false
	}
	rs, err := materializeRows(rows, true)
	if err != nil || len(rs.Rows) == 0 {
		return false
	}
	c.addTypedRows(schema, table, []string{pkCol}, rs.Columns, rs.Rows)
	return true
}

// Bundle returns a deterministic PgHydrationBundle containing the schema_hash,
// schema_ddl, and all captured pre-image table rows.
func (c *SeedCollector) Bundle() *PgHydrationBundle {
	c.mu.Lock()
	defer c.mu.Unlock()

	keys := make([]string, 0, len(c.tables))
	for k := range c.tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tables := make([]PgSeedTable, 0, len(keys))
	for _, k := range keys {
		ct := c.tables[k]
		if len(ct.rows) == 0 {
			continue
		}
		rowsCopy := make([][]TypedCell, len(ct.rows))
		for i, r := range ct.rows {
			rowsCopy[i] = append([]TypedCell(nil), r...)
		}
		tables = append(tables, PgSeedTable{
			Schema:     ct.schema,
			Table:      ct.table,
			PrimaryKey: append([]string(nil), ct.pk...),
			Columns:    append([]string(nil), ct.columns...),
			Rows:       rowsCopy,
		})
	}
	hash := c.schemaHash
	if hash == "" && c.schemaDDL != "" {
		hash = ComputeSchemaHash(c.schemaDDL)
	}
	return &PgHydrationBundle{
		Version:    SeedBundleVersion,
		SchemaHash: hash,
		SchemaDDL:  c.schemaDDL,
		Tables:     tables,
	}
}

// --- SQL & Cell Helpers ---

func decodeSeedCell(c TypedCell) (any, error) {
	if c.Type == "json" {
		if c.Val == nil {
			return nil, nil
		}
		if s, ok := c.Val.(string); ok {
			return s, nil
		}
		b, err := json.Marshal(c.Val)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	return decodeCell(c)
}

func qualifiedTableKey(schema, table string) string {
	if schema == "" {
		schema = "public"
	}
	return strings.ToLower(schema) + "." + strings.ToLower(table)
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteIdents(idents []string) string {
	quoted := make([]string, len(idents))
	for i, id := range idents {
		quoted[i] = quoteIdent(id)
	}
	return strings.Join(quoted, ", ")
}

func quoteTable(schema, table string) string {
	if schema == "" {
		schema = "public"
	}
	return quoteIdent(schema) + "." + quoteIdent(table)
}

func buildPKFingerprint(pkIdx []int, row []TypedCell) string {
	if len(pkIdx) == 0 {
		b, _ := json.Marshal(row)
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	parts := make([]string, len(pkIdx))
	for i, idx := range pkIdx {
		if idx < len(row) {
			parts[i] = fmt.Sprintf("%s:%v", row[idx].Type, row[idx].Val)
		}
	}
	return strings.Join(parts, "|")
}

type sqlTargetInfo struct {
	kind        string
	schema      string
	table       string
	alias       string
	whereClause string
	rawSQL      string
}

const sqlIdentPat = `(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)`
const sqlQualTablePat = `(` + sqlIdentPat + `(?:\s*\.\s*` + sqlIdentPat + `)?)`

var (
	reFromTable      = regexp.MustCompile(`(?is)\bFROM\s+` + sqlQualTablePat)
	reUpdateTable    = regexp.MustCompile(`(?is)^\s*UPDATE\s+(?:ONLY\s+)?` + sqlQualTablePat + `(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?\s+SET\b`)
	reDeleteTable    = regexp.MustCompile(`(?is)^\s*DELETE\s+FROM\s+(?:ONLY\s+)?` + sqlQualTablePat + `(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?`)
	reInsertTable    = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+` + sqlQualTablePat)
	reWhereClause    = regexp.MustCompile(`(?is)\bWHERE\s+(.+?)(?:\s+\b(?:RETURNING|ORDER\s+BY|GROUP\s+BY|HAVING|LIMIT|OFFSET|FOR\s+UPDATE|FOR\s+SHARE|FOR\s+NO\s+KEY\s+UPDATE|FOR\s+KEY\s+SHARE)\b|;?\s*$)`)
	reInsertColsVals = regexp.MustCompile(`(?is)INSERT\s+INTO\s+\S+\s*\(([^)]+)\)\s*VALUES\s*\(([^)]+)\)`)
)

func parseSQLTarget(sqlStr, defaultSchema string) sqlTargetInfo {
	cleaned := strings.TrimSpace(stripSQLCommentsAndSpaces(sqlStr))
	upper := strings.ToUpper(cleaned)
	info := sqlTargetInfo{schema: defaultSchema, rawSQL: cleaned}

	switch {
	case strings.HasPrefix(upper, "UPDATE"):
		info.kind = "update"
		if m := reUpdateTable.FindStringSubmatch(cleaned); len(m) >= 2 {
			info.schema, info.table = splitQualifiedName(m[1], defaultSchema)
			if len(m) >= 3 && !strings.EqualFold(m[2], "SET") {
				info.alias = m[2]
			}
		}
	case strings.HasPrefix(upper, "DELETE"):
		info.kind = "delete"
		if m := reDeleteTable.FindStringSubmatch(cleaned); len(m) >= 2 {
			info.schema, info.table = splitQualifiedName(m[1], defaultSchema)
			if len(m) >= 3 {
				if al := strings.ToUpper(m[2]); al != "WHERE" && al != "RETURNING" && al != "USING" {
					info.alias = m[2]
				}
			}
		}
	case strings.HasPrefix(upper, "INSERT"):
		info.kind = "insert"
		if m := reInsertTable.FindStringSubmatch(cleaned); len(m) >= 2 {
			info.schema, info.table = splitQualifiedName(m[1], defaultSchema)
		}
	case strings.HasPrefix(upper, "SELECT"):
		info.kind = "select"
		if m := reFromTable.FindStringSubmatch(cleaned); len(m) >= 2 {
			info.schema, info.table = splitQualifiedName(m[1], defaultSchema)
		}
	}

	if wm := reWhereClause.FindStringSubmatch(cleaned); len(wm) >= 2 {
		info.whereClause = strings.TrimSpace(wm[1])
	}
	return info
}

func splitQualifiedName(raw, defaultSchema string) (schema, table string) {
	if parts := strings.Split(raw, "."); len(parts) >= 2 {
		return unquoteIdent(parts[0]), unquoteIdent(parts[1])
	}
	return defaultSchema, unquoteIdent(raw)
}

func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func remapWhereParams(whereClause string, origArgs []any) (string, []any) {
	if whereClause == "" || len(origArgs) == 0 {
		return whereClause, nil
	}
	mapping := make(map[int]int)
	var remapped []any
	var out strings.Builder
	var inSingle, inDouble bool

	for i := 0; i < len(whereClause); i++ {
		ch := whereClause[i]
		if ch == '\'' && !inDouble {
			out.WriteByte(ch)
			if inSingle && i+1 < len(whereClause) && whereClause[i+1] == '\'' {
				i++
				out.WriteByte('\'')
				continue
			}
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			out.WriteByte(ch)
			continue
		}
		if !inSingle && !inDouble && ch == '$' && i+1 < len(whereClause) && whereClause[i+1] >= '1' && whereClause[i+1] <= '9' {
			j := i + 1
			for j < len(whereClause) && whereClause[j] >= '0' && whereClause[j] <= '9' {
				j++
			}
			if idx, err := strconv.Atoi(whereClause[i+1 : j]); err == nil && idx >= 1 && idx <= len(origArgs) {
				newIdx, ok := mapping[idx]
				if !ok {
					remapped = append(remapped, origArgs[idx-1])
					newIdx = len(remapped)
					mapping[idx] = newIdx
				}
				out.WriteByte('$')
				out.WriteString(strconv.Itoa(newIdx))
				i = j - 1
				continue
			}
		}
		out.WriteByte(ch)
	}
	return out.String(), remapped
}

func extractInsertPKValues(sqlStr, pkCol string, args []any) []any {
	m := reInsertColsVals.FindStringSubmatch(sqlStr)
	if len(m) < 3 {
		return nil
	}
	cols := strings.Split(m[1], ",")
	vals := strings.Split(m[2], ",")
	pkIdx := -1
	for i, c := range cols {
		if strings.EqualFold(unquoteIdent(strings.TrimSpace(c)), pkCol) {
			pkIdx = i
			break
		}
	}
	if pkIdx < 0 || pkIdx >= len(vals) {
		return nil
	}
	tok := strings.TrimSpace(vals[pkIdx])
	switch {
	case strings.HasPrefix(tok, "$"):
		if idx, err := strconv.Atoi(tok[1:]); err == nil && idx >= 1 && idx <= len(args) {
			return []any{args[idx-1]}
		}
	case len(tok) >= 2 && tok[0] == '\'' && tok[len(tok)-1] == '\'':
		return []any{tok[1 : len(tok)-1]}
	default:
		if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
			return []any{n}
		}
	}
	return nil
}

func stripSQLCommentsAndSpaces(s string) string {
	var b strings.Builder
	var inSingle, inDouble bool
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inSingle && !inDouble {
			if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
				b.WriteByte(' ')
				continue
			}
			if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
				b.WriteByte(' ')
				continue
			}
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
		} else if ch == '"' && !inSingle {
			inDouble = !inDouble
		}
		b.WriteByte(ch)
	}
	return strings.TrimSpace(b.String())
}
