package contract

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

// LinkOptions configures cross-service contract piping from Producer A to Consumer B.
type LinkOptions struct {
	ProducerCapsule    string
	ProducerNew        string
	ProducerOld        string
	ConsumerBin        string
	SinkPatterns       []string
	ConsumerSource     string
	ConsumerInvariants string
	OutCapsule         string
	Now                time.Time

	// Optional replay hooks for testing; when nil, replay.RunHostWith is used.
	ProducerNewRun ReplayFunc
	ProducerOldRun ReplayFunc
	ConsumerRun    ReplayFunc
}

// PipedMessage describes one producer Output record extracted and mapped to a
// consumer Input record in the piped capsule.
type PipedMessage struct {
	ConsumerSeq    uint64 `json:"consumer_seq"`
	ProducerSeq    uint64 `json:"producer_seq"`
	ProducerStep   int    `json:"producer_step"`
	OutputIndex    int    `json:"output_index"`
	Sink           string `json:"sink"`
	Source         string `json:"source"`
	PayloadPreview string `json:"payload_preview,omitempty"`
}

// LinkBreak identifies the producer step, sink, and consumer failure when a
// cross-service contract breaks.
type LinkBreak struct {
	ProducerSeq    uint64 `json:"producer_seq"`
	ProducerStep   int    `json:"producer_step"`
	Sink           string `json:"sink"`
	ConsumerSeq    uint64 `json:"consumer_seq"`
	ConsumerStatus string `json:"consumer_status"`
	Invariant      string `json:"invariant,omitempty"`
	Detail         string `json:"detail"`
	PayloadPreview string `json:"payload_preview,omitempty"`
}

// LinkReport is the outcome of `kavach contract link`.
type LinkReport struct {
	Verdict            string         `json:"verdict"`
	Passed             bool           `json:"passed"`
	Detail             string         `json:"detail,omitempty"`
	ProducerCapsule    string         `json:"producer_capsule"`
	ProducerService    string         `json:"producer_service,omitempty"`
	ProducerOld        string         `json:"producer_old,omitempty"`
	ProducerNew        string         `json:"producer_new"`
	SinkPatterns       []string       `json:"sink_patterns"`
	ConsumerBin        string         `json:"consumer_bin"`
	ConsumerSource     string         `json:"consumer_source,omitempty"`
	OutCapsule         string         `json:"out_capsule,omitempty"`
	MatchedOutputs     int            `json:"matched_outputs"`
	ConsumerVerdict    string         `json:"consumer_verdict,omitempty"`
	ConsumerInvariants []string       `json:"consumer_invariants,omitempty"`
	Piped              []PipedMessage `json:"piped,omitempty"`
	Break              *LinkBreak     `json:"break,omitempty"`
	Warnings           []string       `json:"warnings,omitempty"`
}

// MatchSink reports whether sink matches a glob pattern (* and ?).
// Unlike filepath.Match, * crosses '/' and ':' so patterns such as
// "http:*", "webhook:*", and "kafka:*" match URLs and topic paths.
func MatchSink(pattern, sink string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return false
	}
	return wildcardMatch(p, sink)
}

func matchAnySink(patterns []string, sink string) bool {
	for _, p := range patterns {
		if MatchSink(p, sink) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// Link replays Producer A's PR binary on ProducerCapsule, extracts emitted
// Output records matching SinkPatterns, builds a valid consumer .kavach capsule
// preserving causal order, and replays it against Consumer B.
func Link(opts LinkOptions) (*LinkReport, error) {
	if strings.TrimSpace(opts.ProducerCapsule) == "" {
		return nil, errors.New("producer capsule is required")
	}
	if strings.TrimSpace(opts.ProducerNew) == "" && opts.ProducerNewRun == nil {
		return nil, errors.New("producer new command is required")
	}
	if strings.TrimSpace(opts.ConsumerBin) == "" && opts.ConsumerRun == nil {
		return nil, errors.New("consumer host command is required")
	}
	var patterns []string
	for _, p := range opts.SinkPatterns {
		if t := strings.TrimSpace(p); t != "" {
			patterns = append(patterns, t)
		}
	}
	if len(patterns) == 0 {
		return nil, errors.New("at least one sink pattern is required")
	}

	prodJournal, err := journal.ReadFile(opts.ProducerCapsule)
	if err != nil {
		return nil, fmt.Errorf("producer capsule: %w", err)
	}

	rep := &LinkReport{
		ProducerCapsule: opts.ProducerCapsule,
		ProducerService: prodJournal.Header.Meta.Service,
		ProducerNew:     opts.ProducerNew,
		SinkPatterns:    patterns,
		ConsumerBin:     opts.ConsumerBin,
		ConsumerSource:  opts.ConsumerSource,
		OutCapsule:      opts.OutCapsule,
		Piped:           []PipedMessage{},
	}

	allProdInputs := make(map[uint64]bool)
	for _, r := range prodJournal.Records {
		if r.Type == journal.TypeInput {
			allProdInputs[r.Seq] = true
		}
	}

	prodOpts := replay.Options{Features: allProdInputs}
	if !opts.Now.IsZero() {
		nowVal := opts.Now.UTC()
		prodOpts.Now = func() time.Time { return nowVal }
	}

	runProdNew := opts.ProducerNewRun
	if runProdNew == nil {
		cmd := opts.ProducerNew
		runProdNew = func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunHostWith(j, cmd, o)
		}
	}

	prodRes, err := runProdNew(prodJournal, prodOpts)
	if err != nil {
		return nil, fmt.Errorf("producer new: %w", err)
	}

	var oldMatched []PipedMessage
	if strings.TrimSpace(opts.ProducerOld) != "" || opts.ProducerOldRun != nil {
		runProdOld := opts.ProducerOldRun
		if runProdOld == nil {
			cmd := opts.ProducerOld
			runProdOld = func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
				return replay.RunHostWith(j, cmd, o)
			}
		}
		oldRes, err := runProdOld(prodJournal, prodOpts)
		if err != nil {
			return nil, fmt.Errorf("producer old: %w", err)
		}
		rep.ProducerOld = oldRes.String()
		if oldRes.Passed() {
			oldMatched, _ = buildConsumerStream(oldRes, patterns, opts.ConsumerSource)
		}
	}

	if !prodRes.Passed() {
		rep.Verdict = prodRes.String()
		rep.Passed = false
		rep.Detail = fmt.Sprintf("producer build failed (%s): %s", prodRes.String(), prodRes.Detail)
		return rep, nil
	}

	piped, consumerRecords := buildConsumerStream(prodRes, patterns, opts.ConsumerSource)
	rep.Piped = piped
	rep.MatchedOutputs = len(piped)

	consService := "consumer"
	if prodJournal.Header.Meta.Service != "" {
		consService = prodJournal.Header.Meta.Service + "-consumer"
	}
	consMeta := journal.Meta{
		Service:     consService,
		Start:       journal.StartGenesis,
		Compression: journal.CompressionNone,
		Producer:    "kavach-contract-link",
		RecordedAt:  prodJournal.Header.Meta.RecordedAt,
	}

	if opts.OutCapsule != "" {
		if dir := filepath.Dir(opts.OutCapsule); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("out capsule dir: %w", err)
			}
		}
		if err := journal.WriteFile(opts.OutCapsule, consMeta, consumerRecords); err != nil {
			return nil, fmt.Errorf("write out capsule: %w", err)
		}
	}

	if len(piped) == 0 {
		if len(oldMatched) > 0 {
			first := oldMatched[0]
			rep.Verdict = fmt.Sprintf("cross_service_break@%d", first.ProducerSeq)
			rep.Passed = false
			rep.Detail = fmt.Sprintf("producer step seq %d (step %d) -> sink %s -> producer-new emitted 0 matching outputs (old build emitted %d)",
				first.ProducerSeq, first.ProducerStep, first.Sink, len(oldMatched))
			rep.Break = &LinkBreak{
				ProducerSeq:    first.ProducerSeq,
				ProducerStep:   first.ProducerStep,
				Sink:           first.Sink,
				ConsumerStatus: "dropped_output",
				Detail:         rep.Detail,
			}
			return rep, nil
		}
		rep.Verdict = "pass"
		rep.Passed = true
		rep.ConsumerVerdict = "skipped (0 matched outputs)"
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("no producer outputs matched sink pattern %q", strings.Join(patterns, ", ")))
		return rep, nil
	}

	consumerJournal := &journal.Journal{
		Header:  journal.Header{Major: journal.Major, Minor: journal.Minor, Meta: consMeta},
		Records: consumerRecords,
	}

	consFeatures := make(map[uint64]bool, len(piped))
	for _, pm := range piped {
		consFeatures[pm.ConsumerSeq] = true
	}
	invPath := strings.TrimSpace(opts.ConsumerInvariants)
	if strings.EqualFold(invPath, "none") || strings.EqualFold(invPath, "off") {
		invPath = ""
	}
	consOpts := replay.Options{
		Features:       consFeatures,
		InvariantsPath: invPath,
	}
	if !opts.Now.IsZero() {
		nowVal := opts.Now.UTC()
		consOpts.Now = func() time.Time { return nowVal }
	}

	runCons := opts.ConsumerRun
	if runCons == nil {
		cmd := opts.ConsumerBin
		runCons = func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunHostWith(j, cmd, o)
		}
	}

	consRes, err := runCons(consumerJournal, consOpts)
	if err != nil {
		return nil, fmt.Errorf("consumer: %w", err)
	}
	rep.ConsumerVerdict = consRes.String()
	rep.ConsumerInvariants = consRes.Invariants

	if consRes.Passed() {
		rep.Verdict = "pass"
		rep.Passed = true
		return rep, nil
	}

	pm := findPipedMessage(piped, consRes.Seq)
	consSeq := pm.ConsumerSeq
	if consRes.Seq != nil && *consRes.Seq != 0 {
		consSeq = *consRes.Seq
	}
	rep.Verdict = fmt.Sprintf("cross_service_break@%d", pm.ProducerSeq)
	rep.Passed = false
	rep.Detail = fmt.Sprintf("producer step seq %d (step %d) -> sink %s (consumer input seq %d) -> %s: %s",
		pm.ProducerSeq, pm.ProducerStep, pm.Sink, consSeq, consRes.String(), consRes.Detail)
	rep.Break = &LinkBreak{
		ProducerSeq:    pm.ProducerSeq,
		ProducerStep:   pm.ProducerStep,
		Sink:           pm.Sink,
		ConsumerSeq:    consSeq,
		ConsumerStatus: consRes.String(),
		Invariant:      consRes.Invariant,
		Detail:         consRes.Detail,
		PayloadPreview: pm.PayloadPreview,
	}
	return rep, nil
}

func buildConsumerStream(prodRes *replay.Result, patterns []string, sourceOverride string) ([]PipedMessage, []journal.Record) {
	records := []journal.Record{
		{
			Seq:   0,
			Type:  journal.TypeEnvironment,
			Flags: journal.FlagCritical,
			Facts: []journal.Fact{},
		},
	}
	var piped []PipedMessage
	nextSeq := uint64(1)
	for stepIdx, st := range prodRes.Steps {
		for outIdx, out := range st.Outputs {
			if !matchAnySink(patterns, out.Sink) {
				continue
			}
			src := strings.TrimSpace(sourceOverride)
			if src == "" {
				src = out.Sink
			}
			if src == "" {
				src = "contract-link"
			}
			pos := fmt.Sprintf("producer_step=%d;producer_seq=%d;output=%d;sink=%s", stepIdx+1, st.Seq, outIdx, out.Sink)
			dataCopy := append([]byte(nil), out.Data...)
			records = append(records, journal.Record{
				Seq:      nextSeq,
				Type:     journal.TypeInput,
				Source:   src,
				Position: pos,
				Data:     dataCopy,
			})
			piped = append(piped, PipedMessage{
				ConsumerSeq:    nextSeq,
				ProducerSeq:    st.Seq,
				ProducerStep:   stepIdx + 1,
				OutputIndex:    outIdx,
				Sink:           out.Sink,
				Source:         src,
				PayloadPreview: previewPayload(dataCopy, 200),
			})
			nextSeq++
		}
	}
	return piped, records
}

func findPipedMessage(piped []PipedMessage, seq *uint64) PipedMessage {
	if seq != nil && *seq != 0 {
		for _, pm := range piped {
			if pm.ConsumerSeq == *seq {
				return pm
			}
		}
	}
	if len(piped) > 0 {
		return piped[len(piped)-1]
	}
	return PipedMessage{}
}

func previewPayload(b []byte, limit int) string {
	if len(b) == 0 {
		return ""
	}
	trunc := limit > 0 && len(b) > limit
	if trunc {
		b = b[:limit]
	}
	var s string
	if utf8.Valid(b) {
		s = string(b)
	} else {
		s = fmt.Sprintf("%x", b)
	}
	if trunc {
		s += "..."
	}
	return s
}
