package kavachpgx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kavachlabs/kavach-go"
	"github.com/kavachlabs/kavach-go/matcher"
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
	var env seedEnvelope
	if err := json.Unmarshal(data, &env); err == nil && env.Bundle != nil {
		if env.Bundle.Version == 0 {
			env.Bundle.Version = SeedBundleVersion
		}
		return env.Bundle, nil
	}
	var b PgHydrationBundle
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("kavachpgx: decode PgHydrationBundle: %w", err)
	}
	if b.Version == 0 {
		b.Version = SeedBundleVersion
	}
	return &b, nil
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

	pkRows, err := q.Query(ctx, pkQuery)
	if err == nil {
		for pkRows.Next() {
			var schemaName, tableName, colName string
			if err := pkRows.Scan(&schemaName, &tableName, &colName); err == nil {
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

	idxRows, err := q.Query(ctx, idxQuery)
	if err == nil {
		for idxRows.Next() {
			var schemaName, tableName, indexDef string
			if err := idxRows.Scan(&schemaName, &tableName, &indexDef); err == nil {
				if tm := metas[qualifiedTableKey(schemaName, tableName)]; tm != nil {
					if !strings.Contains(strings.ToLower(indexDef), "_pkey ") {
						tm.IndexDDLs = append(tm.IndexDDLs, makeIndexIfNotExists(indexDef))
					}
				}
			}
		}
		idxRows.Close()
	}

	// Collect applied migrations if standard migration tables exist.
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
		schema string
		table  string
		query  string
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
			if err := rows.Scan(&v); err == nil {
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
		// Normalize serial defaults: if nextval(...) references a sequence that wasn't created,
		// use plain type + default only when non-nextval or create sequence. Keeping plain type
		// ensures hydrated pre-images + explicit IDs work without missing sequence errors.
		colType := col.TypeSQL
		b.WriteString(colType)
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
		pkCols := make([]string, len(tm.PrimaryKey))
		for i, c := range tm.PrimaryKey {
			pkCols[i] = quoteIdent(c)
		}
		b.WriteString("  PRIMARY KEY (")
		b.WriteString(strings.Join(pkCols, ", "))
		b.WriteString(")\n")
	}
	b.WriteString(");")
	return b.String()
}

func makeIndexIfNotExists(def string) string {
	trimmed := strings.TrimSpace(def)
	upper := strings.ToUpper(trimmed)
	switch {
	case strings.HasPrefix(upper, "CREATE UNIQUE INDEX ") && !strings.HasPrefix(upper, "CREATE UNIQUE INDEX IF NOT EXISTS "):
		trimmed = "CREATE UNIQUE INDEX IF NOT EXISTS " + trimmed[len("CREATE UNIQUE INDEX "):]
	case strings.HasPrefix(upper, "CREATE INDEX ") && !strings.HasPrefix(upper, "CREATE INDEX IF NOT EXISTS "):
		trimmed = "CREATE INDEX IF NOT EXISTS " + trimmed[len("CREATE INDEX "):]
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
	mu            sync.Mutex
	cfg           SeedCollectorConfig
	source        QueryExecer
	schemaHash    string
	schemaDDL     string
	metas         map[string]*TableMeta
	tables        map[string]*capturedTable
	totalRows     int
	introspected  bool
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
	meta := c.metas[key]
	if len(pk) == 0 && meta != nil && len(meta.PrimaryKey) > 0 {
		pk = meta.PrimaryKey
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

	// Map incoming columns onto ct.columns if ct already has columns.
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
		if c.totalRows >= c.cfg.MaxRows {
			return
		}
		if c.cfg.MaxRowsPerTable > 0 && len(ct.rows) >= c.cfg.MaxRowsPerTable {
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
	if target.kind != "update" && target.kind != "delete" {
		return
	}
	if target.whereClause == "" {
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
	rs, err := materializeSeedRows(rows)
	if err != nil || len(rs.Rows) == 0 {
		return
	}
	c.addTypedRows(target.schema, target.table, nil, rs.Columns, rs.Rows)
}

func materializeSeedRows(rows pgx.Rows) (*RecordedResultSet, error) {
	defer rows.Close()
	fds := rows.FieldDescriptions()
	cols := make([]string, len(fds))
	for i, fd := range fds {
		cols[i] = fd.Name
	}
	var outRows [][]TypedCell
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		cells := make([]TypedCell, len(vals))
		for i, v := range vals {
			if v != nil && i < len(fds) && (fds[i].DataTypeOID == pgtype.JSONOID || fds[i].DataTypeOID == pgtype.JSONBOID) {
				switch x := v.(type) {
				case string:
					cells[i] = TypedCell{Type: "json", Val: x}
				case []byte:
					cells[i] = TypedCell{Type: "json", Val: string(x)}
				default:
					if b, mErr := json.Marshal(x); mErr == nil {
						cells[i] = TypedCell{Type: "json", Val: string(b)}
					} else {
						cells[i] = encodeCell(v)
					}
				}
				continue
			}
			cells[i] = encodeCell(v)
		}
		outRows = append(outRows, cells)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &RecordedResultSet{
		Columns: cols,
		Rows:    outRows,
	}, nil
}

func (c *SeedCollector) captureInsertConflictPreImage(ctx context.Context, src QueryExecer, target sqlTargetInfo, args []any, remaining int) {
	upper := strings.ToUpper(target.rawSQL)
	if !strings.Contains(upper, "ON CONFLICT") {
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
	key := qualifiedTableKey(target.schema, target.table)
	c.mu.Lock()
	meta := c.metas[key]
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
				if pkIdx < len(r) {
					v, err := decodeCell(r[pkIdx])
					if err == nil && v != nil {
						k := fmt.Sprint(v)
						if _, ok := seen[k]; !ok {
							seen[k] = struct{}{}
							pkVals = append(pkVals, v)
							if len(pkVals) >= remaining {
								break
							}
						}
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
	query := fmt.Sprintf(
		"SELECT * FROM %s WHERE %s IN (%s)",
		quoteTable(schema, table),
		quoteIdent(pkCol),
		strings.Join(placeholders, ", "),
	)
	rows, err := src.Query(ctx, query, pkVals...)
	if err != nil {
		return false
	}
	rs, err := materializeSeedRows(rows)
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
			rc := make([]TypedCell, len(r))
			copy(rc, r)
			rowsCopy[i] = rc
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

// --- Nested Transaction Rewriter (SAVEPOINT kv_app_<depth>) ---

// TxAction describes how an application SQL statement should be handled inside
// SAVEPOINT kv_0.
type TxAction uint8

const (
	TxActionForward TxAction = iota
	TxActionRewrite
	TxActionCommitLocal
	TxActionRollbackLocal
)

// TxDecision is the result of TxRewriter.Rewrite.
type TxDecision struct {
	Action     TxAction
	SQL        string
	CommandTag string
	TxStatus   byte // 'T' (in tx), 'I' (idle), 'E' (error)
	IsBegin    bool
	IsCommit   bool
	IsRollback bool
}

// TxRewriter transparently rewrites application-level BEGIN/COMMIT/ROLLBACK
// into nested savepoints (kv_app_<depth>) so forwarding COMMIT never closes the
// outer transaction holding SAVEPOINT kv_0.
type TxRewriter struct {
	mu    sync.Mutex
	depth int
}

// Depth returns the current nested application transaction depth.
func (r *TxRewriter) Depth() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.depth
}

// Reset resets nested app transaction depth back to 0 (called on ROLLBACK TO SAVEPOINT kv_0).
func (r *TxRewriter) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.depth = 0
}

// Rewrite inspects sqlStr and returns how it should be executed inside kv_0.
func (r *TxRewriter) Rewrite(sqlStr string) TxDecision {
	cleaned := stripSQLCommentsAndSpaces(sqlStr)
	cleaned = strings.TrimSuffix(cleaned, ";")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return TxDecision{Action: TxActionForward, SQL: sqlStr}
	}
	fields := strings.Fields(cleaned)
	verb := strings.ToUpper(fields[0])

	r.mu.Lock()
	defer r.mu.Unlock()

	switch verb {
	case "BEGIN", "START":
		if verb == "START" && (len(fields) < 2 || !strings.EqualFold(fields[1], "TRANSACTION")) {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		r.depth++
		spName := fmt.Sprintf("kv_app_%d", r.depth)
		return TxDecision{
			Action:     TxActionRewrite,
			SQL:        "SAVEPOINT " + spName,
			CommandTag: "BEGIN",
			TxStatus:   'T',
			IsBegin:    true,
		}

	case "COMMIT", "END":
		if verb == "END" && len(fields) > 1 && !strings.EqualFold(fields[1], "TRANSACTION") && !strings.EqualFold(fields[1], "WORK") {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		if r.depth <= 0 {
			// Guard outer transaction holding kv_0 from a stray COMMIT.
			return TxDecision{
				Action:     TxActionCommitLocal,
				CommandTag: "COMMIT",
				TxStatus:   'I',
				IsCommit:   true,
			}
		}
		spName := fmt.Sprintf("kv_app_%d", r.depth)
		r.depth--
		txStatus := byte('I')
		if r.depth > 0 {
			txStatus = 'T'
		}
		return TxDecision{
			Action:     TxActionRewrite,
			SQL:        "RELEASE SAVEPOINT " + spName,
			CommandTag: "COMMIT",
			TxStatus:   txStatus,
			IsCommit:   true,
		}

	case "ROLLBACK":
		// Preserve explicit `ROLLBACK TO [SAVEPOINT] <name>` statements.
		if len(fields) >= 2 && strings.EqualFold(fields[1], "TO") {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		if len(fields) >= 2 && strings.EqualFold(fields[1], "PREPARED") {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		if r.depth <= 0 {
			return TxDecision{
				Action:     TxActionRollbackLocal,
				CommandTag: "ROLLBACK",
				TxStatus:   'I',
				IsRollback: true,
			}
		}
		spName := fmt.Sprintf("kv_app_%d", r.depth)
		r.depth--
		txStatus := byte('I')
		if r.depth > 0 {
			txStatus = 'T'
		}
		return TxDecision{
			Action:     TxActionRewrite,
			SQL:        "ROLLBACK TO SAVEPOINT " + spName,
			CommandTag: "ROLLBACK",
			TxStatus:   txStatus,
			IsRollback: true,
		}

	default:
		return TxDecision{Action: TxActionForward, SQL: sqlStr}
	}
}

// --- Proxy-Layer Fault Injection ---

const (
	// ProxyFault40001 injects PostgreSQL serialization_failure (SQLSTATE 40001).
	ProxyFault40001 = "40001"
	// ProxyFault25006 injects PostgreSQL read_only_sql_transaction (SQLSTATE 25006).
	ProxyFault25006 = "25006"
	// ProxyFaultDrop injects an immediate connection drop (EOF / ECONNRESET).
	ProxyFaultDrop = "drop"
	// ProxyFaultEOF injects an immediate EOF connection drop.
	ProxyFaultEOF = "EOF"
	// ProxyFaultECONNRESET injects an immediate connection reset drop.
	ProxyFaultECONNRESET = "ECONNRESET"
)

// ProxyFaultRule configures a proxy-layer fault fired before hitting Postgres.
type ProxyFaultRule struct {
	Code        string
	SQLContains string
	Message     string
	Once        bool
	Nth         int // 1-based matching call number (0 = every match unless Once)

	hits  int
	fired bool
}

// ProxyFaultInjector evaluates ProxyFaultRules before queries reach Postgres.
type ProxyFaultInjector struct {
	mu    sync.Mutex
	rules []*ProxyFaultRule
}

// NewProxyFaultInjector builds a ProxyFaultInjector with optional initial rules.
func NewProxyFaultInjector(rules ...ProxyFaultRule) *ProxyFaultInjector {
	inj := &ProxyFaultInjector{}
	for _, r := range rules {
		inj.Add(r)
	}
	return inj
}

// Add appends a fault rule to the injector.
func (p *ProxyFaultInjector) Add(rule ProxyFaultRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := rule
	p.rules = append(p.rules, &cp)
}

// Reset resets hit counters and re-arms Once rules between replay variants.
func (p *ProxyFaultInjector) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.rules {
		r.hits = 0
		r.fired = false
	}
}

// Clear removes all fault rules.
func (p *ProxyFaultInjector) Clear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules = nil
}

// Match returns the matching fault rule action (if any) for sqlStr before
// forwarding to Postgres. Tx-control statements are skipped unless explicitly
// matched by SQLContains.
func (p *ProxyFaultInjector) Match(sqlStr string) (code string, message string, isDrop bool, matched bool) {
	if p == nil {
		return "", "", false, false
	}
	_, normSQL, _, _ := sqlClassify(sqlStr)
	txCtrl := isTxControlSQL(normSQL)

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.rules {
		if r.Once && r.fired {
			continue
		}
		if r.SQLContains == "" && txCtrl {
			continue
		}
		if r.SQLContains != "" && !strings.Contains(strings.ToLower(sqlStr), strings.ToLower(r.SQLContains)) {
			continue
		}
		r.hits++
		if r.Nth > 0 && r.hits != r.Nth {
			continue
		}
		if r.Once {
			r.fired = true
		}
		c := normalizeProxyFaultCode(r.Code)
		if c == ProxyFaultDrop || c == ProxyFaultEOF || c == ProxyFaultECONNRESET {
			msg := r.Message
			if msg == "" {
				msg = fmt.Sprintf("kavachpgx: injected proxy connection drop (%s)", c)
			}
			return c, msg, true, true
		}
		msg := r.Message
		if msg == "" {
			msg = defaultProxyFaultMessage(c)
		}
		return c, msg, false, true
	}
	return "", "", false, false
}

func normalizeProxyFaultCode(code string) string {
	trimmed := strings.TrimSpace(code)
	switch strings.ToUpper(trimmed) {
	case "40001", "PG_40001":
		return ProxyFault40001
	case "25006", "PG_25006":
		return ProxyFault25006
	case "DROP":
		return ProxyFaultDrop
	case "EOF":
		return ProxyFaultEOF
	case "ECONNRESET", "CONNRESET":
		return ProxyFaultECONNRESET
	default:
		return trimmed
	}
}

func defaultProxyFaultMessage(code string) string {
	switch code {
	case ProxyFault40001:
		return "could not serialize access due to concurrent update"
	case ProxyFault25006:
		return "cannot execute statement in a read-only transaction"
	default:
		return "injected proxy fault"
	}
}

func buildInjectedPgError(code, msg string) error {
	return &pgconn.PgError{
		Severity: "ERROR",
		Code:     code,
		Message:  msg,
	}
}

// --- SavepointWorker: Pre-Warmed Tmpfs Postgres Replay Worker ---

// SavepointWorkerConfig configures a SavepointWorker.
type SavepointWorkerConfig struct {
	KV            *kavach.Kavach
	FaultInjector *ProxyFaultInjector
	WriteSink     func(sql string, args []string) string
	ArgNormalizer func(sql string, args []string) []string
}

// SavepointWorker maintains a pre-warmed PostgreSQL connection inside an outer
// transaction + SAVEPOINT kv_0 so replay variants reset in sub-millisecond time
// via `ROLLBACK TO SAVEPOINT kv_0;`.
type SavepointWorker struct {
	mu            sync.Mutex
	conn          *pgx.Conn
	ownsConn      bool
	cfg           SavepointWorkerConfig
	tx            TxRewriter
	schemaHash    string
	bundleHash    string
	hydrated      bool
	inOuterTx     bool
	pendingOuts   [][]OutputPending
	resetCount    int64
	lastResetTime time.Duration
}

// OutputPending buffers a write output during a nested kv_app_<depth> tx.
type OutputPending struct {
	ctx      context.Context
	sink     string
	sql      string
	normSQL  string
	args     []string
	tag      string
	affected int64
}

var _ DB = (*SavepointWorker)(nil)

// NewSavepointWorker connects to dsn and returns a pre-warmed SavepointWorker.
func NewSavepointWorker(ctx context.Context, dsn string, cfg SavepointWorkerConfig) (*SavepointWorker, error) {
	connCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("kavachpgx: parse savepoint dsn: %w", err)
	}
	connCfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		return nil, fmt.Errorf("kavachpgx: connect savepoint worker: %w", err)
	}
	w := NewSavepointWorkerFromConn(conn, cfg)
	w.ownsConn = true
	return w, nil
}

// NewSavepointWorkerFromConn wraps an existing *pgx.Conn in a SavepointWorker.
func NewSavepointWorkerFromConn(conn *pgx.Conn, cfg SavepointWorkerConfig) *SavepointWorker {
	return &SavepointWorker{
		conn: conn,
		cfg:  cfg,
	}
}

// FaultInjector returns the worker's proxy-layer fault injector (initializing if nil).
func (w *SavepointWorker) FaultInjector() *ProxyFaultInjector {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cfg.FaultInjector == nil {
		w.cfg.FaultInjector = NewProxyFaultInjector()
	}
	return w.cfg.FaultInjector
}

// SetKavach binds kv to the worker for ModeReplay output emission and fault matching.
func (w *SavepointWorker) SetKavach(kv *kavach.Kavach) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cfg.KV = kv
}

// SchemaHash returns the currently hydrated schema hash.
func (w *SavepointWorker) SchemaHash() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.schemaHash
}

// LastResetDuration returns the duration of the most recent Reset() call.
func (w *SavepointWorker) LastResetDuration() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastResetTime
}

// Hydrate ensures the schema for bundle is present (applying SchemaDDL on hash
// miss), opens the outer transaction, seeds only the bundle's touched rows,
// and establishes `SAVEPOINT kv_0;`.
func (w *SavepointWorker) Hydrate(ctx context.Context, bundle *PgHydrationBundle) error {
	if bundle == nil {
		return errors.New("kavachpgx: nil PgHydrationBundle")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return errors.New("kavachpgx: nil connection in SavepointWorker")
	}

	bBytes, err := MarshalHydrationBundle(bundle)
	if err != nil {
		return err
	}
	bSum := sha256.Sum256(bBytes)
	bHash := hex.EncodeToString(bSum[:])

	// Fast path: exact same bundle already hydrated at SAVEPOINT kv_0.
	if w.hydrated && w.inOuterTx && w.bundleHash == bHash {
		return w.resetLocked(ctx)
	}

	// Close any existing outer transaction before DDL / re-seeding.
	if w.inOuterTx {
		_, _ = w.conn.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
		w.inOuterTx = false
		w.tx.Reset()
		w.pendingOuts = nil
	}

	// 1. Hydrate schema on schema_hash miss.
	targetSchemaHash := bundle.SchemaHash
	if targetSchemaHash == "" && bundle.SchemaDDL != "" {
		targetSchemaHash = ComputeSchemaHash(bundle.SchemaDDL)
	}
	if targetSchemaHash != "" && w.schemaHash != targetSchemaHash && strings.TrimSpace(bundle.SchemaDDL) != "" {
		res := w.conn.PgConn().Exec(ctx, bundle.SchemaDDL)
		if _, err := res.ReadAll(); err != nil {
			return fmt.Errorf("kavachpgx: apply schema ddl: %w", err)
		}
		w.schemaHash = targetSchemaHash
	}

	// 2. Open outer transaction and seed only the capsule's touched rows.
	if _, err := w.conn.PgConn().Exec(ctx, "BEGIN").ReadAll(); err != nil {
		return fmt.Errorf("kavachpgx: begin outer hydration tx: %w", err)
	}
	w.inOuterTx = true

	if err := w.seedTablesLocked(ctx, bundle.Tables); err != nil {
		_, _ = w.conn.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
		w.inOuterTx = false
		return err
	}

	// 3. Establish SAVEPOINT kv_0;
	if _, err := w.conn.PgConn().Exec(ctx, "SAVEPOINT "+OuterSavepointName).ReadAll(); err != nil {
		_, _ = w.conn.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
		w.inOuterTx = false
		return fmt.Errorf("kavachpgx: set SAVEPOINT %s: %w", OuterSavepointName, err)
	}

	w.hydrated = true
	w.bundleHash = bHash
	w.tx.Reset()
	w.pendingOuts = nil
	return nil
}

func (w *SavepointWorker) seedTablesLocked(ctx context.Context, tables []PgSeedTable) error {
	if len(tables) == 0 {
		return nil
	}
	// Truncate touched tables cleanly inside the outer tx before inserting pre-images.
	tableRefs := make([]string, 0, len(tables))
	for _, tbl := range tables {
		if tbl.Table == "" {
			continue
		}
		tableRefs = append(tableRefs, quoteTable(tbl.Schema, tbl.Table))
	}
	if len(tableRefs) > 0 {
		truncSQL := "TRUNCATE TABLE " + strings.Join(tableRefs, ", ") + " RESTART IDENTITY CASCADE"
		if _, err := w.conn.PgConn().Exec(ctx, truncSQL).ReadAll(); err != nil {
			// Fallback to DELETE FROM if TRUNCATE is restricted by permissions.
			for _, ref := range tableRefs {
				if _, delErr := w.conn.PgConn().Exec(ctx, "DELETE FROM "+ref).ReadAll(); delErr != nil {
					return fmt.Errorf("kavachpgx: clear table %s: %w", ref, delErr)
				}
			}
		}
	}

	for _, tbl := range tables {
		if tbl.Table == "" || len(tbl.Columns) == 0 || len(tbl.Rows) == 0 {
			continue
		}
		if err := w.insertSeedRowsLocked(ctx, tbl); err != nil {
			return err
		}
	}
	return nil
}

func (w *SavepointWorker) insertSeedRowsLocked(ctx context.Context, tbl PgSeedTable) error {
	colIdents := make([]string, len(tbl.Columns))
	for i, col := range tbl.Columns {
		colIdents[i] = quoteIdent(col)
	}
	numCols := len(tbl.Columns)
	valClauses := make([]string, len(tbl.Rows))
	args := make([]any, 0, len(tbl.Rows)*numCols)
	pIdx := 1
	for rIdx, row := range tbl.Rows {
		phs := make([]string, numCols)
		for cIdx := 0; cIdx < numCols; cIdx++ {
			phs[cIdx] = fmt.Sprintf("$%d", pIdx)
			pIdx++
			if cIdx < len(row) {
				v, err := decodeSeedCell(row[cIdx])
				if err != nil {
					return fmt.Errorf("kavachpgx: decode seed cell (%s.%s row %d col %d): %w", tbl.Schema, tbl.Table, rIdx, cIdx, err)
				}
				args = append(args, v)
			} else {
				args = append(args, nil)
			}
		}
		valClauses[rIdx] = "(" + strings.Join(phs, ", ") + ")"
	}

	var sqlBuf strings.Builder
	sqlBuf.WriteString("INSERT INTO ")
	sqlBuf.WriteString(quoteTable(tbl.Schema, tbl.Table))
	sqlBuf.WriteString(" (")
	sqlBuf.WriteString(strings.Join(colIdents, ", "))
	sqlBuf.WriteString(") OVERRIDING SYSTEM VALUE VALUES ")
	sqlBuf.WriteString(strings.Join(valClauses, ", "))
	if len(tbl.PrimaryKey) > 0 {
		pkIdents := make([]string, len(tbl.PrimaryKey))
		for i, pk := range tbl.PrimaryKey {
			pkIdents[i] = quoteIdent(pk)
		}
		sqlBuf.WriteString(" ON CONFLICT (")
		sqlBuf.WriteString(strings.Join(pkIdents, ", "))
		sqlBuf.WriteString(") DO UPDATE SET ")
		sets := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			qi := quoteIdent(col)
			sets = append(sets, qi+" = EXCLUDED."+qi)
		}
		sqlBuf.WriteString(strings.Join(sets, ", "))
	}

	if _, err := w.conn.Exec(ctx, sqlBuf.String(), args...); err != nil {
		return fmt.Errorf("kavachpgx: seed table %s.%s: %w", tbl.Schema, tbl.Table, err)
	}
	return nil
}

// Reset rolls back the database state to `SAVEPOINT kv_0` in a single Postgres
// round-trip and resets nested tx state and fault rules for the next variant.
func (w *SavepointWorker) Reset(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.resetLocked(ctx)
}

func (w *SavepointWorker) resetLocked(ctx context.Context) error {
	if w.conn == nil {
		return errors.New("kavachpgx: nil connection in SavepointWorker")
	}
	if !w.inOuterTx {
		return errors.New("kavachpgx: SavepointWorker not hydrated (no outer transaction)")
	}
	start := time.Now()
	_, err := w.conn.PgConn().Exec(ctx, "ROLLBACK TO SAVEPOINT "+OuterSavepointName).ReadAll()
	w.lastResetTime = time.Since(start)
	w.resetCount++
	w.tx.Reset()
	w.pendingOuts = nil
	if w.cfg.FaultInjector != nil {
		w.cfg.FaultInjector.Reset()
	}
	return err
}

// Close rolls back the outer transaction and closes the underlying connection if owned.
func (w *SavepointWorker) Close() {
	w.mu.Lock()
	conn := w.conn
	owns := w.ownsConn
	inTx := w.inOuterTx
	w.conn = nil
	w.inOuterTx = false
	w.hydrated = false
	w.mu.Unlock()

	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if inTx {
			_, _ = conn.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
		}
		if owns {
			_ = conn.Close(ctx)
		}
	}
}

// Ping verifies connection liveness.
func (w *SavepointWorker) Ping(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return errors.New("kavachpgx: nil connection in SavepointWorker")
	}
	_, err := w.conn.PgConn().Exec(ctx, "SELECT 1").ReadAll()
	return err
}

func (w *SavepointWorker) checkFaultLocked(sqlStr string) error {
	if w.cfg.FaultInjector != nil {
		if code, msg, isDrop, ok := w.cfg.FaultInjector.Match(sqlStr); ok {
			if isDrop {
				return &ProxyDropError{Code: code, Message: msg}
			}
			return buildInjectedPgError(code, msg)
		}
	}
	return nil
}

// ProxyDropError represents an injected connection drop (EOF/ECONNRESET) at the proxy layer.
type ProxyDropError struct {
	Code    string
	Message string
}

func (e *ProxyDropError) Error() string {
	return e.Message
}

func (w *SavepointWorker) recordOrBufferOutputLocked(ctx context.Context, sqlStr, normSQL string, args []string, tag string, affected int64) {
	if w.cfg.KV == nil || !w.cfg.KV.IsReplay() {
		return
	}
	if _, ok := w.cfg.KV.ActiveStep(ctx); !ok {
		return
	}
	sink := "pg:exec"
	if w.cfg.WriteSink != nil {
		sink = w.cfg.WriteSink(sqlStr, args)
	}
	if sink == "" {
		return
	}
	if w.cfg.ArgNormalizer != nil {
		args = w.cfg.ArgNormalizer(sqlStr, args)
	}
	depth := w.tx.Depth()
	item := OutputPending{
		ctx:      ctx,
		sink:     sink,
		sql:      sqlStr,
		normSQL:  normSQL,
		args:     args,
		tag:      tag,
		affected: affected,
	}
	if depth > 0 {
		for len(w.pendingOuts) < depth {
			w.pendingOuts = append(w.pendingOuts, nil)
		}
		w.pendingOuts[depth-1] = append(w.pendingOuts[depth-1], item)
		return
	}
	emitWriteOutput(ctx, w.cfg.KV, item.sink, item.sql, item.normSQL, item.args, item.tag, item.affected, nil)
}

func (w *SavepointWorker) handleTxCommitOutputsLocked() {
	if len(w.pendingOuts) == 0 {
		return
	}
	top := w.pendingOuts[len(w.pendingOuts)-1]
	w.pendingOuts = w.pendingOuts[:len(w.pendingOuts)-1]
	if len(w.pendingOuts) > 0 {
		// Merge into enclosing nested transaction.
		w.pendingOuts[len(w.pendingOuts)-1] = append(w.pendingOuts[len(w.pendingOuts)-1], top...)
		return
	}
	for _, item := range top {
		emitWriteOutput(item.ctx, w.cfg.KV, item.sink, item.sql, item.normSQL, item.args, item.tag, item.affected, nil)
	}
}

func (w *SavepointWorker) handleTxRollbackOutputsLocked() {
	if len(w.pendingOuts) == 0 {
		return
	}
	w.pendingOuts = w.pendingOuts[:len(w.pendingOuts)-1]
}

// Exec executes sqlStr inside SAVEPOINT kv_0, rewriting nested BEGIN/COMMIT/ROLLBACK
// and checking proxy-layer fault injection before touching Postgres.
func (w *SavepointWorker) Exec(ctx context.Context, sqlStr string, args ...any) (pgconn.CommandTag, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return pgconn.CommandTag{}, errors.New("kavachpgx: nil connection in SavepointWorker")
	}

	if err := w.checkFaultLocked(sqlStr); err != nil {
		return pgconn.CommandTag{}, err
	}

	dec := w.tx.Rewrite(sqlStr)
	switch dec.Action {
	case TxActionCommitLocal:
		w.handleTxCommitOutputsLocked()
		return pgconn.NewCommandTag(dec.CommandTag), nil
	case TxActionRollbackLocal:
		w.handleTxRollbackOutputsLocked()
		return pgconn.NewCommandTag(dec.CommandTag), nil
	case TxActionRewrite:
		tag, err := w.conn.Exec(ctx, dec.SQL)
		if err != nil {
			return tag, err
		}
		if dec.IsCommit {
			w.handleTxCommitOutputsLocked()
		} else if dec.IsRollback {
			w.handleTxRollbackOutputsLocked()
		}
		return pgconn.NewCommandTag(dec.CommandTag), nil
	}

	tag, err := w.conn.Exec(ctx, sqlStr, args...)
	if err != nil {
		return tag, err
	}
	_, normSQL, isWrite, _ := sqlClassify(sqlStr)
	if isWrite && !isTxControlSQL(normSQL) {
		w.recordOrBufferOutputLocked(ctx, sqlStr, normSQL, formatAnyArgs(args), defaultCommandTag(sqlStr), 0)
	}
	return tag, nil
}

// Query executes a SQL query directly against the hydrated tmpfs Postgres
// inside SAVEPOINT kv_0 (with 0 StepTable gateway matching).
func (w *SavepointWorker) Query(ctx context.Context, sqlStr string, args ...any) (pgx.Rows, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return nil, errors.New("kavachpgx: nil connection in SavepointWorker")
	}

	if err := w.checkFaultLocked(sqlStr); err != nil {
		return nil, err
	}

	dec := w.tx.Rewrite(sqlStr)
	if dec.Action == TxActionCommitLocal || dec.Action == TxActionRollbackLocal {
		if dec.IsCommit {
			w.handleTxCommitOutputsLocked()
		} else {
			w.handleTxRollbackOutputsLocked()
		}
		return newReplayRows(&RecordedResultSet{CommandTag: dec.CommandTag}), nil
	}
	execSQL := sqlStr
	execArgs := args
	if dec.Action == TxActionRewrite {
		execSQL = dec.SQL
		execArgs = nil
	}

	rows, err := w.conn.Query(ctx, execSQL, execArgs...)
	if err != nil {
		return nil, err
	}
	// Materialize rows immediately so the connection lock can be released safely
	// and pgx.Rows iteration remains independent of w.mu.
	rs, matErr := materializePGXRows(rows)
	if matErr != nil {
		return nil, matErr
	}
	if dec.Action == TxActionRewrite {
		if dec.IsCommit {
			w.handleTxCommitOutputsLocked()
		} else if dec.IsRollback {
			w.handleTxRollbackOutputsLocked()
		}
		rs.CommandTag = dec.CommandTag
		return newReplayRows(rs), nil
	}
	_, normSQL, isWrite, hasReturning := sqlClassify(sqlStr)
	if isWrite && hasReturning && !isTxControlSQL(normSQL) {
		tag := rs.CommandTag
		if tag == "" {
			tag = defaultCommandTag(sqlStr)
		}
		w.recordOrBufferOutputLocked(ctx, sqlStr, normSQL, formatAnyArgs(args), tag, int64(len(rs.Rows)))
	}
	return newReplayRows(rs), nil
}

// QueryRow executes a query expected to return at most one row.
func (w *SavepointWorker) QueryRow(ctx context.Context, sqlStr string, args ...any) pgx.Row {
	rows, err := w.Query(ctx, sqlStr, args...)
	if err != nil {
		return &errorRow{err: err}
	}
	return &singleRow{rows: rows}
}

// CopyFrom executes COPY FROM STDIN on the hydrated Postgres connection inside kv_0.
func (w *SavepointWorker) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return 0, errors.New("kavachpgx: nil connection in SavepointWorker")
	}
	copySQL := fmt.Sprintf("COPY %s (%s) FROM STDIN", tableName.Sanitize(), pgx.Identifier(columnNames).Sanitize())
	if err := w.checkFaultLocked(copySQL); err != nil {
		return 0, err
	}
	n, err := w.conn.CopyFrom(ctx, tableName, columnNames, rowSrc)
	if err == nil {
		_, normSQL, _, _ := sqlClassify(copySQL)
		w.recordOrBufferOutputLocked(ctx, copySQL, normSQL, nil, fmt.Sprintf("COPY %d", n), n)
	}
	return n, err
}

// SendBatch executes a pgx.Batch sequentially through SavepointWorker.
func (w *SavepointWorker) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return &wrappedBatchResults{
		ctx:     ctx,
		batch:   b,
		execFn:  w.Exec,
		queryFn: w.Query,
	}
}

// Begin starts a nested application transaction (SAVEPOINT kv_app_<depth>) inside kv_0.
func (w *SavepointWorker) Begin(ctx context.Context) (pgx.Tx, error) {
	return w.BeginTx(ctx, pgx.TxOptions{})
}

// BeginTx starts a nested application transaction (SAVEPOINT kv_app_<depth>) inside kv_0.
func (w *SavepointWorker) BeginTx(ctx context.Context, _ pgx.TxOptions) (pgx.Tx, error) {
	if _, err := w.Exec(ctx, "BEGIN"); err != nil {
		return nil, err
	}
	return &savepointTx{worker: w}, nil
}

// execWireParams executes a raw wire-level extended or simple query on w.conn.PgConn()
// inside w.mu, applying proxy fault injection, nested TxRewriter, and Output buffering.
func (w *SavepointWorker) execWireParams(
	ctx context.Context,
	sqlStr string,
	paramValues [][]byte,
	paramOIDs []uint32,
	paramFormats []int16,
	resultFormats []int16,
	isSimple bool,
) (fields []pgproto3.FieldDescription, wireRows [][]*string, cmdTag string, err error, txStatus byte, dropped bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return nil, nil, "", errors.New("kavachpgx: nil connection in SavepointWorker"), 'I', false
	}

	if fErr := w.checkFaultLocked(sqlStr); fErr != nil {
		var dropErr *ProxyDropError
		if errors.As(fErr, &dropErr) {
			return nil, nil, "", fErr, 'E', true
		}
		return nil, nil, "", fErr, w.currentTxStatusLocked(), false
	}

	dec := w.tx.Rewrite(sqlStr)
	switch dec.Action {
	case TxActionCommitLocal:
		w.handleTxCommitOutputsLocked()
		return nil, nil, dec.CommandTag, nil, dec.TxStatus, false
	case TxActionRollbackLocal:
		w.handleTxRollbackOutputsLocked()
		return nil, nil, dec.CommandTag, nil, dec.TxStatus, false
	case TxActionRewrite:
		res := w.conn.PgConn().Exec(ctx, dec.SQL)
		_, rErr := res.ReadAll()
		if rErr != nil {
			return nil, nil, "", rErr, w.currentTxStatusLocked(), false
		}
		if dec.IsCommit {
			w.handleTxCommitOutputsLocked()
		} else if dec.IsRollback {
			w.handleTxRollbackOutputsLocked()
		}
		return nil, nil, dec.CommandTag, nil, dec.TxStatus, false
	}

	var rows [][]*string
	var fds []pgproto3.FieldDescription
	var tag string

	if isSimple && len(paramValues) == 0 {
		mrr := w.conn.PgConn().Exec(ctx, sqlStr)
		for mrr.NextResult() {
			rr := mrr.ResultReader()
			fds = toProtoFieldDescriptions(rr.FieldDescriptions())
			for rr.NextRow() {
				rows = append(rows, encodeWireRow(rr.Values()))
			}
			cTag, _ := rr.Close()
			tag = cTag.String()
		}
		if err := mrr.Close(); err != nil {
			return nil, nil, "", err, w.currentTxStatusLocked(), false
		}
	} else {
		rr := w.conn.PgConn().ExecParams(ctx, sqlStr, paramValues, paramOIDs, paramFormats, resultFormats)
		fds = toProtoFieldDescriptions(rr.FieldDescriptions())
		for rr.NextRow() {
			rows = append(rows, encodeWireRow(rr.Values()))
		}
		cTag, cErr := rr.Close()
		if cErr != nil {
			return nil, nil, "", cErr, w.currentTxStatusLocked(), false
		}
		tag = cTag.String()
	}

	_, normSQL, isWrite, hasReturning := sqlClassify(sqlStr)
	if isWrite && !isTxControlSQL(normSQL) {
		argStrs := formatWireParams(paramValues, paramFormats)
		affected := int64(0)
		if hasReturning {
			affected = int64(len(rows))
		}
		emitTag := tag
		if emitTag == "" {
			emitTag = defaultCommandTag(sqlStr)
		}
		w.recordOrBufferOutputLocked(ctx, sqlStr, normSQL, argStrs, emitTag, affected)
	}
	return fds, rows, tag, nil, w.currentTxStatusLocked(), false
}

func toProtoFieldDescriptions(in []pgconn.FieldDescription) []pgproto3.FieldDescription {
	if len(in) == 0 {
		return nil
	}
	out := make([]pgproto3.FieldDescription, len(in))
	for i, fd := range in {
		out[i] = pgproto3.FieldDescription{
			Name:                 []byte(fd.Name),
			TableOID:             fd.TableOID,
			TableAttributeNumber: fd.TableAttributeNumber,
			DataTypeOID:          fd.DataTypeOID,
			DataTypeSize:         fd.DataTypeSize,
			TypeModifier:         fd.TypeModifier,
			Format:               fd.Format,
		}
	}
	return out
}

func (w *SavepointWorker) currentTxStatusLocked() byte {
	if w.tx.Depth() > 0 {
		return 'T'
	}
	return 'I'
}

type savepointTx struct {
	worker *SavepointWorker
	closed bool
}

var _ pgx.Tx = (*savepointTx)(nil)

func (t *savepointTx) Begin(ctx context.Context) (pgx.Tx, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	if _, err := t.worker.Exec(ctx, "BEGIN"); err != nil {
		return nil, err
	}
	return &savepointTx{worker: t.worker}, nil
}

func (t *savepointTx) Commit(ctx context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	_, err := t.worker.Exec(ctx, "COMMIT")
	return err
}

func (t *savepointTx) Rollback(ctx context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	_, err := t.worker.Exec(ctx, "ROLLBACK")
	return err
}

func (t *savepointTx) Exec(ctx context.Context, sqlStr string, arguments ...any) (pgconn.CommandTag, error) {
	if t.closed {
		return pgconn.CommandTag{}, pgx.ErrTxClosed
	}
	return t.worker.Exec(ctx, sqlStr, arguments...)
}

func (t *savepointTx) Query(ctx context.Context, sqlStr string, args ...any) (pgx.Rows, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	return t.worker.Query(ctx, sqlStr, args...)
}

func (t *savepointTx) QueryRow(ctx context.Context, sqlStr string, args ...any) pgx.Row {
	rows, err := t.Query(ctx, sqlStr, args...)
	if err != nil {
		return &errorRow{err: err}
	}
	return &singleRow{rows: rows}
}

func (t *savepointTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	if t.closed {
		return 0, pgx.ErrTxClosed
	}
	return t.worker.CopyFrom(ctx, tableName, columnNames, rowSrc)
}

func (t *savepointTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return &wrappedBatchResults{
		ctx:     ctx,
		batch:   b,
		tx:      t,
		execFn:  t.Exec,
		queryFn: t.Query,
	}
}

func (t *savepointTx) LargeObjects() pgx.LargeObjects { return pgx.LargeObjects{} }

func (t *savepointTx) Prepare(_ context.Context, name, sqlStr string) (*pgconn.StatementDescription, error) {
	return &pgconn.StatementDescription{Name: name, SQL: sqlStr}, nil
}

func (t *savepointTx) Conn() *pgx.Conn { return nil }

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

var (
	reFromTable   = regexp.MustCompile(`(?is)\bFROM\s+((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)`)
	reUpdateTable = regexp.MustCompile(`(?is)^\s*UPDATE\s+(?:ONLY\s+)?((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?\s+SET\b`)
	reDeleteTable = regexp.MustCompile(`(?is)^\s*DELETE\s+FROM\s+(?:ONLY\s+)?((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)(?:\s+(?:AS\s+)?([a-zA-Z_][a-zA-Z0-9_$]*))?`)
	reInsertTable = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+((?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*)(?:\s*\.\s*(?:"[^"]+"|[a-zA-Z_][a-zA-Z0-9_$]*))?)`)
	reWhereClause = regexp.MustCompile(`(?is)\bWHERE\s+(.+?)(?:\s+\b(?:RETURNING|ORDER\s+BY|GROUP\s+BY|HAVING|LIMIT|OFFSET|FOR\s+UPDATE|FOR\s+SHARE|FOR\s+NO\s+KEY\s+UPDATE|FOR\s+KEY\s+SHARE)\b|;?\s*$)`)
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
				al := strings.ToUpper(m[2])
				if al != "WHERE" && al != "RETURNING" && al != "USING" {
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
	parts := strings.Split(raw, ".")
	if len(parts) >= 2 {
		return unquoteIdent(parts[0]), unquoteIdent(parts[1])
	}
	return defaultSchema, unquoteIdent(parts[0])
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
	inSingle := false
	inDouble := false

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
			idx, err := strconv.Atoi(whereClause[i+1 : j])
			if err == nil && idx >= 1 && idx <= len(origArgs) {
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

var reInsertColsVals = regexp.MustCompile(`(?is)INSERT\s+INTO\s+\S+\s*\(([^)]+)\)\s*VALUES\s*\(([^)]+)\)`)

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
	if strings.HasPrefix(tok, "$") {
		if idx, err := strconv.Atoi(tok[1:]); err == nil && idx >= 1 && idx <= len(args) {
			return []any{args[idx-1]}
		}
	} else if len(tok) >= 2 && tok[0] == '\'' && tok[len(tok)-1] == '\'' {
		return []any{tok[1 : len(tok)-1]}
	} else if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return []any{n}
	}
	return nil
}

func stripSQLCommentsAndSpaces(s string) string {
	var b strings.Builder
	inSingle := false
	inDouble := false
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

// dropConnImmediately terminates conn with TCP RST (when supported) or close,
// simulating an abrupt EOF / ECONNRESET at the proxy layer.
func dropConnImmediately(conn net.Conn) {
	if conn == nil {
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}

// Unused import guards if matcher/io only used conditionally.
var (
	_ = io.EOF
	_ = matcher.TierStrictSeq
)
