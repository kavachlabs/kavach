package bench

import (
	"testing"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// TestUnseenOp verifies the closed-world gap without AST vocabulary, and proves
// that feeding deterministic Go AST domain vocabulary extracted from bench/bugs.go
// closes the blind spot: the narrow restock-only fix is now rejected with
// StatusVariantFailed on the 1-event recording at $0 LLM tokens.
func TestUnseenOp(t *testing.T) {
	j, err := journal.ReadFile("testdata/unseen-op/incident.kavach")
	if err != nil {
		t.Fatal(err)
	}
	var build func(Mode) func() kavach.Handler
	for _, b := range Bugs() {
		if b.Name == "nil-map" {
			build = func(m Mode) func() kavach.Handler { return func() kavach.Handler { return b.New(m) } }
		}
	}
	verifyWith := func(m Mode, opts replay.VerifyOptions) *replay.Verification {
		v, err := replay.Verify(j, build(Buggy), build(m), opts)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Closed-world baseline (no AST vocab): narrow fix escapes.
	if v := verifyWith(Fixed, replay.VerifyOptions{}); v.Status != replay.StatusFixed {
		t.Errorf("correct fix (no vocab): %s: %s", v, v.Detail)
	}
	if v := verifyWith(Narrow, replay.VerifyOptions{}); v.Status != replay.StatusFixed {
		t.Errorf("narrow fix (no vocab): %s, want %s", v, replay.StatusFixed)
	}

	// With deterministic AST vocabulary extracted from bench/bugs.go ($0 tokens):
	// "return" is harvested from `switch ev.Op { case "restock", "return": }` and
	// immediately rejects the narrow fix while the general fix stays verified.
	vocab, err := astfe.ExtractVocabFromDir(".", astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("ExtractVocabFromDir: %v", err)
	}
	astOpts := replay.VerifyOptions{
		Vocab:          vocab.Fields,
		VocabAddFields: vocab.OptionalFields,
	}
	if v := verifyWith(Fixed, astOpts); v.Status != replay.StatusFixed {
		t.Errorf("correct fix (with AST vocab): %s: %s", v, v.Detail)
	}
	if v := verifyWith(Narrow, astOpts); v.Status != replay.StatusVariantFailed {
		t.Errorf("narrow fix (with AST vocab): %s, want %s", v, replay.StatusVariantFailed)
	}

	// The same event as a return: the narrow fix is wrong.
	ret := *j
	ret.Records = append([]journal.Record(nil), j.Records...)
	for i := range ret.Records {
		if ret.Records[i].Type == journal.TypeInput {
			ret.Records[i].Data = []byte(`{"id":"s1","op":"return","wh":"wh-3","sku":"bolt","qty":7}`)
		}
	}
	for m, want := range map[Mode]replay.Status{Fixed: replay.StatusFixed, Narrow: replay.StatusStillFailing} {
		r, err := replay.Run(&ret, build(m))
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != want {
			t.Errorf("%s build on a return: %s, want %s", m, r, want)
		}
	}
}
