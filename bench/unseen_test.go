package bench

import (
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// TestUnseenOp pins a known gap. The fixture, built by hand, is one restock of a
// warehouse that was never seeded. A return crashes the same way, but the word
// "return" is not in the recording, so no variant contains it and a fix that
// handles only restocks is accepted. Once variants can use values from
// elsewhere, the narrow fix must be rejected: change want below.
func TestUnseenOp(t *testing.T) {
	const want = replay.StatusFixed // should be replay.StatusVariantFailed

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
	verify := func(m Mode) *replay.Verification {
		v, err := replay.Verify(j, build(Buggy), build(m), replay.VerifyOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := verify(Fixed); v.Status != replay.StatusFixed {
		t.Errorf("correct fix: %s: %s", v, v.Detail)
	}
	if v := verify(Narrow); v.Status != want {
		t.Errorf("narrow fix: %s, want %s", v, want)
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
