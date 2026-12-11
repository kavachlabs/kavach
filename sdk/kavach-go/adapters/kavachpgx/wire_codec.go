package kavachpgx

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// --- Wire Encoding / Decoding Helpers ---

func paramFormatCode(fmts []int16, i int) int16 {
	if len(fmts) == 1 {
		return fmts[0]
	}
	if i < len(fmts) {
		return fmts[i]
	}
	return 0
}

func formatWireParams(params [][]byte, fmts []int16) []string {
	if len(params) == 0 {
		return nil
	}
	out := make([]string, len(params))
	for i, p := range params {
		if p == nil {
			out[i] = "<nil>"
			continue
		}
		if paramFormatCode(fmts, i) == pgproto3.BinaryFormat {
			out[i] = "hex:" + hex.EncodeToString(p)
		} else {
			out[i] = string(p)
		}
	}
	return out
}

func cloneFieldDescriptions(in []pgproto3.FieldDescription) []pgproto3.FieldDescription {
	out := make([]pgproto3.FieldDescription, len(in))
	for i, fd := range in {
		fd.Name = append([]byte(nil), fd.Name...)
		out[i] = fd
	}
	return out
}

func encodeWireRow(vals [][]byte) []*string {
	row := make([]*string, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		s := base64.StdEncoding.EncodeToString(v)
		row[i] = &s
	}
	return row
}

func decodeBase64WireRow(wr []*string) [][]byte {
	vals := make([][]byte, len(wr))
	for i, cell := range wr {
		if cell == nil {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(*cell)
		if err != nil {
			vals[i] = []byte(*cell)
		} else {
			vals[i] = b
		}
	}
	return vals
}

func buildRowDescription(rs *RecordedResultSet) *pgproto3.RowDescription {
	fields := make([]pgproto3.FieldDescription, len(rs.Columns))
	for i, name := range rs.Columns {
		oid := uint32(pgtype.TextOID)
		if i < len(rs.ColumnOIDs) && rs.ColumnOIDs[i] != 0 {
			oid = rs.ColumnOIDs[i]
		} else if len(rs.Rows) > 0 && i < len(rs.Rows[0]) {
			oid = inferOIDFromCell(rs.Rows[0][i])
		}
		var format int16
		if i < len(rs.ColumnFormats) {
			format = rs.ColumnFormats[i]
		}
		fields[i] = pgproto3.FieldDescription{
			Name:         []byte(name),
			DataTypeOID:  oid,
			DataTypeSize: -1,
			TypeModifier: -1,
			Format:       format,
		}
	}
	return &pgproto3.RowDescription{Fields: fields}
}

func sendWireRows(be *pgproto3.Backend, rs *RecordedResultSet) {
	if len(rs.WireRows) > 0 {
		sendBase64WireRows(be, rs.WireRows)
		return
	}
	// Backward-compatible fallback: convert TypedCell rows to text-format DataRows.
	for _, row := range rs.Rows {
		vals := make([][]byte, len(row))
		for i, c := range row {
			v, err := decodeCell(c)
			if err != nil || v == nil {
				continue
			}
			switch x := v.(type) {
			case []byte:
				vals[i] = x
			case time.Time:
				vals[i] = []byte(x.UTC().Format("2006-01-02 15:04:05.999999+00"))
			case bool:
				if x {
					vals[i] = []byte("t")
				} else {
					vals[i] = []byte("f")
				}
			default:
				vals[i] = []byte(fmt.Sprint(x))
			}
		}
		be.Send(&pgproto3.DataRow{Values: vals})
	}
}

func inferOIDFromCell(c TypedCell) uint32 {
	switch c.Type {
	case "bool":
		return pgtype.BoolOID
	case "int64":
		return pgtype.Int8OID
	case "float64":
		return pgtype.Float8OID
	case "bytes":
		return pgtype.ByteaOID
	case "time":
		return pgtype.TimestamptzOID
	default:
		return pgtype.TextOID
	}
}

func formatErrorResponse(er *pgproto3.ErrorResponse) string {
	sev := er.Severity
	if sev == "" {
		sev = "ERROR"
	}
	if er.Code != "" {
		return fmt.Sprintf("%s: %s (SQLSTATE %s)", sev, er.Message, er.Code)
	}
	return fmt.Sprintf("%s: %s", sev, er.Message)
}

func buildErrorResponse(err error) *pgproto3.ErrorResponse {
	pgErr := reconstructPGError(err)
	var pe *pgconn.PgError
	if errors.As(pgErr, &pe) {
		sev := pe.Severity
		if sev == "" {
			sev = "ERROR"
		}
		return &pgproto3.ErrorResponse{
			Severity: sev,
			Code:     pe.Code,
			Message:  pe.Message,
		}
	}
	return &pgproto3.ErrorResponse{
		Severity: "ERROR",
		Code:     "XX000",
		Message:  err.Error(),
	}
}

func nextTxStatus(cur byte, normSQL string) byte {
	fields := strings.Fields(strings.TrimSpace(normSQL))
	if len(fields) == 0 {
		return cur
	}
	switch strings.ToUpper(fields[0]) {
	case "BEGIN", "START":
		return 'T'
	case "COMMIT", "END":
		return 'I'
	case "ROLLBACK":
		// ROLLBACK TO SAVEPOINT keeps the outer transaction active.
		if len(fields) >= 2 && strings.ToUpper(fields[1]) == "TO" {
			return 'T'
		}
		return 'I'
	default:
		return cur
	}
}

func txControlTag(normSQL string) string {
	fields := strings.Fields(strings.TrimSpace(normSQL))
	if len(fields) == 0 {
		return "OK"
	}
	return strings.ToUpper(fields[0])
}

func countCopyColumns(sqlStr string) int {
	l := strings.IndexByte(sqlStr, '(')
	r := strings.IndexByte(sqlStr, ')')
	if l < 0 || r <= l {
		return 1
	}
	if parts := strings.Split(sqlStr[l+1:r], ","); len(parts) > 0 {
		return len(parts)
	}
	return 1
}

func parseCopyTagCount(tag string) int64 {
	fields := strings.Fields(tag)
	if len(fields) >= 2 && strings.EqualFold(fields[0], "COPY") {
		if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// countBinaryCopyRows parses a PostgreSQL binary COPY stream ("PGCOPY\n\xff\r\n\x00")
// and returns the exact number of tuples written.
func countBinaryCopyRows(buf []byte) int64 {
	const headerMin = 19
	if len(buf) < headerMin {
		return 0
	}
	// Skip 11-byte signature + 4-byte flags + 4-byte extension len + extension bytes.
	pos := 19 + int(binary.BigEndian.Uint32(buf[15:19]))
	var count int64
	for pos+2 <= len(buf) {
		ncols := int16(binary.BigEndian.Uint16(buf[pos : pos+2]))
		pos += 2
		if ncols < 0 {
			break // trailer -1
		}
		for c := int16(0); c < ncols; c++ {
			if pos+4 > len(buf) {
				return count
			}
			flen := int32(binary.BigEndian.Uint32(buf[pos : pos+4]))
			pos += 4
			if flen > 0 {
				if pos+int(flen) > len(buf) {
					return count
				}
				pos += int(flen)
			}
		}
		count++
	}
	return count
}

func rawPassthrough(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(b, a) }()
	go func() { defer wg.Done(); _, _ = io.Copy(a, b) }()
	wg.Wait()
}

func wireParamsToAny(params [][]byte, fmts []int16) []any {
	if len(params) == 0 {
		return nil
	}
	out := make([]any, len(params))
	for i, p := range params {
		if p == nil {
			continue
		}
		if paramFormatCode(fmts, i) == pgproto3.BinaryFormat {
			switch len(p) {
			case 1:
				out[i] = p[0] != 0
			case 4:
				out[i] = int32(binary.BigEndian.Uint32(p))
			case 8:
				out[i] = int64(binary.BigEndian.Uint64(p))
			case 16:
				out[i] = fmt.Sprintf("%x-%x-%x-%x-%x", p[0:4], p[4:6], p[6:8], p[8:10], p[10:16])
			default:
				out[i] = append([]byte(nil), p...)
			}
		} else {
			out[i] = string(p)
		}
	}
	return out
}

func wireRowsToTypedCells(fields []pgproto3.FieldDescription, wireRows [][]*string) ([]string, [][]TypedCell) {
	cols := make([]string, len(fields))
	for i, fd := range fields {
		cols[i] = string(fd.Name)
	}
	rows := make([][]TypedCell, len(wireRows))
	for rIdx, wr := range wireRows {
		cells := make([]TypedCell, len(fields))
		for cIdx, fd := range fields {
			if cIdx >= len(wr) || wr[cIdx] == nil {
				cells[cIdx] = TypedCell{Type: "null"}
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(*wr[cIdx])
			if err != nil {
				cells[cIdx] = TypedCell{Type: "string", Val: *wr[cIdx]}
				continue
			}
			if fd.Format == pgproto3.BinaryFormat {
				cells[cIdx] = decodeBinaryWireCell(fd.DataTypeOID, raw)
			} else {
				cells[cIdx] = decodeTextWireCell(fd.DataTypeOID, string(raw))
			}
		}
		rows[rIdx] = cells
	}
	return cols, rows
}

func decodeBinaryWireCell(oid uint32, raw []byte) TypedCell {
	switch oid {
	case pgtype.BoolOID:
		if len(raw) >= 1 {
			return TypedCell{Type: "bool", Val: raw[0] != 0}
		}
	case pgtype.Int2OID:
		if len(raw) >= 2 {
			return TypedCell{Type: "int64", Val: strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(raw))), 10)}
		}
	case pgtype.Int4OID:
		if len(raw) >= 4 {
			return TypedCell{Type: "int64", Val: strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(raw))), 10)}
		}
	case pgtype.Int8OID:
		if len(raw) >= 8 {
			return TypedCell{Type: "int64", Val: strconv.FormatInt(int64(binary.BigEndian.Uint64(raw)), 10)}
		}
	case pgtype.UUIDOID:
		if len(raw) == 16 {
			return TypedCell{Type: "string", Val: fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])}
		}
	case pgtype.JSONBOID:
		if len(raw) > 1 {
			return TypedCell{Type: "string", Val: string(raw[1:])}
		}
	case pgtype.JSONOID, pgtype.TextOID, pgtype.VarcharOID:
		return TypedCell{Type: "string", Val: string(raw)}
	}
	return TypedCell{Type: "bytes", Val: base64.StdEncoding.EncodeToString(raw)}
}

func decodeTextWireCell(oid uint32, s string) TypedCell {
	switch oid {
	case pgtype.BoolOID:
		return TypedCell{Type: "bool", Val: s == "t" || strings.EqualFold(s, "true")}
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID:
		return TypedCell{Type: "int64", Val: s}
	case pgtype.Float4OID, pgtype.Float8OID:
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return TypedCell{Type: "float64", Val: f}
		}
	}
	return TypedCell{Type: "string", Val: s}
}
