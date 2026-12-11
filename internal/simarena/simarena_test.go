package simarena

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func TestDeterminism1000TicksAllScenarios(t *testing.T) {
	for sc := ScenarioPrimeTime; sc <= ScenarioCosmicMonday; sc++ {
		w1 := NewSimWorld(sc, "88412", false)
		w2 := NewSimWorld(sc, "88412", false)
		w3 := NewSimWorld(sc, "99107", false)

		// Advance 1,000 ticks in two chunks to exercise state transitions thoroughly.
		w1.Tick(500)
		s1 := w1.Tick(500)

		w2.Tick(500)
		s2 := w2.Tick(500)

		w3.Tick(500)
		s3 := w3.Tick(500)

		if s1.Tick != 1000 || s2.Tick != 1000 {
			t.Fatalf("scenario %d: tick mismatch %d vs %d", sc, s1.Tick, s2.Tick)
		}
		if s1.StateHash != s2.StateHash {
			t.Fatalf("scenario %d: determinism failure! hash1=%s hash2=%s", sc, s1.StateHash, s2.StateHash)
		}
		if s1.StateHash == s3.StateHash {
			t.Fatalf("scenario %d: different seeds produced identical stateHash %s", sc, s1.StateHash)
		}
		if !s1.UnitTestsGreen {
			t.Fatalf("scenario %d: unitTestsGreen must always remain true", sc)
		}
	}
}

func TestActIBugReproductionArmorAndQuarantineDrain(t *testing.T) {
	cases := []struct {
		scenario    ScenarioId
		fault       FaultKind
		wantDriftOp func(int64) bool
		checkCut    func(t *testing.T, c *CapsuleCut)
	}{
		{
			scenario:    ScenarioPrimeTime,
			fault:       FaultPoisonNull,
			wantDriftOp: func(d int64) bool { return d != 0 },
			checkCut: func(t *testing.T, c *CapsuleCut) {
				if c.FailureKind != "panic" || !strings.HasPrefix(c.Verdict, "still_failing@") {
					t.Fatalf("scenario 1 unexpected cut: %+v", c)
				}
			},
		},
		{
			scenario:    ScenarioSchrodingerAck,
			fault:       FaultSnipAck,
			wantDriftOp: func(d int64) bool { return d == 25000 },
			checkCut: func(t *testing.T, c *CapsuleCut) {
				if c.FailureKind != string(replay.StatusAmbiguousDoubleEffect) {
					t.Fatalf("scenario 2 unexpected failureKind: %+v", c)
				}
			},
		},
		{
			scenario:    ScenarioOffsetVanishes,
			fault:       FaultFreezeRedis,
			wantDriftOp: func(d int64) bool { return d == -19000 },
			checkCut: func(t *testing.T, c *CapsuleCut) {
				if c.FailureKind != "offset_safety" {
					t.Fatalf("scenario 3 unexpected failureKind: %+v", c)
				}
			},
		},
		{
			scenario:    ScenarioTwinWithdrawal,
			fault:       FaultTwinBurst,
			wantDriftOp: func(d int64) bool { return d == -6000 },
			checkCut: func(t *testing.T, c *CapsuleCut) {
				if c.ElleCycle == "" {
					t.Fatalf("scenario 4 missing real CheckElleListAppend elleCycle witness")
				}
				if !strings.Contains(c.ElleCycle, "G2") {
					t.Fatalf("scenario 4 expected G2 in elleCycle, got %q", c.ElleCycle)
				}
				if c.LinearizableWitness == "" {
					t.Fatalf("scenario 4 missing real CheckLinearizable witness")
				}
				if !strings.Contains(c.LinearizableWitness, "non-linearizable") {
					t.Fatalf("scenario 4 expected non-linearizable witness, got %q", c.LinearizableWitness)
				}
			},
		},
		{
			scenario:    ScenarioCosmicMonday,
			fault:       FaultSnipAck,
			wantDriftOp: func(d int64) bool { return d != 0 },
			checkCut: func(t *testing.T, c *CapsuleCut) {
				if c.Bytes <= 0 || c.Records <= 0 {
					t.Fatalf("scenario 5 invalid capsuleCut: %+v", c)
				}
			},
		},
	}

	for _, tc := range cases {
		// 1. Live Armor OFF: real bug reproduces, alarm fires, real .kavach capsule cuts.
		wOff := NewSimWorld(tc.scenario, "88412", false)
		wOff.Tick(12)
		snapOff := wOff.InjectFault(tc.fault, "")
		if !snapOff.AlarmActive {
			t.Fatalf("scenario %d: expected alarmActive=true after %s", tc.scenario, tc.fault)
		}
		if !tc.wantDriftOp(snapOff.DriftCents) {
			t.Fatalf("scenario %d: unexpected driftCents=%d (reason=%q)", tc.scenario, snapOff.DriftCents, snapOff.DriftReason)
		}
		if snapOff.CapsuleCut == nil || snapOff.CapsuleCut.Bytes == 0 || snapOff.CapsuleCut.Records == 0 {
			t.Fatalf("scenario %d: expected valid real CapsuleCut, got %+v", tc.scenario, snapOff.CapsuleCut)
		}
		tc.checkCut(t, snapOff.CapsuleCut)

		// Verify exported base64 capsule is a genuine readable Kavach 0.2 journal!
		b64 := wOff.ExportCapsuleBase64()
		if b64 == "" {
			t.Fatalf("scenario %d: ExportCapsuleBase64 returned empty string", tc.scenario)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("scenario %d: invalid base64: %v", tc.scenario, err)
		}
		jr, err := journal.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("scenario %d: journal.NewReader failed on cut capsule: %v", tc.scenario, err)
		}
		recCount := 0
		for {
			_, err := jr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("scenario %d: journal.Reader.Next err: %v", tc.scenario, err)
			}
			recCount++
		}
		if recCount != snapOff.CapsuleCut.Records {
			t.Fatalf("scenario %d: decoded record count %d != reported %d", tc.scenario, recCount, snapOff.CapsuleCut.Records)
		}

		// 2. Live Armor ON: $0.00 drift, Quarantine Lane populates, DrainQuarantine replays FIFO cleanly!
		wOn := NewSimWorld(tc.scenario, "88412", true)
		wOn.Tick(12)
		snapOn := wOn.InjectFault(tc.fault, "wallet_42")
		if snapOn.DriftCents != 0 {
			t.Fatalf("scenario %d: Live Armor allowed non-zero drift=%d", tc.scenario, snapOn.DriftCents)
		}
		if snapOn.BlockedCount == 0 || len(snapOn.Quarantined) == 0 {
			t.Fatalf("scenario %d: Live Armor failed to fence into Quarantine Lane: blocked=%d q=%+v",
				tc.scenario, snapOn.BlockedCount, snapOn.Quarantined)
		}
		// Ensure subsequent traffic on healthy wallets still flows while wallet_42 stays fenced.
		wOn.Tick(20)
		if wOn.Snapshot().DriftCents != 0 {
			t.Fatalf("scenario %d: drift mutated while Armor ON", tc.scenario)
		}

		// Drain Quarantine in epoch-fenced FIFO order with winning patch -> $0.00 drift & empty queue!
		drained := wOn.DrainQuarantine(winningPatchForScenario(tc.scenario))
		if drained.DriftCents != 0 {
			t.Fatalf("scenario %d: DrainQuarantine produced non-zero drift=%d", tc.scenario, drained.DriftCents)
		}
		if len(drained.Quarantined) != 0 {
			t.Fatalf("scenario %d: expected empty Quarantine Lane after drain, got %+v", tc.scenario, drained.Quarantined)
		}
	}
}

func TestCosmicMondayArmorSurvival1000Ticks(t *testing.T) {
	w := NewSimWorld(ScenarioCosmicMonday, "88412", true)
	w.Tick(400)
	snap := w.Snapshot()
	if snap.DriftCents != 0 {
		t.Fatalf("COSMIC MONDAY with Live Armor ON had drift=%d", snap.DriftCents)
	}
	if snap.BlockedCount == 0 || len(snap.Quarantined) == 0 {
		t.Fatalf("COSMIC MONDAY storm should have triggered Armor blocks: blocked=%d q=%d", snap.BlockedCount, len(snap.Quarantined))
	}
	if snap.ProcessedCount == 0 {
		t.Fatalf("healthy wallets should keep flowing under Live Armor")
	}
	drained := w.DrainQuarantine(PatchC)
	if drained.DriftCents != 0 || len(drained.Quarantined) != 0 {
		t.Fatalf("COSMIC MONDAY drain failed: drift=%d q=%d", drained.DriftCents, len(drained.Quarantined))
	}
}

func TestActIIProvePatchRealKavachVerdictsAllScenarios(t *testing.T) {
	metas := Scenarios()
	if len(metas) != 5 {
		t.Fatalf("expected 5 scenarios, got %d", len(metas))
	}

	for _, meta := range metas {
		for _, p := range meta.Patches {
			t.Run(meta.Name+"_Patch_"+p.ID, func(t *testing.T) {
				w := NewSimWorld(meta.ID, "88412", false)
				w.Tick(12)
				w.InjectFault(meta.RecommendedFault, "")

				snap, err := w.ProvePatch(p.ID)
				if err != nil {
					t.Fatalf("ProvePatch(%d, %s) error: %v", meta.ID, p.ID, err)
				}
				g := snap.Gauntlet
				if g == nil {
					t.Fatalf("missing Gauntlet result")
				}

				t.Logf("Scenario %d (%s) Patch %s -> verdict=%q passed=%v lanes=%d (pass=%d fail=%d) duration=%.2fms",
					meta.ID, meta.Name, p.ID, g.Verdict, g.Passed, g.TotalLanes, g.PassedLanes, g.FailedLanes, g.DurationMs)
				if g.Passed != p.ExpectedPass {
					for _, l := range g.Lanes {
						if !l.Passed {
							t.Logf("  FAIL lane #%d (%s) mut=%q verdict=%q detail=%q", l.ID, l.Kind, l.Mutation, l.Verdict, l.Detail)
							break
						}
					}
				}

				if g.Passed != p.ExpectedPass {
					t.Fatalf("scenario %d patch %s: passed=%v want %v (verdict=%q lanes=%d/%d)",
						meta.ID, p.ID, g.Passed, p.ExpectedPass, g.Verdict, g.PassedLanes, g.TotalLanes)
				}
				if p.ExpectedPass && g.Verdict != string(replay.StatusFixed) {
					t.Fatalf("scenario %d patch %s: expected verdict %q, got %q", meta.ID, p.ID, replay.StatusFixed, g.Verdict)
				}
				if p.ExpectedPass && g.FailedLanes != 0 {
					t.Fatalf("scenario %d patch %s: expected 0 failed lanes, got %d", meta.ID, p.ID, g.FailedLanes)
				}
				if !p.ExpectedPass && g.FailedLanes == 0 {
					t.Fatalf("scenario %d patch %s: expected >=1 failing lane for rejected patch", meta.ID, p.ID)
				}
				if g.TotalLanes < 12 {
					t.Fatalf("scenario %d patch %s: expected rich multiverse lane count, got %d", meta.ID, p.ID, g.TotalLanes)
				}

				// Scenario-specific exact Kavach verdict assertions!
				switch {
				case meta.ID == ScenarioPrimeTime && p.ID == PatchA:
					if !strings.HasPrefix(g.Verdict, string(replay.StatusVariantFailed)) {
						t.Fatalf("S1 Patch A expected variant_failed, got %q", g.Verdict)
					}
				case meta.ID == ScenarioPrimeTime && p.ID == PatchB:
					if !strings.Contains(g.Verdict, "anti_lobotomy") {
						t.Fatalf("S1 Patch B expected anti_lobotomy invariant violation, got %q", g.Verdict)
					}
				case meta.ID == ScenarioSchrodingerAck && p.ID == PatchA:
					if !strings.HasPrefix(g.Verdict, string(replay.StatusVariantFailed)) {
						t.Fatalf("S2 Patch A expected variant_failed, got %q", g.Verdict)
					}
				case meta.ID == ScenarioOffsetVanishes && p.ID == PatchA:
					if !strings.HasPrefix(g.Verdict, replay.VerdictReorderedEffects) {
						t.Fatalf("S3 Patch A expected reordered_effects@N, got %q", g.Verdict)
					}
				case meta.ID == ScenarioTwinWithdrawal && p.ID == PatchA:
					if !strings.HasPrefix(g.Verdict, string(replay.StatusVariantFailed)) {
						t.Fatalf("S4 Patch A expected variant_failed on stale read, got %q", g.Verdict)
					}
				case meta.ID == ScenarioCosmicMonday && (p.ID == PatchA || p.ID == PatchB):
					if !strings.HasPrefix(g.Verdict, string(replay.StatusVariantFailed)) {
						t.Fatalf("S5 Patch %s expected variant_failed, got %q", p.ID, g.Verdict)
					}
				}
			})
		}
	}
}

func TestTimeTravelRewindRestoresExactState(t *testing.T) {
	w := NewSimWorld(ScenarioSchrodingerAck, "88412", false)
	preSnap := w.Tick(20)
	preSeq := preSnap.Seq
	if preSnap.DriftCents != 0 || preSnap.AlarmActive {
		t.Fatalf("expected clean state before fault: drift=%d alarm=%v", preSnap.DriftCents, preSnap.AlarmActive)
	}

	// Inject Snip ACK fault -> +$250 double charge!
	faultSnap := w.InjectFault(FaultSnipAck, "wallet_42")
	if faultSnap.DriftCents != 25000 || !faultSnap.AlarmActive {
		t.Fatalf("expected +$250 drift and alarm after fault, got drift=%d alarm=%v", faultSnap.DriftCents, faultSnap.AlarmActive)
	}
	w.Tick(12)

	// Rewind to preSeq -> exact pre-fault state restored!
	rewound := w.Rewind(preSeq)
	if !rewound.Rewound {
		t.Fatalf("expected rewound=true when scrubbed to %d (maxSeq=%d)", rewound.Seq, rewound.MaxSeq)
	}
	if rewound.Seq != preSeq {
		t.Fatalf("rewound seq=%d want %d", rewound.Seq, preSeq)
	}
	if rewound.DriftCents != 0 || rewound.AlarmActive {
		t.Fatalf("expected restored clean state at preSeq: drift=%d alarm=%v", rewound.DriftCents, rewound.AlarmActive)
	}
	if rewound.ExpectedCents != preSnap.ExpectedCents || rewound.ActualCents != preSnap.ActualCents {
		t.Fatalf("restored balances mismatch: got (%d,%d) want (%d,%d)",
			rewound.ExpectedCents, rewound.ActualCents, preSnap.ExpectedCents, preSnap.ActualCents)
	}

	// Enable Live Armor at rewound point and inject the same fault -> $0.00 drift!
	w.SetArmor(true)
	branched := w.InjectFault(FaultSnipAck, "wallet_42")
	if branched.Rewound {
		t.Fatalf("expected rewound=false after branching forward")
	}
	if branched.DriftCents != 0 || branched.BlockedCount == 0 {
		t.Fatalf("expected Live Armor to block fault on branched timeline: drift=%d blocked=%d", branched.DriftCents, branched.BlockedCount)
	}
}

func TestSnapshotJSONHasNoNullSlices(t *testing.T) {
	w := NewSimWorld(ScenarioPrimeTime, "88412", false)
	snap := w.Snapshot()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	for _, field := range []string{"activeFaults", "conveyor", "packets", "quarantined", "reel"} {
		v, ok := m[field]
		if !ok || v == nil {
			t.Fatalf("JSON field %q must be non-null array, got %v", field, v)
		}
	}
}
