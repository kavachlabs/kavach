package astfe

import (
	"path"
	"regexp"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/sql"
)

var (
	reSQLCreateTable = regexp.MustCompile(`(?i)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_."]+)`)
	reSQLCreateView  = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?VIEW\s+([A-Za-z0-9_."]+)`)
	reSQLCreateEnum  = regexp.MustCompile(`(?i)\bCREATE\s+TYPE\s+([A-Za-z0-9_."]+)\s+AS\s+ENUM\s*\(([^)]+)\)`)
	reSQLCheckIn     = regexp.MustCompile(`(?i)\bCHECK\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s+IN\s*\(([^)]+)\)`)
	reSQLSingleLit   = regexp.MustCompile(`'([^']+)'`)
)

func init() {
	RegisterFileExtractor(extractSQLFile, ".sql")
}

// extractSQLFile parses SQL DDL with pure-Go gotreesitter SQL grammar to extract
// table/view declarations, CREATE TYPE AS ENUM values, and CHECK (col IN (...))
// domain vocabulary literals.
func extractSQLFile(rel string, src []byte, opts BuildOptions) (*FileFacts, error) {
	facts := &FileFacts{
		Path:     rel,
		Language: "sql",
		Package:  path.Dir(rel),
	}
	lang := sql.Language()
	_ = parseBounded(lang, src, opts.timeoutUS(), func(root *gotreesitter.Node) {
		var walk func(n *gotreesitter.Node, d int)
		walk = func(n *gotreesitter.Node, d int) {
			if n == nil || d > 24 {
				return
			}
			nt := n.Type(lang)
			line := int(n.StartPoint().Row) + 1
			if nt == "create_table" || nt == "create_view" || nt == "create_type" || nt == "statement" {
				txt := n.Text(src)
				extractSQLStatementFacts(rel, line, int(n.EndPoint().Row)+1, txt, facts)
				if nt != "statement" {
					return
				}
			}
			for _, ch := range n.Children() {
				walk(ch, d+1)
			}
		}
		walk(root, 0)
	})
	// Fallback statement sweep for dialect-specific PostgreSQL DDL (e.g. CREATE TYPE ... AS ENUM)
	if len(facts.Decls) == 0 && len(facts.BranchLiterals) == 0 {
		extractSQLStatementFacts(rel, 1, strings.Count(string(src), "\n")+1, string(src), facts)
	}
	return facts, nil
}

func extractSQLStatementFacts(rel string, startLine, endLine int, txt string, facts *FileFacts) {
	for _, m := range reSQLCreateTable.FindAllStringSubmatch(txt, -1) {
		tbl := strings.Trim(m[1], `"`)
		id := makeDeclID(rel, "", tbl, startLine)
		if !hasDeclID(facts, id) {
			facts.Decls = append(facts.Decls, Decl{
				ID:        id,
				Name:      tbl,
				BareName:  tbl,
				Kind:      DeclTable,
				Language:  "sql",
				File:      rel,
				Package:   facts.Package,
				StartLine: startLine,
				EndLine:   endLine,
				Arity:     -1,
				Exported:  true,
			})
		}
	}
	for _, m := range reSQLCreateView.FindAllStringSubmatch(txt, -1) {
		vw := strings.Trim(m[1], `"`)
		id := makeDeclID(rel, "", vw, startLine)
		if !hasDeclID(facts, id) {
			facts.Decls = append(facts.Decls, Decl{
				ID:        id,
				Name:      vw,
				BareName:  vw,
				Kind:      DeclView,
				Language:  "sql",
				File:      rel,
				Package:   facts.Package,
				StartLine: startLine,
				EndLine:   endLine,
				Arity:     -1,
				Exported:  true,
			})
		}
	}
	for _, m := range reSQLCreateEnum.FindAllStringSubmatch(txt, -1) {
		enumName := strings.Trim(m[1], `"`)
		if dot := strings.LastIndexByte(enumName, '.'); dot >= 0 {
			enumName = enumName[dot+1:]
		}
		var vals []string
		for _, lm := range reSQLSingleLit.FindAllStringSubmatch(m[2], -1) {
			vals = appendUniqueStrings(vals, lm[1])
		}
		if len(vals) > 0 {
			facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
				File:       rel,
				Line:       startLine,
				FieldHint:  normalizeFieldHint(enumName),
				Values:     vals,
				ValueKind:  "string",
				SourceKind: "sql_check",
			})
		}
	}
	for _, m := range reSQLCheckIn.FindAllStringSubmatch(txt, -1) {
		col := normalizeFieldHint(m[1])
		var vals []string
		for _, lm := range reSQLSingleLit.FindAllStringSubmatch(m[2], -1) {
			vals = appendUniqueStrings(vals, lm[1])
		}
		if col != "" && len(vals) > 0 {
			facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
				File:       rel,
				Line:       startLine,
				FieldHint:  col,
				Values:     vals,
				ValueKind:  "string",
				SourceKind: "sql_check",
			})
		}
	}
}

func hasDeclID(f *FileFacts, id string) bool {
	for _, d := range f.Decls {
		if d.ID == id {
			return true
		}
	}
	return false
}
