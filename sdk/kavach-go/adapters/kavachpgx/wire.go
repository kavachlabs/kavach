package kavachpgx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kavachlabs/kavach-go"
)

const offlinePlaceholderDSN = "postgres://kavach@127.0.0.1:5432/kavach?sslmode=disable"

// WireOptions customizes the PostgreSQL wire-protocol (pgproto3) *pgxpool.Pool
// adapter used by WrapPGXConfig, NewPGXPool, and NewPGXPoolWithConfig.
type WireOptions struct {
	// ArgNormalizer optionally normalizes bound SQL parameter strings (e.g.,
	// replacing random UUID batch IDs) before Gateway fingerprinting and write Output emission.
	ArgNormalizer func(sql string, args []string) []string
	// WriteSink optionally overrides the Output sink for SQL writes (default: "pg:exec").
	// Returning "" suppresses Output emission for that statement. Returning distinct
	// sinks (e.g. "pg:lease:worker", "pg:lease:queue") lets concurrent goroutines
	// match cleanly under per-sink output comparison.
	WriteSink func(sql string, args []string) string
	// SeedCollector optionally captures schema metadata and touched row PK/pre-images
	// at the wire-proxy boundary during ModeRecord.
	SeedCollector *SeedCollector
	// FaultInjector optionally injects proxy-layer SQLSTATE 40001, 25006, or
	// connection-drop (EOF/ECONNRESET) faults before hitting Postgres.
	FaultInjector *ProxyFaultInjector
	// SavepointWorker optionally switches ModeReplay onto the savepoint-hydrated
	// tmpfs Postgres wire-proxy target (preserving stub mode when nil).
	SavepointWorker *SavepointWorker
}

func mergeWireOptions(opts ...WireOptions) WireOptions {
	var out WireOptions
	for _, o := range opts {
		if o.ArgNormalizer != nil {
			out.ArgNormalizer = o.ArgNormalizer
		}
		if o.WriteSink != nil {
			out.WriteSink = o.WriteSink
		}
		if o.SeedCollector != nil {
			out.SeedCollector = o.SeedCollector
		}
		if o.FaultInjector != nil {
			out.FaultInjector = o.FaultInjector
		}
		if o.SavepointWorker != nil {
			out.SavepointWorker = o.SavepointWorker
		}
	}
	return out
}

func resolveWriteSink(opt WireOptions, sqlStr string, args []string) string {
	if opt.WriteSink != nil {
		return opt.WriteSink(sqlStr, args)
	}
	return "pg:exec"
}

// WrapPGXConfig configures cfg.ConnConfig.DialFunc with Kavach's transparent
// PostgreSQL v3 wire-protocol (pgproto3) recorder/replayer so unmodified
// libraries requiring a concrete *pgxpool.Pool run 100% offline in ModeReplay
// and record full-fidelity typed OID/wire rows in ModeRecord.
func WrapPGXConfig(kv *kavach.Kavach, cfg *pgxpool.Config, opts ...WireOptions) {
	if kv == nil || kv.IsOff() || cfg == nil || cfg.ConnConfig == nil {
		return
	}
	opt := mergeWireOptions(opts...)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	if kv.IsReplay() {
		cfg.ConnConfig.TLSConfig = nil
		cfg.ConnConfig.Fallbacks = nil
		if opt.SavepointWorker != nil {
			WrapPGXSavepointConfig(kv, cfg, opt.SavepointWorker, opt)
			return
		}
		cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go serveReplayWireConn(serverConn, kv, opt)
			return clientConn, nil
		}
		return
	}

	origDial := cfg.ConnConfig.DialFunc
	if origDial == nil {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		origDial = dialer.DialContext
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		upstream, err := origDial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		clientConn, proxyConn := net.Pipe()
		go proxyRecordWireConn(proxyConn, upstream, kv, opt)
		return clientConn, nil
	}
}

// WrapPGXSavepointConfig configures cfg to route all *pgxpool.Pool connections
// through Kavach's savepoint wire-proxy target backed by worker (inside SAVEPOINT kv_0),
// rewriting nested app BEGIN/COMMIT/ROLLBACK and applying proxy-layer fault injection.
func WrapPGXSavepointConfig(kv *kavach.Kavach, cfg *pgxpool.Config, worker *SavepointWorker, opts ...WireOptions) {
	if cfg == nil || cfg.ConnConfig == nil || worker == nil {
		return
	}
	opt := mergeWireOptions(opts...)
	worker.applyWireOptions(kv, opt)
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.ConnConfig.TLSConfig = nil
	cfg.ConnConfig.Fallbacks = nil
	cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go serveSavepointWireConn(serverConn, kv, worker, opt)
		return clientConn, nil
	}
}

// NewPGXSavepointPool returns a concrete *pgxpool.Pool wired to worker's
// savepoint wire-proxy target without dialing any external host from dsn.
func NewPGXSavepointPool(ctx context.Context, kv *kavach.Kavach, worker *SavepointWorker, opts ...WireOptions) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(offlinePlaceholderDSN)
	if err != nil {
		return nil, err
	}
	WrapPGXSavepointConfig(kv, cfg, worker, opts...)
	return pgxpool.NewWithConfig(ctx, cfg)
}

// StartSavepointTCPProxy starts a loopback TCP PostgreSQL v3 wire proxy backed
// by worker (supporting real TCP ECONNRESET via SO_LINGER=0, SQLSTATE 40001/25006,
// and nested app savepoint rewriting). Returns the listening "127.0.0.1:port" address
// and a close function.
func StartSavepointTCPProxy(ctx context.Context, kv *kavach.Kavach, worker *SavepointWorker, opts ...WireOptions) (string, func() error, error) {
	if worker == nil {
		return "", nil, errors.New("kavachpgx: nil SavepointWorker")
	}
	opt := mergeWireOptions(opts...)
	if kv != nil {
		worker.SetKavach(kv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSavepointWireConn(conn, kv, worker, opt)
		}
	}()
	return ln.Addr().String(), ln.Close, nil
}

// NewPGXPool parses dsn, wraps it via WrapPGXConfig, and returns a concrete *pgxpool.Pool.
// In ModeReplay it NEVER dials the network (even if dsn is empty or unreachable).
func NewPGXPool(ctx context.Context, kv *kavach.Kavach, dsn string, opts ...WireOptions) (*pgxpool.Pool, error) {
	if kv != nil && kv.IsReplay() && strings.TrimSpace(dsn) == "" {
		dsn = offlinePlaceholderDSN
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		if kv != nil && kv.IsReplay() {
			cfg, err = pgxpool.ParseConfig(offlinePlaceholderDSN)
		}
		if err != nil {
			return nil, err
		}
	}
	return NewPGXPoolWithConfig(ctx, kv, cfg, opts...)
}

// NewPGXPoolWithConfig wraps cfg via WrapPGXConfig and returns a concrete *pgxpool.Pool.
// In ModeReplay it runs 100% offline over in-process net.Pipe() pgproto3 connections.
func NewPGXPoolWithConfig(ctx context.Context, kv *kavach.Kavach, cfg *pgxpool.Config, opts ...WireOptions) (*pgxpool.Pool, error) {
	if cfg == nil {
		var err error
		cfg, err = pgxpool.ParseConfig(offlinePlaceholderDSN)
		if err != nil {
			return nil, err
		}
	}
	WrapPGXConfig(kv, cfg, opts...)
	return pgxpool.NewWithConfig(ctx, cfg)
}

// --- Record Mode: Transparent & Intercepted pgproto3 Wire Proxy ---

type wireOpKind uint8

const (
	wireOpParse wireOpKind = iota + 1
	wireOpBind
	wireOpDescribePortal
	wireOpDescribeStmt
	wireOpExecute
	wireOpClose
	wireOpSync
	wireOpSimpleQuery
	wireOpInjectError
	wireOpInjectSimpleError
)

type wireOp struct {
	kind      wireOpKind
	sql       string
	args      []string
	described bool
	faultCode string
	faultMsg  string
}

type wirePortal struct {
	sql       string
	args      []string
	rawArgs   []any
	described bool
}

func proxyRecordWireConn(clientConn, upstream net.Conn, kv *kavach.Kavach, opt WireOptions) {
	defer clientConn.Close()
	defer upstream.Close()

	intercepted := opt.SeedCollector != nil || opt.FaultInjector != nil
	feParser := pgproto3.NewFrontend(upstream, io.Discard)
	clientOut := pgproto3.NewBackend(nil, clientConn)

	var (
		beParser    *pgproto3.Backend
		upstreamOut *pgproto3.Frontend
	)

	if intercepted {
		if !relayRawStartup(clientConn, upstream) {
			return
		}
		if !relayInterceptedAuth(clientConn, upstream, feParser, clientOut) {
			return
		}
		beParser = pgproto3.NewBackend(clientConn, io.Discard)
		upstreamOut = pgproto3.NewFrontend(strings.NewReader(""), upstream)
	} else {
		// Tee every frontend byte verbatim to upstream while decoding messages.
		feReader := io.TeeReader(clientConn, upstream)
		beParser = pgproto3.NewBackend(feReader, io.Discard)
		if !relayTeeStartup(beParser, clientConn, upstream) {
			return
		}
	}

	opCh := make(chan wireOp, 256)
	var wg sync.WaitGroup
	wg.Add(1)

	// Upstream -> Client: decode upstream responses and forward to clientConn ONLY
	// AFTER kv.RecordGateway / kv.RecordOutput completes, eliminating races with StepContext.End().
	go func() {
		defer wg.Done()
		if !intercepted {
			// Drain startup/auth handshake until initial ReadyForQuery.
			for {
				msg, err := feParser.Receive()
				if err != nil {
					return
				}
				clientOut.Send(msg)
				if err := clientOut.Flush(); err != nil {
					return
				}
				if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
					break
				}
			}
		}
		runRecordReplyLoop(feParser, clientOut, kv, opt, opCh)
	}()

	cleanExit := runRecordClientLoop(clientConn, beParser, upstreamOut, opt, opCh)
	close(opCh)
	if !cleanExit {
		_ = upstream.Close()
	}
	wg.Wait()
}

func handleSSLReply(clientConn, upstream net.Conn) (upgraded bool, ok bool) {
	var b [1]byte
	if _, err := io.ReadFull(upstream, b[:]); err != nil {
		return false, false
	}
	if _, err := clientConn.Write(b[:]); err != nil {
		return false, false
	}
	if b[0] == 'S' {
		// Encrypted TLS session established: fall back to raw bidirectional passthrough.
		rawPassthrough(clientConn, upstream)
		return true, true
	}
	return false, true
}

func relayTeeStartup(beParser *pgproto3.Backend, clientConn, upstream net.Conn) bool {
	for {
		msg, err := beParser.ReceiveStartupMessage()
		if err != nil {
			return false
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			upgraded, ok := handleSSLReply(clientConn, upstream)
			if !ok || upgraded {
				return false
			}
			continue
		case *pgproto3.StartupMessage:
			return true
		default:
			return false
		}
	}
}

func relayRawStartup(clientConn, upstream net.Conn) bool {
	for {
		pkt, code, err := readRawStartupPacket(clientConn)
		if err != nil {
			return false
		}
		if _, err := upstream.Write(pkt); err != nil {
			return false
		}
		switch code {
		case 80877103, 80877104: // SSLRequest, GSSEncRequest
			upgraded, ok := handleSSLReply(clientConn, upstream)
			if !ok || upgraded {
				return false
			}
			continue
		case 196608: // StartupMessage (protocol 3.0)
			return true
		default: // CancelRequest or unknown
			return false
		}
	}
}

func relayInterceptedAuth(clientConn, upstream net.Conn, feParser *pgproto3.Frontend, clientOut *pgproto3.Backend) bool {
	for {
		msg, err := feParser.Receive()
		if err != nil {
			return false
		}
		clientOut.Send(msg)
		if err := clientOut.Flush(); err != nil {
			return false
		}
		switch msg.(type) {
		case *pgproto3.AuthenticationCleartextPassword,
			*pgproto3.AuthenticationMD5Password,
			*pgproto3.AuthenticationSASL,
			*pgproto3.AuthenticationSASLContinue,
			*pgproto3.AuthenticationGSS,
			*pgproto3.AuthenticationGSSContinue:
			respPkt, err := readRawFrontendMsg(clientConn)
			if err != nil {
				return false
			}
			if _, err := upstream.Write(respPkt); err != nil {
				return false
			}
		case *pgproto3.ReadyForQuery:
			return true
		case *pgproto3.ErrorResponse:
			return false
		}
	}
}

func runRecordReplyLoop(feParser *pgproto3.Frontend, clientOut *pgproto3.Backend, kv *kavach.Kavach, opt WireOptions, opCh <-chan wireOp) {
	nextMsg := func() (pgproto3.BackendMessage, error) {
		for {
			m, err := feParser.Receive()
			if err != nil {
				return nil, err
			}
			switch m.(type) {
			case *pgproto3.NoticeResponse, *pgproto3.ParameterStatus,
				*pgproto3.NotificationResponse, *pgproto3.BackendKeyData:
				clientOut.Send(m)
			default:
				return m, nil
			}
		}
	}

	drainUntilRFQ := func() bool {
		for {
			m, err := nextMsg()
			if err != nil {
				return false
			}
			clientOut.Send(m)
			if _, ok := m.(*pgproto3.ReadyForQuery); ok {
				return clientOut.Flush() == nil
			}
		}
	}

	var (
		lastFields    []pgproto3.FieldDescription
		skipUntilSync bool
		pendingErr    string
	)

	for op := range opCh {
		if skipUntilSync {
			switch op.kind {
			case wireOpExecute:
				if op.described && pendingErr != "" {
					recordWireGateway(kv, op.sql, op.args, nil, pendingErr)
					pendingErr = ""
				}
			case wireOpSync:
				if !drainUntilRFQ() {
					return
				}
				skipUntilSync = false
				pendingErr = ""
				lastFields = nil
			}
			continue
		}

		switch op.kind {
		case wireOpParse, wireOpBind, wireOpClose:
			m, err := nextMsg()
			if err != nil {
				return
			}
			clientOut.Send(m)
			if er, ok := m.(*pgproto3.ErrorResponse); ok {
				pendingErr = formatErrorResponse(er)
				skipUntilSync = true
			}

		case wireOpDescribeStmt:
			m, err := nextMsg()
			if err != nil {
				return
			}
			clientOut.Send(m)
			if er, ok := m.(*pgproto3.ErrorResponse); ok {
				pendingErr = formatErrorResponse(er)
				skipUntilSync = true
				continue
			}
			if _, ok := m.(*pgproto3.ParameterDescription); ok {
				m2, err := nextMsg()
				if err != nil {
					return
				}
				switch x := m2.(type) {
				case *pgproto3.RowDescription:
					rs := buildWireResultSet(cloneFieldDescriptions(x.Fields), nil, "DESCRIBE", op.sql)
					recordWireDescribeGateway(kv, op.sql, rs, "")
				case *pgproto3.NoData:
					recordWireDescribeGateway(kv, op.sql, &RecordedResultSet{CommandTag: "DESCRIBE"}, "")
				case *pgproto3.ErrorResponse:
					pendingErr = formatErrorResponse(x)
					skipUntilSync = true
				}
				clientOut.Send(m2)
			}

		case wireOpDescribePortal:
			m, err := nextMsg()
			if err != nil {
				return
			}
			switch x := m.(type) {
			case *pgproto3.RowDescription:
				lastFields = cloneFieldDescriptions(x.Fields)
			case *pgproto3.NoData:
				lastFields = nil
			case *pgproto3.ErrorResponse:
				pendingErr = formatErrorResponse(x)
				skipUntilSync = true
				lastFields = nil
			}
			clientOut.Send(m)

		case wireOpExecute:
			var wireRows [][]*string
			var cmdTag, errStr string
			var termMsg pgproto3.BackendMessage
		execLoop:
			for {
				m, err := nextMsg()
				if err != nil {
					return
				}
				switch x := m.(type) {
				case *pgproto3.DataRow:
					wireRows = append(wireRows, encodeWireRow(x.Values))
					clientOut.Send(m)
				case *pgproto3.CommandComplete:
					cmdTag = string(x.CommandTag)
					termMsg = m
					break execLoop
				case *pgproto3.PortalSuspended, *pgproto3.EmptyQueryResponse:
					termMsg = m
					break execLoop
				case *pgproto3.ErrorResponse:
					errStr = formatErrorResponse(x)
					skipUntilSync = true
					termMsg = m
					break execLoop
				default:
					clientOut.Send(m)
				}
			}
			recordWireOpResult(kv, opt, op.sql, op.args, op.described, lastFields, wireRows, cmdTag, errStr)
			lastFields = nil
			if termMsg != nil {
				clientOut.Send(termMsg)
			}

		case wireOpSync:
			if !drainUntilRFQ() {
				return
			}

		case wireOpSimpleQuery:
			var (
				fields         []pgproto3.FieldDescription
				wireRows       [][]*string
				cmdTag, errStr string
				isCopy, hasRow bool
				rfqMsg         pgproto3.BackendMessage
			)
		simpleLoop:
			for {
				m, err := nextMsg()
				if err != nil {
					return
				}
				switch x := m.(type) {
				case *pgproto3.CopyInResponse:
					isCopy = true
					clientOut.Send(m)
					if err := clientOut.Flush(); err != nil {
						return
					}
				case *pgproto3.RowDescription:
					fields = cloneFieldDescriptions(x.Fields)
					hasRow = true
					clientOut.Send(m)
				case *pgproto3.DataRow:
					wireRows = append(wireRows, encodeWireRow(x.Values))
					clientOut.Send(m)
				case *pgproto3.CommandComplete:
					cmdTag = string(x.CommandTag)
					clientOut.Send(m)
				case *pgproto3.ErrorResponse:
					errStr = formatErrorResponse(x)
					clientOut.Send(m)
				case *pgproto3.ReadyForQuery:
					rfqMsg = m
					break simpleLoop
				default:
					clientOut.Send(m)
				}
			}
			if isCopy {
				if errStr == "" {
					_, normSQL, _, _ := sqlClassify(op.sql)
					if sink := resolveWriteSink(opt, op.sql, nil); sink != "" {
						emitWriteOutput(context.Background(), kv, sink, op.sql, normSQL, nil, cmdTag, parseCopyTagCount(cmdTag), nil)
					}
				}
			} else if strings.TrimSpace(op.sql) != "" {
				_, normSQL, isWrite, hasReturning := sqlClassify(op.sql)
				if !isTxControlSQL(normSQL) {
					recordWireOpResult(kv, opt, op.sql, nil, hasRow || !isWrite || hasReturning, fields, wireRows, cmdTag, errStr)
				}
			}
			if rfqMsg != nil {
				clientOut.Send(rfqMsg)
			}
			if err := clientOut.Flush(); err != nil {
				return
			}

		case wireOpInjectError, wireOpInjectSimpleError:
			errResp := buildErrorResponse(buildInjectedPgError(op.faultCode, op.faultMsg))
			errStr := formatErrorResponse(errResp)
			if op.kind == wireOpInjectError {
				recordWireOpResult(kv, opt, op.sql, op.args, op.described, lastFields, nil, "", errStr)
				lastFields = nil
				clientOut.Send(errResp)
				skipUntilSync = true
			} else {
				recordWireOpResult(kv, opt, op.sql, nil, true, nil, nil, "", errStr)
				clientOut.Send(errResp)
				if !sendReadyForQuery(clientOut, 'I') {
					return
				}
			}
		}
	}
}

// runRecordClientLoop decodes client frontend frames and pushes wireOps to opCh.
// When upstreamOut != nil (intercepted mode), it also forwards messages explicitly,
// evaluates FaultInjector, and invokes SeedCollector pre-image hooks.
// Returns true on clean termination (Terminate or fault drop), false on EOF/error.
func runRecordClientLoop(
	clientConn net.Conn,
	beParser *pgproto3.Backend,
	upstreamOut *pgproto3.Frontend,
	opt WireOptions,
	opCh chan<- wireOp,
) bool {
	stmts := make(map[string]string)
	portals := make(map[string]*wirePortal)

	sendUp := func(m pgproto3.FrontendMessage, flush bool) {
		if upstreamOut == nil {
			return
		}
		upstreamOut.Send(m)
		if flush {
			_ = upstreamOut.Flush()
		}
	}

	captureWrite := func(sqlStr string, rawArgs []any) {
		if opt.SeedCollector == nil || sqlStr == "" {
			return
		}
		if _, _, isWrite, _ := sqlClassify(sqlStr); isWrite {
			opt.SeedCollector.CaptureBeforeWrite(context.Background(), nil, sqlStr, rawArgs)
		}
	}

	for {
		msg, err := beParser.Receive()
		if err != nil {
			return false
		}
		switch m := msg.(type) {
		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			sendUp(m, false)
			opCh <- wireOp{kind: wireOpParse}

		case *pgproto3.Bind:
			sqlStr := stmts[m.PreparedStatement]
			args := formatWireParams(m.Parameters, m.ParameterFormatCodes)
			if opt.ArgNormalizer != nil {
				args = opt.ArgNormalizer(sqlStr, args)
			}
			pt := &wirePortal{sql: sqlStr, args: args}
			if opt.SeedCollector != nil {
				pt.rawArgs = wireParamsToAny(m.Parameters, m.ParameterFormatCodes)
			}
			portals[m.DestinationPortal] = pt
			sendUp(m, false)
			opCh <- wireOp{kind: wireOpBind}

		case *pgproto3.Describe:
			sendUp(m, false)
			if m.ObjectType == 'P' {
				if p := portals[m.Name]; p != nil {
					p.described = true
				}
				opCh <- wireOp{kind: wireOpDescribePortal}
			} else {
				opCh <- wireOp{kind: wireOpDescribeStmt, sql: stmts[m.Name]}
			}

		case *pgproto3.Execute:
			var sqlStr string
			var args []string
			var rawArgs []any
			var described bool
			if p := portals[m.Portal]; p != nil {
				sqlStr = p.sql
				args = append([]string(nil), p.args...)
				rawArgs = p.rawArgs
				described = p.described
			}
			if upstreamOut != nil && opt.FaultInjector != nil {
				if code, msg, isDrop, matched := opt.FaultInjector.Match(sqlStr); matched {
					if isDrop {
						dropConnImmediately(clientConn)
						return true
					}
					opCh <- wireOp{
						kind:      wireOpInjectError,
						sql:       sqlStr,
						args:      args,
						described: described,
						faultCode: code,
						faultMsg:  msg,
					}
					continue
				}
			}
			if upstreamOut != nil {
				captureWrite(sqlStr, rawArgs)
			}
			sendUp(m, false)
			opCh <- wireOp{kind: wireOpExecute, sql: sqlStr, args: args, described: described}

		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(stmts, m.Name)
			} else if m.ObjectType == 'P' {
				delete(portals, m.Name)
			}
			sendUp(m, false)
			opCh <- wireOp{kind: wireOpClose}

		case *pgproto3.Sync:
			sendUp(m, true)
			opCh <- wireOp{kind: wireOpSync}

		case *pgproto3.Flush, *pgproto3.CopyData, *pgproto3.CopyDone, *pgproto3.CopyFail:
			sendUp(m, true)

		case *pgproto3.Query:
			if upstreamOut != nil && opt.FaultInjector != nil {
				if code, msg, isDrop, matched := opt.FaultInjector.Match(m.String); matched {
					if isDrop {
						dropConnImmediately(clientConn)
						return true
					}
					opCh <- wireOp{
						kind:      wireOpInjectSimpleError,
						sql:       m.String,
						faultCode: code,
						faultMsg:  msg,
					}
					continue
				}
			}
			if upstreamOut != nil {
				captureWrite(m.String, nil)
			}
			sendUp(m, true)
			opCh <- wireOp{kind: wireOpSimpleQuery, sql: m.String}

		case *pgproto3.Terminate:
			sendUp(m, true)
			return true
		}
	}
}

func recordGatewayResult(kv *kavach.Kavach, call kavach.GatewayCall, rs *RecordedResultSet, errStr string) {
	if errStr != "" {
		call.Error = errStr
	} else if rs != nil {
		if encoded, err := marshalResultSet(rs); err == nil {
			call.Response = encoded
		}
	}
	kv.RecordGateway(context.Background(), call)
}

func recordWireGateway(kv *kavach.Kavach, sqlStr string, args []string, rs *RecordedResultSet, errStr string) {
	call, _, _, _ := buildQueryGatewayCall(sqlStr, args)
	recordGatewayResult(kv, call, rs, errStr)
}

func recordWireDescribeGateway(kv *kavach.Kavach, sqlStr string, rs *RecordedResultSet, errStr string) {
	_, normSQL, _, _ := sqlClassify(sqlStr)
	recordGatewayResult(kv, kavach.GatewayCall{
		Driver:       "pg",
		Gateway:      "pg:describe",
		Op:           sqlStr,
		NormalizedOp: normSQL,
	}, rs, errStr)
}

func recordWireOpResult(
	kv *kavach.Kavach,
	opt WireOptions,
	sqlStr string,
	args []string,
	described bool,
	fields []pgproto3.FieldDescription,
	wireRows [][]*string,
	cmdTag string,
	errStr string,
) {
	ctx := context.Background()
	_, normSQL, isWrite, hasReturning := sqlClassify(sqlStr)
	if isTxControlSQL(normSQL) {
		return
	}

	if described && !(isWrite && !hasReturning && len(fields) == 0) {
		rs := buildWireResultSet(fields, wireRows, cmdTag, sqlStr)
		recordWireGateway(kv, sqlStr, args, rs, errStr)
		if opt.SeedCollector != nil && errStr == "" && !isWrite && len(fields) > 0 && len(wireRows) > 0 {
			cols, typedRows := wireRowsToTypedCells(fields, wireRows)
			opt.SeedCollector.CaptureFromSelect(ctx, nil, sqlStr, nil, cols, typedRows)
		}
		if isWrite && hasReturning && errStr == "" {
			if sink := resolveWriteSink(opt, sqlStr, args); sink != "" {
				emitWriteOutput(ctx, kv, sink, sqlStr, normSQL, args, rs.CommandTag, int64(len(wireRows)), nil)
			}
		}
		return
	}

	if isWrite && errStr == "" {
		if sink := resolveWriteSink(opt, sqlStr, args); sink != "" {
			emitWriteOutput(ctx, kv, sink, sqlStr, normSQL, args, defaultCommandTag(sqlStr), 0, nil)
		}
	}
}

func buildWireResultSet(fields []pgproto3.FieldDescription, wireRows [][]*string, cmdTag, sqlStr string) *RecordedResultSet {
	cols := make([]string, len(fields))
	oids := make([]uint32, len(fields))
	fmts := make([]int16, len(fields))
	for i, fd := range fields {
		cols[i] = string(fd.Name)
		oids[i] = fd.DataTypeOID
		fmts[i] = fd.Format
	}
	if cmdTag == "" {
		cmdTag = defaultCommandTag(sqlStr)
	}
	return &RecordedResultSet{
		Columns:       cols,
		ColumnOIDs:    oids,
		ColumnFormats: fmts,
		WireRows:      wireRows,
		CommandTag:    cmdTag,
		RowsAffected:  int64(len(wireRows)),
	}
}

func readRawStartupPacket(r io.Reader) ([]byte, uint32, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, 0, err
	}
	pktLen := binary.BigEndian.Uint32(hdr[0:4])
	code := binary.BigEndian.Uint32(hdr[4:8])
	if pktLen < 8 || pktLen > 1024*1024 {
		return nil, 0, fmt.Errorf("kavachpgx: invalid startup packet length %d", pktLen)
	}
	pkt := make([]byte, pktLen)
	copy(pkt[:8], hdr[:])
	if pktLen > 8 {
		if _, err := io.ReadFull(r, pkt[8:]); err != nil {
			return nil, 0, err
		}
	}
	return pkt, code, nil
}

func readRawFrontendMsg(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	bodyLen := binary.BigEndian.Uint32(hdr[1:5])
	if bodyLen < 4 || bodyLen > 16*1024*1024 {
		return nil, fmt.Errorf("kavachpgx: invalid frontend msg length %d", bodyLen)
	}
	pkt := make([]byte, 1+bodyLen)
	copy(pkt[:5], hdr[:])
	if bodyLen > 4 {
		if _, err := io.ReadFull(r, pkt[5:]); err != nil {
			return nil, err
		}
	}
	return pkt, nil
}
