package scanutil

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
)

// DefaultImportName infers the default local package identifier for a Go import
// path, stripping trailing major-version segments (e.g. /v5) and hyphen prefixes
// (e.g. go-redis -> redis).
func DefaultImportName(pkgPath string) string {
	parts := strings.Split(pkgPath, "/")
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	if len(last) >= 2 && last[0] == 'v' && IsAllDigits(last[1:]) && len(parts) >= 2 {
		last = parts[len(parts)-2]
	}
	if idx := strings.LastIndexByte(last, '-'); idx >= 0 {
		last = last[idx+1:]
	}
	return last
}

// ParseGoImports returns a map of local identifier -> import path and the
// ordered list of all unquoted import paths (including blank/dot imports) from file.
func ParseGoImports(file *ast.File) (aliases map[string]string, paths []string) {
	aliases = make(map[string]string, len(file.Imports))
	paths = make([]string, 0, len(file.Imports))
	for _, imp := range file.Imports {
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		paths = append(paths, pkgPath)
		var local string
		if imp.Name != nil {
			local = imp.Name.Name
		} else {
			local = DefaultImportName(pkgPath)
		}
		if local != "" && local != "_" && local != "." {
			aliases[local] = pkgPath
		}
	}
	return aliases, paths
}

// ExprTypeString formats a Go type/receiver AST expression cleanly (identifiers,
// pointers, selectors, slices, and generic instantiations).
func ExprTypeString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return "*" + ExprTypeString(x.X)
	case *ast.SelectorExpr:
		return ExprTypeString(x.X) + "." + x.Sel.Name
	case *ast.ArrayType:
		return "[]" + ExprTypeString(x.Elt)
	case *ast.IndexExpr:
		return ExprTypeString(x.X)
	case *ast.IndexListExpr:
		return ExprTypeString(x.X)
	default:
		return ""
	}
}

// FuncReceiverType returns the dereferenced receiver type name of fn, or "".
func FuncReceiverType(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		return strings.TrimPrefix(ExprTypeString(fn.Recv.List[0].Type), "*")
	}
	return ""
}

// FuncReceiverIdent returns the receiver variable name of fn, or "".
func FuncReceiverIdent(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		return fn.Recv.List[0].Names[0].Name
	}
	return ""
}

// FormatFuncName returns "Recv.Name" for methods and "Name" for free functions.
func FormatFuncName(fn *ast.FuncDecl) string {
	if recv := FuncReceiverType(fn); recv != "" {
		return recv + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// StringLit unquotes an *ast.BasicLit string expression.
func StringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

// StructStringField extracts a string literal field value from a struct CompositeLit.
func StructStringField(lit *ast.CompositeLit, field string) string {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
			if s, ok := StringLit(kv.Value); ok {
				return s
			}
		}
	}
	return ""
}

// HandlerArgName extracts the trailing handler function/method symbol name from
// a route registration call's arguments, returning fallback when unavailable.
func HandlerArgName(args []ast.Expr, fallback string) string {
	if len(args) >= 2 {
		switch fn := args[len(args)-1].(type) {
		case *ast.Ident:
			return fn.Name
		case *ast.SelectorExpr:
			return ExprTypeString(fn)
		}
	}
	return fallback
}

// FuncAcceptsContext reports whether fn declares a context.Context parameter.
func FuncAcceptsContext(fn *ast.FuncDecl) bool {
	if fn.Type == nil || fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		if strings.HasSuffix(ExprTypeString(field.Type), "context.Context") {
			return true
		}
	}
	return false
}

// IsGoKafkaImportPath reports whether pkgPath is a known Go Kafka client library.
func IsGoKafkaImportPath(pkgPath string) bool {
	lower := strings.ToLower(pkgPath)
	return ContainsAny(lower, "franz-go", "kafka-go", "sarama", "confluent-kafka-go")
}

// MatchAnyPrefix reports whether pkgPath equals any prefix or is a subpackage of it.
func MatchAnyPrefix(pkgPath string, prefixes []string) bool {
	for _, p := range prefixes {
		if pkgPath == p || strings.HasPrefix(pkgPath, p+"/") {
			return true
		}
	}
	return false
}
