package kreport_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/compose"
	"github.com/kavachlabs/kavach/internal/kreport"
	"github.com/kavachlabs/kavach/replay"
)

func TestRenderExploreAllFormats(t *testing.T) {
	payload := kreport.ExploreJSON{
		ExploreReport: replay.ExploreReport{
			Seed:            42,
			Budget:          64,
			SchedulesRun:    48,
			CapsulesScanned: 2,
			UniqueFindings:  2,
			NewFindings:     1,
			PreExisting:     1,
			FixedFindings:   1,
			TotalFailures:   5,
			Passed:          false,
			Summary:         "48 schedule(s) across 2 capsule(s): 2 unique finding(s) (1 new, 1 pre-existing, 1 fixed)",
			Findings: []replay.ExploreFinding{
				{
					ID:            "finding-01",
					Signature:     "panic: nil pointer in charge",
					Status:        replay.FindingStatusNew,
					Fixture:       "testdata/orders.kavach",
					Mutation:      "ambiguous-commit (timeout -> 23505)",
					Kind:          replay.KindGatewayFault,
					Verdict:       "still_failing@3",
					Detail:        "panic: nil pointer in charge",
					HitCount:      4,
					OriginalSteps: 6,
					ShrunkSteps:   2,
					Shrunk:        true,
					SavedFile:     ".kavach/findings/finding-01.kavach",
				},
				{
					ID:        "finding-02",
					Signature: "error: legacy timeout",
					Status:    replay.FindingStatusPreExisting,
					Reason:    "tracked in JIRA-42",
					Fixture:   "testdata/legacy.kavach",
					HitCount:  1,
				},
			},
			Fixed: []replay.ExploreFinding{
				{
					ID:        "fixed-01",
					Signature: "panic: old rounding bug",
					Status:    replay.FindingStatusFixed,
					Reason:    "resolved in PR #10",
					Fixture:   "testdata/orders.kavach",
				},
			},
			InvariantStats: []replay.InvariantStat{
				{Name: "bal_non_neg", Kind: "non_negative", Cases: 12, Status: "holds"},
				{Name: "typo_rule", Kind: "non_negative", Cases: 0, Status: "vacuous", Detail: "rule evaluated 0 cases"},
			},
		},
		Bin: "./bin/orders",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	// Issue format: honest autonomous exploration attribution + replay cmd + vacuous cases table.
	issueOut, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatIssue})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[kavach explore]",
		"Autonomous single-build fault exploration",
		"not from a `kavach diff` fix verification",
		"kavach replay .kavach/findings/finding-01.kavach --bin ./bin/orders",
		"kavach findings accept 'panic: nil pointer in charge'",
		"| `bal_non_neg` | `non_negative` | 12 | `holds` |",
		"| `typo_rule` | `non_negative` | 0 | ⚠️ `vacuous` |",
		"Fixed Known Findings",
		"panic: old rounding bug",
	} {
		if !strings.Contains(issueOut, want) {
			t.Fatalf("issue output missing %q:\n%s", want, issueOut)
		}
	}

	// PR comment format.
	prOut, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatPR})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prOut, "❌ NEW FINDINGS") || !strings.Contains(prOut, "Pre-existing") {
		t.Fatalf("unexpected PR output:\n%s", prOut)
	}

	// JSON format.
	jsonOut, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	var norm kreport.NormalizedReport
	if err := json.Unmarshal([]byte(jsonOut), &norm); err != nil {
		t.Fatal(err)
	}
	if norm.Kind != kreport.KindExplore || norm.Passed || len(norm.Commands) != 1 {
		t.Fatalf("unexpected normalized explore report: %+v", norm)
	}
}

func TestRenderDiffDistinguishesFromExplore(t *testing.T) {
	diffJSON := `{
		"fixture": "testdata/incident.kavach",
		"verdict": "variant_failed(4)@12",
		"status": "variant_failed",
		"detail": "variant 4 (clock shifted by -5m): still_failing@12",
		"old": "still_failing@12",
		"new": "fixed",
		"old_bin": "./bin/old",
		"new_bin": "./bin/new",
		"variants": {
			"required": 10,
			"candidates": 32,
			"reproducing": 12,
			"passing": 11,
			"checks": [
				{
					"id": 4,
					"mutation": "clock shifted by -5m",
					"kind": "clock",
					"incident_seq": 12,
					"reproduces": true,
					"old": "still_failing@12",
					"new": "still_failing@12",
					"passed": false,
					"file": "/tmp/v04.kavach",
					"detail": "still_failing@12"
				}
			]
		},
		"regressions": {
			"neighbours": 2,
			"candidates": 8,
			"counted": 8,
			"passing": 8,
			"checks": []
		},
		"invariant_stats": [
			{"name": "bal_non_neg", "kind": "non_negative", "cases": 5, "status": "holds"}
		]
	}`

	issueOut, err := kreport.Render([]byte(diffJSON), kreport.RenderOptions{Format: kreport.FormatIssue})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[kavach diff]",
		"Fix verification (`kavach diff` comparing `--old` vs `--new` builds)",
		"kavach replay /tmp/v04.kavach --bin ./bin/new",
		"| `bal_non_neg` | `non_negative` | 5 | `holds` |",
	} {
		if !strings.Contains(issueOut, want) {
			t.Fatalf("diff issue output missing %q:\n%s", want, issueOut)
		}
	}

	mdOut, err := kreport.Render([]byte(diffJSON), kreport.RenderOptions{Format: kreport.FormatMarkdown})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mdOut, "distinct from `kavach explore`") {
		t.Fatalf("expected diff md to distinguish from explore:\n%s", mdOut)
	}
}

func TestRenderComposeExploreAndRun(t *testing.T) {
	comp := kreport.ComposeJSON{
		ExploreReport: compose.ExploreReport{
			BaselinePassed: true,
			TrialsRun:      10,
			Findings: []compose.Finding{
				{
					ID:               "finding-001-seed-3",
					Confirmed:        true,
					ConfirmSuccesses: 2,
					ConfirmAttempts:  2,
					OriginalSchedule: compose.Schedule{Seed: 3, Actions: []compose.FaultAction{{Step: 1, Kind: compose.KindKill, Service: "db"}, {Step: 2, Kind: compose.KindPause, Service: "app"}}},
					MinimalSchedule:  compose.Schedule{Seed: 3, Actions: []compose.FaultAction{{Step: 1, Kind: compose.KindKill, Service: "db"}}},
					MinimalResult: compose.RunResult{
						Passed: false,
						Failures: []compose.CheckFailure{
							{Kind: "always", Name: "no_split_brain", Message: "two primaries"},
						},
					},
				},
			},
		},
		ReproDirs: map[string]string{
			"finding-001-seed-3": ".kavach/findings/finding-001-seed-3",
		},
	}
	raw, err := json.Marshal(comp)
	if err != nil {
		t.Fatal(err)
	}
	out, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatIssue})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[kavach compose]",
		"Black-box Docker Compose fault exploration",
		"kavach compose run --schedule",
		"no_split_brain",
		".kavach/findings/finding-001-seed-3/repro.sh",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("compose issue output missing %q:\n%s", want, out)
		}
	}
}
