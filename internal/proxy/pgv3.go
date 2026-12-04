package proxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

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
		_ = p.writePGErrorAndClose(client, "08006", "kavach proxy: upstream postgres connect failed: "+err.Error())
		return
	}
	defer upstream.Close()
	p.trackConn(upstream)
	defer p.untrackConn(upstream)

	clientBR := bufio.NewReaderSize(client, 32*1024)
	upBR := bufio.NewReaderSize(upstream, 32*1024)

	// 1. Startup handshake (SSLRequest / GSSEncRequest / CancelRequest / StartupMessage).
	for {
		rawPkt, code, err := readPGStartupPacket(clientBR)
		if err != nil {
			return
		}
		switch code {
		case pgSSLRequestCode, pgGSSRequestCode:
			if !p.cfg.PGSSLPassThrough {
				if _, err := client.Write([]byte{'N'}); err != nil {
					return
				}
				continue
			}
			if _, err := upstream.Write(rawPkt); err != nil {
				return
			}
			var resp [1]byte
			if _, err := io.ReadFull(upBR, resp[:]); err != nil {
				return
			}
			if _, err := client.Write(resp[:]); err != nil {
				return
			}
			if resp[0] == 'S' {
				rawBidirectionalCopy(clientBR, client, upBR, upstream)
				return
			}
			continue

		case pgCancelCode:
			_, _ = upstream.Write(rawPkt)
			return

		case pgProtoV3:
			if _, err := upstream.Write(rawPkt); err != nil {
				return
			}
		default:
			if _, err := upstream.Write(rawPkt); err != nil {
				return
			}
		}
		break
	}

	// 2. Auth & startup relay until initial ReadyForQuery ('Z').
	var txStatus byte = 'I'
	for {
		msgType, payload, raw, err := readPGMessage(upBR)
		if err != nil {
			return
		}
		if _, err := client.Write(raw); err != nil {
			return
		}
		switch msgType {
		case 'R':
			if len(payload) >= 4 {
				authKind := binary.BigEndian.Uint32(payload[:4])
				// 0 = AuthenticationOk, 12 = AuthenticationSASLFinal; all others expect client response.
				if authKind != 0 && authKind != 12 {
					feType, _, feRaw, ferr := readPGMessage(clientBR)
					if ferr != nil {
						return
					}
					if _, werr := upstream.Write(feRaw); werr != nil {
						return
					}
					if feType == 'X' {
						return
					}
				}
			}
		case 'Z':
			if len(payload) >= 1 {
				txStatus = payload[0]
			}
			goto steadyState
		}
	}

steadyState:
	opCh := make(chan pgWireOp, 256)
	var wg sync.WaitGroup
	wg.Add(1)

	// Writer goroutine: Upstream -> Client + Kavach step emission.
	go func() {
		defer wg.Done()
		var (
			lastFields      []pgFieldDesc
			skipUntilSync   bool
			localInjectErr  bool
			pendingErr      string
			curTxStatus     = txStatus
		)

		nextBackend := func() (byte, []byte, []byte, error) {
			for {
				mt, pay, raw, rerr := readPGMessage(upBR)
				if rerr != nil {
					return 0, nil, nil, rerr
				}
				switch mt {
				case 'N', 'S', 'K', 'A':
					if _, werr := client.Write(raw); werr != nil {
						return 0, nil, nil, werr
					}
					continue
				default:
					return mt, pay, raw, nil
				}
			}
		}

		for op := range opCh {
			if op.kind == pgOpSimpleQuery && op.faultSQLState != "" {
				wireMsg := pgInjectedWireMessage(op.faultSQLState)
				errMsg := fmt.Sprintf("ERROR: %s (SQLSTATE %s)", wireMsg, op.faultSQLState)
				errRaw := buildPGErrorResponse(op.faultSQLState, wireMsg)
				if _, werr := client.Write(errRaw); werr != nil {
					return
				}
				rfqStatus := curTxStatus
				if rfqStatus == 'T' {
					rfqStatus = 'E'
				}
				if _, werr := client.Write([]byte{'Z', 0, 0, 0, 5, rfqStatus}); werr != nil {
					return
				}
				p.recordPGStep(op.sql, op.args, true, nil, nil, "", errMsg, true)
				continue
			}

			if op.kind == pgOpExecute && op.faultSQLState != "" {
				wireMsg := pgInjectedWireMessage(op.faultSQLState)
				errMsg := fmt.Sprintf("ERROR: %s (SQLSTATE %s)", wireMsg, op.faultSQLState)
				if !localInjectErr {
					errRaw := buildPGErrorResponse(op.faultSQLState, wireMsg)
					if _, werr := client.Write(errRaw); werr != nil {
						return
					}
					localInjectErr = true
					p.recordPGStep(op.sql, op.args, op.described, nil, nil, "", errMsg, true)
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
						p.recordPGStep(op.sql, op.args, true, nil, nil, "", pendingErr, false)
						pendingErr = ""
					}
				case pgOpSync:
					for {
						mt, pay, raw, rerr := nextBackend()
						if rerr != nil {
							return
						}
						if _, werr := client.Write(raw); werr != nil {
							return
						}
						if mt == 'Z' {
							if len(pay) >= 1 {
								curTxStatus = pay[0]
							}
							break
						}
					}
					skipUntilSync = false
					pendingErr = ""
					lastFields = nil
				}
				continue
			}

			switch op.kind {
			case pgOpParse, pgOpBind, pgOpClose:
				mt, pay, raw, rerr := nextBackend()
				if rerr != nil {
					return
				}
				if _, werr := client.Write(raw); werr != nil {
					return
				}
				if mt == 'E' {
					pendingErr = parsePGErrorResponse(pay)
					skipUntilSync = true
				}

			case pgOpDescribeStmt:
				mt, pay, raw, rerr := nextBackend()
				if rerr != nil {
					return
				}
				if _, werr := client.Write(raw); werr != nil {
					return
				}
				if mt == 'E' {
					pendingErr = parsePGErrorResponse(pay)
					skipUntilSync = true
					continue
				}
				if mt == 't' { // ParameterDescription -> followed by RowDescription or NoData
					mt2, pay2, raw2, rerr2 := nextBackend()
					if rerr2 != nil {
						return
					}
					if _, werr := client.Write(raw2); werr != nil {
						return
					}
					if mt2 == 'E' {
						pendingErr = parsePGErrorResponse(pay2)
						skipUntilSync = true
					}
				}

			case pgOpDescribePortal:
				mt, pay, raw, rerr := nextBackend()
				if rerr != nil {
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
				if _, werr := client.Write(raw); werr != nil {
					return
				}

			case pgOpExecute:
				var wireRows [][]*string
				var cmdTag string
				var errStr string
				for {
					mt, pay, raw, rerr := nextBackend()
					if rerr != nil {
						return
					}
					if _, werr := client.Write(raw); werr != nil {
						return
					}
					switch mt {
					case 'D':
						wireRows = append(wireRows, parsePGDataRow(pay, lastFields))
					case 'C':
						cmdTag = trimNull(pay)
						goto execDone
					case 's', 'I':
						goto execDone
					case 'E':
						errStr = parsePGErrorResponse(pay)
						skipUntilSync = true
						goto execDone
					}
				}
			execDone:
				p.recordPGStep(op.sql, op.args, op.described, lastFields, wireRows, cmdTag, errStr, false)
				lastFields = nil

			case pgOpSync:
				for {
					mt, pay, raw, rerr := nextBackend()
					if rerr != nil {
						return
					}
					if mt == 'Z' {
						if len(pay) >= 1 {
							curTxStatus = pay[0]
							if localInjectErr && curTxStatus == 'T' {
								raw = []byte{'Z', 0, 0, 0, 5, 'E'}
								curTxStatus = 'E'
							}
						}
						if _, werr := client.Write(raw); werr != nil {
							return
						}
						break
					}
					if _, werr := client.Write(raw); werr != nil {
						return
					}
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
					mt, pay, raw, rerr := nextBackend()
					if rerr != nil {
						return
					}
					if _, werr := client.Write(raw); werr != nil {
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
					p.recordPGStep(op.sql, nil, described, fields, wireRows, cmdTag, errStr, false)
				}
			}
		}
	}()

	// Reader loop: Client -> Upstream.
	stmts := make(map[string]string)
	portals := make(map[string]*pgPortal)
	skipExecUntilSync := false

	for {
		mt, pay, raw, err := readPGMessage(clientBR)
		if err != nil {
			break
		}
		switch mt {
		case 'P': // Parse
			stmtName, rest := readCString(pay)
			query, _ := readCString(rest)
			stmts[stmtName] = query
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpParse}

		case 'B': // Bind
			portalName, rest := readCString(pay)
			stmtName, rest := readCString(rest)
			args := parsePGBindParams(rest)
			portals[portalName] = &pgPortal{sql: stmts[stmtName], args: args}
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpBind}

		case 'D': // Describe
			if len(pay) >= 1 {
				objType := pay[0]
				name, _ := readCString(pay[1:])
				if _, werr := upstream.Write(raw); werr != nil {
					goto done
				}
				if objType == 'P' {
					if pt := portals[name]; pt != nil {
						pt.described = true
					}
					opCh <- pgWireOp{kind: pgOpDescribePortal}
				} else {
					opCh <- pgWireOp{kind: pgOpDescribeStmt, sql: stmts[name]}
				}
			}

		case 'E': // Execute
			portalName, _ := readCString(pay)
			var sqlStr string
			var args []string
			var described bool
			if pt := portals[portalName]; pt != nil {
				sqlStr = pt.sql
				args = append([]string(nil), pt.args...)
				described = pt.described
			}
			if skipExecUntilSync {
				opCh <- pgWireOp{kind: pgOpExecute, sql: sqlStr, args: args, described: described, skipReply: true}
				continue
			}
			sqlState, drop := p.faults.NextPG()
			if drop {
				p.recordPGDropMarker("pg", sqlStr)
				_ = client.Close()
				_ = upstream.Close()
				goto done
			}
			if sqlState != "" {
				skipExecUntilSync = true
				opCh <- pgWireOp{kind: pgOpExecute, sql: sqlStr, args: args, described: described, faultSQLState: sqlState}
				continue
			}
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpExecute, sql: sqlStr, args: args, described: described}

		case 'C': // Close
			if len(pay) >= 1 {
				objType := pay[0]
				name, _ := readCString(pay[1:])
				if objType == 'S' {
					delete(stmts, name)
				} else if objType == 'P' {
					delete(portals, name)
				}
			}
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpClose}

		case 'S': // Sync
			skipExecUntilSync = false
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpSync}

		case 'H', 'd', 'c', 'f': // Flush, CopyData, CopyDone, CopyFail
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}

		case 'Q': // Simple Query
			sqlStr, _ := readCString(pay)
			sqlState, drop := p.faults.NextPG()
			if drop {
				p.recordPGDropMarker("pg", sqlStr)
				_ = client.Close()
				_ = upstream.Close()
				goto done
			}
			if sqlState != "" {
				opCh <- pgWireOp{kind: pgOpSimpleQuery, sql: sqlStr, faultSQLState: sqlState}
				continue
			}
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
			opCh <- pgWireOp{kind: pgOpSimpleQuery, sql: sqlStr}

		case 'X': // Terminate
			_, _ = upstream.Write(raw)
			goto done

		default:
			if _, werr := upstream.Write(raw); werr != nil {
				goto done
			}
		}
	}

done:
	close(opCh)
	_ = upstream.Close()
	wg.Wait()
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
	injectedFault bool,
) {
	seq := p.pgQueries.Add(1)
	gateway, normSQL, isWrite, hasReturning := pgClassifySQL(sqlStr)

	reqBytes, _ := json.Marshal(struct {
		Driver        string   `json:"driver"`
		Op            string   `json:"op"`
		NormalizedOp  string   `json:"normalized_op"`
		KeyArgs       []string `json:"key_args,omitempty"`
		OpFingerprint string   `json:"op_fingerprint"`
	}{
		Driver:        "pg",
		Op:            sqlStr,
		NormalizedOp:  normSQL,
		KeyArgs:       args,
		OpFingerprint: computeFingerprint("pg", normSQL, args),
	})

	inputRec := journal.Record{
		Type:     journal.TypeInput,
		Source:   "pg:query",
		Position: strconv.FormatInt(seq, 10),
		Data:     reqBytes,
	}

	var interior []journal.Record

	if errStr != "" {
		interior = append(interior, journal.Record{
			Type:    journal.TypeGateway,
			Flags:   journal.FlagCritical,
			Gateway: gateway,
			Request: reqBytes,
			Error:   errStr,
			Scope:   journal.ScopeRemote,
		})
		kind := journal.MarkerError
		if injectedFault {
			kind = journal.MarkerError
		}
		interior = append(interior, journal.Record{
			Type:    journal.TypeMarker,
			Flags:   journal.FlagCritical,
			Kind:    kind,
			Message: errStr,
		})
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

func (p *Proxy) writePGErrorAndClose(conn net.Conn, sqlState, msg string) error {
	_, err := conn.Write(buildPGErrorResponse(sqlState, msg))
	return err
}

func readPGStartupPacket(r *bufio.Reader) ([]byte, uint32, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, 0, err
	}
	totalLen := binary.BigEndian.Uint32(lenBuf[:])
	if totalLen < 8 || totalLen > pgMaxPacketLen {
		return nil, 0, fmt.Errorf("pg: invalid startup length %d", totalLen)
	}
	raw := make([]byte, totalLen)
	copy(raw[:4], lenBuf[:])
	if _, err := io.ReadFull(r, raw[4:]); err != nil {
		return nil, 0, err
	}
	code := binary.BigEndian.Uint32(raw[4:8])
	return raw, code, nil
}

func readPGMessage(r *bufio.Reader) (msgType byte, payload []byte, raw []byte, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, nil, err
	}
	msgType = hdr[0]
	bodyLen := binary.BigEndian.Uint32(hdr[1:5])
	if bodyLen < 4 || bodyLen > pgMaxPacketLen {
		return 0, nil, nil, fmt.Errorf("pg: invalid message length %d for type %q", bodyLen, msgType)
	}
	raw = make([]byte, 1+bodyLen)
	copy(raw[:5], hdr[:])
	if _, err := io.ReadFull(r, raw[5:]); err != nil {
		return 0, nil, nil, err
	}
	return msgType, raw[5:], raw, nil
}

func readCString(b []byte) (string, []byte) {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		return string(b[:idx]), b[idx+1:]
	}
	return string(b), nil
}

func trimNull(b []byte) string {
	s, _ := readCString(b)
	return s
}

func parsePGBindParams(b []byte) []string {
	if len(b) < 2 {
		return nil
	}
	numFmt := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	if len(b) < numFmt*2+2 {
		return nil
	}
	fmts := make([]int16, numFmt)
	for i := 0; i < numFmt; i++ {
		fmts[i] = int16(binary.BigEndian.Uint16(b[i*2 : i*2+2]))
	}
	b = b[numFmt*2:]
	numParams := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	if numParams == 0 {
		return nil
	}
	args := make([]string, numParams)
	for i := 0; i < numParams; i++ {
		if len(b) < 4 {
			break
		}
		plen := int32(binary.BigEndian.Uint32(b[:4]))
		b = b[4:]
		if plen < 0 {
			args[i] = "<nil>"
			continue
		}
		if len(b) < int(plen) {
			break
		}
		val := b[:plen]
		b = b[plen:]
		var fmtCode int16
		if len(fmts) == 1 {
			fmtCode = fmts[0]
		} else if i < len(fmts) {
			fmtCode = fmts[i]
		}
		if fmtCode == 1 {
			args[i] = "base64:" + base64.StdEncoding.EncodeToString(val)
		} else {
			args[i] = string(val)
		}
	}
	return args
}

func parsePGRowDescription(b []byte) []pgFieldDesc {
	if len(b) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	out := make([]pgFieldDesc, 0, n)
	for i := 0; i < n; i++ {
		name, rest := readCString(b)
		if len(rest) < 18 {
			break
		}
		fd := pgFieldDesc{
			Name:        name,
			TableOID:    binary.BigEndian.Uint32(rest[0:4]),
			ColumnAttr:  binary.BigEndian.Uint16(rest[4:6]),
			DataTypeOID: binary.BigEndian.Uint32(rest[6:10]),
			TypeSize:    int16(binary.BigEndian.Uint16(rest[10:12])),
			TypeMod:     int32(binary.BigEndian.Uint32(rest[12:16])),
			Format:      int16(binary.BigEndian.Uint16(rest[16:18])),
		}
		out = append(out, fd)
		b = rest[18:]
	}
	return out
}

func parsePGDataRow(b []byte, fields []pgFieldDesc) []*string {
	if len(b) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	row := make([]*string, n)
	for i := 0; i < n; i++ {
		if len(b) < 4 {
			break
		}
		clen := int32(binary.BigEndian.Uint32(b[:4]))
		b = b[4:]
		if clen < 0 {
			row[i] = nil
			continue
		}
		if len(b) < int(clen) {
			break
		}
		val := b[:clen]
		b = b[clen:]
		var s string
		if i < len(fields) && fields[i].Format == 1 {
			s = "base64:" + base64.StdEncoding.EncodeToString(val)
		} else {
			s = string(val)
		}
		row[i] = &s
	}
	return row
}

func parsePGErrorResponse(b []byte) string {
	var sev, code, msg string
	for len(b) > 0 {
		ft := b[0]
		b = b[1:]
		if ft == 0 {
			break
		}
		val, rest := readCString(b)
		b = rest
		switch ft {
		case 'S':
			sev = val
		case 'C':
			code = val
		case 'M':
			msg = val
		}
	}
	if sev == "" {
		sev = "ERROR"
	}
	if code != "" {
		return fmt.Sprintf("%s: %s (SQLSTATE %s)", sev, msg, code)
	}
	return fmt.Sprintf("%s: %s", sev, msg)
}

func buildPGErrorResponse(sqlState, msg string) []byte {
	var body bytes.Buffer
	body.WriteByte('S')
	body.WriteString("ERROR")
	body.WriteByte(0)
	body.WriteByte('V')
	body.WriteString("ERROR")
	body.WriteByte(0)
	body.WriteByte('C')
	body.WriteString(sqlState)
	body.WriteByte(0)
	body.WriteByte('M')
	body.WriteString(msg)
	body.WriteByte(0)
	body.WriteByte(0)

	total := uint32(4 + body.Len())
	out := make([]byte, 1+total)
	out[0] = 'E'
	binary.BigEndian.PutUint32(out[1:5], total)
	copy(out[5:], body.Bytes())
	return out
}

func pgInjectedWireMessage(sqlState string) string {
	switch sqlState {
	case "40001":
		return "could not serialize access due to concurrent update"
	case "25006":
		return "cannot execute command in a read-only transaction"
	default:
		return fmt.Sprintf("kavach injected postgres fault (SQLSTATE %s)", sqlState)
	}
}

func buildPGResultSet(fields []pgFieldDesc, wireRows [][]*string, cmdTag, sqlStr string) *pgRecordedResultSet {
	cols := make([]string, len(fields))
	oids := make([]uint32, len(fields))
	fmts := make([]int16, len(fields))
	for i, fd := range fields {
		cols[i] = fd.Name
		oids[i] = fd.DataTypeOID
		fmts[i] = fd.Format
	}
	if cmdTag == "" {
		cmdTag = defaultPGCommandTag(sqlStr)
	}
	return &pgRecordedResultSet{
		Columns:       cols,
		ColumnOIDs:    oids,
		ColumnFormats: fmts,
		WireRows:      wireRows,
		CommandTag:    cmdTag,
		RowsAffected:  int64(len(wireRows)),
	}
}

func pgClassifySQL(query string) (gateway string, normSQL string, isWrite bool, hasReturning bool) {
	normSQL = normalizeSQL(query)
	fields := strings.Fields(strings.TrimSpace(normSQL))
	kind := "exec"
	if len(fields) > 0 {
		switch strings.ToUpper(fields[0]) {
		case "SELECT", "WITH", "SHOW", "EXPLAIN", "VALUES":
			kind = "select"
		case "INSERT":
			kind = "insert"
		case "UPDATE":
			kind = "update"
		case "DELETE":
			kind = "delete"
		}
	}
	upper := " " + strings.ToUpper(normSQL) + " "
	hasReturning = strings.Contains(upper, " RETURNING ")
	isWrite = kind != "select"
	if !isWrite {
		gateway = "pg:select"
	} else {
		gateway = "pg:" + kind
	}
	return gateway, normSQL, isWrite, hasReturning
}

func normalizeSQL(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	inSpace := false
	writeSpace := func() {
		if b.Len() > 0 && !inSpace {
			b.WriteByte(' ')
			inSpace = true
		}
	}
	for i := 0; i < n; {
		c := sql[i]
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			writeSpace()
			continue
		}
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			writeSpace()
			continue
		}
		if unicode.IsSpace(rune(c)) {
			writeSpace()
			i++
			continue
		}
		if c == '\'' {
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if c == '$' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9' {
			i++
			for i < n && sql[i] >= '0' && sql[i] <= '9' {
				i++
			}
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i
			for j < n && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if j < n && sql[j] == '.' && j+1 < n && sql[j+1] >= '0' && sql[j+1] <= '9' {
				j++
				for j < n && sql[j] >= '0' && sql[j] <= '9' {
					j++
				}
			}
			if j == n || !isSQLIdentChar(sql[j]) {
				b.WriteByte('?')
				inSpace = false
				i = j
				continue
			}
		}
		b.WriteByte(c)
		inSpace = false
		i++
	}
	out := strings.TrimSpace(b.String())
	return strings.TrimSpace(strings.TrimRight(out, ";"))
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func defaultPGCommandTag(sqlStr string) string {
	fields := strings.Fields(strings.TrimSpace(sqlStr))
	if len(fields) == 0 {
		return "OK"
	}
	switch strings.ToUpper(fields[0]) {
	case "INSERT":
		return "INSERT 0 1"
	case "UPDATE":
		return "UPDATE 1"
	case "DELETE":
		return "DELETE 1"
	case "SELECT":
		return "SELECT 0"
	default:
		return strings.ToUpper(fields[0])
	}
}

func parsePGTagCount(tag string) int64 {
	fields := strings.Fields(tag)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func rawBidirectionalCopy(clientBR *bufio.Reader, client net.Conn, upBR *bufio.Reader, upstream net.Conn) {
	var cr io.Reader = client
	if clientBR != nil {
		cr = clientBR
	}
	var ur io.Reader = upstream
	if upBR != nil {
		ur = upBR
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, cr)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, ur)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}
