package proxy

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

const (
	pgProtoV3        uint32 = 196608   // 3.0
	pgSSLRequestCode uint32 = 80877103 // 0x04d2162f
	pgGSSRequestCode uint32 = 80877104 // 0x04d21630
	pgCancelCode     uint32 = 80877102 // 0x04d2162e
	pgMaxPacketLen          = 64 << 20
)

type pgOpKind uint8

const (
	pgOpParse pgOpKind = iota + 1
	pgOpBind
	pgOpDescribeStmt
	pgOpDescribePortal
	pgOpExecute
	pgOpClose
	pgOpSync
	pgOpSimpleQuery
)

type pgWireOp struct {
	kind          pgOpKind
	sql           string
	args          []string
	described     bool
	faultSQLState string
	skipReply     bool
}

type pgPortal struct {
	sql       string
	args      []string
	described bool
}

type pgFieldDesc struct {
	Name        string
	TableOID    uint32
	ColumnAttr  uint16
	DataTypeOID uint32
	TypeSize    int16
	TypeMod     int32
	Format      int16
}

type pgRecordedResultSet struct {
	Columns       []string    `json:"columns"`
	ColumnOIDs    []uint32    `json:"column_oids,omitempty"`
	ColumnFormats []int16     `json:"column_formats,omitempty"`
	WireRows      [][]*string `json:"wire_rows,omitempty"`
	CommandTag    string      `json:"command_tag,omitempty"`
	RowsAffected  int64       `json:"rows_affected,omitempty"`
	Error         string      `json:"error,omitempty"`
}

type pgRecordedExec struct {
	SQL           string   `json:"sql"`
	NormalizedSQL string   `json:"normalized_sql"`
	Args          []string `json:"args,omitempty"`
	CommandTag    string   `json:"command_tag,omitempty"`
	RowsAffected  int64    `json:"rows_affected,omitempty"`
	Error         string   `json:"error,omitempty"`
}

func (p *Proxy) handlePGConn(client net.Conn) {
	defer client.Close()

	upstream, err := net.DialTimeout(p.pgTargetNet, p.pgTargetAddr, 10*time.Second)
	if err != nil {
		_, _ = client.Write(buildPGErrorResponse("08006", "kavach proxy: upstream postgres connect failed: "+err.Error()))
		return
	}
	defer upstream.Close()
	p.trackConn(upstream)
	defer p.untrackConn(upstream)

	clientBR := bufio.NewReaderSize(client, 32*1024)
	upBR := bufio.NewReaderSize(upstream, 32*1024)

	txStatus, ok := p.pgHandshake(client, clientBR, upstream, upBR)
	if !ok {
		return
	}

	opCh := make(chan pgWireOp, 256)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.pgReplyLoop(client, upBR, opCh, txStatus)
	}()

	p.pgForwardLoop(client, clientBR, upstream, opCh)
	close(opCh)
	_ = upstream.Close()
	wg.Wait()
}

func (p *Proxy) pgHandshake(client net.Conn, clientBR *bufio.Reader, upstream net.Conn, upBR *bufio.Reader) (byte, bool) {
	// 1. Startup handshake (SSLRequest / GSSEncRequest / CancelRequest / StartupMessage).
	for {
		rawPkt, code, err := readPGStartupPacket(clientBR)
		if err != nil {
			return 0, false
		}
		switch code {
		case pgSSLRequestCode, pgGSSRequestCode:
			if !p.cfg.PGSSLPassThrough {
				if _, err := client.Write([]byte{'N'}); err != nil {
					return 0, false
				}
				continue
			}
			if _, err := upstream.Write(rawPkt); err != nil {
				return 0, false
			}
			var resp [1]byte
			if _, err := io.ReadFull(upBR, resp[:]); err != nil {
				return 0, false
			}
			if _, err := client.Write(resp[:]); err != nil {
				return 0, false
			}
			if resp[0] == 'S' {
				rawBidirectionalCopy(clientBR, client, upBR, upstream)
				return 0, false
			}
			continue
		case pgCancelCode:
			_, _ = upstream.Write(rawPkt)
			return 0, false
		default:
			if _, err := upstream.Write(rawPkt); err != nil {
				return 0, false
			}
		}
		break
	}

	// 2. Auth & startup relay until initial ReadyForQuery ('Z').
	var txStatus byte = 'I'
	for {
		msgType, payload, raw, err := readPGMessage(upBR)
		if err != nil {
			return 0, false
		}
		if _, err := client.Write(raw); err != nil {
			return 0, false
		}
		switch msgType {
		case 'R':
			// 0 = AuthenticationOk, 12 = AuthenticationSASLFinal; all others expect client response.
			if len(payload) >= 4 {
				authKind := binary.BigEndian.Uint32(payload[:4])
				if authKind != 0 && authKind != 12 {
					feType, _, feRaw, ferr := readPGMessage(clientBR)
					if ferr != nil {
						return 0, false
					}
					if _, werr := upstream.Write(feRaw); werr != nil || feType == 'X' {
						return 0, false
					}
				}
			}
		case 'Z':
			if len(payload) >= 1 {
				txStatus = payload[0]
			}
			return txStatus, true
		}
	}
}

func (p *Proxy) pgReplyLoop(client net.Conn, upBR *bufio.Reader, opCh <-chan pgWireOp, txStatus byte) {
	var (
		lastFields     []pgFieldDesc
		skipUntilSync  bool
		localInjectErr bool
		pendingErr     string
		curTxStatus    = txStatus
	)

	// relayNext forwards async notices/parameters ('N','S','K','A') and returns the
	// next synchronous backend frame, forwarding it to client unless forward is false.
	nextBackend := func(forward bool) (byte, []byte, []byte, error) {
		for {
			mt, pay, raw, err := readPGMessage(upBR)
			if err != nil {
				return 0, nil, nil, err
			}
			switch mt {
			case 'N', 'S', 'K', 'A':
				if _, werr := client.Write(raw); werr != nil {
					return 0, nil, nil, werr
				}
			default:
				if forward {
					if _, werr := client.Write(raw); werr != nil {
						return 0, nil, nil, werr
					}
				}
				return mt, pay, raw, nil
			}
		}
	}

	drainUntilRFQ := func(rewriteInjectedTx bool) bool {
		for {
			mt, pay, raw, err := nextBackend(false)
			if err != nil {
				return false
			}
			if mt == 'Z' && len(pay) >= 1 {
				curTxStatus = pay[0]
				if rewriteInjectedTx && curTxStatus == 'T' {
					raw = []byte{'Z', 0, 0, 0, 5, 'E'}
					curTxStatus = 'E'
				}
			}
			if _, werr := client.Write(raw); werr != nil {
				return false
			}
			if mt == 'Z' {
				return true
			}
		}
	}

	sendInjectedFault := func(op pgWireOp, sendRFQ bool) bool {
		wireMsg := pgInjectedWireMessage(op.faultSQLState)
		errMsg := fmt.Sprintf("ERROR: %s (SQLSTATE %s)", wireMsg, op.faultSQLState)
		if _, werr := client.Write(buildPGErrorResponse(op.faultSQLState, wireMsg)); werr != nil {
			return false
		}
		if sendRFQ {
			rfqStatus := curTxStatus
			if rfqStatus == 'T' {
				rfqStatus = 'E'
			}
			if _, werr := client.Write([]byte{'Z', 0, 0, 0, 5, rfqStatus}); werr != nil {
				return false
			}
		}
		p.recordPGStep(op.sql, op.args, op.described || sendRFQ, nil, nil, "", errMsg)
		return true
	}

	for op := range opCh {
		if op.faultSQLState != "" {
			switch op.kind {
			case pgOpSimpleQuery:
				if !sendInjectedFault(op, true) {
					return
				}
			case pgOpExecute:
				if !localInjectErr {
					if !sendInjectedFault(op, false) {
						return
					}
					localInjectErr = true
				}
			}
			continue
		}
		if op.skipReply {
			continue
		}

		if skipUntilSync {
			switch op.kind {
			case pgOpExecute:
				if op.described && pendingErr != "" {
					p.recordPGStep(op.sql, op.args, true, nil, nil, "", pendingErr)
					pendingErr = ""
				}
			case pgOpSync:
				if !drainUntilRFQ(false) {
					return
				}
				skipUntilSync = false
				pendingErr = ""
				lastFields = nil
			}
			continue
		}

		switch op.kind {
		case pgOpParse, pgOpBind, pgOpClose:
			mt, pay, _, err := nextBackend(true)
			if err != nil {
				return
			}
			if mt == 'E' {
				pendingErr = parsePGErrorResponse(pay)
				skipUntilSync = true
			}

		case pgOpDescribeStmt:
			mt, pay, _, err := nextBackend(true)
			if err != nil {
				return
			}
			if mt == 'E' {
				pendingErr = parsePGErrorResponse(pay)
				skipUntilSync = true
				continue
			}
			if mt == 't' { // ParameterDescription -> followed by RowDescription or NoData
				mt2, pay2, _, err2 := nextBackend(true)
				if err2 != nil {
					return
				}
				if mt2 == 'E' {
					pendingErr = parsePGErrorResponse(pay2)
					skipUntilSync = true
				}
			}

		case pgOpDescribePortal:
			mt, pay, _, err := nextBackend(true)
			if err != nil {
				return
			}
			switch mt {
			case 'T':
				lastFields = parsePGRowDescription(pay)
			case 'n':
				lastFields = nil
			case 'E':
				pendingErr = parsePGErrorResponse(pay)
				skipUntilSync = true
				lastFields = nil
			}

		case pgOpExecute:
			var wireRows [][]*string
			var cmdTag, errStr string
			for {
				mt, pay, _, err := nextBackend(true)
				if err != nil {
					return
				}
				switch mt {
				case 'D':
					wireRows = append(wireRows, parsePGDataRow(pay, lastFields))
					continue
				case 'C':
					cmdTag = trimNull(pay)
				case 'E':
					errStr = parsePGErrorResponse(pay)
					skipUntilSync = true
				case 's', 'I':
				default:
					continue
				}
				break
			}
			p.recordPGStep(op.sql, op.args, op.described, lastFields, wireRows, cmdTag, errStr)
			lastFields = nil

		case pgOpSync:
			if !drainUntilRFQ(localInjectErr) {
				return
			}
			localInjectErr = false

		case pgOpSimpleQuery:
			var (
				fields   []pgFieldDesc
				wireRows [][]*string
				cmdTag   string
				errStr   string
				hasRows  bool
			)
			for {
				mt, pay, _, err := nextBackend(true)
				if err != nil {
					return
				}
				switch mt {
				case 'T':
					fields = parsePGRowDescription(pay)
					hasRows = true
				case 'D':
					wireRows = append(wireRows, parsePGDataRow(pay, fields))
				case 'C':
					cmdTag = trimNull(pay)
				case 'E':
					errStr = parsePGErrorResponse(pay)
				case 'Z':
					if len(pay) >= 1 {
						curTxStatus = pay[0]
					}
					goto simpleDone
				}
			}
		simpleDone:
			if strings.TrimSpace(op.sql) != "" {
				_, _, isWrite, hasReturning := pgClassifySQL(op.sql)
				described := hasRows || !isWrite || hasReturning || errStr != ""
				p.recordPGStep(op.sql, nil, described, fields, wireRows, cmdTag, errStr)
			}
		}
	}
}

func (p *Proxy) pgForwardLoop(client net.Conn, clientBR *bufio.Reader, upstream net.Conn, opCh chan<- pgWireOp) {
	stmts := make(map[string]string)
	portals := make(map[string]*pgPortal)
	skipExecUntilSync := false

	forward := func(raw []byte, op pgWireOp) bool {
		if _, err := upstream.Write(raw); err != nil {
			return false
		}
		if op.kind != 0 {
			opCh <- op
		}
		return true
	}

	for {
		mt, pay, raw, err := readPGMessage(clientBR)
		if err != nil {
			return
		}
		switch mt {
		case 'P': // Parse
			stmtName, rest := readCString(pay)
			query, _ := readCString(rest)
			stmts[stmtName] = query
			if !forward(raw, pgWireOp{kind: pgOpParse}) {
				return
			}

		case 'B': // Bind
			portalName, rest := readCString(pay)
			stmtName, rest := readCString(rest)
			portals[portalName] = &pgPortal{sql: stmts[stmtName], args: parsePGBindParams(rest)}
			if !forward(raw, pgWireOp{kind: pgOpBind}) {
				return
			}

		case 'D': // Describe
			if len(pay) >= 1 {
				objType := pay[0]
				name, _ := readCString(pay[1:])
				op := pgWireOp{kind: pgOpDescribeStmt, sql: stmts[name]}
				if objType == 'P' {
					if pt := portals[name]; pt != nil {
						pt.described = true
					}
					op = pgWireOp{kind: pgOpDescribePortal}
				}
				if !forward(raw, op) {
					return
				}
			}

		case 'E': // Execute
			portalName, _ := readCString(pay)
			op := pgWireOp{kind: pgOpExecute}
			if pt := portals[portalName]; pt != nil {
				op.sql = pt.sql
				op.args = append([]string(nil), pt.args...)
				op.described = pt.described
			}
			if skipExecUntilSync {
				op.skipReply = true
				opCh <- op
				continue
			}
			sqlState, drop := p.faults.NextPG()
			if drop {
				p.recordPGDropMarker("pg", op.sql)
				_ = client.Close()
				_ = upstream.Close()
				return
			}
			if sqlState != "" {
				skipExecUntilSync = true
				op.faultSQLState = sqlState
				opCh <- op
				continue
			}
			if !forward(raw, op) {
				return
			}

		case 'C': // Close
			if len(pay) >= 1 {
				name, _ := readCString(pay[1:])
				if pay[0] == 'S' {
					delete(stmts, name)
				} else if pay[0] == 'P' {
					delete(portals, name)
				}
			}
			if !forward(raw, pgWireOp{kind: pgOpClose}) {
				return
			}

		case 'S': // Sync
			skipExecUntilSync = false
			if !forward(raw, pgWireOp{kind: pgOpSync}) {
				return
			}

		case 'Q': // Simple Query
			sqlStr, _ := readCString(pay)
			sqlState, drop := p.faults.NextPG()
			if drop {
				p.recordPGDropMarker("pg", sqlStr)
				_ = client.Close()
				_ = upstream.Close()
				return
			}
			op := pgWireOp{kind: pgOpSimpleQuery, sql: sqlStr, faultSQLState: sqlState}
			if sqlState != "" {
				opCh <- op
				continue
			}
			if !forward(raw, op) {
				return
			}

		case 'X': // Terminate
			_, _ = upstream.Write(raw)
			return

		default: // Flush, CopyData, CopyDone, CopyFail, etc.
			if !forward(raw, pgWireOp{}) {
				return
			}
		}
	}
}

func (p *Proxy) recordPGDropMarker(proto, detail string) {
	msg := "connection dropped by fault injection"
	if detail != "" {
		msg += ": " + detail
	}
	_ = p.emitter.EmitMarker(journal.MarkerError, msg, []byte(proto))
}

func (p *Proxy) recordPGStep(
	sqlStr string,
	args []string,
	described bool,
	fields []pgFieldDesc,
	wireRows [][]*string,
	cmdTag string,
	errStr string,
) {
	seq := p.pgQueries.Add(1)
	gateway, normSQL, isWrite, hasReturning := pgClassifySQL(sqlStr)

	reqBytes := marshalGatewayRequest("pg", sqlStr, normSQL, args, nil, nil)

	inputRec := journal.Record{
		Type:     journal.TypeInput,
		Source:   "pg:query",
		Position: strconv.FormatInt(seq, 10),
		Data:     reqBytes,
	}

	var interior []journal.Record

	if errStr != "" {
		interior = append(interior,
			journal.Record{
				Type:    journal.TypeGateway,
				Flags:   journal.FlagCritical,
				Gateway: gateway,
				Request: reqBytes,
				Error:   errStr,
				Scope:   journal.ScopeRemote,
			},
			journal.Record{
				Type:    journal.TypeMarker,
				Flags:   journal.FlagCritical,
				Kind:    journal.MarkerError,
				Message: errStr,
			},
		)
		_ = p.emitter.EmitStep(time.Now().UTC().UnixNano(), inputRec, interior...)
		return
	}

	if described && !(isWrite && !hasReturning && len(fields) == 0) {
		rs := buildPGResultSet(fields, wireRows, cmdTag, sqlStr)
		respBytes, _ := json.Marshal(rs)
		interior = append(interior, journal.Record{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  gateway,
			Request:  reqBytes,
			Response: respBytes,
			Scope:    journal.ScopeRemote,
		})
	}

	if isWrite {
		if cmdTag == "" {
			cmdTag = defaultPGCommandTag(sqlStr)
		}
		rowsAffected := parsePGTagCount(cmdTag)
		if rowsAffected == 0 && len(wireRows) > 0 {
			rowsAffected = int64(len(wireRows))
		}
		execBytes, _ := json.Marshal(pgRecordedExec{
			SQL:           sqlStr,
			NormalizedSQL: normSQL,
			Args:          args,
			CommandTag:    cmdTag,
			RowsAffected:  rowsAffected,
		})
		interior = append(interior, journal.Record{
			Type:  journal.TypeOutput,
			Sink:  "pg:exec",
			Data:  execBytes,
			Scope: journal.ScopeRemote,
		})
	}

	_ = p.emitter.EmitStep(time.Now().UTC().UnixNano(), inputRec, interior...)
}
