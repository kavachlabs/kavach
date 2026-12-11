package kavachpgx

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kavachlabs/kavach-go"
)

// --- Offline Startup & Common Wire Helpers ---

var offlineStartupParams = []pgproto3.ParameterStatus{
	{Name: "server_version", Value: "16.0"},
	{Name: "client_encoding", Value: "UTF8"},
	{Name: "DateStyle", Value: "ISO, MDY"},
	{Name: "standard_conforming_strings", Value: "on"},
	{Name: "TimeZone", Value: "UTC"},
	{Name: "integer_datetimes", Value: "on"},
}

func serveOfflineStartup(conn net.Conn, be *pgproto3.Backend) bool {
	for {
		msg, err := be.ReceiveStartupMessage()
		if err != nil {
			return false
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return false
			}
			continue
		case *pgproto3.StartupMessage:
			be.Send(&pgproto3.AuthenticationOk{})
			for i := range offlineStartupParams {
				be.Send(&offlineStartupParams[i])
			}
			be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
			return sendReadyForQuery(be, 'I')
		default: // CancelRequest or unknown
			return false
		}
	}
}

func sendReadyForQuery(be *pgproto3.Backend, txStatus byte) bool {
	be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
	return be.Flush() == nil
}

func sendQueryError(be *pgproto3.Backend, err error, txStatus *byte) {
	be.Send(buildErrorResponse(err))
	if *txStatus == 'T' {
		*txStatus = 'E'
	}
}

// handleSkipUntilSync drains messages following an extended-protocol error until Sync or Terminate.
// Returns true when the connection loop should exit.
func handleSkipUntilSync(be *pgproto3.Backend, msg pgproto3.FrontendMessage, txStatus byte, skip *bool) bool {
	switch msg.(type) {
	case *pgproto3.Sync:
		*skip = false
		return !sendReadyForQuery(be, txStatus)
	case *pgproto3.Terminate:
		return true
	}
	return false
}

func isEmptyOrCommentSQL(sqlStr string) bool {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sqlStr), ";"))
	return trimmed == "" || strings.HasPrefix(trimmed, "--")
}

func emitActiveWireWrite(kv *kavach.Kavach, opt WireOptions, sqlStr, normSQL string, args []string, tag string, rowCount int64) {
	ctx := context.Background()
	if _, ok := kv.ActiveStep(ctx); !ok {
		return
	}
	if sink := resolveWriteSink(opt, sqlStr, args); sink != "" {
		emitWriteOutput(ctx, kv, sink, sqlStr, normSQL, args, tag, rowCount, nil)
	}
}

func sendBase64WireRows(be *pgproto3.Backend, wireRows [][]*string) {
	for _, wr := range wireRows {
		be.Send(&pgproto3.DataRow{Values: decodeBase64WireRow(wr)})
	}
}

func resultTagAndRows(rs *RecordedResultSet, sqlStr string) (string, int64) {
	tag := rs.CommandTag
	if tag == "" {
		tag = defaultCommandTag(sqlStr)
	}
	rowCount := int64(len(rs.WireRows))
	if rowCount == 0 {
		rowCount = int64(len(rs.Rows))
	}
	return tag, rowCount
}

// --- Replay Mode: 100% Offline In-Process pgproto3 Backend ---

type replayPortal struct {
	sql       string
	args      []string
	described bool
	rs        *RecordedResultSet
}

func serveReplayWireConn(conn net.Conn, kv *kavach.Kavach, opt WireOptions) {
	defer conn.Close()
	be := pgproto3.NewBackend(conn, conn)
	if !serveOfflineStartup(conn, be) {
		return
	}

	txStatus := byte('I')
	stmts := make(map[string]string)
	portals := make(map[string]*replayPortal)
	skipUntilSync := false

	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		if skipUntilSync {
			if handleSkipUntilSync(be, msg, txStatus, &skipUntilSync) {
				return
			}
			continue
		}

		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return

		case *pgproto3.Flush:
			if err := be.Flush(); err != nil {
				return
			}

		case *pgproto3.Sync:
			if !sendReadyForQuery(be, txStatus) {
				return
			}

		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			be.Send(&pgproto3.ParseComplete{})

		case *pgproto3.Bind:
			sqlStr := stmts[m.PreparedStatement]
			args := formatWireParams(m.Parameters, m.ParameterFormatCodes)
			if opt.ArgNormalizer != nil {
				args = opt.ArgNormalizer(sqlStr, args)
			}
			portals[m.DestinationPortal] = &replayPortal{sql: sqlStr, args: args}
			be.Send(&pgproto3.BindComplete{})

		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(stmts, m.Name)
			} else if m.ObjectType == 'P' {
				delete(portals, m.Name)
			}
			be.Send(&pgproto3.CloseComplete{})

		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				be.Send(&pgproto3.ParameterDescription{})
				if rs := replayWireDescribe(kv, stmts[m.Name]); rs != nil && len(rs.Columns) > 0 {
					be.Send(buildRowDescription(rs))
				} else {
					be.Send(&pgproto3.NoData{})
				}
				continue
			}
			p := portals[m.Name]
			if p == nil {
				be.Send(&pgproto3.NoData{})
				continue
			}
			_, normSQL, isWrite, hasReturning := sqlClassify(p.sql)
			if isTxControlSQL(normSQL) || (isWrite && !hasReturning) {
				// Pure DML inside SendBatch or tx-control: no result columns; handled on Execute as Output/tx-control.
				be.Send(&pgproto3.NoData{})
				continue
			}
			p.described = true
			rs, qErr := replayWireQuery(kv, p.sql, p.args)
			if qErr != nil {
				sendQueryError(be, qErr, &txStatus)
				skipUntilSync = true
				continue
			}
			p.rs = rs
			if len(rs.Columns) > 0 {
				be.Send(buildRowDescription(rs))
			} else {
				be.Send(&pgproto3.NoData{})
			}

		case *pgproto3.Execute:
			p := portals[m.Portal]
			if p == nil {
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
				continue
			}
			_, normSQL, isWrite, hasReturning := sqlClassify(p.sql)
			if p.described {
				rs := p.rs
				if rs == nil {
					rs = &RecordedResultSet{CommandTag: defaultCommandTag(p.sql)}
				}
				sendWireRows(be, rs)
				tag, rowCount := resultTagAndRows(rs, p.sql)
				if isWrite && hasReturning && !isTxControlSQL(normSQL) {
					emitActiveWireWrite(kv, opt, p.sql, normSQL, p.args, tag, rowCount)
				}
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
				continue
			}

			// Non-Describe Execute (pgx.Exec):
			if isTxControlSQL(normSQL) {
				txStatus = nextTxStatus(txStatus, normSQL)
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(txControlTag(normSQL))})
				continue
			}
			if isWrite {
				tag := defaultCommandTag(p.sql)
				emitActiveWireWrite(kv, opt, p.sql, normSQL, p.args, tag, 0)
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
				continue
			}
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})

		case *pgproto3.Query:
			sqlStr := m.String
			if isEmptyOrCommentSQL(sqlStr) {
				be.Send(&pgproto3.EmptyQueryResponse{})
				if !sendReadyForQuery(be, txStatus) {
					return
				}
				continue
			}

			upper := strings.ToUpper(strings.TrimSpace(sqlStr))
			if strings.HasPrefix(upper, "COPY ") && strings.Contains(upper, " FROM STDIN") {
				if err := handleReplayCopyIn(be, kv, opt, sqlStr, &txStatus); err != nil {
					return
				}
				continue
			}

			_, normSQL, isWrite, hasReturning := sqlClassify(sqlStr)
			if isTxControlSQL(normSQL) {
				txStatus = nextTxStatus(txStatus, normSQL)
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(txControlTag(normSQL))})
				if !sendReadyForQuery(be, txStatus) {
					return
				}
				continue
			}

			if !isWrite || hasReturning {
				rs, qErr := replayWireQuery(kv, sqlStr, nil)
				if qErr != nil {
					sendQueryError(be, qErr, &txStatus)
					if !sendReadyForQuery(be, txStatus) {
						return
					}
					continue
				}
				if len(rs.Columns) > 0 {
					be.Send(buildRowDescription(rs))
					sendWireRows(be, rs)
				}
				tag, rowCount := resultTagAndRows(rs, sqlStr)
				if isWrite && hasReturning {
					emitActiveWireWrite(kv, opt, sqlStr, normSQL, nil, tag, rowCount)
				}
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
				if !sendReadyForQuery(be, txStatus) {
					return
				}
				continue
			}

			// Simple-protocol write without RETURNING.
			tag := defaultCommandTag(sqlStr)
			emitActiveWireWrite(kv, opt, sqlStr, normSQL, nil, tag, 0)
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
			if !sendReadyForQuery(be, txStatus) {
				return
			}
		}
	}
}

func replayWireQuery(kv *kavach.Kavach, sqlStr string, args []string) (*RecordedResultSet, error) {
	ctx := context.Background()
	if _, ok := kv.ActiveStep(ctx); !ok {
		return &RecordedResultSet{CommandTag: defaultCommandTag(sqlStr)}, nil
	}
	call, _, _, _ := buildQueryGatewayCall(sqlStr, args)
	return replayResultSet(ctx, kv, call)
}

func replayWireDescribe(kv *kavach.Kavach, sqlStr string) *RecordedResultSet {
	ctx := context.Background()
	if _, ok := kv.ActiveStep(ctx); ok {
		_, normSQL, _, _ := sqlClassify(sqlStr)
		call := kavach.GatewayCall{
			Driver:       "pg",
			Gateway:      "pg:describe",
			Op:           sqlStr,
			NormalizedOp: normSQL,
		}
		if respBytes, err := kv.ReplayGateway(ctx, call); err == nil {
			if rs, decErr := unmarshalResultSet(respBytes); decErr == nil {
				return rs
			}
		}
	}
	return synthesizeSelectDescribe(sqlStr)
}

func synthesizeSelectDescribe(sqlStr string) *RecordedResultSet {
	trimmed := strings.TrimSpace(sqlStr)
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "SELECT ") {
		return nil
	}
	fromIdx := strings.Index(upper, " FROM ")
	if fromIdx <= len("SELECT ") {
		return nil
	}
	rawCols := strings.Split(trimmed[len("SELECT "):fromIdx], ",")
	cols := make([]string, 0, len(rawCols))
	oids := make([]uint32, 0, len(rawCols))
	fmts := make([]int16, 0, len(rawCols))
	for _, rc := range rawCols {
		c := strings.Trim(strings.TrimSpace(rc), `"`)
		if c == "" || c == "*" {
			continue
		}
		cols = append(cols, c)
		oids = append(oids, pgtype.TextOID)
		fmts = append(fmts, pgproto3.TextFormat)
	}
	if len(cols) == 0 {
		return nil
	}
	return &RecordedResultSet{Columns: cols, ColumnOIDs: oids, ColumnFormats: fmts, CommandTag: "DESCRIBE"}
}

func handleReplayCopyIn(be *pgproto3.Backend, kv *kavach.Kavach, opt WireOptions, sqlStr string, txStatus *byte) error {
	isBinary := strings.Contains(strings.ToUpper(sqlStr), "BINARY")
	colCount := countCopyColumns(sqlStr)
	overall := byte(0)
	colFmt := uint16(0)
	if isBinary {
		overall = 1
		colFmt = 1
	}
	fmts := make([]uint16, colCount)
	for i := range fmts {
		fmts[i] = colFmt
	}
	be.Send(&pgproto3.CopyInResponse{OverallFormat: overall, ColumnFormatCodes: fmts})
	if err := be.Flush(); err != nil {
		return err
	}

	var copyBuf []byte
	var textLines int64
	for {
		msg, err := be.Receive()
		if err != nil {
			return err
		}
		switch m := msg.(type) {
		case *pgproto3.CopyData:
			if isBinary {
				copyBuf = append(copyBuf, m.Data...)
			} else {
				for _, b := range m.Data {
					if b == '\n' {
						textLines++
					}
				}
			}
		case *pgproto3.CopyDone:
			rowCount := textLines
			if isBinary {
				rowCount = countBinaryCopyRows(copyBuf)
			}
			tag := fmt.Sprintf("COPY %d", rowCount)
			_, normSQL, _, _ := sqlClassify(sqlStr)
			emitActiveWireWrite(kv, opt, sqlStr, normSQL, nil, tag, rowCount)
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: *txStatus})
			return be.Flush()
		case *pgproto3.CopyFail:
			be.Send(&pgproto3.ErrorResponse{
				Severity: "ERROR",
				Code:     "57014",
				Message:  m.Message,
			})
			if *txStatus == 'T' {
				*txStatus = 'E'
			}
			be.Send(&pgproto3.ReadyForQuery{TxStatus: *txStatus})
			return be.Flush()
		}
	}
}

// --- Replay Mode: Savepoint-Hydrated Wire-Proxy Target ---

type savepointStmt struct {
	sql       string
	paramOIDs []uint32
}

type savepointPortal struct {
	sql       string
	params    [][]byte
	paramOIDs []uint32
	paramFmts []int16
	resFmts   []int16
	described bool
	fields    []pgproto3.FieldDescription
	wireRows  [][]*string
	cmdTag    string
}

func serveSavepointWireConn(conn net.Conn, kv *kavach.Kavach, worker *SavepointWorker, opt WireOptions) {
	_, _ = kv, opt
	defer conn.Close()
	be := pgproto3.NewBackend(conn, conn)
	if !serveOfflineStartup(conn, be) {
		return
	}

	txStatus := byte('I')
	stmts := make(map[string]savepointStmt)
	portals := make(map[string]*savepointPortal)
	skipUntilSync := false

	execSP := func(sqlStr string, params [][]byte, oids []uint32, pFmts, rFmts []int16, simple bool) (
		fields []pgproto3.FieldDescription, wireRows [][]*string, cmdTag string, ok, closed bool,
	) {
		var qErr error
		var nextTx byte
		var dropped bool
		fields, wireRows, cmdTag, qErr, nextTx, dropped = worker.execWireParams(
			context.Background(), sqlStr, params, oids, pFmts, rFmts, simple,
		)
		if dropped {
			dropConnImmediately(conn)
			return nil, nil, "", false, true
		}
		if qErr != nil {
			sendQueryError(be, qErr, &txStatus)
			if simple {
				return nil, nil, "", false, !sendReadyForQuery(be, txStatus)
			}
			skipUntilSync = true
			return nil, nil, "", false, false
		}
		txStatus = nextTx
		return fields, wireRows, cmdTag, true, false
	}

	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		if skipUntilSync {
			if handleSkipUntilSync(be, msg, txStatus, &skipUntilSync) {
				return
			}
			continue
		}

		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return

		case *pgproto3.Flush:
			if err := be.Flush(); err != nil {
				return
			}

		case *pgproto3.Sync:
			if !sendReadyForQuery(be, txStatus) {
				return
			}

		case *pgproto3.Parse:
			stmts[m.Name] = savepointStmt{
				sql:       m.Query,
				paramOIDs: append([]uint32(nil), m.ParameterOIDs...),
			}
			be.Send(&pgproto3.ParseComplete{})

		case *pgproto3.Bind:
			st := stmts[m.PreparedStatement]
			paramsCopy := make([][]byte, len(m.Parameters))
			for i, p := range m.Parameters {
				if p != nil {
					paramsCopy[i] = append([]byte(nil), p...)
				}
			}
			portals[m.DestinationPortal] = &savepointPortal{
				sql:       st.sql,
				params:    paramsCopy,
				paramOIDs: append([]uint32(nil), st.paramOIDs...),
				paramFmts: append([]int16(nil), m.ParameterFormatCodes...),
				resFmts:   append([]int16(nil), m.ResultFormatCodes...),
			}
			be.Send(&pgproto3.BindComplete{})

		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(stmts, m.Name)
			} else if m.ObjectType == 'P' {
				delete(portals, m.Name)
			}
			be.Send(&pgproto3.CloseComplete{})

		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				be.Send(&pgproto3.ParameterDescription{})
				if rs := synthesizeSelectDescribe(stmts[m.Name].sql); rs != nil && len(rs.Columns) > 0 {
					be.Send(buildRowDescription(rs))
				} else {
					be.Send(&pgproto3.NoData{})
				}
				continue
			}
			p := portals[m.Name]
			if p == nil {
				be.Send(&pgproto3.NoData{})
				continue
			}
			_, normSQL, isWrite, hasReturning := sqlClassify(p.sql)
			if isTxControlSQL(normSQL) || (isWrite && !hasReturning) {
				be.Send(&pgproto3.NoData{})
				continue
			}
			p.described = true
			fields, wireRows, cmdTag, ok, closed := execSP(p.sql, p.params, p.paramOIDs, p.paramFmts, p.resFmts, false)
			if closed {
				return
			}
			if !ok {
				continue
			}
			p.fields, p.wireRows, p.cmdTag = fields, wireRows, cmdTag
			if len(fields) > 0 {
				be.Send(&pgproto3.RowDescription{Fields: fields})
			} else {
				be.Send(&pgproto3.NoData{})
			}

		case *pgproto3.Execute:
			p := portals[m.Portal]
			if p == nil {
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
				continue
			}
			wireRows, cmdTag := p.wireRows, p.cmdTag
			if !p.described {
				var ok, closed bool
				_, wireRows, cmdTag, ok, closed = execSP(p.sql, p.params, p.paramOIDs, p.paramFmts, p.resFmts, false)
				if closed {
					return
				}
				if !ok {
					continue
				}
			}
			sendBase64WireRows(be, wireRows)
			if cmdTag == "" {
				cmdTag = defaultCommandTag(p.sql)
			}
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte(cmdTag)})

		case *pgproto3.Query:
			sqlStr := m.String
			if isEmptyOrCommentSQL(sqlStr) {
				be.Send(&pgproto3.EmptyQueryResponse{})
				if !sendReadyForQuery(be, txStatus) {
					return
				}
				continue
			}

			fields, wireRows, cmdTag, ok, closed := execSP(sqlStr, nil, nil, nil, nil, true)
			if closed {
				return
			}
			if !ok {
				continue
			}
			if len(fields) > 0 {
				be.Send(&pgproto3.RowDescription{Fields: fields})
				sendBase64WireRows(be, wireRows)
			}
			if cmdTag == "" {
				cmdTag = defaultCommandTag(sqlStr)
			}
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte(cmdTag)})
			if !sendReadyForQuery(be, txStatus) {
				return
			}
		}
	}
}
