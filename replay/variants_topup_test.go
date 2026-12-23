package replay_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func variantsOf(t *testing.T, j *journal.Journal, opts replay.VariantOptions) []*journal.Journal {
	t.Helper()
	vs, err := replay.VariantsWithOptions(j, opts)
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

func mutationsOf(vs []*journal.Journal, kind string) string {
	var out []string
	for _, v := range vs {
		if v.Header.Meta.Variant.Kind == kind {
			out = append(out, v.Header.Meta.Variant.Mutation)
		}
	}
	return strings.Join(out, "\n")
}

// withoutIdentity encodes everything replay sees of a variant.
func withoutIdentity(t *testing.T, v *journal.Journal) string {
	t.Helper()
	var b bytes.Buffer
	for _, r := range v.Records {
		e, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(e)
	}
	return b.String()
}

func TestBoundaryFieldMutations(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{`{"n":7}`, []string{`"n" 7 → -1`, `"n" 7 → 2147483647`, `"n" 7 → 9223372036854775807`, `"n" 7 → null`, `"n" 7 → "7"`}},
		{`{"s":"abc"}`, []string{`"s" "abc" → ""`, `"s" "abc" → null`, `"s" "abc" → "ABC"`, `"s" "abc" → 0`}},
		{`{"s":"12"}`, []string{`"s" "12" → 12`}},
		{`{"b":true}`, []string{`"b" true → null`, `"b" true → "true"`}},
		{`{"f":2.5}`, []string{`"f" 2.5 → -2.5`, `"f" 2.5 → null`, `"f" 2.5 → "2.5"`}},
		{`{"a":["x"]}`, []string{`"a" ["x"] → []`, `"a" ["x"] → null`, `"a"[0] "x" → ""`, `"a"[0] "x" → null`}},
		{`{"p":{"q":{"n":7}}}`, []string{`"p.q.n" 7 → null`, `"p.q.n" 7 → -1`, `"p.q" {"n":7} → {}`, `"p.q" {"n":7} → null`}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			j := makeJSONIncidentJournal([]string{tc.input}, nil, nil)
			got := mutationsOf(variantsOf(t, j, replay.VariantOptions{}), replay.KindField) + "\n"
			for _, w := range tc.want {
				if !strings.Contains(got, ": "+w+"\n") {
					t.Errorf("missing %s in:\n%s", w, got)
				}
			}
		})
	}
}

func TestBoundaryMutationsLeaveMetadataAlone(t *testing.T) {
	j := makeJSONIncidentJournal([]string{`{"n":7,"trace_id":"t1","email":"a@b.c"}`}, nil, nil)
	for _, v := range variantsOf(t, j, replay.VariantOptions{}) {
		if m := v.Header.Meta.Variant.Mutation; strings.Contains(m, "trace_id") || strings.Contains(m, "email") {
			t.Errorf("metadata mutated: %s", m)
		}
	}
}

func TestSmallInputsGetMorePairs(t *testing.T) {
	j := makeJSONIncidentJournal([]string{`{"n":7,"s":"abc"}`}, nil, nil)
	got := mutationsOf(variantsOf(t, j, replay.VariantOptions{}), replay.KindPair)
	if n := strings.Count(got, "\n") + 1; n < 6 {
		t.Errorf("%d pair variants, want at least 6:\n%s", n, got)
	}
}

// A clock variant of a service that never reads the clock through the SDK
// must still change something: it moves the timestamps in the inputs.
func TestClockVariantsShiftEventTimesWithoutClockReads(t *testing.T) {
	j := makeJSONIncidentJournal([]string{
		`{"n":1,"created_at":"2026-01-15T10:00:00Z"}`,
		`{"n":2,"created_at":1768471200}`,
	}, nil, nil)
	found := map[string]bool{}
	for _, v := range variantsOf(t, j, replay.VariantOptions{}) {
		info := v.Header.Meta.Variant
		if info.Kind != replay.KindClock {
			continue
		}
		var inputs []string
		for _, r := range v.Records {
			if r.Type == journal.TypeInput {
				inputs = append(inputs, string(r.Data))
			}
		}
		switch {
		case strings.HasSuffix(info.Mutation, "event times shifted by +36h"):
			found["all"] = true
			want := []string{
				`{"n":1,"created_at":"2026-01-16T22:00:00Z"}`,
				fmt.Sprintf(`{"n":2,"created_at":%d}`, 1768471200+36*3600),
			}
			if inputs[0] != want[0] || inputs[1] != want[1] {
				t.Errorf("%s: got %v, want %v", info.Mutation, inputs, want)
			}
		case strings.HasSuffix(info.Mutation, "event time skewed by -1h"):
			found["failing"] = true
			if !strings.Contains(inputs[0], "2026-01-15T10:00:00Z") || !strings.Contains(inputs[1], fmt.Sprint(1768471200-3600)) {
				t.Errorf("%s: got %v", info.Mutation, inputs)
			}
		}
	}
	if !found["all"] || !found["failing"] {
		t.Errorf("missing event-time variants, found %v", found)
	}
}

// incidentAsReplayed encodes j as withoutIdentity does a variant, which holds
// no markers or outputs.
func incidentAsReplayed(t *testing.T, j *journal.Journal) string {
	t.Helper()
	c := *j
	c.Records = nil
	for _, r := range j.Records {
		if r.Type != journal.TypeMarker && r.Type != journal.TypeOutput {
			c.Records = append(c.Records, r)
		}
	}
	return withoutIdentity(t, &c)
}

// Shifting a clock nobody read gives an exact copy of the incident, which
// passes whenever the incident does and so must not count as a variant.
func TestVariantsAreDistinctFromTheIncident(t *testing.T) {
	for name, j := range map[string]*journal.Journal{
		"no clock":   makeJSONIncidentJournal([]string{`{"id":"e1","n":7}`}, nil, nil),
		"clock":      makeJSONIncidentJournal([]string{`{"id":"e1","n":7}`}, []int64{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()}, nil),
		"event time": makeJSONIncidentJournal([]string{`{"n":7,"at":"2026-01-15T10:00:00Z"}`}, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			seen := map[string]string{incidentAsReplayed(t, j): "the incident"}
			for _, v := range variantsOf(t, j, replay.VariantOptions{}) {
				info := v.Header.Meta.Variant
				key := withoutIdentity(t, v)
				if prev, dup := seen[key]; dup {
					t.Errorf("%q is the same journal as %q", info.Mutation, prev)
				}
				seen[key] = info.Mutation
			}
		})
	}
}

func TestTopUpRespectsBudgetKindsAndIDs(t *testing.T) {
	var fields []string
	for i := range 12 {
		fields = append(fields, fmt.Sprintf(`"k%d":%d`, i, i+10))
	}
	big := makeJSONIncidentJournal([]string{"{" + strings.Join(fields, ",") + "}"}, nil, nil)
	vs := variantsOf(t, big, replay.VariantOptions{})
	if len(vs) != replay.MaxCandidates {
		t.Errorf("%d variants, want the full budget of %d", len(vs), replay.MaxCandidates)
	}
	for i, v := range vs {
		if v.Header.Meta.Variant.ID != i+1 {
			t.Fatalf("variant %d has ID %d", i+1, v.Header.Meta.Variant.ID)
		}
	}

	small := makeJSONIncidentJournal([]string{`{"n":7,"at":"2026-01-15T10:00:00Z"}`}, nil, nil)
	for _, v := range variantsOf(t, small, replay.VariantOptions{ExcludeKinds: []string{"clock", "pair"}}) {
		if k := v.Header.Meta.Variant.Kind; k == replay.KindClock || k == replay.KindPair {
			t.Errorf("excluded kind %s generated: %s", k, v.Header.Meta.Variant.Mutation)
		}
	}
}

// Null and type swaps are for the incident only. Regression variants compare
// outputs with the old build, where a fix may rightly treat null differently.
func TestRegressionVariantsGetNoBoundaryValues(t *testing.T) {
	j := makeJSONIncidentJournal([]string{`{"op":"a","n":7}`, `{"op":"a","n":8}`}, nil, nil)
	rvs, err := replay.RegressionVariants(j, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rvs) == 0 {
		t.Fatal("no regression variants")
	}
	for _, v := range rvs {
		if m := v.Header.Meta.Variant.Mutation; strings.Contains(m, "→ null") || strings.Contains(m, "2147483647") {
			t.Errorf("boundary value in a regression variant: %s", m)
		}
	}
}
