package replay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/journal"
)

// CoverageMode selects how subprocess block coverage is collected and parsed.
type CoverageMode string

const (
	// CoverageModeGo collects Go coverage via GOCOVERDIR and `go tool covdata`.
	CoverageModeGo CoverageMode = "go"
	// CoverageModeNode collects Node >= 22 coverage via NODE_V8_COVERAGE.
	CoverageModeNode CoverageMode = "node"
	// CoverageModeAuto enables both Go and Node coverage env vars and detects
	// the active runtime from the files written by the host process.
	CoverageModeAuto CoverageMode = "auto"
)

// CoverageProfile holds per-block execution counts from a single replay run.
type CoverageProfile struct {
	Mode   CoverageMode
	Blocks map[string]uint32

	nodeRanges map[nodeFuncKey][]v8RangeRecord
}

// UncoveredFunc summarizes uncovered basic blocks grouped by function.
type UncoveredFunc struct {
	File   string `json:"file"`
	Func   string `json:"func"`
	Line   int    `json:"line"`
	Blocks int    `json:"uncovered_blocks"`
}

// CoverageSummary summarizes cumulative block coverage across all profiles
// recorded by a CoverageCollector.
type CoverageSummary struct {
	Mode          CoverageMode `json:"mode"`
	BlocksTotal   int          `json:"blocks_total"`
	BlocksCovered int          `json:"blocks_covered"`
	Pct           float64      `json:"pct"`
}

// CoverageCollector collects per-run subprocess coverage without SDK changes
// and tracks cumulative block novelty and uncovered handlers across runs.
type CoverageCollector struct {
	mode    CoverageMode
	workDir string
	nextRun atomic.Uint64

	mu              sync.Mutex
	detectedMode    CoverageMode
	seen            map[string]bool
	covered         map[string]bool
	goMetaSeen      map[string]bool
	goFuncs         map[string][]goFuncInfo
	nodeCovered     map[nodeFuncKey][]interval
	nodeMeta        map[string]nodeBlockInfo
	warnings        []string
	warnSet         map[string]bool
	hasEmptyWarning bool
}

type goFuncInfo struct {
	name string
	line int
}

type nodeFuncKey struct {
	url      string
	funcName string
	fnStart  int
}

type v8RangeRecord struct {
	blockID string
	start   int
	end     int
	count   int64
}

type nodeBlockInfo struct {
	funcKey nodeFuncKey
	start   int
	end     int
}

type interval struct {
	start int
	end   int
}

// NewCoverageCollector creates a collector writing per-run coverage outputs
// under workDir using mode ("go", "node", or "auto").
func NewCoverageCollector(mode CoverageMode, workDir string) (*CoverageCollector, error) {
	norm := CoverageMode(strings.ToLower(strings.TrimSpace(string(mode))))
	if norm == "" {
		norm = CoverageModeAuto
	}
	switch norm {
	case CoverageModeGo, CoverageModeNode, CoverageModeAuto:
	default:
		return nil, fmt.Errorf("kavach coverage: unsupported mode %q (want go, node, or auto)", mode)
	}
	if workDir == "" {
		var err error
		workDir, err = os.MkdirTemp("", "kavach-cover-*")
		if err != nil {
			return nil, fmt.Errorf("kavach coverage: create temp work dir: %w", err)
		}
	} else if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("kavach coverage: create work dir %s: %w", workDir, err)
	}
	return &CoverageCollector{
		mode:        norm,
		workDir:     workDir,
		seen:        map[string]bool{},
		covered:     map[string]bool{},
		goMetaSeen:  map[string]bool{},
		goFuncs:     map[string][]goFuncInfo{},
		nodeCovered: map[nodeFuncKey][]interval{},
		nodeMeta:    map[string]nodeBlockInfo{},
		warnSet:     map[string]bool{},
	}, nil
}

// ReplayFunc returns a ReplayFunc that launches a fresh host process on every
// invocation (never reusing pooled hosts) so coverage counters flush on clean
// exit, and attaches the parsed CoverageProfile to Result.Coverage.
func (c *CoverageCollector) ReplayFunc(command string, opts Options) ReplayFunc {
	return func(j *journal.Journal) (*Result, error) {
		if c.mode == CoverageModeGo {
			if _, err := exec.LookPath("go"); err != nil {
				return nil, fmt.Errorf("kavach coverage: go executable not found on PATH: %w", err)
			}
		}
		runID := c.nextRun.Add(1)
		runDir := filepath.Join(c.workDir, fmt.Sprintf("run-%d", runID))
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			return nil, fmt.Errorf("kavach coverage: create run dir: %w", err)
		}
		defer os.RemoveAll(runDir)

		var extraEnv []string
		switch c.mode {
		case CoverageModeGo:
			extraEnv = []string{"GOCOVERDIR=" + runDir}
		case CoverageModeNode:
			extraEnv = []string{"NODE_V8_COVERAGE=" + runDir}
		case CoverageModeAuto:
			extraEnv = []string{"GOCOVERDIR=" + runDir, "NODE_V8_COVERAGE=" + runDir}
		}

		res, err := runHostWithEnv(j, command, opts, extraEnv)
		if err != nil {
			return nil, err
		}
		prof, err := c.collectRunDir(runDir)
		if err != nil {
			return nil, err
		}
		res.Coverage = prof
		return res, nil
	}
}

// Novelty counts blocks in p hit for the first time and records p's covered
// and uncovered blocks in the collector. Missing or empty profiles return 0
// and surface a warning without failing.
func (c *CoverageCollector) Novelty(p *CoverageProfile) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if p == nil || len(p.Blocks) == 0 {
		if !c.hasEmptyWarning {
			c.addWarningLocked("missing or empty coverage output")
			c.hasEmptyWarning = true
		}
		return 0
	}

	if c.mode == CoverageModeAuto && c.detectedMode == "" && p.Mode != "" && p.Mode != CoverageModeAuto {
		c.detectedMode = p.Mode
	}

	var pNodeMeta map[string]nodeBlockInfo
	if len(p.nodeRanges) > 0 {
		pNodeMeta = make(map[string]nodeBlockInfo, len(p.Blocks))
		for fk, ranges := range p.nodeRanges {
			for _, r := range ranges {
				info := nodeBlockInfo{
					funcKey: fk,
					start:   r.start,
					end:     r.end,
				}
				pNodeMeta[r.blockID] = info
				c.nodeMeta[r.blockID] = info
			}
		}
	}

	novel := 0
	for id, hits := range p.Blocks {
		if !c.seen[id] && hits == 0 && pNodeMeta != nil {
			if meta, ok := pNodeMeta[id]; ok && intervalCoveredBy(c.nodeCovered[meta.funcKey], meta.start, meta.end) {
				c.seen[id] = true
				c.covered[id] = true
				continue
			}
		}
		c.seen[id] = true
		if hits > 0 && !c.covered[id] {
			c.covered[id] = true
			novel++
		}
	}

	if len(p.nodeRanges) > 0 {
		for fk, ranges := range p.nodeRanges {
			runSegs := v8CoveredIntervals(ranges)
			if len(runSegs) > 0 {
				c.nodeCovered[fk] = mergeIntervals(append(c.nodeCovered[fk], runSegs...))
			}
		}
		for id := range c.seen {
			if c.covered[id] {
				continue
			}
			meta, ok := c.nodeMeta[id]
			if !ok {
				continue
			}
			if intervalCoveredBy(c.nodeCovered[meta.funcKey], meta.start, meta.end) {
				c.covered[id] = true
				novel++
			}
		}
	}

	return novel
}

// Uncovered returns functions with at least one uncovered block across all
// recorded runs, sorted descending by uncovered block count (then deterministically
// by file, line, and function name). A limit <= 0 returns all entries.
func (c *CoverageCollector) Uncovered(limit int) []UncoveredFunc {
	c.mu.Lock()
	defer c.mu.Unlock()

	type groupKey struct {
		file     string
		funcName string
		line     int
		fnStart  int
		isNode   bool
	}
	counts := map[groupKey]int{}
	minGoLine := map[string]int{}
	srcCache := map[string][]byte{}
	srcAttempted := map[string]bool{}

	readCached := func(filePath string) []byte {
		if srcAttempted[filePath] {
			return srcCache[filePath]
		}
		srcAttempted[filePath] = true
		if filePath == "" {
			return nil
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		srcCache[filePath] = data
		return data
	}

	// Precompute fallback Go function info from readable source files when
	// covdata func was not available (e.g., pure textfmt unit tests).
	goFallbackFuncs := map[string][]goFuncInfo{}

	for id := range c.seen {
		if c.covered[id] {
			continue
		}

		// Check Node V8 block format first (either via recorded nodeMeta or ID syntax).
		if meta, ok := c.nodeMeta[id]; ok {
			filePath := fileURLToPath(meta.funcKey.url)
			fnName := meta.funcKey.funcName
			if fnName == "" {
				fnName = "(anonymous)"
			}
			line := 0
			if src := readCached(filePath); src != nil {
				line = offsetToLine(src, meta.funcKey.fnStart)
			}
			counts[groupKey{
				file:     filePath,
				funcName: fnName,
				line:     line,
				fnStart:  meta.funcKey.fnStart,
				isNode:   true,
			}]++
			continue
		}
		if rawURL, fnName, startOff, _, ok := parseNodeBlockID(id); ok {
			filePath := fileURLToPath(rawURL)
			dispName := fnName
			if dispName == "" {
				dispName = "(anonymous)"
			}
			line := 0
			if src := readCached(filePath); src != nil {
				line = offsetToLine(src, startOff)
			}
			// Group synthetic Node blocks without nodeMeta by (file, funcName);
			// keep the earliest line observed for that function.
			gk := groupKey{file: filePath, funcName: dispName, isNode: true}
			if _, exists := counts[gk]; !exists {
				minGoLine[filePath+"\x00"+dispName] = line
			} else if line > 0 {
				cur := minGoLine[filePath+"\x00"+dispName]
				if cur == 0 || line < cur {
					minGoLine[filePath+"\x00"+dispName] = line
				}
			}
			counts[gk]++
			continue
		}

		// Check Go textfmt block format: file:startLine.startCol,endLine.endCol
		if file, startLine, ok := parseGoBlockID(id); ok {
			funcs := c.goFuncs[file]
			if len(funcs) == 0 {
				if cached, seenFallback := goFallbackFuncs[file]; seenFallback {
					funcs = cached
				} else {
					if src := readCached(file); src != nil {
						funcs = parseGoFuncsFromSource(file, src)
					}
					goFallbackFuncs[file] = funcs
				}
			}
			if gf, found := lookupGoFunc(funcs, startLine); found {
				counts[groupKey{file: file, funcName: gf.name, line: gf.line}]++
			} else {
				gk := groupKey{file: file, funcName: path.Base(file), line: -1}
				counts[gk]++
				if cur, ok := minGoLine[file]; !ok || startLine < cur {
					minGoLine[file] = startLine
				}
			}
			continue
		}

		// Fallback for arbitrary synthetic block IDs.
		counts[groupKey{funcName: id}]++
	}

	out := make([]UncoveredFunc, 0, len(counts))
	for gk, n := range counts {
		line := gk.line
		if gk.isNode && gk.fnStart == 0 && line == 0 {
			if l, ok := minGoLine[gk.file+"\x00"+gk.funcName]; ok {
				line = l
			}
		} else if !gk.isNode && line == -1 {
			line = minGoLine[gk.file]
		}
		out = append(out, UncoveredFunc{
			File:   gk.file,
			Func:   gk.funcName,
			Line:   line,
			Blocks: n,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Blocks != out[j].Blocks {
			return out[i].Blocks > out[j].Blocks
		}
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Func < out[j].Func
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Summary returns cumulative block counts and coverage percentage across all
// runs recorded by the collector.
func (c *CoverageCollector) Summary() CoverageSummary {
	c.mu.Lock()
	defer c.mu.Unlock()

	total := len(c.seen)
	covered := len(c.covered)
	pct := 0.0
	if total > 0 {
		pct = math.Round(float64(covered)*10000/float64(total)) / 100
	}
	return CoverageSummary{
		Mode:          c.currentModeLocked(),
		BlocksTotal:   total,
		BlocksCovered: covered,
		Pct:           pct,
	}
}

// Warnings returns deduplicated non-fatal coverage warnings encountered by
// the collector in order of first occurrence.
func (c *CoverageCollector) Warnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.warnings) == 0 {
		return nil
	}
	out := make([]string, len(c.warnings))
	copy(out, c.warnings)
	return out
}

func (c *CoverageCollector) currentModeLocked() CoverageMode {
	if c.mode == CoverageModeAuto && c.detectedMode != "" {
		return c.detectedMode
	}
	return c.mode
}

func (c *CoverageCollector) setDetectedMode(m CoverageMode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == CoverageModeAuto && c.detectedMode == "" {
		c.detectedMode = m
	}
}

func (c *CoverageCollector) addWarning(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addWarningLocked(msg)
}

func (c *CoverageCollector) addWarningLocked(msg string) {
	if msg == "" || c.warnSet[msg] {
		return
	}
	c.warnSet[msg] = true
	c.warnings = append(c.warnings, msg)
	if strings.Contains(msg, "missing") || strings.Contains(msg, "empty") {
		c.hasEmptyWarning = true
	}
}

func (c *CoverageCollector) collectRunDir(runDir string) (*CoverageProfile, error) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return nil, fmt.Errorf("kavach coverage: read run dir %s: %w", runDir, err)
	}
	var metaFiles, counterFiles, v8Files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "covmeta."):
			metaFiles = append(metaFiles, name)
		case strings.HasPrefix(name, "covcounters."):
			counterFiles = append(counterFiles, name)
		case strings.HasPrefix(name, "coverage-") && strings.HasSuffix(name, ".json"):
			v8Files = append(v8Files, name)
		}
	}

	mode := c.mode
	if mode == CoverageModeAuto {
		hasGo := len(metaFiles) > 0 || len(counterFiles) > 0
		hasNode := len(v8Files) > 0
		switch {
		case hasNode && !hasGo:
			mode = CoverageModeNode
		case hasGo && !hasNode:
			mode = CoverageModeGo
		case hasGo && hasNode:
			c.mu.Lock()
			det := c.detectedMode
			c.mu.Unlock()
			if det != "" {
				mode = det
			} else {
				mode = CoverageModeNode
			}
		default:
			c.addWarning("missing or empty coverage output: no Go or Node coverage files produced")
			c.mu.Lock()
			curMode := c.currentModeLocked()
			c.mu.Unlock()
			return &CoverageProfile{Mode: curMode, Blocks: map[string]uint32{}}, nil
		}
		c.setDetectedMode(mode)
	}

	switch mode {
	case CoverageModeGo:
		return c.collectGoRunDir(runDir, metaFiles, counterFiles)
	case CoverageModeNode:
		return c.collectNodeRunDir(runDir, v8Files)
	default:
		return nil, fmt.Errorf("kavach coverage: unsupported mode %q", mode)
	}
}

func (c *CoverageCollector) collectGoRunDir(runDir string, metaFiles, counterFiles []string) (*CoverageProfile, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("kavach coverage: go executable not found on PATH: %w", err)
	}
	if len(metaFiles) == 0 && len(counterFiles) == 0 {
		c.addWarning("missing or empty Go coverage output (ensure --bin is built with go build -cover)")
		return &CoverageProfile{Mode: CoverageModeGo, Blocks: map[string]uint32{}}, nil
	}
	if len(counterFiles) == 0 {
		c.addWarning("Go coverage counters missing (host process did not exit cleanly)")
	}

	profilePath := filepath.Join(runDir, "profile.txt")
	var stderr bytes.Buffer
	cmd := exec.Command(goBin, "tool", "covdata", "textfmt", "-i="+runDir, "-o="+profilePath)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kavach coverage: go tool covdata textfmt: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	data, err := os.ReadFile(profilePath)
	if err != nil {
		if os.IsNotExist(err) {
			c.addWarning("missing or empty Go coverage output")
			return &CoverageProfile{Mode: CoverageModeGo, Blocks: map[string]uint32{}}, nil
		}
		return nil, fmt.Errorf("kavach coverage: read textfmt output: %w", err)
	}
	prof, err := ParseGoTextfmt(data)
	if err != nil {
		return nil, err
	}
	if len(prof.Blocks) == 0 {
		c.addWarning("missing or empty Go coverage output after filtering")
	}

	metaKey := strings.Join(metaFiles, ",")
	c.mu.Lock()
	alreadyParsed := metaKey != "" && c.goMetaSeen[metaKey]
	c.mu.Unlock()
	if !alreadyParsed {
		funcCmd := exec.Command(goBin, "tool", "covdata", "func", "-i="+runDir)
		if out, err := funcCmd.Output(); err == nil {
			funcs := parseGoCovdataFunc(out)
			c.mu.Lock()
			for f, list := range funcs {
				c.goFuncs[f] = list
			}
			if metaKey != "" {
				c.goMetaSeen[metaKey] = true
			}
			c.mu.Unlock()
		}
	}

	return prof, nil
}

func (c *CoverageCollector) collectNodeRunDir(runDir string, v8Files []string) (*CoverageProfile, error) {
	if len(v8Files) == 0 {
		c.addWarning("missing or empty Node V8 coverage output (ensure --bin runs under Node >= 22)")
		return &CoverageProfile{Mode: CoverageModeNode, Blocks: map[string]uint32{}}, nil
	}
	merged := &CoverageProfile{
		Mode:       CoverageModeNode,
		Blocks:     map[string]uint32{},
		nodeRanges: map[nodeFuncKey][]v8RangeRecord{},
	}
	parsedAny := false
	for _, name := range v8Files {
		data, err := os.ReadFile(filepath.Join(runDir, name))
		if err != nil {
			c.addWarning(fmt.Sprintf("failed to read V8 coverage file %s: %v", name, err))
			continue
		}
		if err := parseV8CoverageInto(merged, data); err != nil {
			c.addWarning(fmt.Sprintf("failed to parse V8 coverage file %s: %v", name, err))
			continue
		}
		parsedAny = true
	}
	if !parsedAny || len(merged.Blocks) == 0 {
		c.addWarning("missing or empty Node V8 coverage output after filtering")
	}
	return merged, nil
}

// ParseGoTextfmt parses `go tool covdata textfmt` output into a CoverageProfile,
// excluding Kavach SDK packages, standard library packages, and vendor code.
func ParseGoTextfmt(data []byte) (*CoverageProfile, error) {
	prof := &CoverageProfile{
		Mode:   CoverageModeGo,
		Blocks: map[string]uint32{},
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	// Allow long lines for deeply nested file paths.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("kavach coverage: textfmt line %d: expected 3 fields, got %d", lineNo, len(fields))
		}
		blockID := fields[0]
		file, _, ok := parseGoBlockID(blockID)
		if !ok {
			return nil, fmt.Errorf("kavach coverage: textfmt line %d: invalid block id %q", lineNo, blockID)
		}
		if _, err := strconv.Atoi(fields[1]); err != nil {
			return nil, fmt.Errorf("kavach coverage: textfmt line %d: invalid statement count %q: %w", lineNo, fields[1], err)
		}
		if isExcludedGoFile(file) {
			continue
		}
		cnt, err := strconv.ParseUint(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("kavach coverage: textfmt line %d: invalid count %q: %w", lineNo, fields[2], err)
		}
		prof.Blocks[blockID] = addSaturateUint32(prof.Blocks[blockID], clampUint32(cnt))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("kavach coverage: scan textfmt: %w", err)
	}
	return prof, nil
}

type v8CoverageFile struct {
	Result []v8ScriptCoverage `json:"result"`
}

type v8ScriptCoverage struct {
	ScriptID  string               `json:"scriptId"`
	URL       string               `json:"url"`
	Functions []v8FunctionCoverage `json:"functions"`
}

type v8FunctionCoverage struct {
	FunctionName string            `json:"functionName"`
	Ranges       []v8CoverageRange `json:"ranges"`
	IsBlockCov   bool              `json:"isBlockCoverage"`
}

type v8CoverageRange struct {
	StartOffset int   `json:"startOffset"`
	EndOffset   int   `json:"endOffset"`
	Count       int64 `json:"count"`
}

// ParseV8Coverage parses a Node 22 NODE_V8_COVERAGE `coverage-*.json` document
// into a CoverageProfile, excluding node: internals, node_modules, and
// @kavachlabs packages.
func ParseV8Coverage(data []byte) (*CoverageProfile, error) {
	prof := &CoverageProfile{
		Mode:       CoverageModeNode,
		Blocks:     map[string]uint32{},
		nodeRanges: map[nodeFuncKey][]v8RangeRecord{},
	}
	if err := parseV8CoverageInto(prof, data); err != nil {
		return nil, err
	}
	return prof, nil
}

func parseV8CoverageInto(prof *CoverageProfile, data []byte) error {
	var doc v8CoverageFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("kavach coverage: parse V8 coverage JSON: %w", err)
	}
	if prof.Blocks == nil {
		prof.Blocks = map[string]uint32{}
	}
	if prof.nodeRanges == nil {
		prof.nodeRanges = map[nodeFuncKey][]v8RangeRecord{}
	}
	for _, script := range doc.Result {
		if isExcludedNodeURL(script.URL) {
			continue
		}
		for _, fn := range script.Functions {
			if len(fn.Ranges) == 0 {
				continue
			}
			fnStart := fn.Ranges[0].StartOffset
			for _, r := range fn.Ranges[1:] {
				if r.StartOffset < fnStart {
					fnStart = r.StartOffset
				}
			}
			fk := nodeFuncKey{
				url:      script.URL,
				funcName: fn.FunctionName,
				fnStart:  fnStart,
			}
			for _, r := range fn.Ranges {
				blockID := fmt.Sprintf("%s#%s@%d-%d", script.URL, fn.FunctionName, r.StartOffset, r.EndOffset)
				var cnt uint32
				if r.Count > 0 {
					cnt = clampUint32(uint64(r.Count))
				}
				prof.Blocks[blockID] = addSaturateUint32(prof.Blocks[blockID], cnt)
				prof.nodeRanges[fk] = append(prof.nodeRanges[fk], v8RangeRecord{
					blockID: blockID,
					start:   r.StartOffset,
					end:     r.EndOffset,
					count:   r.Count,
				})
			}
		}
	}
	return nil
}

func parseGoCovdataFunc(out []byte) map[string][]goFuncInfo {
	res := map[string][]goFuncInfo{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] == "total" {
			continue
		}
		loc := strings.TrimSuffix(fields[0], ":")
		colon := strings.LastIndexByte(loc, ':')
		if colon <= 0 || colon+1 >= len(loc) {
			continue
		}
		file := loc[:colon]
		if isExcludedGoFile(file) {
			continue
		}
		lineNum, err := strconv.Atoi(loc[colon+1:])
		if err != nil || lineNum <= 0 {
			continue
		}
		funcName := fields[1]
		res[file] = append(res[file], goFuncInfo{name: funcName, line: lineNum})
	}
	for file, list := range res {
		sort.Slice(list, func(i, j int) bool {
			if list[i].line != list[j].line {
				return list[i].line < list[j].line
			}
			return list[i].name < list[j].name
		})
		res[file] = list
	}
	return res
}

func parseGoFuncsFromSource(file string, src []byte) []goFuncInfo {
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return nil
	}
	var out []goFuncInfo
	for _, decl := range af.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		name := fd.Name.Name
		if fd.Recv != nil && len(fd.Recv.List) > 0 {
			recv := exprName(fd.Recv.List[0].Type)
			if recv != "" {
				name = recv + "." + name
			}
		}
		out = append(out, goFuncInfo{
			name: name,
			line: fset.Position(fd.Pos()).Line,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].name < out[j].name
	})
	return out
}

func exprName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return "*" + exprName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return exprName(t.X)
	case *ast.IndexListExpr:
		return exprName(t.X)
	default:
		return ""
	}
}

func lookupGoFunc(funcs []goFuncInfo, blockStartLine int) (goFuncInfo, bool) {
	if len(funcs) == 0 {
		return goFuncInfo{}, false
	}
	idx := sort.Search(len(funcs), func(i int) bool {
		return funcs[i].line > blockStartLine
	})
	if idx == 0 {
		return goFuncInfo{}, false
	}
	return funcs[idx-1], true
}

func parseGoBlockID(id string) (file string, startLine int, ok bool) {
	colon := strings.LastIndexByte(id, ':')
	if colon <= 0 || colon+1 >= len(id) {
		return "", 0, false
	}
	file = id[:colon]
	span := id[colon+1:]
	comma := strings.IndexByte(span, ',')
	if comma <= 0 || comma+1 >= len(span) {
		return "", 0, false
	}
	startPart := span[:comma]
	dot := strings.IndexByte(startPart, '.')
	if dot <= 0 || dot+1 >= len(startPart) {
		return "", 0, false
	}
	ln, err := strconv.Atoi(startPart[:dot])
	if err != nil || ln <= 0 {
		return "", 0, false
	}
	if _, err := strconv.Atoi(startPart[dot+1:]); err != nil {
		return "", 0, false
	}
	endPart := span[comma+1:]
	edot := strings.IndexByte(endPart, '.')
	if edot <= 0 || edot+1 >= len(endPart) {
		return "", 0, false
	}
	if _, err := strconv.Atoi(endPart[:edot]); err != nil {
		return "", 0, false
	}
	if _, err := strconv.Atoi(endPart[edot+1:]); err != nil {
		return "", 0, false
	}
	return file, ln, true
}

func parseNodeBlockID(id string) (rawURL, funcName string, startOff, endOff int, ok bool) {
	at := strings.LastIndexByte(id, '@')
	if at <= 0 || at+1 >= len(id) {
		return "", "", 0, 0, false
	}
	prefix := id[:at]
	hash := strings.IndexByte(prefix, '#')
	if hash <= 0 {
		return "", "", 0, 0, false
	}
	rawURL = prefix[:hash]
	funcName = prefix[hash+1:]
	sStr, eStr, hasDash := strings.Cut(id[at+1:], "-")
	if !hasDash {
		return "", "", 0, 0, false
	}
	s, err1 := strconv.Atoi(sStr)
	e, err2 := strconv.Atoi(eStr)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return "", "", 0, 0, false
	}
	return rawURL, funcName, s, e, true
}

var goStdlibRoots = map[string]bool{
	"archive":   true,
	"arena":     true,
	"bufio":     true,
	"builtin":   true,
	"bytes":     true,
	"cmp":       true,
	"compress":  true,
	"container": true,
	"context":   true,
	"crypto":    true,
	"database":  true,
	"debug":     true,
	"embed":     true,
	"encoding":  true,
	"errors":    true,
	"expvar":    true,
	"flag":      true,
	"fmt":       true,
	"go":        true,
	"hash":      true,
	"html":      true,
	"image":     true,
	"index":     true,
	"internal":  true,
	"io":        true,
	"iter":      true,
	"log":       true,
	"maps":      true,
	"math":      true,
	"mime":      true,
	"net":       true,
	"os":        true,
	"path":      true,
	"plugin":    true,
	"reflect":   true,
	"regexp":    true,
	"runtime":   true,
	"slices":    true,
	"sort":      true,
	"strconv":   true,
	"strings":   true,
	"structs":   true,
	"sync":      true,
	"syscall":   true,
	"testing":   true,
	"text":      true,
	"time":      true,
	"unicode":   true,
	"unique":    true,
	"unsafe":    true,
	"weak":      true,
}

func isExcludedGoFile(file string) bool {
	f := strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")
	if f == "" {
		return true
	}
	if strings.HasPrefix(f, "vendor/") || strings.Contains(f, "/vendor/") {
		return true
	}
	if strings.HasPrefix(f, "github.com/kavachlabs/") {
		if strings.HasPrefix(f, "github.com/kavachlabs/kavach/examples/") ||
			strings.HasPrefix(f, "github.com/kavachlabs/kavach/bench/") {
			return false
		}
		return true
	}
	if strings.HasPrefix(f, "/") || strings.HasPrefix(f, "./") || strings.HasPrefix(f, "../") {
		return false
	}
	pkgDir := path.Dir(f)
	if pkgDir == "." || pkgDir == "command-line-arguments" {
		return false
	}
	firstSeg := pkgDir
	if idx := strings.IndexByte(pkgDir, '/'); idx >= 0 {
		firstSeg = pkgDir[:idx]
	}
	return goStdlibRoots[firstSeg]
}

func isExcludedNodeURL(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	if u == "" || strings.HasPrefix(u, "node:") {
		return true
	}
	mapped := fileURLToPath(u)
	slash := filepath.ToSlash(mapped)
	if strings.Contains(slash, "/node_modules/") || strings.HasPrefix(slash, "node_modules/") {
		return true
	}
	if strings.Contains(slash, "/@kavachlabs/") ||
		strings.HasPrefix(slash, "@kavachlabs/") ||
		strings.Contains(u, "@kavachlabs/") ||
		strings.Contains(u, "@kavachlabs%2F") ||
		strings.Contains(u, "@kavachlabs%2f") {
		return true
	}
	if (strings.Contains(slash, "/sdk/typescript/") || strings.Contains(slash, "/sdk/kavach-ts/packages/")) &&
		!strings.Contains(slash, "/examples/") {
		return true
	}
	return false
}

func fileURLToPath(rawURL string) string {
	if !strings.HasPrefix(rawURL, "file://") {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "file" {
		return rawURL
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}

// offsetToLine converts a V8 UTF-16 code unit offset within src into a 1-based line number.
func offsetToLine(src []byte, offset int) int {
	if offset < 0 {
		return 0
	}
	line := 1
	utf16Pos := 0
	for len(src) > 0 {
		if utf16Pos >= offset {
			return line
		}
		r, size := utf8.DecodeRune(src)
		if r == '\n' {
			line++
		}
		if r >= 0x10000 {
			utf16Pos += 2
		} else {
			utf16Pos++
		}
		src = src[size:]
	}
	return line
}

func v8CoveredIntervals(ranges []v8RangeRecord) []interval {
	if len(ranges) == 0 {
		return nil
	}
	ptSet := make(map[int]bool, len(ranges)*2)
	for _, r := range ranges {
		if r.end > r.start {
			ptSet[r.start] = true
			ptSet[r.end] = true
		}
	}
	if len(ptSet) < 2 {
		return nil
	}
	pts := make([]int, 0, len(ptSet))
	for pt := range ptSet {
		pts = append(pts, pt)
	}
	sort.Ints(pts)

	var out []interval
	for i := 0; i+1 < len(pts); i++ {
		a, b := pts[i], pts[i+1]
		if b <= a {
			continue
		}
		bestLen := -1
		var bestCount int64
		for _, r := range ranges {
			if r.start <= a && b <= r.end {
				rlen := r.end - r.start
				if bestLen < 0 || rlen < bestLen {
					bestLen = rlen
					bestCount = r.count
				}
			}
		}
		if bestLen >= 0 && bestCount > 0 {
			if n := len(out); n > 0 && out[n-1].end == a {
				out[n-1].end = b
			} else {
				out = append(out, interval{start: a, end: b})
			}
		}
	}
	return out
}

func mergeIntervals(segs []interval) []interval {
	if len(segs) <= 1 {
		return segs
	}
	sort.Slice(segs, func(i, j int) bool {
		if segs[i].start != segs[j].start {
			return segs[i].start < segs[j].start
		}
		return segs[i].end < segs[j].end
	})
	out := make([]interval, 0, len(segs))
	cur := segs[0]
	for _, s := range segs[1:] {
		if s.start <= cur.end {
			if s.end > cur.end {
				cur.end = s.end
			}
			continue
		}
		out = append(out, cur)
		cur = s
	}
	return append(out, cur)
}

func intervalCoveredBy(segs []interval, start, end int) bool {
	if end <= start || len(segs) == 0 {
		return false
	}
	idx := sort.Search(len(segs), func(i int) bool {
		return segs[i].start > start
	})
	if idx == 0 {
		return false
	}
	seg := segs[idx-1]
	return seg.start <= start && end <= seg.end
}

// PatchBranch describes an AST branch (if/else/case/match arm) modified by a PR
// diff that must receive >= 1 runtime hit during verification.
type PatchBranch struct {
	File      string `json:"file"`
	FuncName  string `json:"func_name,omitempty"`
	Kind      string `json:"kind,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// UncoveredPatchBranch reports an edited AST branch that recorded 0 runtime hits.
type UncoveredPatchBranch struct {
	File      string `json:"file"`
	FuncName  string `json:"func_name,omitempty"`
	Kind      string `json:"kind,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// CheckPatchBranches verifies that every edited AST branch in `branches` was
// executed at least once across the profiles recorded in `c`. Any edited branch
// with zero covered basic blocks overlapping [StartLine, EndLine] is returned
// so VerifyWith can refuse StatusFixed with StatusUncoveredPatchBranch.
func (c *CoverageCollector) CheckPatchBranches(branches []PatchBranch) []UncoveredPatchBranch {
	if c == nil || len(branches) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	type lineSpan struct {
		start int
		end   int
	}
	coveredByFile := map[string][]lineSpan{}
	for id, hit := range c.covered {
		if !hit {
			continue
		}
		if file, sLine, eLine, ok := parseGoBlockSpan(id); ok {
			nf := filepath.ToSlash(file)
			coveredByFile[nf] = append(coveredByFile[nf], lineSpan{start: sLine, end: eLine})
			continue
		}
		if meta, ok := c.nodeMeta[id]; ok {
			fp := filepath.ToSlash(fileURLToPath(meta.funcKey.url))
			if src, err := os.ReadFile(fp); err == nil {
				sLine := offsetToLine(src, meta.start)
				eLine := offsetToLine(src, meta.end)
				if eLine < sLine {
					eLine = sLine
				}
				coveredByFile[fp] = append(coveredByFile[fp], lineSpan{start: sLine, end: eLine})
			}
		}
	}

	var uncovered []UncoveredPatchBranch
	for _, br := range branches {
		nf := filepath.ToSlash(strings.TrimPrefix(br.File, "./"))
		end := br.EndLine
		if end < br.StartLine {
			end = br.StartLine
		}
		hit := false
		for covFile, spans := range coveredByFile {
			if covFile != nf && !strings.HasSuffix(covFile, "/"+nf) && !strings.HasSuffix(nf, "/"+covFile) {
				continue
			}
			for _, sp := range spans {
				if sp.end >= br.StartLine && sp.start <= end {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if !hit {
			uncovered = append(uncovered, UncoveredPatchBranch{
				File:      br.File,
				FuncName:  br.FuncName,
				Kind:      br.Kind,
				StartLine: br.StartLine,
				EndLine:   end,
			})
		}
	}
	return uncovered
}

func parseGoBlockSpan(id string) (file string, startLine, endLine int, ok bool) {
	colon := strings.LastIndexByte(id, ':')
	if colon <= 0 || colon >= len(id)-1 {
		return "", 0, 0, false
	}
	file = id[:colon]
	span := id[colon+1:]
	comma := strings.IndexByte(span, ',')
	if comma <= 0 || comma >= len(span)-1 {
		f, sl, ok2 := parseGoBlockID(id)
		return f, sl, sl, ok2
	}
	left, right := span[:comma], span[comma+1:]
	if dot := strings.IndexByte(left, '.'); dot > 0 {
		left = left[:dot]
	}
	if dot := strings.IndexByte(right, '.'); dot > 0 {
		right = right[:dot]
	}
	sl, err1 := strconv.Atoi(left)
	el, err2 := strconv.Atoi(right)
	if err1 != nil || err2 != nil || sl <= 0 {
		return "", 0, 0, false
	}
	if el < sl {
		el = sl
	}
	return file, sl, el, true
}

func clampUint32(v uint64) uint32 {
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func addSaturateUint32(a, b uint32) uint32 {
	sum := uint64(a) + uint64(b)
	if sum > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(sum)
}
