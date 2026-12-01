package contract_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/contract"
	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/internal/testrecorder"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestMain(m *testing.M) { os.Exit(testrecorder.Run(m)) }

// store is a key-value handler. Inputs are {"argv":[...]}. The base build
// knows SET and GET; the feature is INCR.
type store struct {
	kv      map[string]string
	incr    bool // implements INCR
	sloppy  bool // INCR on a non-integer value stores garbage instead of failing
	newNil  bool // GET of a missing key answers differently: a regression
	counted map[string]bool
}

func (s *store) Handle(env kavach.Env, in kavach.Input) error {
	var cmd struct{ Argv []string }
	if err := json.Unmarshal(in.Data, &cmd); err != nil {
		return err
	}
	reply := func(r string) { env.Emit("reply", []byte(r)) }
	a := cmd.Argv
	switch {
	case len(a) == 3 && a[0] == "SET":
		s.kv[a[1]] = a[2]
		reply("OK")
	case len(a) == 2 && a[0] == "GET":
		v, ok := s.kv[a[1]]
		switch {
		case ok:
			reply(v)
		case s.newNil:
			reply("(nil)")
		default:
			reply("nil")
		}
	case len(a) == 2 && a[0] == "INCR" && s.incr:
		n, err := strconv.ParseInt(orZero(s.kv[a[1]]), 10, 64)
		if err != nil && !s.sloppy {
			reply("ERR value is not an integer")
			return nil
		}
		v := strconv.FormatInt(n+1, 10)
		if err != nil {
			v = s.kv[a[1]] + "+1"
		}
		s.kv[a[1]] = v
		s.counted[a[1]] = true
		reply(v)
	default:
		reply("ERR unknown command")
	}
	return nil
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// Invariants: from the spec, "a key INCR has counted holds an integer".
func (s *store) Invariants() []kavach.Invariant {
	return []kavach.Invariant{{Name: "counter-holds-integer", Check: func() error {
		for k := range s.counted {
			if _, err := strconv.ParseInt(s.kv[k], 10, 64); err != nil {
				return &json.UnsupportedValueError{Str: k + " holds " + s.kv[k]}
			}
		}
		return nil
	}}}
}

func build(mod func(*store)) contract.ReplayFunc {
	return func(j *journal.Journal, opts replay.Options) (*replay.Result, error) {
		return replay.RunWith(j, func() kavach.Handler {
			s := &store{kv: map[string]string{}, counted: map[string]bool{}}
			mod(s)
			return s
		}, opts)
	}
}

var (
	base       = build(func(s *store) {})
	good       = build(func(s *store) { s.incr = true })
	sloppy     = build(func(s *store) { s.incr, s.sloppy = true, true })
	regressing = build(func(s *store) { s.incr, s.newNil = true, true })
)

func record(t *testing.T) string {
	t.Helper()
	n := int64(1_700_000_000_000_000_000)
	dir := t.TempDir()
	r := kavach.NewRecorder(&store{kv: map[string]string{}, counted: map[string]bool{}}, kavach.Options{
		Service: "store", Dir: dir,
		Clock: func() time.Time { n += 1_000_000; return time.Unix(0, n) },
		Rand:  rand.New(rand.NewSource(1)),
	})
	defer r.Close()
	for i, argv := range [][]string{
		{"SET", "greeting", "hello"}, {"SET", "n", "41"}, {"GET", "greeting"}, {"GET", "missing"},
		{"INCR", "n"}, {"GET", "n"}, {"INCR", "fresh"},
	} {
		b, _ := json.Marshal(map[string]any{"argv": argv})
		if err := r.Step(kavach.Input{Source: "test", Position: strconv.Itoa(i), Data: b}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(true); err != nil {
		t.Fatal(err)
	}
	var m []string
	filepath.WalkDir(dir, func(p string, _ os.DirEntry, _ error) error {
		if strings.HasSuffix(p, ".kavach") {
			m = append(m, p)
		}
		return nil
	})
	if len(m) != 1 {
		t.Fatalf("want one journal under %s, got %v", dir, m)
	}
	return m[0]
}

func newContract(t *testing.T) *contract.Dir {
	t.Helper()
	traffic := record(t)
	work := t.TempDir()
	spec := filepath.Join(work, "SPEC.md")
	os.WriteFile(spec, []byte("INCR adds one to the integer at a key; a missing key counts as 0; a non-integer value is an error.\n"), 0o644)
	d, err := contract.Init(filepath.Join(work, "contract"), contract.InitOptions{
		Spec: spec, Traffic: traffic,
		// The GET of the counter reads what INCR wrote, so its output changes
		// too: a step that depends on the feature is a feature step.
		FeatureMatch: []string{`$.argv[0]=="INCR"`, `$.argv==["GET","n"]`},
		Invariants:   []string{"counter-holds-integer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func check(t *testing.T, d *contract.Dir, newBuild contract.ReplayFunc) *contract.Report {
	t.Helper()
	r, err := d.Check(contract.CheckOptions{Old: base, New: newBuild, Parallel: 4})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFeatureMatchSelectsSteps(t *testing.T) {
	d := newContract(t)
	if got := len(d.Features); got != 3 {
		t.Fatalf("feature steps: got %v, want the two INCR inputs and the GET of the counter", d.FeatureSeqs())
	}
}

func TestCheckVerdicts(t *testing.T) {
	d := newContract(t)

	r := check(t, d, base)
	if !strings.HasPrefix(r.Verdict, "unreached@") || len(r.Unreached) != 3 {
		t.Errorf("base build: got %s, unreached %v", r.Verdict, r.Unreached)
	}

	r = check(t, d, regressing)
	if !strings.HasPrefix(r.Verdict, "regression@") {
		t.Errorf("regressing build: got %s (%s)", r.Verdict, r.Detail)
	}

	r = check(t, d, sloppy)
	if !strings.HasPrefix(r.Verdict, "variant_failed(") {
		t.Errorf("sloppy build: got %s (%s); a variant that INCRs the string key must break counter-holds-integer", r.Verdict, r.Detail)
	}
	if len(r.VariantFailures) == 0 || r.VariantFailures[0].File == "" {
		t.Errorf("sloppy build: failing variants not saved: %+v", r.VariantFailures)
	}
	argVariant := false
	for _, f := range r.VariantFailures {
		argVariant = argVariant || strings.Contains(f.Mutation, `"argv"[1] "n" → "greeting"`)
	}
	if !argVariant {
		t.Errorf("sloppy build: no failing variant moves INCR to the string key: %+v", r.VariantFailures)
	}
	failed := map[string]int{}
	for _, f := range r.VariantFailures {
		if f.Kind == "" {
			t.Errorf("sloppy build: variant %d (%s) has no kind", f.ID, f.Mutation)
		}
		failed[f.Kind]++
	}
	total := 0
	for k, c := range r.VariantKinds {
		total += c.Candidates
		if c.Candidates != c.Passed+c.Preexisting+failed[k] {
			t.Errorf("sloppy build: kind %s counts %+v, %d failed", k, *c, failed[k])
		}
	}
	if total != r.VariantCandidates {
		t.Errorf("sloppy build: kinds count %d variants, report %d", total, r.VariantCandidates)
	}

	r = check(t, d, good)
	if r.Verdict != "unapproved" || len(r.Changed) != 3 {
		t.Errorf("good build, unapproved: got %s, changed %d", r.Verdict, len(r.Changed))
	}
	if _, err := d.Approve(false, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	r = check(t, d, good)
	if !r.Passed || r.Verdict != "pass" {
		t.Errorf("good build, approved: got %s (%s)", r.Verdict, r.Detail)
	}
	if r.VariantsPassed == 0 {
		t.Errorf("good build: no variants passed of %d", r.VariantCandidates)
	}

	os.WriteFile(filepath.Join(d.Path, d.Contract.Spec), []byte("changed\n"), 0o644)
	r = check(t, d, good)
	if r.Verdict != "stale_lock" {
		t.Errorf("after editing the spec: got %s", r.Verdict)
	}
}

func TestStreakCountsRepeatedOutcomes(t *testing.T) {
	d := newContract(t)
	var r *contract.Report
	for i := 0; i < 3; i++ {
		r = check(t, d, regressing)
	}
	if r.Round != 3 || r.Streak != 3 {
		t.Errorf("got round %d streak %d, want 3 and 3", r.Round, r.Streak)
	}
	r = check(t, d, good)
	if r.Streak != 1 {
		t.Errorf("a different outcome: streak %d, want 1", r.Streak)
	}
}

func TestCheckSavesEveryRoundsFailingVariants(t *testing.T) {
	d := newContract(t)
	// A stale round 2 from an earlier contract in the same directory.
	stale := filepath.Join(d.Path, contract.DirRounds, "2", "variant-99.kavach")
	os.MkdirAll(filepath.Dir(stale), 0o755)
	os.WriteFile(stale, []byte("stale"), 0o644)

	r1 := check(t, d, sloppy)
	r2 := check(t, d, sloppy)
	if r1.Round != 1 || r2.Round != 2 || r2.Streak != 2 {
		t.Fatalf("got rounds %d, %d and streak %d, want 1, 2 and 2", r1.Round, r2.Round, r2.Streak)
	}
	for _, r := range []*contract.Report{r1, r2} {
		if len(r.VariantFailures) == 0 {
			t.Fatalf("round %d: no failing variants", r.Round)
		}
		rdir := filepath.Join(d.Path, contract.DirRounds, strconv.Itoa(r.Round))
		for _, f := range r.VariantFailures {
			want := filepath.Join(rdir, fmt.Sprintf("variant-%02d.kavach", f.ID))
			if f.Saved != want {
				t.Errorf("round %d, variant %d: saved %q, want %q", r.Round, f.ID, f.Saved, want)
			}
			j, err := journal.ReadFile(f.Saved)
			if err != nil {
				t.Fatalf("round %d, variant %d: %v", r.Round, f.ID, err)
			}
			if v := j.Header.Meta.Variant; v == nil || v.ID != f.ID || v.Mutation != f.Mutation {
				t.Errorf("round %d, variant %d: saved journal's variant is %+v", r.Round, f.ID, v)
			}
			b, err := os.ReadFile(strings.TrimSuffix(f.Saved, ".kavach") + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var res replay.Result
			if err := json.Unmarshal(b, &res); err != nil {
				t.Fatal(err)
			}
			if len(res.Steps) == 0 || res.String() != f.Verdict {
				t.Errorf("round %d, variant %d: saved result %s with %d steps, want %s with steps", r.Round, f.ID, res.String(), len(res.Steps), f.Verdict)
			}
		}
		entries, _ := os.ReadDir(rdir)
		if len(entries) != 2*len(r.VariantFailures) {
			t.Errorf("round %d: %d files in %s, want %d", r.Round, len(entries), rdir, 2*len(r.VariantFailures))
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("round 2 kept a stale file from an earlier contract: %v", err)
	}
	if r := check(t, d, good); len(r.VariantFailures) != 0 {
		t.Fatalf("good build: failing variants %+v", r.VariantFailures)
	}
	if _, err := os.Stat(filepath.Join(d.Path, contract.DirRounds, "3")); !os.IsNotExist(err) {
		t.Errorf("a round with no failing variants wrote rounds/3: %v", err)
	}
}

func TestMissingInvariant(t *testing.T) {
	traffic := record(t)
	work := t.TempDir()
	spec := filepath.Join(work, "SPEC.md")
	os.WriteFile(spec, []byte("spec\n"), 0o644)
	d, err := contract.Init(filepath.Join(work, "c"), contract.InitOptions{
		Spec: spec, Traffic: traffic, FeatureMatch: []string{`$.argv[0]=="INCR"`},
		Invariants: []string{"counter-holds-integer", "never-declared"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := check(t, d, good)
	if r.Verdict != "missing_invariant(never-declared)" {
		t.Errorf("got %s", r.Verdict)
	}
	if len(r.Invariants) != 2 || !slices.Contains(r.Declared, "counter-holds-integer") || slices.Contains(r.Declared, "never-declared") {
		t.Errorf("invariants %v, declared %v", r.Invariants, r.Declared)
	}
}

func TestBaselineMismatch(t *testing.T) {
	d := newContract(t)
	r, err := d.Check(contract.CheckOptions{Old: regressing, New: good})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Verdict, "baseline_mismatch(") {
		t.Errorf("got %s", r.Verdict)
	}
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		expr, data string
		want       bool
	}{
		{`$.argv[0]=="INCR"`, `{"argv":["INCR","n"]}`, true},
		{`$.argv[0]=="INCR"`, `{"argv":["GET","n"]}`, false},
		{`$.argv[5]=="INCR"`, `{"argv":["INCR"]}`, false},
		{`$["event type"]==3`, `{"event type":3.0}`, true},
		{`$.a.b==true`, `{"a":{"b":true}}`, true},
		{`$.a==1`, `not json`, false},
	} {
		m, err := contract.ParseMatch(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := m.Matches([]byte(c.data)); got != c.want {
			t.Errorf("%s on %s: got %v", c.expr, c.data, got)
		}
	}
	for _, bad := range []string{`argv==1`, `$.a=1`, `$.a==nope`, `$[x]==1`} {
		if _, err := contract.ParseMatch(bad); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestParseSteps(t *testing.T) {
	got, err := contract.ParseSteps("3,5-7, 10")
	if err != nil || len(got) != 3 || got[0] != (contract.StepRange{3, 3}) || got[1] != (contract.StepRange{5, 7}) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := contract.ParseSteps("7-5"); err == nil {
		t.Error("7-5: want an error")
	}
}

type effectOrderHandler struct {
	swap   bool
	v2     bool
	readOK bool
}

func (h *effectOrderHandler) Handle(env kavach.Env, in kavach.Input) error {
	var cmd struct{ Op string }
	if err := json.Unmarshal(in.Data, &cmd); err != nil {
		return err
	}
	if cmd.Op == "PROCESS" {
		if h.readOK {
			_, _ = env.Query("pg:select", []byte(`{"sql":"select 1"}`))
		}
		ver := "v1"
		if h.v2 {
			ver = "v2"
		}
		if h.swap {
			_, _ = env.Query("redis:zadd", []byte(`{"key":"refresh","member":"tx-1"}`))
			env.Emit("kafka:events_enriched", []byte(`{"tx":"tx-1","ver":"`+ver+`"}`))
		} else {
			env.Emit("kafka:events_enriched", []byte(`{"tx":"tx-1","ver":"`+ver+`"}`))
			_, _ = env.Query("redis:zadd", []byte(`{"key":"refresh","member":"tx-1"}`))
		}
		return nil
	}
	env.Emit("reply", []byte("OK"))
	return nil
}

func TestCheckReorderedEffectsWarnStrictAndCausalOrder(t *testing.T) {
	work := t.TempDir()
	trafficPath := filepath.Join(work, "traffic.kavach")
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "test", Data: []byte(`{"op":"PING"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 3, Type: journal.TypeInput, Source: "test", Data: []byte(`{"op":"PROCESS"}`)},
		{Seq: 4, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"select 1"}`), Response: []byte(`{"ok":true}`)},
		{Seq: 5, Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"tx":"tx-1","ver":"v1"}`)},
		{Seq: 6, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"key":"refresh","member":"tx-1"}`), Response: []byte(`1`)},
	}
	if err := journal.WriteFile(trafficPath, journal.Meta{
		Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis,
	}, recs); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(work, "SPEC.md")
	os.WriteFile(spec, []byte("Emit enriched v2 before flagging refresh.\n"), 0o644)
	d, err := contract.Init(filepath.Join(work, "contract"), contract.InitOptions{
		Spec: spec, Traffic: trafficPath, FeatureMatch: []string{`$.op=="PROCESS"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Approve(false, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}

	mkBuild := func(swap, v2 bool) contract.ReplayFunc {
		return func(j *journal.Journal, opts replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler {
				return &effectOrderHandler{swap: swap, v2: v2, readOK: true}
			}, opts)
		}
	}

	// 1. Default mode: warns with ReorderedEffects & Warnings, still passes.
	r, err := d.Check(contract.CheckOptions{
		Old:        mkBuild(false, false),
		New:        mkBuild(true, true),
		NoVariants: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Passed || r.Verdict != "pass" {
		t.Fatalf("default mode should warn and pass, got verdict=%q detail=%q", r.Verdict, r.Detail)
	}
	if len(r.ReorderedEffects) != 1 || len(r.ReorderedEffects[0].SwappedPairs) != 1 {
		t.Fatalf("expected 1 reordered effect with 1 swapped pair, got %+v", r.ReorderedEffects)
	}
	sp := r.ReorderedEffects[0].SwappedPairs[0]
	if sp.Before != "kafka:events_enriched" || sp.After != "redis:zadd" {
		t.Fatalf("unexpected swapped pair: %+v", sp)
	}
	foundWarn := false
	for _, w := range r.Warnings {
		if w.Code == replay.WarningReorderedEffects {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected %s warning in %+v", replay.WarningReorderedEffects, r.Warnings)
	}

	// 2. Old == nil (reconstructs baseline effects from recorded traffic) + StrictEffectOrder -> fails with reordered_effects@3.
	rStrict, err := d.Check(contract.CheckOptions{
		New:               mkBuild(true, true),
		NoVariants:        true,
		StrictEffectOrder: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rStrict.Passed || rStrict.Verdict != "reordered_effects@3" {
		t.Fatalf("strict mode: got verdict=%q passed=%v detail=%q, want reordered_effects@3", rStrict.Verdict, rStrict.Passed, rStrict.Detail)
	}

	// 3. Matching causal_order invariant -> fails with invariant_violated(enriched_before_refresh)@3 even without StrictEffectOrder.
	rCausal, err := d.Check(contract.CheckOptions{
		Old:        mkBuild(false, false),
		New:        mkBuild(true, true),
		NoVariants: true,
		Invariants: []kconfig.InvariantRule{{
			Name:   "enriched_before_refresh",
			Kind:   kconfig.KindCausalOrder,
			Before: "kafka:events_enriched",
			After:  []string{"redis:zadd"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rCausal.Passed || rCausal.Verdict != "invariant_violated(enriched_before_refresh)@3" {
		t.Fatalf("causal_order mode: got verdict=%q passed=%v detail=%q", rCausal.Verdict, rCausal.Passed, rCausal.Detail)
	}
}

type ttlRotHandler struct {
	wallNow func() time.Time
	v2      bool
}

func (h *ttlRotHandler) Handle(env kavach.Env, in kavach.Input) error {
	var payload struct {
		Op         string `json:"op"`
		IngestedAt string `json:"ingested_at"`
	}
	if err := json.Unmarshal(in.Data, &payload); err != nil {
		return err
	}
	ts, err := time.Parse(time.RFC3339, payload.IngestedAt)
	if err != nil {
		return err
	}
	if h.wallNow().Sub(ts) > 12*time.Hour {
		env.Emit("kafka:events_dead_letter", []byte(`{"failed_at":"`+h.wallNow().UTC().Format(time.RFC3339)+`"}`))
		return nil
	}
	ver := "v1"
	if h.v2 {
		ver = "v2"
	}
	env.Emit("kafka:events_enriched", []byte(`{"ver":"`+ver+`"}`))
	return nil
}

func TestCheckClockRotWarningAndRebaseTimestamps(t *testing.T) {
	work := t.TempDir()
	recordedAt := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	replayNow := recordedAt.Add(6 * 24 * time.Hour)

	trafficPath := filepath.Join(work, "traffic.kavach")
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"op":"EVENT","ingested_at":"2026-11-24T12:00:00Z"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"ver":"v1"}`)},
	}
	if err := journal.WriteFile(trafficPath, journal.Meta{
		Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis,
		RecordedAt: recordedAt.Format(time.RFC3339),
	}, recs); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(work, "SPEC.md")
	os.WriteFile(spec, []byte("Emit enriched v2.\n"), 0o644)
	d, err := contract.Init(filepath.Join(work, "contract"), contract.InitOptions{
		Spec: spec, Traffic: trafficPath, FeatureMatch: []string{`$.op=="EVENT"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Approve(false, recordedAt); err != nil {
		t.Fatal(err)
	}

	newBuild := func(j *journal.Journal, opts replay.Options) (*replay.Result, error) {
		return replay.RunWith(j, func() kavach.Handler {
			return &ttlRotHandler{wallNow: func() time.Time { return replayNow }, v2: true}
		}, opts)
	}

	// Without RebaseTimestamps: aged capsule routes to DLQ and surfaces clock_rot_warning.
	rAged, err := d.Check(contract.CheckOptions{
		New:        newBuild,
		NoVariants: true,
		Now:        replayNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	hasClockRot := false
	for _, w := range rAged.Warnings {
		if w.Code == replay.WarningClockRot {
			hasClockRot = true
		}
	}
	if !hasClockRot {
		t.Fatalf("expected %s warning without RebaseTimestamps, got warnings=%+v", replay.WarningClockRot, rAged.Warnings)
	}

	// With RebaseTimestamps: payload ingested_at shifts forward, no DLQ rot, no clock_rot_warning, passes cleanly.
	rRebased, err := d.Check(contract.CheckOptions{
		New:              newBuild,
		NoVariants:       true,
		Now:              replayNow,
		RebaseTimestamps: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rRebased.Passed || rRebased.Verdict != "pass" {
		t.Fatalf("rebased check: got verdict=%q detail=%q", rRebased.Verdict, rRebased.Detail)
	}
	for _, w := range rRebased.Warnings {
		if w.Code == replay.WarningClockRot {
			t.Fatalf("unexpected clock_rot_warning after RebaseTimestamps: %+v", w)
		}
	}
	if len(rRebased.Changed) != 1 || len(rRebased.Changed[0].Replay) != 1 || rRebased.Changed[0].Replay[0].Sink != "kafka:events_enriched" {
		t.Fatalf("expected kafka:events_enriched v2 output after rebase, got changed=%+v", rRebased.Changed)
	}
}
