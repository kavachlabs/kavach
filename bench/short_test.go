package bench

import (
	"fmt"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// unseenAxis lists the short incidents whose narrow fix cannot be rejected:
// it is narrow along a value that occurs nowhere in the shortened recording,
// so no variant can contain it.
var unseenAxis = map[string]string{
	"empty-order/1": "no event has a coupon",
	"empty-order/2": "no event has a coupon",
	"nil-map/1":     "no event is a return",
	"nil-map/2":     "no event is a return",
	"nil-map/3":     "no event is a return",
}

// tooFewVariants lists the short incidents whose correct fix stays unverified.
var tooFewVariants = map[string]string{
	"update-before-create/1": "the error names the customer and event, so only changes to the plan reproduce it",
}

// TestShortIncidents repeats the planted bugs with only the last one to three
// events. With so little history there is little to move, drop or redeliver,
// so the variants must come from the failing input itself: the correct fix has
// to be provable, and the narrow one must still not pass.
func TestShortIncidents(t *testing.T) {
	const wantIncidents = 19 // the rest need more history to fail; guards the skip below
	incidents := 0
	for _, b := range Bugs() {
		for n := 1; n <= 3; n++ {
			short := b
			dropped := len(b.Events) - n
			short.Events = b.Events[dropped:]
			if !b.Start.IsZero() {
				short.Start = b.Start.Add(time.Duration(dropped) * 90 * time.Minute)
			}
			path, err := Record(short, t.TempDir())
			if err != nil {
				t.Logf("%s/%d: not an incident with this history: %v", b.Name, n, err)
				continue
			}
			incidents++
			name := fmt.Sprintf("%s/%d", b.Name, n)
			t.Run(name, func(t *testing.T) {
				j, err := journal.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				verify := func(m Mode) *replay.Verification {
					v, err := replay.Verify(j, func() kavach.Handler { return b.New(Buggy) }, func() kavach.Handler { return b.New(m) }, replay.VerifyOptions{})
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				fixed, narrow := verify(Fixed), verify(Narrow)
				t.Logf("fixed=%s (%d/%d %v) narrow=%s", fixed, fixed.Reproducing, fixed.Candidates, fixed.ReproducingByKind, narrow)
				want := replay.StatusFixed
				if why, ok := tooFewVariants[name]; ok {
					want = replay.StatusUnverified
					t.Logf("correct fix not verified: %s", why)
				}
				if fixed.Status != want {
					t.Errorf("correct fix: %s, want %s: %s", fixed, want, fixed.Detail)
				}
				why, unseen := unseenAxis[name]
				switch rejected := narrow.Status == replay.StatusVariantFailed; {
				case unseen && rejected:
					t.Errorf("narrow fix is rejected now; remove %s from unseenAxis", name)
				case unseen:
					t.Logf("narrow fix not rejected: %s", why)
				case !rejected:
					t.Errorf("narrow fix: %s, want variant_failed", narrow)
				}
			})
		}
	}
	if incidents != wantIncidents {
		t.Errorf("%d short incidents recorded, want %d", incidents, wantIncidents)
	}
}

// TestShortIncidentsWithASTVocab proves that seeding VerifyOptions with
// deterministic AST domain vocabulary extracted from bench/bugs.go rejects ALL
// 5 previously escaping unseenAxis narrow fixes (empty-order/1-2, nil-map/1-3)
// with StatusVariantFailed while keeping every general fix verified.
func TestShortIncidentsWithASTVocab(t *testing.T) {
	vocab, err := astfe.ExtractVocabFromDir(".", astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("ExtractVocabFromDir: %v", err)
	}
	for _, b := range Bugs() {
		if b.Name != "nil-map" && b.Name != "empty-order" {
			continue
		}
		for n := 1; n <= 3; n++ {
			name := fmt.Sprintf("%s/%d", b.Name, n)
			if _, ok := unseenAxis[name]; !ok {
				continue
			}
			short := b
			dropped := len(b.Events) - n
			short.Events = b.Events[dropped:]
			if !b.Start.IsZero() {
				short.Start = b.Start.Add(time.Duration(dropped) * 90 * time.Minute)
			}
			path, err := Record(short, t.TempDir())
			if err != nil {
				t.Fatalf("%s: record: %v", name, err)
			}
			t.Run(name, func(t *testing.T) {
				j, err := journal.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				opts := replay.VerifyOptions{
					Vocab:              vocab.Fields,
					VocabAddFields:     vocab.OptionalFields,
					VocabFieldSiblings: vocab.FieldSiblings,
				}
				fixed, err := replay.Verify(j, func() kavach.Handler { return b.New(Buggy) }, func() kavach.Handler { return b.New(Fixed) }, opts)
				if err != nil {
					t.Fatal(err)
				}
				narrow, err := replay.Verify(j, func() kavach.Handler { return b.New(Buggy) }, func() kavach.Handler { return b.New(Narrow) }, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("with AST vocab: fixed=%s (%d/%d) narrow=%s", fixed, fixed.Reproducing, fixed.Candidates, narrow)
				if fixed.Status != replay.StatusFixed {
					t.Errorf("correct fix: %s, want fixed: %s", fixed, fixed.Detail)
				}
				if narrow.Status != replay.StatusVariantFailed {
					t.Errorf("narrow fix: %s, want variant_failed", narrow)
				}
			})
		}
	}
}
