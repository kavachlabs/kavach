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

func TestRenderDiffReorderedEffectsAndClockRotWarnings(t *testing.T) {
	diffJSON := `{
		"fixture": "capsules/01_retry.kavach",
		"verdict": "ok",
		"status": "ok",
		"old": "ok",
		"new": "ok",
		"old_bin": "./bin/old",
		"new_bin": "./bin/new",
		"variants": {"required": 0, "candidates": 0, "reproducing": 0, "passing": 0, "checks": []},
		"regressions": {"neighbours": 0, "candidates": 0, "counted": 0, "passing": 0, "checks": []},
		"reordered_effects": [
			{
				"step": 3,
				"seq": 3,
				"old_order": ["kafka:events_enriched", "kafka:events_charged_in_advance", "redis:zadd"],
				"new_order": ["redis:zadd", "kafka:events_enriched", "kafka:events_charged_in_advance"],
				"swapped_pairs": [
					{"before": "kafka:events_enriched", "after": "redis:zadd"},
					{"before": "kafka:events_charged_in_advance", "after": "redis:zadd"}
				]
			}
		],
		"warnings": [
			{
				"code": "reordered_effects",
				"step": 3,
				"seq": 3,
				"message": "patch moved \"redis:zadd\" ahead of \"kafka:events_enriched\" on step 3"
			},
			{
				"code": "clock_rot_warning",
				"step": 5,
				"seq": 5,
				"message": "possible wall-clock expiry rot on step 5: capsule is 144h0m0s old with 0 recorded clock reads",
				"detail": "emitted expiry/DLQ output(s) [kafka:events_dead_letter] absent from baseline"
			}
		],
		"effect_order_volatile": true
	}`

	for _, format := range []string{kreport.FormatMarkdown, kreport.FormatPR, kreport.FormatIssue} {
		out, err := kreport.Render([]byte(diffJSON), kreport.RenderOptions{Format: format})
		if err != nil {
			t.Fatalf("format %s: %v", format, err)
		}
		for _, want := range []string{
			"reordered_effects",
			"Patch moved `redis:zadd` ahead of `kafka:events_enriched`",
			"Patch moved `redis:zadd` ahead of `kafka:events_charged_in_advance`",
			"clock_rot_warning",
			"--rebase-timestamps",
			"env.Now()",
			"Effect Order Volatility",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("format %s missing %q:\n%s", format, want, out)
			}
		}
	}

	jsonOut, err := kreport.Render([]byte(diffJSON), kreport.RenderOptions{Format: kreport.FormatJSON})
	if err != nil {
		t.Fatalf("format json: %v", err)
	}
	var norm kreport.NormalizedReport
	if err := json.Unmarshal([]byte(jsonOut), &norm); err != nil {
		t.Fatalf("unmarshal normalized json: %v", err)
	}
	if len(norm.ReorderedEffects) != 1 || len(norm.ReorderedEffects[0].SwappedPairs) != 2 {
		t.Fatalf("expected reordered_effects in normalized JSON, got %+v", norm.ReorderedEffects)
	}
	if len(norm.Warnings) != 2 {
		t.Fatalf("expected 2 warnings in normalized JSON, got %+v", norm.Warnings)
	}
}

func TestRenderDiffMultiAggregatesReorderedAndWarnings(t *testing.T) {
	multi := `{
		"passed": true,
		"fixtures": [
			{
				"fixture": "a.kavach",
				"verdict": "ok",
				"status": "ok",
				"old": "ok",
				"new": "ok",
				"variants": {"required": 0, "candidates": 0, "reproducing": 0, "passing": 0, "checks": []},
				"regressions": {"neighbours": 0, "candidates": 0, "counted": 0, "passing": 0, "checks": []},
				"reordered_effects": [
					{
						"step": 2,
						"old_order": ["kafka:events_enriched", "redis:zadd"],
						"new_order": ["redis:zadd", "kafka:events_enriched"],
						"swapped_pairs": [{"before": "kafka:events_enriched", "after": "redis:zadd"}]
					}
				],
				"warnings": [
					{
						"code": "clock_rot_warning",
						"step": 2,
						"message": "possible wall-clock expiry rot on step 2"
					}
				]
			}
		]
	}`
	out, err := kreport.Render([]byte(multi), kreport.RenderOptions{Format: kreport.FormatPR})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Patch moved `redis:zadd` ahead of `kafka:events_enriched`") ||
		!strings.Contains(out, "clock_rot_warning") ||
		!strings.Contains(out, "--rebase-timestamps") {
		t.Fatalf("multi diff PR output missing expected sections:\n%s", out)
	}
}

func TestRenderRulesCheckLintWarningsAllFormats(t *testing.T) {
	payload := kreport.RulesCheckJSON{
		RuleCheckReport: replay.RuleCheckReport{
			Passed:  true,
			Summary: "2 rule(s): 2 pass",
			Rules: []replay.RuleCheckResult{
				{Name: "no_dup_enriched", Kind: "at_most_once_emit", Cases: 3, Status: "holds", MutationStatus: "caught", Passed: true},
				{Name: "enriched_before_refresh", Kind: "causal_order", Cases: 3, Status: "holds", MutationStatus: "caught", Passed: true},
			},
			LintWarnings: []replay.RuleLintWarning{
				{
					Code:    replay.LintSinkSemanticsConflict,
					Rule:    "no_dup_enriched",
					Sink:    "kafka:events_enriched",
					Message: "at_most_once_emit with retry_scope=all conflicts with idempotent at_least_once sink",
				},
				{
					Code:    replay.LintSagaEarlyEmitConflict,
					Rule:    "no_dup_enriched",
					Sink:    "kafka:events_enriched",
					Message: "on_error_emit_count: 0 conflicts with causal_order.before preceding retryable redis:zadd",
				},
			},
		},
		InvariantsPath: ".kavach/invariants.yaml",
		Capsules:       []string{"capsules/baseline.kavach"},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{kreport.FormatMarkdown, kreport.FormatPR, kreport.FormatIssue} {
		out, err := kreport.Render(raw, kreport.RenderOptions{Format: format})
		if err != nil {
			t.Fatalf("format %s: %v", format, err)
		}
		for _, want := range []string{
			"kavach rules check",
			"sink_semantics_conflict",
			"saga_early_emit_conflict",
			"kafka:events_enriched",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("format %s missing %q:\n%s", format, want, out)
			}
		}
	}
	jsonOut, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	var norm kreport.NormalizedReport
	if err := json.Unmarshal([]byte(jsonOut), &norm); err != nil {
		t.Fatal(err)
	}
	if norm.Kind != kreport.KindRulesCheck || len(norm.LintWarnings) != 2 {
		t.Fatalf("unexpected normalized rules_check report: %+v", norm)
	}
}

func TestRenderExploreV05InformationalBatchAndNonIdempotent(t *testing.T) {
	payload := kreport.ExploreJSON{
		ExploreReport: replay.ExploreReport{
			Seed:                 7,
			Budget:               32,
			SchedulesRun:         24,
			CapsulesScanned:      1,
			UniqueFindings:       2,
			NewFindings:          2,
			TotalFailures:        3,
			SuppressedDuplicates: 4,
			Passed:               false,
			Summary:              "24 schedule(s): 2 unique finding(s), 4 suppressed idempotent duplicate(s)",
			Findings: []replay.ExploreFinding{
				{
					ID:            "finding-01",
					Signature:     "invariant_violated(no_skipped_uncommitted_offset)",
					Status:        replay.FindingStatusNew,
					Fixture:       "capsules/lago_commit_baseline.kavach",
					Mutation:      "partial_batch_fail_then_next_batch (redis:zadd fault -> next batch)",
					Kind:          replay.KindBatchCommitAdvance,
					RetryDomain:   replay.RetryDomainInProcess,
					Verdict:       "invariant_violated(no_skipped_uncommitted_offset)@2",
					Detail:        "kafka:commit advanced partition 0 committed_offset to 3 past unresolved failed offset 1",
					HitCount:      2,
					OriginalSteps: 5,
					ShrunkSteps:   2,
					Shrunk:        true,
					SavedFile:     ".kavach/findings/finding-01.kavach",
				},
				{
					ID:          "finding-02",
					Signature:   "non_idempotent_duplicate: kafka:events_enriched key=tx-42",
					Status:      replay.FindingStatusNew,
					Fixture:     "capsules/lago_commit_baseline.kavach",
					Mutation:    "partial_batch_fail_then_rebalance",
					Kind:        replay.KindNonIdempotentDuplicate,
					RetryDomain: replay.RetryDomainRebalance,
					Verdict:     "non_idempotent_duplicate@3",
					Detail:      "duplicate emit on dedup_key $.transaction_id changed canonical payload",
					HitCount:    1,
				},
			},
			Informational: []replay.InformationalFinding{
				{
					Code:        replay.InformationalSuppressedDuplicate,
					Sink:        "kafka:events_enriched",
					Rule:        "no_dup_in_process",
					RetryDomain: replay.RetryDomainRebalance,
					DedupKey:    "$.transaction_id",
					Count:       4,
					Fixture:     "capsules/lago_commit_baseline.kavach",
					Message:     "identical-payload duplicate suppressed on idempotent sink",
				},
			},
			Warnings: []replay.Warning{
				{
					Code:    replay.WarningClockRot,
					Step:    1,
					Message: "possible wall-clock expiry rot on step 1",
				},
			},
		},
		Bin: "./bin/lago-host",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{kreport.FormatMarkdown, kreport.FormatPR, kreport.FormatIssue} {
		out, err := kreport.Render(raw, kreport.RenderOptions{Format: format})
		if err != nil {
			t.Fatalf("format %s: %v", format, err)
		}
		for _, want := range []string{
			"batch_commit_advance",
			"non_idempotent_duplicate",
			"in_process_retry",
			"rebalance_redelivery",
			"Suppressed Idempotent Duplicates",
			"suppressed_idempotent_duplicate",
			"kafka:events_enriched",
			"$.transaction_id",
			"clock_rot_warning",
			"--rebase-timestamps",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("format %s missing %q:\n%s", format, want, out)
			}
		}
	}
	jsonOut, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	var norm kreport.NormalizedReport
	if err := json.Unmarshal([]byte(jsonOut), &norm); err != nil {
		t.Fatal(err)
	}
	if norm.SuppressedDuplicates != 4 || len(norm.Informational) != 1 || len(norm.Warnings) != 1 {
		t.Fatalf("unexpected normalized v0.5 explore JSON: %+v", norm)
	}
}

func TestRenderExploreClimbAndCoverage(t *testing.T) {
	payload := kreport.ExploreJSON{
		ExploreReport: replay.ExploreReport{
			Seed:            1,
			Budget:          16,
			SchedulesRun:    24,
			CapsulesScanned: 1,
			UniqueFindings:  1,
			NewFindings:     1,
			Passed:          false,
			Summary:         "24 schedule(s) across 1 capsule(s): 1 unique finding(s) (1 new, 0 pre-existing, 0 fixed)",
			Climb: &replay.ClimbStats{
				Target:         "novelty",
				Rounds:         3,
				Schedules:      8,
				SeedsInvested:  4,
				MaxHopsReached: 2,
				BestScore:      3,
			},
			Coverage: &replay.CoverageSummary{
				Mode:          replay.CoverageModeGo,
				BlocksTotal:   100,
				BlocksCovered: 72,
				Pct:           72.0,
			},
			UncoveredHandlers: []replay.UncoveredFunc{
				{File: "ledger.go", Func: "HandleRefund", Line: 88, Blocks: 4},
			},
			Findings: []replay.ExploreFinding{
				{
					ID:            "finding-01",
					Status:        replay.FindingStatusNew,
					Kind:          replay.KindClimb,
					Hops:          2,
					Mutation:      "field + duplicate",
					Signature:     "panic: boom",
					HitCount:      1,
					OriginalSteps: 2,
					ShrunkSteps:   2,
				},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	md, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatMarkdown})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Climb", "Subprocess Coverage", "72.0%", "Top Uncovered Handlers", "HandleRefund", "**Hops**: `2`"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
}
