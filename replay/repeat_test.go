package replay_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func repeatJournal() *journal.Journal {
	return hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "sink:a", Data: []byte(`"a"`)},
	)
}

// failsOnRuns returns a handler factory whose handlers fail on runs where fail
// returns true; runs count from 1.
func failsOnRuns(fail func(run int32) bool) func() kavach.Handler {
	var runs atomic.Int32
	return func() kavach.Handler {
		run := runs.Add(1)
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if fail(run) {
				return errors.New("double billed")
			}
			env.Emit("sink:a", []byte(`"a"`))
			return nil
		})
	}
}

func TestRepeatFailsWhenAnyRunFails(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fail         func(run int32) bool
		wantFailed   int
		wantPassed   bool
		intermittent bool
		summary      string
	}{
		{"none", func(int32) bool { return false }, 0, true, false, "failed 0 of 12 runs (12 ok)"},
		{"first run passes", func(r int32) bool { return r > 5 }, 7, false, true, "failed 7 of 12 runs (5 ok, 7 still_failing@1)"},
		{"only the last run fails", func(r int32) bool { return r == 12 }, 1, false, true, "failed 1 of 12 runs (11 ok, 1 still_failing@1)"},
		{"all", func(int32) bool { return true }, 12, false, false, "failed 12 of 12 runs (12 still_failing@1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := replay.RunWith(repeatJournal(), failsOnRuns(tc.fail), replay.Options{Repeat: 12})
			if err != nil {
				t.Fatal(err)
			}
			if res.Passed() != tc.wantPassed {
				t.Errorf("verdict = %s, want passed=%v", res, tc.wantPassed)
			}
			if res.Repeat == nil || res.Repeat.Failed != tc.wantFailed || res.Repeat.Intermittent() != tc.intermittent {
				t.Fatalf("Repeat = %+v, want failed=%d intermittent=%v", res.Repeat, tc.wantFailed, tc.intermittent)
			}
			if got := res.Repeat.String(); got != tc.summary {
				t.Errorf("summary = %q, want %q", got, tc.summary)
			}
			if res.EffectOrderVolatile {
				t.Error("a run that fails early was reported as an effect order change")
			}
		})
	}
}

func TestRepeatOmittedForSingleRun(t *testing.T) {
	res, err := replay.Run(repeatJournal(), failsOnRuns(func(int32) bool { return false }))
	if err != nil {
		t.Fatal(err)
	}
	if res.Repeat != nil {
		t.Errorf("Repeat = %+v on a single run", res.Repeat)
	}
}

// Declarative rules are applied by VerifyWith, not by the replay itself, so an
// intermittent violation must be looked for in every run.
func TestVerifyRepeatAppliesRulesToEveryRun(t *testing.T) {
	j := repeatJournal()
	var runs atomic.Int32
	flaky := func() kavach.Handler {
		run := runs.Add(1)
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			env.Emit("sink:a", []byte(`{"id":"1"}`))
			if run == 4 {
				env.Emit("sink:a", []byte(`{"id":"1"}`))
			}
			return nil
		})
	}
	j.Records[len(j.Records)-1].Data = []byte(`{"id":"1"}`)
	good := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			env.Emit("sink:a", []byte(`{"id":"1"}`))
			return nil
		})
	}
	run := func(h func() kavach.Handler) replay.ReplayFunc {
		return func(vj *journal.Journal) (*replay.Result, error) {
			res, err := replay.Run(vj, h)
			// Only the rule may fail the run, not the recorded outputs.
			if res != nil && res.Status == replay.StatusDiverged {
				res.Status, res.Seq, res.Detail = replay.StatusOK, nil, ""
			}
			return res, err
		}
	}
	v, err := replay.VerifyWith(j, run(good), run(flaky), replay.VerifyOptions{
		Repeat:     6,
		Invariants: []kconfig.InvariantRule{{Name: "bill_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "sink:a", Key: "id"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != replay.StatusInvariantViolated {
		t.Fatalf("verdict = %s, want invariant_violated", v)
	}
	if v.New.Repeat == nil || v.New.Repeat.Failed != 1 || v.New.Repeat.Runs != 6 {
		t.Errorf("new Repeat = %+v, want 1 of 6", v.New.Repeat)
	}
	if v.Old.Repeat == nil || v.Old.Repeat.Failed != 0 {
		t.Errorf("old Repeat = %+v, want 0 failed", v.Old.Repeat)
	}
}
