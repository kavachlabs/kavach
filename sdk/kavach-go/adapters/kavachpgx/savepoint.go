package kavachpgx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/kavachlabs/kavach-go"
)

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

func (r *TxRewriter) popSavepointLocked(localAction TxAction, rewritePrefix, tag string, isCommit bool) TxDecision {
	if r.depth <= 0 {
		return TxDecision{
			Action:     localAction,
			CommandTag: tag,
			TxStatus:   'I',
			IsCommit:   isCommit,
			IsRollback: !isCommit,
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
		SQL:        rewritePrefix + spName,
		CommandTag: tag,
		TxStatus:   txStatus,
		IsCommit:   isCommit,
		IsRollback: !isCommit,
	}
}

// Rewrite inspects sqlStr and returns how it should be executed inside kv_0.
func (r *TxRewriter) Rewrite(sqlStr string) TxDecision {
	cleaned := strings.TrimSpace(strings.TrimSuffix(stripSQLCommentsAndSpaces(sqlStr), ";"))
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
		return TxDecision{
			Action:     TxActionRewrite,
			SQL:        fmt.Sprintf("SAVEPOINT kv_app_%d", r.depth),
			CommandTag: "BEGIN",
			TxStatus:   'T',
			IsBegin:    true,
		}

	case "COMMIT", "END":
		if verb == "END" && len(fields) > 1 && !strings.EqualFold(fields[1], "TRANSACTION") && !strings.EqualFold(fields[1], "WORK") {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		return r.popSavepointLocked(TxActionCommitLocal, "RELEASE SAVEPOINT ", "COMMIT", true)

	case "ROLLBACK":
		// Preserve explicit `ROLLBACK TO [SAVEPOINT] <name>` and `ROLLBACK PREPARED`.
		if len(fields) >= 2 && (strings.EqualFold(fields[1], "TO") || strings.EqualFold(fields[1], "PREPARED")) {
			return TxDecision{Action: TxActionForward, SQL: sqlStr}
		}
		return r.popSavepointLocked(TxActionRollbackLocal, "ROLLBACK TO SAVEPOINT ", "ROLLBACK", false)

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
		drop := c == ProxyFaultDrop || c == ProxyFaultEOF || c == ProxyFaultECONNRESET
		msg := r.Message
		if msg == "" {
			if drop {
				msg = fmt.Sprintf("kavachpgx: injected proxy connection drop (%s)", c)
			} else {
				msg = defaultProxyFaultMessage(c)
			}
		}
		return c, msg, drop, true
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
	return &pgconn.PgError{Severity: "ERROR", Code: code, Message: msg}
}

// ProxyDropError represents an injected connection drop (EOF/ECONNRESET) at the proxy layer.
type ProxyDropError struct {
	Code    string
	Message string
}

func (e *ProxyDropError) Error() string { return e.Message }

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
	return &SavepointWorker{conn: conn, cfg: cfg}
}

func (w *SavepointWorker) applyWireOptions(kv *kavach.Kavach, opt WireOptions) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if kv != nil {
		w.cfg.KV = kv
	}
	if opt.FaultInjector != nil {
		w.cfg.FaultInjector = opt.FaultInjector
	}
	if opt.WriteSink != nil {
		w.cfg.WriteSink = opt.WriteSink
	}
	if opt.ArgNormalizer != nil {
		w.cfg.ArgNormalizer = opt.ArgNormalizer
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
		return errNilSavepointConn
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
		if _, err := w.conn.PgConn().Exec(ctx, bundle.SchemaDDL).ReadAll(); err != nil {
			return fmt.Errorf("kavachpgx: apply schema ddl: %w", err)
		}
		w.schemaHash = targetSchemaHash
	}

	// 2. Open outer transaction and seed only the capsule's touched rows.
	if _, err := w.conn.PgConn().Exec(ctx, "BEGIN").ReadAll(); err != nil {
		return fmt.Errorf("kavachpgx: begin outer hydration tx: %w", err)
	}
	w.inOuterTx = true

	abortOuter := func(cause error) error {
		_, _ = w.conn.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
		w.inOuterTx = false
		return cause
	}

	if err := w.seedTablesLocked(ctx, bundle.Tables); err != nil {
		return abortOuter(err)
	}

	// 3. Establish SAVEPOINT kv_0;
	if _, err := w.conn.PgConn().Exec(ctx, "SAVEPOINT "+OuterSavepointName).ReadAll(); err != nil {
		return abortOuter(fmt.Errorf("kavachpgx: set SAVEPOINT %s: %w", OuterSavepointName, err))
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
		if tbl.Table != "" {
			tableRefs = append(tableRefs, quoteTable(tbl.Schema, tbl.Table))
		}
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
	sqlBuf.WriteString(quoteIdents(tbl.Columns))
	sqlBuf.WriteString(") OVERRIDING SYSTEM VALUE VALUES ")
	sqlBuf.WriteString(strings.Join(valClauses, ", "))
	if len(tbl.PrimaryKey) > 0 {
		sqlBuf.WriteString(" ON CONFLICT (")
		sqlBuf.WriteString(quoteIdents(tbl.PrimaryKey))
		sqlBuf.WriteString(") DO UPDATE SET ")
		sets := make([]string, len(tbl.Columns))
		for i, col := range tbl.Columns {
			qi := quoteIdent(col)
			sets[i] = qi + " = EXCLUDED." + qi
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
		return errNilSavepointConn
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
	conn, owns, inTx := w.conn, w.ownsConn, w.inOuterTx
	w.conn, w.inOuterTx, w.hydrated = nil, false, false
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
		return errNilSavepointConn
	}
	_, err := w.conn.PgConn().Exec(ctx, "SELECT 1").ReadAll()
	return err
}

func (w *SavepointWorker) checkFaultLocked(sqlStr string) error {
	if w.cfg.FaultInjector == nil {
		return nil
	}
	if code, msg, isDrop, ok := w.cfg.FaultInjector.Match(sqlStr); ok {
		if isDrop {
			return &ProxyDropError{Code: code, Message: msg}
		}
		return buildInjectedPgError(code, msg)
	}
	return nil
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
	item := OutputPending{
		ctx: ctx, sink: sink, sql: sqlStr, normSQL: normSQL,
		args: args, tag: tag, affected: affected,
	}
	if depth := w.tx.Depth(); depth > 0 {
		for len(w.pendingOuts) < depth {
			w.pendingOuts = append(w.pendingOuts, nil)
		}
		w.pendingOuts[depth-1] = append(w.pendingOuts[depth-1], item)
		return
	}
	emitWriteOutput(ctx, w.cfg.KV, item.sink, item.sql, item.normSQL, item.args, item.tag, item.affected, nil)
}

func (w *SavepointWorker) applyTxOutputsLocked(dec TxDecision) {
	if dec.IsCommit {
		w.handleTxCommitOutputsLocked()
	} else if dec.IsRollback {
		w.handleTxRollbackOutputsLocked()
	}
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
		return pgconn.CommandTag{}, errNilSavepointConn
	}
	if err := w.checkFaultLocked(sqlStr); err != nil {
		return pgconn.CommandTag{}, err
	}

	dec := w.tx.Rewrite(sqlStr)
	switch dec.Action {
	case TxActionCommitLocal, TxActionRollbackLocal:
		w.applyTxOutputsLocked(dec)
		return pgconn.NewCommandTag(dec.CommandTag), nil
	case TxActionRewrite:
		tag, err := w.conn.Exec(ctx, dec.SQL)
		if err != nil {
			return tag, err
		}
		w.applyTxOutputsLocked(dec)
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
		return nil, errNilSavepointConn
	}
	if err := w.checkFaultLocked(sqlStr); err != nil {
		return nil, err
	}

	dec := w.tx.Rewrite(sqlStr)
	if dec.Action == TxActionCommitLocal || dec.Action == TxActionRollbackLocal {
		w.applyTxOutputsLocked(dec)
		return newReplayRows(&RecordedResultSet{CommandTag: dec.CommandTag}), nil
	}
	execSQL, execArgs := sqlStr, args
	if dec.Action == TxActionRewrite {
		execSQL, execArgs = dec.SQL, nil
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
		w.applyTxOutputsLocked(dec)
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
	return rowFromQuery(w.Query(ctx, sqlStr, args...))
}

// CopyFrom executes COPY FROM STDIN on the hydrated Postgres connection inside kv_0.
func (w *SavepointWorker) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return 0, errNilSavepointConn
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
	return &wrappedBatchResults{ctx: ctx, batch: b, execFn: w.Exec, queryFn: w.Query}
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

func readWireResultReader(rr *pgconn.ResultReader, rows [][]*string) ([]pgproto3.FieldDescription, [][]*string, string, error) {
	fds := toProtoFieldDescriptions(rr.FieldDescriptions())
	for rr.NextRow() {
		rows = append(rows, encodeWireRow(rr.Values()))
	}
	cTag, err := rr.Close()
	return fds, rows, cTag.String(), err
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
		return nil, nil, "", errNilSavepointConn, 'I', false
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
	case TxActionCommitLocal, TxActionRollbackLocal:
		w.applyTxOutputsLocked(dec)
		return nil, nil, dec.CommandTag, nil, dec.TxStatus, false
	case TxActionRewrite:
		if _, rErr := w.conn.PgConn().Exec(ctx, dec.SQL).ReadAll(); rErr != nil {
			return nil, nil, "", rErr, w.currentTxStatusLocked(), false
		}
		w.applyTxOutputsLocked(dec)
		return nil, nil, dec.CommandTag, nil, dec.TxStatus, false
	}

	var rows [][]*string
	var fds []pgproto3.FieldDescription
	var tag string

	if isSimple && len(paramValues) == 0 {
		mrr := w.conn.PgConn().Exec(ctx, sqlStr)
		for mrr.NextResult() {
			fds, rows, tag, _ = readWireResultReader(mrr.ResultReader(), rows)
		}
		if err := mrr.Close(); err != nil {
			return nil, nil, "", err, w.currentTxStatusLocked(), false
		}
	} else {
		var cErr error
		fds, rows, tag, cErr = readWireResultReader(
			w.conn.PgConn().ExecParams(ctx, sqlStr, paramValues, paramOIDs, paramFormats, resultFormats),
			rows,
		)
		if cErr != nil {
			return nil, nil, "", cErr, w.currentTxStatusLocked(), false
		}
	}

	_, normSQL, isWrite, hasReturning := sqlClassify(sqlStr)
	if isWrite && !isTxControlSQL(normSQL) {
		affected := int64(0)
		if hasReturning {
			affected = int64(len(rows))
		}
		emitTag := tag
		if emitTag == "" {
			emitTag = defaultCommandTag(sqlStr)
		}
		w.recordOrBufferOutputLocked(ctx, sqlStr, normSQL, formatWireParams(paramValues, paramFormats), emitTag, affected)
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
	return rowFromQuery(t.Query(ctx, sqlStr, args...))
}

func (t *savepointTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	if t.closed {
		return 0, pgx.ErrTxClosed
	}
	return t.worker.CopyFrom(ctx, tableName, columnNames, rowSrc)
}

func (t *savepointTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return &wrappedBatchResults{ctx: ctx, batch: b, tx: t, execFn: t.Exec, queryFn: t.Query}
}

func (t *savepointTx) LargeObjects() pgx.LargeObjects { return pgx.LargeObjects{} }

func (t *savepointTx) Prepare(_ context.Context, name, sqlStr string) (*pgconn.StatementDescription, error) {
	return &pgconn.StatementDescription{Name: name, SQL: sqlStr}, nil
}

func (t *savepointTx) Conn() *pgx.Conn { return nil }
