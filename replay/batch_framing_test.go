package replay_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

var framingKinds = []string{replay.KindBatchMerge, replay.KindBatchReorder, replay.KindBatchSplit}

// allKindsExcept returns every mutation kind but keep, for ExcludeKinds.
func allKindsExcept(keep ...string) []string {
	var out []string
	for _, k := range append([]string{
		replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindDuplicate,
		replay.KindClock, replay.KindGatewayFault, replay.KindBatchCommitAdvance, replay.KindSchrodingerFault,
	}, framingKinds...) {
		if !strings.Contains(strings.Join(keep, ","), k) {
			out = append(out, k)
		}
	}
	return out
}

type usage struct {
	ID string `json:"id"`
	TS int    `json:"ts"`
}

func usagePayload(ts int) string { return fmt.Sprintf(`{"id":"ev-%d","ts":%d}`, ts, ts) }

func billedOutput(ts int) journal.Record {
	return journal.Record{Type: journal.TypeOutput, Sink: "kafka:billed", Data: []byte(fmt.Sprintf(`{"id":"ev-%d"}`, ts))}
}

func singlePolls(tss ...int) *journal.Journal {
	var recs []journal.Record
	for i, ts := range tss {
		recs = append(recs, journal.Record{Type: journal.TypeInput, Source: "kafka:usage", Position: fmt.Sprintf("0:%d", i+10), Data: []byte(usagePayload(ts))}, billedOutput(ts))
	}
	return hostJournal(nil, recs...)
}

func batchPoll(tss ...int) *journal.Journal {
	var recs []testBatchRec
	var outs []journal.Record
	for i, ts := range tss {
		recs = append(recs, makeBatchRec(int64(i+10), usagePayload(ts)))
		outs = append(outs, billedOutput(ts))
	}
	return hostJournal(nil, append([]journal.Record{encodeBatchStep("usage", 0, recs)}, outs...)...)
}

// biller is healthy on ordered, one-record polls. fails sees the records of
// one poll and the highest ts of all earlier polls.
func biller(fails func(poll []usage, prevMax int) bool) func() kavach.Handler {
	return func() kavach.Handler {
		prevMax := 0
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var poll []usage
			if strings.HasPrefix(in.Source, "kafka-batch:") {
				var recs []testBatchRec
				if err := json.Unmarshal(in.Data, &recs); err != nil {
					return err
				}
				for _, r := range recs {
					raw, _ := base64.StdEncoding.DecodeString(r.ValueB64)
					var u usage
					if err := json.Unmarshal(raw, &u); err != nil {
						return err
					}
					poll = append(poll, u)
				}
			} else {
				var u usage
				if err := json.Unmarshal(in.Data, &u); err != nil {
					return err
				}
				poll = append(poll, u)
			}
			bad := fails(poll, prevMax)
			for _, u := range poll {
				env.Emit("kafka:billed", []byte(fmt.Sprintf(`{"id":%q}`, u.ID)))
				if bad {
					env.Emit("kafka:billed", []byte(fmt.Sprintf(`{"id":%q}`, u.ID)))
				}
				prevMax = max(prevMax, u.TS)
			}
			return nil
		})
	}
}

func TestExploreFindsFramingBugsAndNamesTheCause(t *testing.T) {
	rules := []kconfig.InvariantRule{{Name: "bill_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "id"}}
	outOfOrder := func(poll []usage, _ int) bool {
		for i := 1; i < len(poll); i++ {
			if poll[i].TS < poll[i-1].TS {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		name  string
		j     *journal.Journal
		fails func([]usage, int) bool
		kind  string
	}{
		{"merged polls", singlePolls(1, 2, 3), func(p []usage, _ int) bool { return len(p) > 1 }, replay.KindBatchMerge},
		{"late record in a recorded batch", batchPoll(1, 2, 3), outOfOrder, replay.KindBatchReorder},
		{"late record in merged polls", singlePolls(1, 2, 3), outOfOrder, replay.KindBatchReorder},
		{"split batch", batchPoll(1, 2, 3), func(p []usage, prevMax int) bool { return prevMax > 0 }, replay.KindBatchSplit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// All kinds on, and a budget too small for the old search.
			rep, err := replay.Explore([]*journal.Journal{tc.j}, biller(tc.fails), replay.ExploreOptions{Budget: 8, Seed: 1, Invariants: rules})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Findings) == 0 {
				t.Fatalf("no finding in %d schedules", rep.SchedulesRun)
			}
			f := rep.Findings[0]
			if f.Kind != tc.kind {
				t.Errorf("first finding blames %s (%s), want %s", f.Kind, f.Mutation, tc.kind)
			}
			if f.Result == nil || f.Result.Passed() {
				t.Errorf("saved finding does not fail: %v", f.Result)
			}
			// Turning the kind off must remove its schedules.
			rep, err = replay.Explore([]*journal.Journal{tc.j}, biller(tc.fails), replay.ExploreOptions{Budget: 64, Invariants: rules, ExcludeKinds: append(allKindsExcept(framingKinds...), tc.kind)})
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range rep.Findings {
				if f.Kind == tc.kind {
					t.Errorf("excluded kind %s still ran", f.Kind)
				}
			}
		})
	}
}

// framingSchedules returns the polls of every schedule of one kind, as
// "offset=ts" lists, keyed by mutation.
func framingSchedules(t *testing.T, j *journal.Journal, kind string) (polls map[string][]string, journals map[string]*journal.Journal) {
	t.Helper()
	polls, journals = map[string][]string{}, map[string]*journal.Journal{}
	_, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		if v := vj.Header.Meta.Variant; v != nil && v.Kind == kind {
			var got []string
			for _, r := range vj.Records {
				if r.Type != journal.TypeInput {
					continue
				}
				if !strings.HasPrefix(r.Source, "kafka-batch:") {
					got = append(got, "single")
					continue
				}
				var one []string
				for _, br := range decodeBatchStep(t, r.Data) {
					raw, _ := base64.StdEncoding.DecodeString(br.ValueB64)
					var u usage
					_ = json.Unmarshal(raw, &u)
					one = append(one, fmt.Sprintf("%d=%d", br.Offset, u.TS))
				}
				got = append(got, strings.Join(one, " "))
			}
			polls[v.Mutation], journals[v.Mutation] = got, vj
		}
		return replay.Run(vj, biller(func([]usage, int) bool { return false }))
	}, replay.ExploreOptions{Budget: 200, ExcludeKinds: allKindsExcept(kind), Parallel: 1})
	if err != nil {
		t.Fatal(err)
	}
	return polls, journals
}

func TestBatchFramingSchedules(t *testing.T) {
	for _, tc := range []struct {
		name string
		j    *journal.Journal
		kind string
		want []string
	}{
		{"merge", singlePolls(1, 2, 3), replay.KindBatchMerge, []string{
			"10=1 11=2 12=3", "single|11=2 12=3", "10=1 11=2|single"}},
		{"split", batchPoll(1, 2, 3), replay.KindBatchSplit, []string{
			"10=1|11=2|12=3", "10=1 11=2|12=3", "10=1|11=2 12=3"}},
		{"reorder keeps offsets ascending", batchPoll(1, 2, 3), replay.KindBatchReorder, []string{
			"10=3 11=2 12=1", "10=2 11=3 12=1", "10=3 11=1 12=2", "10=1 11=3 12=2", "10=2 11=1 12=3"}},
		{"two records have one other order", batchPoll(1, 2), replay.KindBatchReorder, []string{"10=2 11=1"}},
		{"identical records have no other order", batchPoll(1, 1), replay.KindBatchReorder, nil},
		{"one record cannot be split", batchPoll(1), replay.KindBatchSplit, nil},
		{"one poll cannot be merged", batchPoll(1, 2), replay.KindBatchMerge, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls, _ := framingSchedules(t, tc.j, tc.kind)
			got := map[string]bool{}
			for _, p := range polls {
				got[strings.Join(p, "|")] = true
			}
			if len(got) != len(tc.want) || len(polls) != len(tc.want) {
				t.Errorf("schedules = %v, want %v", polls, tc.want)
			}
			for _, w := range tc.want {
				if !got[w] {
					t.Errorf("missing schedule %q in %v", w, polls)
				}
			}
		})
	}
}

func TestBatchMergeStaysWithinTopicAndPartition(t *testing.T) {
	in := func(source, pos string) journal.Record {
		return journal.Record{Type: journal.TypeInput, Source: source, Position: pos, Data: []byte(usagePayload(1))}
	}
	j := hostJournal(nil, in("kafka:usage", "0:1"), in("kafka:usage", "1:2"), in("kafka:other", "1:3"), in("http", ""), in("kafka:other", "1:4"))
	if polls, _ := framingSchedules(t, j, replay.KindBatchMerge); len(polls) != 0 {
		t.Errorf("merged across topics, partitions or other inputs: %v", polls)
	}
}

func TestBatchReorderMovesReadsWithTheirRecord(t *testing.T) {
	gw := func(id, resp string) journal.Record {
		return journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"` + id + `"}`), Response: []byte(resp)}
	}
	clock := func(n int64) journal.Record { return journal.Record{Type: journal.TypeClock, UnixNanos: n} }
	j := hostJournal(nil,
		encodeBatchStep("usage", 0, []testBatchRec{makeBatchRec(10, usagePayload(1)), makeBatchRec(11, usagePayload(2))}),
		clock(100), gw("ev-1", "one"), clock(200), gw("ev-2", "two"),
	)
	_, journals := framingSchedules(t, j, replay.KindBatchReorder)
	if len(journals) != 1 {
		t.Fatalf("got %d schedules, want 1", len(journals))
	}
	for _, vj := range journals {
		var got []string
		for _, r := range vj.Records {
			switch r.Type {
			case journal.TypeClock:
				got = append(got, fmt.Sprint(r.UnixNanos))
			case journal.TypeGateway:
				got = append(got, string(r.Response))
			}
		}
		if s := strings.Join(got, " "); s != "100 200 two one" {
			t.Errorf("reads = %q, want the clock in order and gateway reads with their record", s)
		}
	}
}

func TestExploreDetectsHostThatCannotReadBatches(t *testing.T) {
	healthy := func([]usage, int) bool { return false }
	// Each host handles single records but not kafka-batch inputs.
	wrap := func(onBatch func() error) func() kavach.Handler {
		return func() kavach.Handler {
			h := biller(healthy)()
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if strings.HasPrefix(in.Source, "kafka-batch:") {
					return onBatch()
				}
				if in.Source == "kafka:control" {
					return nil
				}
				return h.Handle(env, in)
			})
		}
	}
	framing := replay.ExploreOptions{Budget: 40, ExcludeKinds: allKindsExcept(append([]string{replay.KindBatchCommitAdvance}, framingKinds...)...)}
	for name, onBatch := range map[string]func() error{
		"error":   func() error { return fmt.Errorf("unexpected token [") },
		"panic":   func() error { panic("cannot decode") },
		"ignored": func() error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			rep, err := replay.Explore([]*journal.Journal{singlePolls(1, 2, 3)}, wrap(onBatch), framing)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Findings) != 0 || rep.SchedulesRun != 0 {
				t.Errorf("ran %d schedules, findings = %+v; want none", rep.SchedulesRun, rep.Findings)
			}
			if !hasWarning(rep, replay.WarningBatchFormatUnsupported) {
				t.Errorf("no format warning in %+v", rep.Warnings)
			}
		})
	}

	// A host that reads batches, and one whose capsule recorded them, are not flagged.
	bug := func(p []usage, _ int) bool { return len(p) > 1 }
	rules := []kconfig.InvariantRule{{Name: "bill_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "id"}}
	framing.Invariants = rules
	rep, err := replay.Explore([]*journal.Journal{singlePolls(1, 2, 3)}, biller(bug), framing)
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(rep, replay.WarningBatchFormatUnsupported) || len(rep.Findings) == 0 {
		t.Errorf("a bug in merged polls was hidden: warnings %+v", rep.Warnings)
	}
}

func hasWarning(rep *replay.ExploreReport, code string) bool {
	for _, w := range rep.Warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestExploreSeparatesFindingsByMutationKind(t *testing.T) {
	rules := []kconfig.InvariantRule{{Name: "bill_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "id"}}
	// Merged polls and late records both double bill, with one signature.
	bug := func(p []usage, prevMax int) bool { return len(p) > 1 || p[0].TS < prevMax }
	opts := replay.ExploreOptions{Budget: 40, Invariants: rules, ExcludeKinds: allKindsExcept(replay.KindBatchMerge, replay.KindMove)}
	rep, err := replay.Explore([]*journal.Journal{singlePolls(1, 2, 3)}, biller(bug), opts)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]replay.ExploreFinding{}
	for _, f := range rep.Findings {
		if _, dup := kinds[f.Kind]; dup {
			t.Errorf("two findings of kind %s with signature %s", f.Kind, f.Signature)
		}
		kinds[f.Kind] = f
	}
	merge, move := kinds[replay.KindBatchMerge], kinds[replay.KindMove]
	if len(kinds) != 2 || merge.Signature == "" || merge.Signature != move.Signature {
		t.Fatalf("findings = %+v, want one each for batch_merge and move, with one signature", rep.Findings)
	}

	// Accepting the signature once covers both.
	opts.KnownFindings = &kconfig.KnownFindingsFile{Findings: []kconfig.KnownFinding{{Signature: merge.Signature, Reason: "known"}}}
	rep, err = replay.Explore([]*journal.Journal{singlePolls(1, 2, 3)}, biller(bug), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed || rep.PreExisting != 2 || rep.NewFindings != 0 {
		t.Errorf("passed=%v pre-existing=%d new=%d, want both findings pre-existing", rep.Passed, rep.PreExisting, rep.NewFindings)
	}

	// A baseline failure needs no mutation, so mutations do not split it.
	rep, err = replay.Explore([]*journal.Journal{singlePolls(1, 2, 3)}, biller(func([]usage, int) bool { return true }), replay.ExploreOptions{Budget: 40, Invariants: rules})
	if err != nil {
		t.Fatal(err)
	}
	bySig := map[string]int{}
	for _, f := range rep.Findings {
		bySig[f.Signature]++
	}
	if sig := rep.Findings[0].Signature; bySig[sig] != 1 {
		t.Errorf("baseline failure %q reported %d times", sig, bySig[sig])
	}
}
