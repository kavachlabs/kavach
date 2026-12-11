package core

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

// Unified text-block transport scanner (Rust, TypeScript, Python).

type textCommitSpec struct {
	loopPrefixes []string
	rePartial    *regexp.Regexp
	reErrSkip    *regexp.Regexp
	matchCommit  func(line string) string
	rewindHint   string
}

func scanTextBlockCommitHazard(col *ruleCollector, relPath string, blk scanutil.FuncBlock, lines, rawLines []string, sp textCommitSpec) {
	commitLine, commitAPI := -1, ""
	var hasPartialOrSkip, inLoop, sawErrInLoop bool

	for i := blk.StartLine; i <= blk.EndLine; i++ {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		if scanutil.HasAnyPrefix(trimmed, sp.loopPrefixes...) {
			inLoop = true
		}
		if sp.rePartial.MatchString(l) {
			hasPartialOrSkip = true
		}
		if inLoop && sp.reErrSkip.MatchString(l) {
			sawErrInLoop = true
		}
		if inLoop && sawErrInLoop && scanutil.ContainsAny(l, "continue", "break", "return") {
			hasPartialOrSkip = true
		}
		if commitLine < 0 {
			if api := sp.matchCommit(l); api != "" {
				commitLine, commitAPI = i, api
			}
		}
	}

	if commitLine >= 0 && hasPartialOrSkip {
		col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, relPath, commitLine+1, ConfidenceHigh,
			fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (%s) or pause+retry loop", RuleIDCommitWithoutCursorRewind, commitAPI, sp.rewindHint),
			rawLines[commitLine], suggestedOffsetSafetyContract)
	}
}

func emitBatchFramingSuggestion(col *ruleCollector, relPath string, lines, rawLines []string, mask []bool, reBatch *regexp.Regexp) {
	for i, l := range lines {
		if mask != nil && (i >= len(mask) || !mask[i]) {
			continue
		}
		if m := reBatch.FindString(l); m != "" {
			col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, i+1, ConfidenceMedium,
				fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, strings.TrimSpace(m)),
				rawLines[i], suggestedBatchFramingContract)
			return
		}
	}
}

var (
	reRustTransportCtx  = regexp.MustCompile(`\b(?:rdkafka|StreamConsumer|BaseConsumer|CommitMode|commit_message|commit_consumer_state|store_offset|store_offsets|async_nats|jetstream)\b`)
	reRustCommitCall    = regexp.MustCompile(`\.(commit_message|commit_consumer_state|commit|store_offset|store_offsets|ack_all|double_ack|ack)\s*\(`)
	reRustRewindCall    = regexp.MustCompile(`\.(?:seek|seek_partitions|assign|nak|ack_with)\s*\(|AckKind::Nak`)
	reRustPauseCall     = regexp.MustCompile(`\.(?:pause|pause_partitions)\s*\(`)
	reRustRetryLoopLine = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep|interval|tokio::select!)`)
	reRustPartialFilter = regexp.MustCompile(`(?i)(?:\.len\s*\(\s*\)\s*(?:!=|<)|commitable|committable|max_offset|last_ok|processed|unprocessed|\.filter\s*\(|\.retain\s*\()`)
	reRustErrorSkip     = regexp.MustCompile(`(?:Err\s*\(|\.is_err\s*\(\s*\)|\.is_none\s*\(\s*\))`)
	reRustTokioSpawn    = regexp.MustCompile(`\b(?:tokio::(?:task::)?spawn|actix_rt::spawn)\s*\(`)
	reRustEmitCall      = regexp.MustCompile(`(?i)(?:\.(?:send|send_result|publish|produce|emit|post|put)\s*\(|\b(?:producer|publisher|kafka|nats|jetstream)\b)`)
	reRustFallibleCall  = regexp.MustCompile(`(?is)(?:(?:sqlx::|redis|db\.|pool\.|tx\.|client\.|cache\.|store\.|repo\.)[^;]*\?|\.(?:execute|query|query_as|fetch_one|fetch_all|fetch_optional|zadd|set|hset|del|insert|update|delete|post|put|patch)\s*\([^;]*\?)`)
	reRustKafkaBatch    = regexp.MustCompile(`(?:\bVec\s*<\s*(?:BorrowedMessage|OwnedMessage)\b|&\s*\[\s*BorrowedMessage\b|\.(?:recv_batch|next_batch|store_offsets)\s*\()`)

	rustCommitSpec = textCommitSpec{
		loopPrefixes: []string{"for ", "while ", "loop"},
		rePartial:    reRustPartialFilter,
		reErrSkip:    reRustErrorSkip,
		rewindHint:   "seek/nak",
		matchCommit: func(l string) string {
			m := reRustCommitCall.FindStringSubmatch(l)
			if m == nil {
				return ""
			}
			if m[1] == "commit" && scanutil.ContainsAny(strings.ToLower(l), "tx.commit", "txn.commit", "transaction") {
				return ""
			}
			return m[1]
		},
	}

	reTSTransportCtx   = regexp.MustCompile(`\b(?:kafkajs|eachBatch|eachMessage|commitOffsets|commitOffsetsIfNecessary|resolveOffset)\b`)
	reTSCommitCall     = regexp.MustCompile(`(?:\b[A-Za-z_$][\w$.]*\.(commitOffsets|commitOffsetsIfNecessary)\s*\(|\b(resolveOffset)\s*\()`)
	reTSRewindCall     = regexp.MustCompile(`\.\s*seek\s*\(`)
	reTSPauseCall      = regexp.MustCompile(`\.\s*pause\s*\(`)
	reTSRetryLoopHint  = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep|setTimeout|delay)\b`)
	reTSPartialFilter  = regexp.MustCompile(`(?i)(?:\.length\s*(?:!==?|!=|<)|commitable|committable|maxOffset|lastOk|processed|unprocessed|\.filter\s*\()`)
	reTSErrorSkip      = regexp.MustCompile(`(?:\bcatch\b|\bif\s*\([^)]*(?:err|!ok|failed|failure))`)
	reTSFuncBlockStart = regexp.MustCompile(`(?:(?:async\s+)?function\s+([A-Za-z_$][\w$]*)\s*\(|([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{|(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{|^\s*(?:public|private|protected)?\s*(?:async\s+)?([A-Za-z_$][\w$]*)\s*\([^)]*\)(?:\s*:\s*[^={]+)?\s*\{|(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{)`)
	reTSControlKw      = regexp.MustCompile(`^(?:if|for|while|switch|catch|with)$`)
	reTSVoidEmit       = regexp.MustCompile(`\bvoid\s+[A-Za-z_$][\w$.]*\.(?:send|sendBatch|publish|produce|emit|post|fetch)\s*\(`)
	reTSUnawaitedEmit  = regexp.MustCompile(`^\s*[A-Za-z_$][\w$.]*(?:producer|publisher|kafka|nats|broker|queue|emitter)[\w$.]*\.(?:send|sendBatch|publish|produce|emit)\s*\(`)
	reTSFallibleCall   = regexp.MustCompile(`\bawait\s+(?:[A-Za-z_$][\w$.]*\.(?:query|execute|exec|insert|update|delete|create|upsert|save|zadd|set|setnx|hset|del|incr|post|put|patch|fetch|commit)\s*\(|fetch\s*\()`)
	reTSKafkaBatch     = regexp.MustCompile(`\b(?:eachBatch|eachBatchAutoResolve)\b`)

	tsCommitSpec = textCommitSpec{
		loopPrefixes: []string{"for ", "for(", "while ", "while("},
		rePartial:    reTSPartialFilter,
		reErrSkip:    reTSErrorSkip,
		rewindHint:   "seek",
		matchCommit: func(l string) string {
			m := reTSCommitCall.FindStringSubmatch(l)
			if m == nil {
				return ""
			}
			if m[1] != "" {
				return m[1]
			}
			return m[2]
		},
	}

	rePyTransportCtx  = regexp.MustCompile(`\b(?:confluent_kafka|aiokafka|AIOKafkaConsumer|KafkaConsumer|TopicPartition|store_offsets|getmany)\b`)
	rePyCommitCall    = regexp.MustCompile(`([A-Za-z_][\w.]*)\.(commit|store_offsets)\s*\(`)
	rePyRewindCall    = regexp.MustCompile(`\.\s*seek\s*\(`)
	rePyPauseCall     = regexp.MustCompile(`\.\s*pause\s*\(`)
	rePyRetryLoopHint = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep)\b`)
	rePyPartialFilter = regexp.MustCompile(`(?i)(?:len\s*\([^)]+\)\s*(?:!=|<)\s*len\s*\(|commitable|committable|max_offset|last_ok|processed|unprocessed)`)
	rePyErrorSkip     = regexp.MustCompile(`(?:\bexcept\b|\bif\s+[^\n]*(?:err|not\s+ok|failed|failure))`)
	rePyDefStart      = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+([A-Za-z_][\w]*)\s*\(`)
	rePyKafkaBatch    = regexp.MustCompile(`\.(?:consume|getmany)\s*\(|\bcommit\s*\([^)]*\boffsets=`)

	pyCommitSpec = textCommitSpec{
		loopPrefixes: []string{"for ", "async for ", "while "},
		rePartial:    rePyPartialFilter,
		reErrSkip:    rePyErrorSkip,
		rewindHint:   "seek",
		matchCommit: func(l string) string {
			m := rePyCommitCall.FindStringSubmatch(l)
			if m == nil || scanutil.ContainsAny(strings.ToLower(m[1]), "session", "db", "conn", "tx") {
				return ""
			}
			return m[2]
		},
	}
)

func scanRustTransportRules(col *ruleCollector, relPath, stripped string, lines, rawLines []string, nonTestMask []bool) {
	hasSpawn := strings.Contains(stripped, "spawn")
	hasCtxHint := scanutil.ContainsAny(stripped, "rdkafka", "Consumer", "CommitMode", "commit_message", "commit_consumer_state", "store_offset", "async_nats", "jetstream")
	if !hasSpawn && !hasCtxHint {
		return
	}
	var nonTestJoined strings.Builder
	for i, l := range lines {
		if i < len(nonTestMask) && nonTestMask[i] {
			nonTestJoined.WriteString(l)
			nonTestJoined.WriteByte('\n')
		}
	}
	nonTestSrc := nonTestJoined.String()
	hasTransportCtx := reRustTransportCtx.MatchString(nonTestSrc)
	hasTokioSpawn := hasSpawn && reRustTokioSpawn.MatchString(nonTestSrc)
	if !hasTransportCtx && !hasTokioSpawn {
		return
	}
	hasRewind := reRustRewindCall.MatchString(nonTestSrc)
	hasPause := reRustPauseCall.MatchString(nonTestSrc)
	hasInPlaceRetry := hasPause && scanutil.HasBraceLoopMatching(lines, nonTestMask, []string{"loop", "while ", "for "}, reRustRetryLoopLine)

	for _, blk := range scanutil.ExtractBraceBlocks(lines, nonTestMask, reRustFnDecl) {
		if hasTransportCtx && !hasRewind && !(hasPause && hasInPlaceRetry) {
			scanTextBlockCommitHazard(col, relPath, blk, lines, rawLines, rustCommitSpec)
		}
		if hasTokioSpawn {
			scanRustBlockAsyncEmit(col, relPath, blk, lines, rawLines)
		}
	}
	if hasTransportCtx && !isRustTestPath(relPath) {
		emitBatchFramingSuggestion(col, relPath, lines, rawLines, nonTestMask, reRustKafkaBatch)
	}
}

func scanRustBlockAsyncEmit(col *ruleCollector, relPath string, blk scanutil.FuncBlock, lines, rawLines []string) {
	for i := blk.StartLine; i <= blk.EndLine; i++ {
		if !reRustTokioSpawn.MatchString(lines[i]) {
			continue
		}
		parenDepth, spawnEnd, hasEmit := 0, i, false
		for j := i; j <= blk.EndLine; j++ {
			if reRustEmitCall.MatchString(lines[j]) {
				hasEmit = true
			}
			parenDepth += strings.Count(lines[j], "(") - strings.Count(lines[j], ")")
			spawnEnd = j
			if parenDepth <= 0 {
				break
			}
		}
		if hasEmit && spawnEnd+1 <= blk.EndLine && reRustFallibleCall.MatchString(strings.Join(lines[spawnEnd+1:blk.EndLine+1], "\n")) {
			col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, i+1, ConfidenceMedium,
				fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): async tokio::spawn emit precedes fallible call in %s",
					RuleIDAsyncEmitBeforeFallibleCall, blk.Name),
				rawLines[i], suggestedAsyncEmitContract)
			return
		}
	}
}

func scanTSTransportRules(col *ruleCollector, relPath, stripped string, lines, rawLines []string) {
	hasAsyncEmitHint := strings.Contains(stripped, "void ") ||
		scanutil.ContainsAnyFoldASCII(stripped, "producer", "publisher", "kafka", "nats", "broker", "queue", "emitter")
	hasCtxHint := scanutil.ContainsAny(stripped, "kafkajs", "eachBatch", "eachMessage", "commitOffsets", "resolveOffset")
	if !hasAsyncEmitHint && !hasCtxHint {
		return
	}
	hasTransportCtx := hasCtxHint && reTSTransportCtx.MatchString(stripped)
	hasVoidOrUnawaited := hasAsyncEmitHint && (reTSVoidEmit.MatchString(stripped) || reTSUnawaitedEmit.MatchString(stripped))
	if !hasTransportCtx && !hasVoidOrUnawaited {
		return
	}
	hasRewind := hasTransportCtx && reTSRewindCall.MatchString(stripped)
	hasPause := hasTransportCtx && reTSPauseCall.MatchString(stripped)
	hasInPlaceRetry := hasPause && scanutil.HasBraceLoopMatching(lines, nil, []string{"loop", "while ", "for "}, reTSRetryLoopHint)

	var blocks []scanutil.FuncBlock
	for _, b := range scanutil.ExtractBraceBlocks(lines, nil, reTSFuncBlockStart) {
		if !reTSControlKw.MatchString(b.Name) {
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 && len(lines) > 0 {
		blocks = []scanutil.FuncBlock{{Name: "module", StartLine: 0, EndLine: len(lines) - 1}}
	}

	for _, blk := range blocks {
		if hasTransportCtx && !hasRewind && !(hasPause && hasInPlaceRetry) {
			scanTextBlockCommitHazard(col, relPath, blk, lines, rawLines, tsCommitSpec)
		}
		if hasVoidOrUnawaited {
			scanTSBlockAsyncEmit(col, relPath, blk, lines, rawLines)
		}
	}
	if hasTransportCtx && !isTSTestPath(relPath) {
		emitBatchFramingSuggestion(col, relPath, lines, rawLines, nil, reTSKafkaBatch)
	}
}

func scanTSBlockAsyncEmit(col *ruleCollector, relPath string, blk scanutil.FuncBlock, lines, rawLines []string) {
	for i := blk.StartLine; i <= blk.EndLine; i++ {
		l := lines[i]
		isVoid := reTSVoidEmit.MatchString(l)
		isUnawaited := !strings.Contains(l, "await ") && !strings.Contains(l, "return ") && reTSUnawaitedEmit.MatchString(l)
		if !isVoid && !isUnawaited {
			continue
		}
		for k := i + 1; k <= blk.EndLine; k++ {
			if reTSFallibleCall.MatchString(lines[k]) {
				col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): fire-and-forget emit precedes fallible call in %s",
						RuleIDAsyncEmitBeforeFallibleCall, blk.Name),
					rawLines[i], suggestedAsyncEmitContract)
				return
			}
		}
	}
}

func scanPythonTransportRules(col *ruleCollector, relPath, src string, rawLines []string) {
	if !scanutil.ContainsAny(src, "kafka", "Kafka", "TopicPartition", "store_offsets", "getmany") {
		return
	}
	codeLines := make([]string, len(rawLines))
	for i, orig := range rawLines {
		codeLines[i] = scanutil.StripHashComment(orig)
	}
	joined := strings.Join(codeLines, "\n")
	if !rePyTransportCtx.MatchString(joined) {
		return
	}
	hasRewind := rePyRewindCall.MatchString(joined)
	hasPause := rePyPauseCall.MatchString(joined)
	hasInPlaceRetry := hasPause && scanutil.HasIndentLoopMatching(codeLines, []string{"while ", "for ", "async for "}, rePyRetryLoopHint)
	if !isPythonTestPath(relPath) {
		emitBatchFramingSuggestion(col, relPath, codeLines, rawLines, nil, rePyKafkaBatch)
	}
	if hasRewind || (hasPause && hasInPlaceRetry) {
		return
	}

	blocks := scanutil.ExtractIndentBlocks(codeLines, rePyDefStart)
	if len(blocks) == 0 && len(codeLines) > 0 {
		blocks = []scanutil.FuncBlock{{Name: "module", StartLine: 0, EndLine: len(codeLines) - 1}}
	}
	for _, blk := range blocks {
		scanTextBlockCommitHazard(col, relPath, blk, codeLines, rawLines, pyCommitSpec)
	}
}
