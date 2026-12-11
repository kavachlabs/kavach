package core

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

const (
	suggestedOffsetSafetyContract = "Add offset_safety invariant (retry_containment: rewind_or_pause) and wire consumer with kavachkgo.WrapCommitLoop / WrapPollClient (or rewind cursor with SetOffsets/Seek / pause+in-place retry)"
	suggestedAsyncEmitContract    = "Architectural ambiguity (not an automatic bug): declare sinks: (delivery: at_least_once, idempotent: true, dedup_key), set retry_scope: in_process (avoid blanket on_error_emit_count: 0 for checkpointed sagas), and add causal_order if downstream triggers depend on this emit"
	suggestedBatchFramingContract = "Add a batch_framing_equivalence invariant (kind: batch_framing_equivalence, source: kafka:<topic>) in .kavach/invariants.yaml so batch split/merge preserves per-sink outputs and committed offsets"
)

type transportTracker struct {
	goPkgs     map[string]*transportPkgState
	candidates []commitHazardCandidate
}

type transportPkgState struct {
	hasRewind       bool
	hasPause        bool
	hasInPlaceRetry bool
}

type commitHazardCandidate struct {
	pkgKey string
	file   string
	line   int
	api    string
	quote  string
}

func newTransportTracker() *transportTracker {
	return &transportTracker{goPkgs: map[string]*transportPkgState{}}
}

func (t *transportTracker) goPkg(pkgKey string) *transportPkgState {
	st, ok := t.goPkgs[pkgKey]
	if !ok {
		st = &transportPkgState{}
		t.goPkgs[pkgKey] = st
	}
	return st
}

func (t *transportTracker) finalize(col *ruleCollector) {
	for _, c := range t.candidates {
		st := t.goPkgs[c.pkgKey]
		if st != nil && (st.hasRewind || (st.hasPause && st.hasInPlaceRetry)) {
			continue
		}
		col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, c.file, c.line, ConfidenceHigh,
			fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (SetOffsets/Seek) or pause+retry loop", RuleIDCommitWithoutCursorRewind, c.api),
			c.quote, suggestedOffsetSafetyContract)
	}
}

var (
	goKafkaCommitMethods = map[string]bool{
		"CommitRecords": true, "CommitOffsets": true, "CommitUncommittedOffsets": true,
		"MarkCommitRecords": true, "MarkCommitOffsets": true, "MarkOffset": true,
		"MarkMessage": true, "CommitMessages": true,
	}
	goRewindMethods = map[string]bool{
		"SetOffsets": true, "SetOffset": true, "SetOffsetAt": true,
		"ResetOffset": true, "Seek": true, "SeekToOffset": true, "SeekPartitions": true,
	}
	goPauseMethods = map[string]bool{
		"PauseFetchPartitions": true, "PauseFetchTopics": true,
		"PausePartitions": true, "Pause": true, "PauseAll": true,
	}
	goKafkaBatchCallAPIs = map[string]bool{
		"PollFetches": true, "PollRecords": true, "CommitRecords": true,
		"MarkCommitRecords": true, "EachPartition": true, "EachRecord": true,
	}
	reGoKafkaBatchType     = regexp.MustCompile(`(?:\[\s*\]\s*\*?\s*(?:kgo\.Record|sarama\.ConsumerMessage|kafka\.Message|confluentkafka\.Message)|\bkgo\.Fetches\b)`)
	reGoPartialFilterIdent = regexp.MustCompile(`(?i)(?:commitable|committable|lastrecordbefore|maxcommit|processedrecords|okrecords|succeededrecords|retryable|unprocessed|failedrecords)`)
	reGoRetryLoopHint      = regexp.MustCompile(`(?i)(?:retry|backoff|pending|remaining|progress|recordbatch|attempt|pausefetch|sleep|newtimer|after)`)
	reGoEmitMethod         = regexp.MustCompile(`^(?:Produce\w*|Publish\w*|Emit\w*|SendMessage\w*|SendEvent\w*|SendBatch|Send|WriteMessages|Enqueue\w*|Dispatch\w*|Notify\w*|Post|PostForm|PostJSON)$`)
	reGoEmitReceiver       = regexp.MustCompile(`(?i)(?:producer|publisher|kafka|nats|jetstream|emitter|webhook|eventbus|outbox|broker|queue|bus)`)
	reGoFallibleMethod     = regexp.MustCompile(`^(?:Exec\w*|Query\w*|Insert\w*|Update\w*|Delete\w*|Save\w*|Create\w*|Upsert\w*|Commit\w*|Tx\w*|Set\w*|Get\w*|ZAdd\w*|ZRem\w*|HSet\w*|HDel\w*|SAdd\w*|Del\w*|Incr\w*|Decr\w*|Eval\w*|Expire\w*|Pipeline|Do|Post|Put|Patch|Fetch\w*|Call\w*|Flag\w*|Refresh\w*|Has\w*|Charge\w*|Debit\w*|Credit\w*|Persist\w*|Store\w*|Write\w*)$`)
	reGoFallibleReceiver   = regexp.MustCompile(`(?i)(?:db|sql|pg|pgx|pool|tx|gorm|ent|repo|store|redis|rdb|cache|http|client|grpc|rpc|service|svc|refresh|enrich)`)
	reGoIgnoreFalliblePkg  = regexp.MustCompile(`^(?:json|fmt|strconv|strings|bytes|time|errors|log|slog|os|filepath|math|sort|regexp)$`)
)

func hasGoTransportImport(imports map[string]string) (hasKafka, hasNATS, hasErrgroup bool) {
	for _, p := range imports {
		lower := strings.ToLower(p)
		if scanutil.IsGoKafkaImportPath(p) {
			hasKafka = true
		}
		if scanutil.ContainsAny(lower, "nats-io/nats.go", "jetstream") {
			hasNATS = true
		}
		if strings.Contains(lower, "sync/errgroup") {
			hasErrgroup = true
		}
	}
	return hasKafka, hasNATS, hasErrgroup
}

func scanGoTransportFile(col *ruleCollector, tracker *transportTracker, fset *token.FileSet, file *ast.File, imports map[string]string, relPath string, lines []string) {
	pkgKey := path.Dir(relPath) + "\x00" + file.Name.Name
	pkgState := tracker.goPkg(pkgKey)
	hasKafkaImp, hasNATSImp, hasErrgroupImp := hasGoTransportImport(imports)
	isGoTest := strings.HasSuffix(strings.ToLower(relPath), "_test.go")
	emittedBatchSuggestion := false

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		scanGoFuncCommitTransport(tracker, pkgKey, pkgState, fset, fn, hasKafkaImp, hasNATSImp, relPath, lines)
		scanGoFuncAsyncEmit(col, fset, fn, imports, hasErrgroupImp, relPath, lines)

		if !isGoTest && !emittedBatchSuggestion {
			if batchLine, batchAPI, ok := detectGoKafkaBatchFunc(fset, fn, hasKafkaImp); ok {
				col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, batchLine, ConfidenceMedium,
					fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, batchAPI),
					scanutil.LineAt(lines, batchLine), suggestedBatchFramingContract)
				emittedBatchSuggestion = true
			}
		}
	}
}

func detectGoKafkaBatchFunc(fset *token.FileSet, fn *ast.FuncDecl, hasKafkaImp bool) (line int, api string, ok bool) {
	if fn.Type != nil && fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			ts := strings.ReplaceAll(exprText(field.Type), " ", "")
			if reGoKafkaBatchType.MatchString(ts) {
				return fset.Position(field.Pos()).Line, ts, true
			}
		}
	}
	var foundLine int
	var foundAPI string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if foundLine > 0 || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if sel, isSel := node.Fun.(*ast.SelectorExpr); isSel {
				m := sel.Sel.Name
				if goKafkaBatchCallAPIs[m] && (hasKafkaImp || scanutil.ContainsAny(strings.ToLower(exprText(sel.X)), "kgo", "kafka", "client", "fetches")) {
					foundLine, foundAPI = fset.Position(sel.Sel.Pos()).Line, m
					return false
				}
			}
		case *ast.ValueSpec:
			ts := strings.ReplaceAll(exprText(node.Type), " ", "")
			if reGoKafkaBatchType.MatchString(ts) {
				foundLine, foundAPI = fset.Position(node.Pos()).Line, ts
				return false
			}
		}
		return true
	})
	return foundLine, foundAPI, foundLine > 0
}

func scanGoFuncCommitTransport(tracker *transportTracker, pkgKey string, pkgState *transportPkgState, fset *token.FileSet, fn *ast.FuncDecl, hasKafkaImp, hasNATSImp bool, relPath string, lines []string) {
	type commitCall struct {
		pos  token.Pos
		line int
		api  string
	}
	var commits []commitCall
	var funcHasPause, funcHasInPlaceRetry, funcHasPartialFilter, funcHasErrorSkip bool

	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, _ []ast.Node) {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				if id, ok := node.Fun.(*ast.Ident); ok && reGoPartialFilterIdent.MatchString(id.Name) {
					funcHasPartialFilter = true
				}
				return
			}
			method := sel.Sel.Name
			recvLower := strings.ToLower(exprText(sel.X))

			if goRewindMethods[method] || (hasNATSImp && (method == "Nak" || method == "NakWithDelay" || method == "InProgress")) {
				pkgState.hasRewind = true
			}
			if goPauseMethods[method] {
				if (method != "Pause" && method != "PauseAll") || hasKafkaImp || scanutil.ContainsAny(recvLower, "kafka", "consumer", "client", "group") {
					pkgState.hasPause = true
					funcHasPause = true
				}
			}
			if isGoTransportCommitCall(method, recvLower, hasKafkaImp, hasNATSImp) {
				commits = append(commits, commitCall{pos: node.Pos(), line: fset.Position(node.Pos()).Line, api: method})
			}
			if reGoPartialFilterIdent.MatchString(method) {
				funcHasPartialFilter = true
			}
		case *ast.Ident:
			if reGoPartialFilterIdent.MatchString(node.Name) {
				funcHasPartialFilter = true
			}
		case *ast.BinaryExpr:
			if (node.Op == token.NEQ || node.Op == token.LSS || node.Op == token.GTR || node.Op == token.LEQ || node.Op == token.GEQ) &&
				isGoLenCall(node.X) && isGoLenCall(node.Y) {
				funcHasPartialFilter = true
			}
		case *ast.ForStmt:
			if goLoopLooksLikeInPlaceRetry(node.Cond, node.Body) {
				funcHasInPlaceRetry = true
			}
		case *ast.RangeStmt:
			if goLoopLooksLikeInPlaceRetry(nil, node.Body) {
				funcHasInPlaceRetry = true
			}
		}
	})

	if funcHasInPlaceRetry || (funcHasPause && hasGoAnyRetryLoop(fn.Body)) {
		pkgState.hasInPlaceRetry = true
	}
	if len(commits) == 0 {
		return
	}

	firstCommitPos, lastCommitPos := commits[0].pos, commits[len(commits)-1].pos
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok || !goCondLooksLikeErrorOrFailure(ifStmt.Cond) {
			return
		}
		inLoop := hasAncestor[*ast.ForStmt](parents) || hasAncestor[*ast.RangeStmt](parents)
		hasSkipBranch := goBlockHasBranch(ifStmt.Body, token.CONTINUE, token.BREAK) ||
			(ifStmt.Pos() < lastCommitPos && goBlockHasReturn(ifStmt.Body))
		if (inLoop && hasSkipBranch) || (!inLoop && ifStmt.Pos() < firstCommitPos && goBlockHasReturn(ifStmt.Body) && funcHasPartialFilter) {
			funcHasErrorSkip = true
		}
	})

	if !funcHasPartialFilter && !funcHasErrorSkip {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			var loopBody *ast.BlockStmt
			switch lp := n.(type) {
			case *ast.ForStmt:
				loopBody = lp.Body
			case *ast.RangeStmt:
				loopBody = lp.Body
			}
			if loopBody != nil && goLoopConditionallyAppendsBeforeCommit(loopBody) {
				funcHasPartialFilter = true
				return false
			}
			return true
		})
	}
	if !funcHasPartialFilter && !funcHasErrorSkip {
		return
	}

	c := commits[0]
	tracker.candidates = append(tracker.candidates, commitHazardCandidate{
		pkgKey: pkgKey, file: relPath, line: c.line, api: c.api, quote: scanutil.LineAt(lines, c.line),
	})
}

func isGoTransportCommitCall(method, recvLower string, hasKafkaImp, hasNATSImp bool) bool {
	if goKafkaCommitMethods[method] {
		return true
	}
	if method == "Commit" {
		if scanutil.ContainsAny(recvLower, "tx", "db", "sql", "gorm") {
			return false
		}
		return hasKafkaImp || scanutil.ContainsAny(recvLower, "kafka", "consumer", "sess", "sarama")
	}
	return hasNATSImp && (method == "AckAll" || method == "AckSync" || method == "Ack")
}

func isGoLenCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "len"
}

func goLoopLooksLikeInPlaceRetry(cond ast.Expr, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	var hasRetryKeyword, hasTimerOrBackoff, hasWorkOrCommit, hasPauseCall, isMainConsumeChannelLoop bool
	if cond != nil && reGoRetryLoopHint.MatchString(exprText(cond)) {
		hasRetryKeyword = true
	}

	checkChanExpr := func(e ast.Expr) {
		un, ok := e.(*ast.UnaryExpr)
		if !ok || un.Op != token.ARROW {
			return
		}
		txt := strings.ToLower(exprText(un.X))
		if scanutil.ContainsAny(txt, "records", "messages") {
			isMainConsumeChannelLoop = true
		}
		if scanutil.ContainsAny(txt, "timer", "ticker", "backoff", "after", ".c") {
			hasTimerOrBackoff = true
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			if reGoRetryLoopHint.MatchString(node.Name) {
				hasRetryKeyword = true
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				m := sel.Sel.Name
				ml := strings.ToLower(m)
				if goPauseMethods[m] {
					hasPauseCall = true
				}
				if m == "Sleep" || m == "After" || m == "NewTimer" || m == "NewTicker" || strings.Contains(ml, "backoff") {
					hasTimerOrBackoff = true
				}
				if goKafkaCommitMethods[m] || scanutil.ContainsAny(ml, "process", "handle", "retry") {
					hasWorkOrCommit = true
				}
				if reGoRetryLoopHint.MatchString(m) {
					hasRetryKeyword = true
				}
			}
		case *ast.CommClause:
			switch cm := node.Comm.(type) {
			case *ast.AssignStmt:
				for _, rhs := range cm.Rhs {
					checkChanExpr(rhs)
				}
			case *ast.ExprStmt:
				checkChanExpr(cm.X)
			}
		}
		return true
	})

	if isMainConsumeChannelLoop && !hasTimerOrBackoff && !hasPauseCall {
		return false
	}
	return (hasPauseCall && (hasWorkOrCommit || hasTimerOrBackoff || hasRetryKeyword)) ||
		(hasTimerOrBackoff && (hasWorkOrCommit || hasRetryKeyword)) ||
		(hasRetryKeyword && hasWorkOrCommit)
}

func hasGoAnyRetryLoop(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if fs, ok := n.(*ast.ForStmt); ok && goLoopLooksLikeInPlaceRetry(fs.Cond, fs.Body) {
			found = true
			return false
		}
		return true
	})
	return found
}

func goCondLooksLikeErrorOrFailure(cond ast.Expr) bool {
	matched := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if matched {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.NEQ || node.Op == token.EQL {
				l, r := strings.ToLower(exprText(node.X)), strings.ToLower(exprText(node.Y))
				if (strings.Contains(l, "err") && r == "nil") || (strings.Contains(r, "err") && l == "nil") {
					matched = true
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.NOT && scanutil.ContainsAny(strings.ToLower(exprText(node.X)), "ok", "success", "valid") {
				matched = true
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				switch strings.ToLower(sel.Sel.Name) {
				case "failure", "failed", "iserr", "haserror", "isretryable":
					matched = true
				}
			}
		case *ast.Ident:
			switch strings.ToLower(node.Name) {
			case "failed", "retryable", "haserr", "haserror":
				matched = true
			}
		}
		return true
	})
	return matched
}

func goBlockHasBranch(body *ast.BlockStmt, toks ...token.Token) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if br, ok := n.(*ast.BranchStmt); ok {
			for _, tok := range toks {
				if br.Tok == tok {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

func goBlockHasReturn(body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.ReturnStmt); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func goLoopConditionallyAppendsBeforeCommit(loopBody *ast.BlockStmt) bool {
	var hasAppend, hasIf bool
	ast.Inspect(loopBody, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "append" {
				hasAppend = true
			}
		case *ast.IfStmt:
			if goCondLooksLikeErrorOrFailure(node.Cond) {
				hasIf = true
			}
		}
		return true
	})
	return hasAppend && hasIf
}

func scanGoFuncAsyncEmit(col *ruleCollector, fset *token.FileSet, fn *ast.FuncDecl, imports map[string]string, hasErrgroupImp bool, relPath string, lines []string) {
	type asyncEmitSite struct {
		node    ast.Node
		parents []ast.Node
		pos     token.Pos
		endPos  token.Pos
		line    int
		target  string
	}
	type fallibleSite struct {
		node    ast.Node
		parents []ast.Node
		pos     token.Pos
		target  string
	}

	var emits []asyncEmitSite
	var fallibles []fallibleSite

	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		var body ast.Node
		switch node := n.(type) {
		case *ast.GoStmt:
			body = node.Call
		case *ast.CallExpr:
			if isGoErrgroupGoCall(node, hasErrgroupImp) {
				body = node.Args[0]
			}
		}
		if body != nil {
			if target := findGoEmitCallInNode(body, imports); target != "" {
				emits = append(emits, asyncEmitSite{
					node: n, parents: append([]ast.Node(nil), parents...),
					pos: n.Pos(), endPos: n.End(), line: fset.Position(n.Pos()).Line, target: target,
				})
			}
		}
	})
	if len(emits) == 0 {
		return
	}

	isInsideAsyncEmit := func(pos token.Pos) bool {
		for _, e := range emits {
			if pos >= e.pos && pos <= e.endPos {
				return true
			}
		}
		return false
	}

	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		if isInsideAsyncEmit(n.Pos()) || hasAncestor[*ast.DeferStmt](parents) {
			return
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
			return
		}
		if target := classifyGoFallibleCall(call, parents, imports); target != "" {
			fallibles = append(fallibles, fallibleSite{
				node: call, parents: append([]ast.Node(nil), parents...), pos: call.Pos(), target: target,
			})
		}
	})
	if len(fallibles) == 0 {
		return
	}

	for _, em := range emits {
		for _, fb := range fallibles {
			if fb.pos > em.endPos && !goNodesMutuallyExclusive(em.node, em.parents, fb.node, fb.parents) {
				col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, em.line, ConfidenceMedium,
					fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): async emit (%s) precedes fallible call (%s) in %s",
						RuleIDAsyncEmitBeforeFallibleCall, em.target, fb.target, fn.Name.Name),
					scanutil.LineAt(lines, em.line), suggestedAsyncEmitContract)
				break
			}
		}
	}
}

func isGoErrgroupGoCall(call *ast.CallExpr, hasErrgroupImp bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Go" || len(call.Args) != 1 {
		return false
	}
	if _, isFunc := call.Args[0].(*ast.FuncLit); !isFunc {
		return false
	}
	recv := strings.ToLower(exprText(sel.X))
	return hasErrgroupImp || recv == "eg" || recv == "g" || strings.Contains(recv, "group")
}

func findGoEmitCallInNode(root ast.Node, imports map[string]string) string {
	var found string
	ast.Inspect(root, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || isInsideGoLogger([]ast.Node{call}, imports) || isInsideGoTelemetry([]ast.Node{call}) {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		if method == "Close" || method == "Flush" || method == "Ping" || method == "Wait" || method == "End" {
			return true
		}
		recv := exprText(sel.X)
		recvLower := strings.ToLower(recv)
		if reGoEmitMethod.MatchString(method) {
			if method == "Send" || method == "Post" || method == "Do" {
				if reGoEmitReceiver.MatchString(recvLower) || scanutil.ContainsAny(recvLower, "http", "client") {
					found = recv + "." + method
					return false
				}
				return true
			}
			found = recv + "." + method
			return false
		}
		if (reGoEmitReceiver.MatchString(recvLower) || strings.Contains(recvLower, "http")) &&
			(method == "Do" || method == "Put" || method == "Patch" || method == "Request") {
			found = recv + "." + method
			return false
		}
		return true
	})
	return found
}

func classifyGoFallibleCall(call *ast.CallExpr, parents []ast.Node, imports map[string]string) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	method := sel.Sel.Name
	switch method {
	case "Wait", "Close", "Flush", "End", "Error", "Failure", "Value", "Err", "ErrorCode", "ErrorMessage", "IsRetryable":
		return ""
	}
	recv := exprText(sel.X)
	recvLower := strings.ToLower(recv)
	if id, ok := sel.X.(*ast.Ident); ok {
		if reGoIgnoreFalliblePkg.MatchString(id.Name) {
			return ""
		}
		switch imports[id.Name] {
		case "encoding/json", "fmt", "time", "errors", "strings", "strconv":
			return ""
		}
	}
	if reGoEmitMethod.MatchString(method) && reGoEmitReceiver.MatchString(recvLower) {
		return ""
	}
	if !reGoFallibleMethod.MatchString(method) && !reGoFallibleReceiver.MatchString(recvLower) {
		return ""
	}
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.SelectorExpr:
			if p.Sel.Name == "Err" || p.Sel.Name == "Result" {
				return recv + "." + method
			}
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				name := strings.ToLower(exprText(lhs))
				if name == "err" || strings.HasSuffix(name, "err") || scanutil.ContainsAny(name, "result", "res", "resp") {
					return recv + "." + method
				}
			}
			return ""
		case *ast.ReturnStmt:
			return recv + "." + method
		case *ast.IfStmt:
			if goCondLooksLikeErrorOrFailure(p.Cond) {
				return recv + "." + method
			}
			return ""
		case *ast.BlockStmt:
			return ""
		}
	}
	return ""
}

func goNodesMutuallyExclusive(a ast.Node, aParents []ast.Node, b ast.Node, bParents []ast.Node) bool {
	aChain := append(append([]ast.Node(nil), aParents...), a)
	bChain := append(append([]ast.Node(nil), bParents...), b)
	maxCommon := len(aChain)
	if len(bChain) < maxCommon {
		maxCommon = len(bChain)
	}
	lcaIdx := -1
	for i := 0; i < maxCommon && aChain[i] == bChain[i]; i++ {
		lcaIdx = i
	}
	if lcaIdx < 0 || lcaIdx+1 >= len(aChain) || lcaIdx+1 >= len(bChain) {
		return false
	}
	switch lca := aChain[lcaIdx].(type) {
	case *ast.IfStmt:
		aNext, bNext := aChain[lcaIdx+1], bChain[lcaIdx+1]
		return (aNext == lca.Body && bNext == lca.Else) || (aNext == lca.Else && bNext == lca.Body)
	case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		return aChain[lcaIdx+1] != bChain[lcaIdx+1]
	}
	return false
}
