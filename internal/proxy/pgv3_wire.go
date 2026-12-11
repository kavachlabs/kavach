package proxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
)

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
	return raw, binary.BigEndian.Uint32(raw[4:8]), nil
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

func readPGLengthValue(b []byte, binaryFmt bool) (val string, isNull bool, rest []byte, ok bool) {
	if len(b) < 4 {
		return "", false, b, false
	}
	vlen := int32(binary.BigEndian.Uint32(b[:4]))
	b = b[4:]
	if vlen < 0 {
		return "", true, b, true
	}
	if len(b) < int(vlen) {
		return "", false, b, false
	}
	raw := b[:vlen]
	if binaryFmt {
		return "base64:" + base64.StdEncoding.EncodeToString(raw), false, b[vlen:], true
	}
	return string(raw), false, b[vlen:], true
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
	for i := range fmts {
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
		var fmtCode int16
		if len(fmts) == 1 {
			fmtCode = fmts[0]
		} else if i < len(fmts) {
			fmtCode = fmts[i]
		}
		val, isNull, rest, ok := readPGLengthValue(b, fmtCode == 1)
		if !ok {
			break
		}
		b = rest
		if isNull {
			args[i] = "<nil>"
		} else {
			args[i] = val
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
		out = append(out, pgFieldDesc{
			Name:        name,
			TableOID:    binary.BigEndian.Uint32(rest[0:4]),
			ColumnAttr:  binary.BigEndian.Uint16(rest[4:6]),
			DataTypeOID: binary.BigEndian.Uint32(rest[6:10]),
			TypeSize:    int16(binary.BigEndian.Uint16(rest[10:12])),
			TypeMod:     int32(binary.BigEndian.Uint32(rest[12:16])),
			Format:      int16(binary.BigEndian.Uint16(rest[16:18])),
		})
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
		val, isNull, rest, ok := readPGLengthValue(b, i < len(fields) && fields[i].Format == 1)
		if !ok {
			break
		}
		b = rest
		if !isNull {
			s := val
			row[i] = &s
		}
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
	for _, f := range []struct {
		code byte
		val  string
	}{
		{'S', "ERROR"}, {'V', "ERROR"}, {'C', sqlState}, {'M', msg},
	} {
		body.WriteByte(f.code)
		body.WriteString(f.val)
		body.WriteByte(0)
	}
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
	hasReturning = strings.Contains(" "+strings.ToUpper(normSQL)+" ", " RETURNING ")
	isWrite = kind != "select"
	return "pg:" + kind, normSQL, isWrite, hasReturning
}

func skipDigits(s string, i int) int {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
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
			i = skipDigits(sql, i+1)
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := skipDigits(sql, i)
			if j < n && sql[j] == '.' && j+1 < n && sql[j+1] >= '0' && sql[j+1] <= '9' {
				j = skipDigits(sql, j+1)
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
