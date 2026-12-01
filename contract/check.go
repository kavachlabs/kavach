package contract

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

// ReplayFunc replays a journal against one build, with options.
type ReplayFunc func(j *journal.Journal, opts replay.Options) (*replay.Result, error)

// CheckOptions configure Check.
type CheckOptions struct {
	// Old replays the base build. It may be nil, which skips the baseline.
	Old ReplayFunc
	// New replays the build under test. It is required.
	New ReplayFunc
	// NoVariants skips the variants of the feature steps.
	NoVariants bool
	// Parallel is how many variants are replayed at once.
	Parallel int
	// Build names the build in rounds.jsonl, e.g. its host command.
	Build string
	// Now stamps the round (and drives deterministic clock-rot detection /
	// timestamp rebasing when non-zero). Zero means time.Now.
	Now time.Time
	// StrictEffectOrder upgrades any detected ReorderedEffects between the base
	// build (or recorded traffic) and the new build from a warning to a hard
	// failure (reordered_effects@N).
	StrictEffectOrder bool
	// RebaseTimestamps shifts recorded ISO-8601/RFC3339 and Unix timestamp
	// fields in JSON inputs and environment in-memory by
	// (now - journal.RecordedAt) before replay without modifying traffic.kavach.
	RebaseTimestamps bool
	// CausalOrderRules optionally supplies causal_order constraints to match
	// against ReorderedEffects (in addition to any KindCausalOrder rules loaded
	// from InvariantsPath, Invariants, or YAML InvariantSources).
	CausalOrderRules []replay.CausalOrderRule
	// InvariantsPath optionally loads declarative .kavach/invariants.yaml rules
	// (including causal_order rules) and forwards them into replay.Options.
	InvariantsPath string
	// Invariants supplies inline declarative invariant rules evaluated alongside
	// handler-declared invariants.
	Invariants []kconfig.InvariantRule
}

// VariantFailure is a variant of a feature step that the new build failed.
type VariantFailure struct {
	ID       int     `json:"id"`
	Kind     string  `json:"kind"` // the class of mutation: replay.KindField, ...
	Mutation string  `json:"mutation"`
	Feature  uint64  `json:"feature_seq"` // the feature input varied, as a seq of the variant
	Verdict  string  `json:"verdict"`
	Seq      *uint64 `json:"seq,omitempty"`
	Detail   string  `json:"detail,omitempty"`
	File     string  `json:"file,omitempty"`
	// Saved is the round's own copy of the variant, under rounds/<round>/,
	// next to the new build's replay of it (variant-NN.json).
	Saved string `json:"saved,omitempty"`
}

// KindCount counts the variants of one class of mutation. Candidates =
// Passed + Preexisting + the variant failures of that kind.
type KindCount struct {
	Candidates  int `json:"candidates"`
	Passed      int `json:"passed"`
	Preexisting int `json:"preexisting"`
}

// Report is the outcome of checking a build against a contract.
type Report struct {
	// Verdict is "pass", or the first problem: baseline_mismatch(V),
	// missing_invariant(X), regression@N, still_failing@N,
	// invariant_violated(X)@N, nondeterministic@N, variant_failed(K)@N,
	// unreached@N, unapproved or stale_lock.
	Verdict string `json:"verdict"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail,omitempty"`

	Lock     LockState `json:"lock"`
	Features []uint64  `json:"feature_steps"`
	// Baseline is the base build's replay of the traffic, which must be ok
	// with every feature step unreached.
	Baseline string `json:"baseline,omitempty"`
	// New is the new build's replay status.
	New               string          `json:"new"`
	Changed           []replay.Change `json:"changed"`
	Unreached         []uint64        `json:"unreached"`
	MissingInvariants []string        `json:"missing_invariants,omitempty"`
	// Invariants are the invariants the contract requires; Declared, those
	// the new build declares, in the order it checks them.
	Invariants []string `json:"invariants,omitempty"`
	Declared   []string `json:"declared,omitempty"`

	VariantCandidates int `json:"variant_candidates"`
	VariantsPassed    int `json:"variants_passed"`
	// VariantsPreexisting failed on the base build the same way, before the
	// feature input, and are not counted against the new build.
	VariantsPreexisting int              `json:"variants_preexisting"`
	VariantFailures     []VariantFailure `json:"variant_failures"`
	// VariantKinds counts the variants of each class of mutation.
	VariantKinds map[string]*KindCount `json:"variant_kinds,omitempty"`

	// ReorderedEffects lists steps where the new build inverted the relative
	// execution order of two or more mutating effects compared to the base build
	// (or recorded traffic when Old is nil).
	ReorderedEffects []replay.ReorderedEffect `json:"reordered_effects,omitempty"`
	// Warnings collects non-fatal diagnostic advisories (e.g. clock_rot_warning
	// and reordered_effects).
	Warnings []replay.Warning `json:"warnings,omitempty"`

	// Round is this check's number in rounds.jsonl. Streak is how many
	// rounds in a row, ending with this one, had the same outcome.
	Round  int `json:"round"`
	Streak int `json:"streak"`
}

// Check replays the contract's traffic on the new build, sorts its steps
// (SPEC.md §6.4) and checks variants of the feature steps. It records the
// round in rounds.jsonl and saves failing variants under variants/, and with
// the new build's replay of each under rounds/<round>/.
func (d *Dir) Check(o CheckOptions) (*Report, error) {
	r := &Report{Lock: d.Lock(), Features: d.FeatureSeqs(), Changed: []replay.Change{}, Unreached: []uint64{}, VariantFailures: []VariantFailure{}, Invariants: d.Contract.Invariants}
	opts := replay.Options{
		Features:         d.Features,
		RebaseTimestamps: o.RebaseTimestamps,
		InvariantsPath:   o.InvariantsPath,
		Invariants:       o.Invariants,
	}
	if !o.Now.IsZero() {
		nowVal := o.Now.UTC()
		opts.Now = func() time.Time { return nowVal }
	}
	var baseSteps []replay.StepResult
	if o.Old != nil {
		base, err := o.Old(d.Traffic, opts)
		if err != nil {
			return nil, fmt.Errorf("old build: %w", err)
		}
		r.Baseline = base.String()
		r.Warnings = appendUniqueContractWarnings(r.Warnings, base.Warnings...)
		baseSteps = base.Steps
		switch {
		case !base.Passed():
			r.fail("baseline_mismatch("+base.String()+")", "the base build does not replay the traffic: "+base.Detail)
		case len(base.Changed) > 0:
			r.fail(fmt.Sprintf("baseline_mismatch(changed@%d)", base.Changed[0].Seq), "the base build changes a feature step's recorded outputs: "+base.Changed[0].Detail)
		}
	} else {
		if steps, err := replay.StepsFromJournal(d.Traffic); err == nil {
			baseSteps = steps
		}
	}
	if r.Verdict == "" {
		res, err := o.New(d.Traffic, opts)
		if err != nil {
			return nil, fmt.Errorf("new build: %w", err)
		}
		r.New = res.String()
		r.Changed = append(r.Changed, res.Changed...)
		r.Unreached = append(r.Unreached, res.Unreached...)
		r.Declared = res.Invariants
		r.Warnings = appendUniqueContractWarnings(r.Warnings, res.Warnings...)
		r.ReorderedEffects = replay.DetectReorderedEffects(baseSteps, res.Steps)
		for _, re := range r.ReorderedEffects {
			r.Warnings = appendUniqueContractWarnings(r.Warnings, replay.Warning{
				Code:    replay.WarningReorderedEffects,
				Step:    re.Step,
				Seq:     effectiveReorderSeq(re),
				Message: formatContractReorderMessage(re),
				Detail:  formatContractReorderDetail(re),
			})
		}
		for _, name := range d.Contract.Invariants {
			if !contains(res.Invariants, name) {
				r.MissingInvariants = append(r.MissingInvariants, name)
			}
		}
		switch {
		case len(r.MissingInvariants) > 0:
			r.fail("missing_invariant("+r.MissingInvariants[0]+")", fmt.Sprintf("the build declares %v", res.Invariants))
		case res.Status == replay.StatusDiverged:
			r.fail(fmt.Sprintf("regression@%d", *res.Seq), res.Detail)
		case !res.Passed():
			r.fail(res.String(), res.Detail)
		}
		if r.Verdict == "" && len(r.ReorderedEffects) > 0 {
			causalRules := d.collectCausalOrderRules(o)
			if rule, re, sp := replay.MatchCausalOrderReorders(causalRules, r.ReorderedEffects); rule != nil {
				seq := effectiveReorderSeq(*re)
				r.fail(
					fmt.Sprintf("%s(%s)@%d", replay.StatusInvariantViolated, rule.Name, seq),
					fmt.Sprintf("causal_order %q violated on step %d: %q moved ahead of %q (%s)",
						rule.Name, re.Step, sp.After, sp.Before, formatContractReorderDetail(*re)),
				)
			} else if o.StrictEffectOrder {
				first := r.ReorderedEffects[0]
				seq := effectiveReorderSeq(first)
				r.fail(fmt.Sprintf("%s@%d", replay.VerdictReorderedEffects, seq), formatContractReorderDetail(first))
			}
		}
	}
	var failed []failedVariant
	if r.Verdict == "" && !o.NoVariants {
		var err error
		if failed, err = d.checkVariants(r, o); err != nil {
			return nil, err
		}
	}
	switch {
	case r.Verdict != "":
	case len(r.Unreached) > 0:
		r.fail(fmt.Sprintf("unreached@%d", r.Unreached[0]), "the feature step produced the base build's outputs")
	case r.Lock.State == "unapproved":
		r.fail("unapproved", "the build meets the contract, but the contract has not been approved")
	case r.Lock.State == "stale":
		r.fail("stale_lock", fmt.Sprintf("the build meets the contract, but these files changed since it was approved: %v", r.Lock.Changed))
	default:
		r.Verdict, r.Passed = "pass", true
	}
	if err := d.addRound(r, o); err != nil {
		return nil, err
	}
	// After addRound: the round is known, and Saved stays out of the signature.
	if err := d.saveRound(r, failed); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Report) fail(verdict, detail string) {
	if r.Verdict == "" {
		r.Verdict, r.Detail = verdict, detail
	}
}

type failedVariant struct {
	j   *journal.Journal
	res *replay.Result
}

func (d *Dir) checkVariants(r *Report, o CheckOptions) ([]failedVariant, error) {
	vs, err := replay.FeatureVariants(d.Traffic, d.Features)
	if err != nil {
		return nil, err
	}
	r.VariantCandidates = len(vs)
	r.VariantKinds = map[string]*KindCount{}
	for _, v := range vs {
		k := v.Header.Meta.Variant.Kind
		if r.VariantKinds[k] == nil {
			r.VariantKinds[k] = &KindCount{}
		}
		r.VariantKinds[k].Candidates++
	}
	varOpts := replay.Options{
		RebaseTimestamps: o.RebaseTimestamps,
		InvariantsPath:   o.InvariantsPath,
		Invariants:       o.Invariants,
	}
	if !o.Now.IsZero() {
		nowVal := o.Now.UTC()
		varOpts.Now = func() time.Time { return nowVal }
	}
	results := make([]*replay.Result, len(vs))
	errs := make([]error, len(vs))
	sem := make(chan struct{}, max(o.Parallel, 1))
	var wg sync.WaitGroup
	for i, vj := range vs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			results[i], errs[i] = o.New(vj, varOpts)
		}()
	}
	wg.Wait()
	vdir := filepath.Join(d.Path, DirVariants)
	os.RemoveAll(vdir)
	var failed []failedVariant
	for i, res := range results {
		if errs[i] != nil {
			return nil, fmt.Errorf("new build, variant %d: %w", i+1, errs[i])
		}
		info := vs[i].Header.Meta.Variant
		if res.Passed() {
			r.VariantsPassed++
			r.VariantKinds[info.Kind].Passed++
			continue
		}
		// A failure the base build has too, before the feature input, is not
		// the new build's doing: the variant broke behaviour that predates it.
		if o.Old != nil && res.Seq != nil && *res.Seq < info.Incident {
			old, err := o.Old(vs[i], varOpts)
			if err != nil {
				return nil, fmt.Errorf("old build, variant %d: %w", info.ID, err)
			}
			if old.String() == res.String() {
				r.VariantsPreexisting++
				r.VariantKinds[info.Kind].Preexisting++
				continue
			}
		}
		f := VariantFailure{ID: info.ID, Kind: info.Kind, Mutation: info.Mutation, Feature: info.Incident, Verdict: res.String(), Seq: res.Seq, Detail: res.Detail}
		if err := os.MkdirAll(vdir, 0o755); err != nil {
			return nil, err
		}
		f.File = filepath.Join(vdir, fmt.Sprintf("variant-%02d.kavach", info.ID))
		if err := journal.WriteFile(f.File, vs[i].Header.Meta, vs[i].Records); err != nil {
			return nil, err
		}
		r.VariantFailures = append(r.VariantFailures, f)
		failed = append(failed, failedVariant{vs[i], res})
	}
	if len(r.VariantFailures) > 0 {
		f := r.VariantFailures[0]
		v := fmt.Sprintf("variant_failed(%d)", f.ID)
		if f.Seq != nil {
			v += fmt.Sprintf("@%d", *f.Seq)
		}
		r.fail(v, fmt.Sprintf("variant %d (%s): %s", f.ID, f.Mutation, f.Verdict))
	}
	return failed, nil
}

func (d *Dir) saveRound(r *Report, failed []failedVariant) error {
	rdir := filepath.Join(d.Path, DirRounds, strconv.Itoa(r.Round))
	if err := os.RemoveAll(rdir); err != nil {
		return err
	}
	if len(failed) == 0 {
		return nil
	}
	if err := os.MkdirAll(rdir, 0o755); err != nil {
		return err
	}
	for i, fv := range failed {
		f := &r.VariantFailures[i]
		base := filepath.Join(rdir, fmt.Sprintf("variant-%02d", f.ID))
		if err := journal.WriteFile(base+".kavach", fv.j.Header.Meta, fv.j.Records); err != nil {
			return err
		}
		if err := writeJSON(base+".json", fv.res); err != nil {
			return err
		}
		f.Saved = base + ".kavach"
	}
	return nil
}

type round struct {
	Round     int    `json:"round"`
	At        string `json:"at"`
	Build     string `json:"build,omitempty"`
	Verdict   string `json:"verdict"`
	Changed   int    `json:"changed"`
	Signature string `json:"signature"`
}

// signature digests what a build did: the verdict, the changed outputs and
// the failing variants. Two rounds with the same signature made no progress.
func (r *Report) signature() string {
	b, _ := json.Marshal([]any{r.Verdict, r.Changed, r.Unreached, r.VariantFailures})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func (d *Dir) addRound(r *Report, o CheckOptions) error {
	p := filepath.Join(d.Path, FileRounds)
	var prev []round
	if f, err := os.Open(p); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var x round
			if json.Unmarshal(sc.Bytes(), &x) == nil {
				prev = append(prev, x)
			}
		}
		f.Close()
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	cur := round{Round: len(prev) + 1, At: now.UTC().Format(time.RFC3339), Build: o.Build, Verdict: r.Verdict, Changed: len(r.Changed), Signature: r.signature()}
	r.Round, r.Streak = cur.Round, 1
	for i := len(prev) - 1; i >= 0 && prev[i].Signature == cur.Signature; i-- {
		r.Streak++
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(cur)
	_, err = f.Write(append(b, '\n'))
	return err
}

func (d *Dir) collectCausalOrderRules(o CheckOptions) []replay.CausalOrderRule {
	out := append([]replay.CausalOrderRule(nil), o.CausalOrderRules...)
	addFromRules := func(rules []kconfig.InvariantRule) {
		for _, rule := range rules {
			if rule.Kind != kconfig.KindCausalOrder {
				continue
			}
			out = append(out, replay.CausalOrderRule{
				Name:   rule.Name,
				Before: rule.Before,
				After:  append([]string(nil), rule.After...),
			})
		}
	}
	addFromRules(o.Invariants)
	if o.InvariantsPath != "" {
		if f, err := kconfig.LoadInvariants(o.InvariantsPath); err == nil {
			addFromRules(f.Invariants)
		}
	}
	for _, src := range d.Contract.InvariantSources {
		lower := strings.ToLower(src)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		full := src
		if !filepath.IsAbs(full) {
			full = filepath.Join(d.Path, src)
		}
		if f, err := kconfig.LoadInvariants(full); err == nil {
			addFromRules(f.Invariants)
		}
	}
	return out
}

func effectiveReorderSeq(re replay.ReorderedEffect) uint64 {
	if re.Seq > 0 {
		return re.Seq
	}
	if re.Step > 0 {
		return uint64(re.Step)
	}
	return 0
}

func formatContractReorderMessage(re replay.ReorderedEffect) string {
	if len(re.SwappedPairs) == 0 {
		return fmt.Sprintf("step %d reordered mutating effects", re.Step)
	}
	first := re.SwappedPairs[0]
	if len(re.SwappedPairs) == 1 {
		return fmt.Sprintf("patch moved %q ahead of %q on step %d", first.After, first.Before, re.Step)
	}
	return fmt.Sprintf("patch moved %q ahead of %q (%d swapped mutating effect pairs) on step %d",
		first.After, first.Before, len(re.SwappedPairs), re.Step)
}

func formatContractReorderDetail(re replay.ReorderedEffect) string {
	return fmt.Sprintf("step %d mutating effect order changed from [%s] to [%s]",
		re.Step, strings.Join(re.OldOrder, " -> "), strings.Join(re.NewOrder, " -> "))
}

func appendUniqueContractWarnings(dst []replay.Warning, more ...replay.Warning) []replay.Warning {
	type key struct {
		code string
		step int
		msg  string
	}
	seen := make(map[key]bool, len(dst))
	for _, w := range dst {
		seen[key{w.Code, w.Step, w.Message}] = true
	}
	for _, w := range more {
		k := key{w.Code, w.Step, w.Message}
		if seen[k] {
			continue
		}
		seen[k] = true
		dst = append(dst, w)
	}
	return dst
}
