package replay_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// TestExploreRunsNoScheduleTwice explores capsules full of repeated and clocked
// inputs, whose mutations often coincide, and checks what the host is given.
func TestExploreRunsNoScheduleTwice(t *testing.T) {
	in := func(i int, data string) journal.Record {
		return journal.Record{Type: journal.TypeInput, Source: "http", Position: fmt.Sprint(i), Data: []byte(data)}
	}
	clock := func(ns int64) journal.Record { return journal.Record{Type: journal.TypeClock, UnixNanos: ns} }
	const pay, ship = `{"op":"pay","amount":5}`, `{"op":"ship"}`
	j := hostJournal(nil,
		in(0, pay), clock(1e18), in(0, pay), clock(1e18), in(1, ship), clock(1e18+5), in(0, pay), clock(1e18+9))

	given := func(j *journal.Journal) (key string, prefixes []string) {
		h := sha256.New()
		for i, r := range j.Records {
			if i > 0 && r.Type == journal.TypeInput {
				prefixes = append(prefixes, string(h.Sum(nil)))
			}
			r.Seq = 0
			b, _ := json.Marshal(r)
			h.Write(b)
		}
		key = string(h.Sum(nil))
		return key, append(prefixes, key)
	}
	_, seed := given(j)
	isSeed := map[string]bool{}
	for _, p := range seed {
		isSeed[p] = true
	}

	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error { env.Now(); return nil })
	}
	for _, climb := range []bool{false, true} {
		runs, seen := 0, map[string]string{}
		rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
			if v := vj.Header.Meta.Variant; v != nil {
				runs++
				key, _ := given(vj)
				if isSeed[key] {
					t.Errorf("climb=%v: %q only replays the seed or its beginning", climb, v.Mutation)
				}
				if prev, dup := seen[key]; dup {
					t.Errorf("climb=%v: %q repeats %q", climb, v.Mutation, prev)
				}
				seen[key] = v.Mutation
			}
			return replay.Run(vj, handler)
		}, replay.ExploreOptions{Budget: 65, Seed: 1, NoShrink: true, Parallel: 1, Climb: climb, ClimbBudget: 20})
		if err != nil {
			t.Fatal(err)
		}
		if rep.SchedulesRun != runs {
			t.Errorf("climb=%v: reported %d schedules, ran %d", climb, rep.SchedulesRun, runs)
		}
		if rep.SchedulesSkipped == 0 || !strings.Contains(rep.Summary, "repeated schedule(s) skipped") {
			t.Errorf("climb=%v: skipped=%d summary=%q, want the repeats counted", climb, rep.SchedulesSkipped, rep.Summary)
		}
	}
}

// TestExploreFindsOrderBugsWithSmallBudgets covers bugs that need an event to
// arrive late, within a poll or across polls.
func TestExploreFindsOrderBugsWithSmallBudgets(t *testing.T) {
	rules := []kconfig.InvariantRule{{Name: "bill_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "id"}}
	lateInPoll := func(poll []usage, _ int) bool {
		for i := 1; i < len(poll); i++ {
			if poll[i].TS < poll[i-1].TS {
				return true
			}
		}
		return false
	}
	// Only the last record is late, and the others are in order.
	onlyLastLate := func(poll []usage, _ int) bool {
		n := len(poll)
		return n > 2 && lateInPoll(poll[n-2:], 0) && !lateInPoll(poll[:n-1], 0)
	}
	lateAcrossPolls := func(poll []usage, prevMax int) bool { return len(poll) == 1 && poll[0].TS < prevMax }

	for _, tc := range []struct {
		name string
		seed *journal.Journal
		bug  func([]usage, int) bool
	}{
		{"late in a poll, recorded one by one", singlePolls(1, 2, 3, 4, 5, 6), lateInPoll},
		{"late in a poll, recorded as a poll", batchPoll(1, 2, 3, 4, 5, 6), lateInPoll},
		{"only the last record late, recorded one by one", singlePolls(1, 2, 3, 4, 5, 6), onlyLastLate},
		{"only the last record late, recorded as a poll", batchPoll(1, 2, 3, 4, 5, 6), onlyLastLate},
		{"late across polls", singlePolls(1, 2, 3, 4, 5, 6), lateAcrossPolls},
	} {
		for _, budget := range []int{4, 8} {
			rep, err := replay.ExploreWith([]*journal.Journal{tc.seed}, func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, biller(tc.bug))
			}, replay.ExploreOptions{Budget: budget, Seed: 1, Invariants: rules, NoShrink: true})
			if err != nil {
				t.Fatal(err)
			}
			// This biller also bills twice on a redelivery, so only a finding
			// made by a reordering counts.
			found := slices.ContainsFunc(rep.Findings, func(f replay.ExploreFinding) bool {
				return f.Kind == replay.KindBatchReorder || f.Kind == replay.KindMove
			})
			if !found {
				t.Errorf("%s: budget %d did not find it (%s)", tc.name, budget, rep.Summary)
			}
		}
	}
}
