package replay_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func agedJournal(recordedAt string, env []journal.Fact, recs ...journal.Record) *journal.Journal {
	j := hostJournal(env, recs...)
	j.Header.Meta.RecordedAt = recordedAt
	return j
}

func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func hasWarningCode(ws []replay.Warning, code string) bool {
	for _, w := range ws {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestClockRotWarningDLQOutput(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 11, 55, 22, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	for _, dlqSink := range []string{"kafka:events_dead_letter", "kafka:events_dlq"} {
		t.Run(dlqSink, func(t *testing.T) {
			j := agedJournal(recorded.Format(time.RFC3339), nil,
				journal.Record{
					Type:   journal.TypeInput,
					Source: "kafka:events",
					Data:   []byte(`{"transaction_id":"tx_1","ingested_at":"2026-11-25T11:55:22Z"}`),
				},
				journal.Record{
					Type: journal.TypeOutput,
					Sink: "kafka:events_enriched",
					Data: []byte(`{"transaction_id":"tx_1"}`),
				},
			)

			// Handler checks wall-clock age against payload ingested_at (unvirtualized time.Since).
			h := func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					var ev struct {
						TransactionID string `json:"transaction_id"`
						IngestedAt    string `json:"ingested_at"`
					}
					if err := json.Unmarshal(in.Data, &ev); err != nil {
						return err
					}
					ingested, err := time.Parse(time.RFC3339, ev.IngestedAt)
					if err != nil {
						return err
					}
					if replayNow.Sub(ingested) >= 12*time.Hour {
						env.Emit(dlqSink, []byte(`{"transaction_id":"tx_1","reason":"expired"}`))
						return nil
					}
					env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"tx_1"}`))
					return nil
				})
			}

			res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
			if err != nil {
				t.Fatalf("RunWith: %v", err)
			}
			if res.Status != replay.StatusDiverged {
				t.Fatalf("status = %s, want diverged due to DLQ expiry", res.Status)
			}
			if !hasWarningCode(res.Warnings, replay.WarningClockRot) {
				t.Fatalf("expected clock_rot_warning, got %+v", res.Warnings)
			}
			w := res.Warnings[0]
			if w.Step != 1 || w.Seq != 1 || !strings.Contains(w.Detail, dlqSink) {
				t.Errorf("unexpected warning payload: %+v", w)
			}

			// Verify JSON serialization carries code, step, message, detail.
			raw, err := json.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			if m["code"] != "clock_rot_warning" || m["message"] == "" || m["detail"] == "" {
				t.Errorf("unexpected warning JSON: %s", raw)
			}
		})
	}
}

func TestClockRotWarningWallClockTimestampFields(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 11, 55, 22, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		output    string
		wantAlert bool
	}{
		{
			name:      "failed_at within 60s RFC3339",
			output:    `{"status":"failed","failed_at":"2026-12-01T11:59:30Z"}`,
			wantAlert: true,
		},
		{
			name:      "expired_at within 60s nested",
			output:    `{"meta":{"expired_at":"2026-12-01T12:00:25Z"}}`,
			wantAlert: true,
		},
		{
			name:      "timestamp within 60s unix seconds",
			output:    `{"timestamp":` + jsonNumber(replayNow.Add(-15*time.Second).Unix()) + `}`,
			wantAlert: true,
		},
		{
			name:      "timestamp within 60s unix millis",
			output:    `{"timestamp":` + jsonNumber(replayNow.Add(-10*time.Second).UnixMilli()) + `}`,
			wantAlert: true,
		},
		{
			name:      "failed_at outside 60s window",
			output:    `{"status":"failed","failed_at":"2026-12-01T11:58:00Z"}`,
			wantAlert: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := agedJournal(recorded.Format(time.RFC3339), nil,
				journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
				journal.Record{Type: journal.TypeOutput, Sink: "events:status", Data: []byte(`{"status":"ok","timestamp":"2026-11-25T11:55:22Z"}`)},
			)
			h := func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					env.Emit("events:status", []byte(tc.output))
					return nil
				})
			}
			res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
			if err != nil {
				t.Fatalf("RunWith: %v", err)
			}
			got := hasWarningCode(res.Warnings, replay.WarningClockRot)
			if got != tc.wantAlert {
				t.Fatalf("clock_rot_warning = %v, want %v (warnings=%+v)", got, tc.wantAlert, res.Warnings)
			}
		})
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestClockRotWarningNonFiringCases(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 11, 55, 22, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("fresh capsule under 1 hour", func(t *testing.T) {
		freshNow := recorded.Add(30 * time.Minute)
		j := agedJournal(recorded.Format(time.RFC3339), nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_dead_letter", []byte(`{"failed_at":"2026-11-25T12:25:20Z"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(freshNow)})
		if err != nil {
			t.Fatal(err)
		}
		if hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("fresh capsule should not emit clock_rot_warning: %+v", res.Warnings)
		}
	})

	t.Run("step recorded TypeClock reads", func(t *testing.T) {
		j := agedJournal(recorded.Format(time.RFC3339), nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: recorded.UnixNano()},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				_ = env.Now()
				env.Emit("kafka:events_dead_letter", []byte(`{"failed_at":"2026-12-01T12:00:00Z"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
		if err != nil {
			t.Fatal(err)
		}
		if hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("step with recorded clock reads should not emit clock_rot_warning: %+v", res.Warnings)
		}
	})

	t.Run("baseline already emitted DLQ", func(t *testing.T) {
		j := agedJournal(recorded.Format(time.RFC3339), nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_dead_letter", Data: []byte(`{"reason":"bad_schema"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_dead_letter", []byte(`{"reason":"bad_schema"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
		if err != nil {
			t.Fatal(err)
		}
		if hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("baseline DLQ should not emit clock_rot_warning: %+v", res.Warnings)
		}
	})

	t.Run("normal non-DLQ non-wall-clock output", func(t *testing.T) {
		j := agedJournal(recorded.Format(time.RFC3339), nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1","timestamp":"2026-11-25T11:55:22Z"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_enriched", []byte(`{"id":"1","timestamp":"2026-11-25T11:55:22Z"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != replay.StatusOK || hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("normal output should pass without warning: status=%s warnings=%+v", res.Status, res.Warnings)
		}
	})

	t.Run("baseline already emitted wall-clock timestamp", func(t *testing.T) {
		j := agedJournal(recorded.Format(time.RFC3339), nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "events:status", Data: []byte(`{"failed_at":"2026-12-01T11:59:50Z"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("events:status", []byte(`{"failed_at":"2026-12-01T11:59:50Z"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
		if err != nil {
			t.Fatal(err)
		}
		if hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("baseline recent timestamp should not emit clock_rot_warning: %+v", res.Warnings)
		}
	})

	t.Run("empty RecordedAt", func(t *testing.T) {
		j := agedJournal("", nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		)
		h := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_dead_letter", []byte(`{"failed_at":"2026-12-01T12:00:00Z"}`))
				return nil
			})
		}
		res, err := replay.RunWith(j, h, replay.Options{Now: fixedClock(replayNow)})
		if err != nil {
			t.Fatal(err)
		}
		if hasWarningCode(res.Warnings, replay.WarningClockRot) {
			t.Fatalf("empty RecordedAt should not emit clock_rot_warning: %+v", res.Warnings)
		}
	})
}

func TestRebaseTimestampsPreservesDiskAndShiftsAccurately(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) // exact delta = +6 days (518400s)
	delta := replayNow.Sub(recorded)

	origUnixSec := time.Date(2026, 11, 25, 11, 55, 22, 0, time.UTC).Unix()
	origUnixMS := time.Date(2026, 11, 25, 11, 55, 22, 123_000_000, time.UTC).UnixMilli()
	batchInner := `{"transaction_id":"tx_b1","ingested_at":"2026-11-25T11:55:22Z"}`
	batchInput := `[{"offset":10,"timestamp_ms":` + jsonNumber(origUnixMS) + `,"value_b64":"` + base64.StdEncoding.EncodeToString([]byte(batchInner)) + `"}]`

	inputJSON := `{` +
		`"transaction_id":"tx_1",` +
		`"ingested_at":"2026-11-25T11:55:22Z",` +
		`"created_at":"2026-11-25T11:55:22",` +
		`"updated_at":"2026-11-25T17:25:22+05:30",` +
		`"occurred_at":"2026-11-25T11:55:22.123456Z",` +
		`"timestamp":` + jsonNumber(origUnixSec) + `,` +
		`"event_time":` + jsonNumber(origUnixMS) + `,` +
		`"retry_time":500,` +
		`"meta":{"sent_at":"2026-11-25T11:55:00Z","expires_at":"2026-11-26T11:55:00Z"}` +
		`}`

	envFacts := []journal.Fact{
		{Key: "env.STARTED_AT", Form: journal.FactValue, Value: []byte("2026-11-25T11:50:00Z")},
		{Key: "env.EVENT_TIMESTAMP", Form: journal.FactValue, Value: []byte(jsonNumber(origUnixSec))},
		{Key: "env.PORT", Form: journal.FactValue, Value: []byte("8080")},
	}

	j := agedJournal(recorded.Format(time.RFC3339), envFacts,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(inputJSON)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx_1","ingested_at":"2026-11-25T11:55:22Z"}`)},
		journal.Record{Type: journal.TypeInput, Source: "kafka-batch:events", Position: "0:10-10", Data: []byte(batchInput)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx_b1"}`)},
	)

	// Write fixture to disk and snapshot its SHA-256 hash.
	fixturePath := filepath.Join(t.TempDir(), "aged.kavach")
	if err := journal.WriteFile(fixturePath, j.Header.Meta, j.Records); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	diskBefore, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	hashBefore := sha256.Sum256(diskBefore)

	loaded, err := journal.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	origInputCopy := string(loaded.Records[1].Data)

	// Direct unit check on RebaseJournalTimestamps.
	rebased, gotDelta := replay.RebaseJournalTimestamps(loaded, replayNow)
	if gotDelta != delta {
		t.Fatalf("delta = %s, want %s", gotDelta, delta)
	}
	// Verify environment facts shifted accurately while PORT remained untouched.
	factsByKey := map[string]string{}
	for _, f := range rebased.Records[0].Facts {
		factsByKey[f.Key] = string(f.Value)
	}
	if factsByKey["env.STARTED_AT"] != "2026-12-01T11:50:00Z" {
		t.Errorf("env.STARTED_AT = %q, want 2026-12-01T11:50:00Z", factsByKey["env.STARTED_AT"])
	}
	if factsByKey["env.EVENT_TIMESTAMP"] != jsonNumber(origUnixSec+int64(delta.Seconds())) {
		t.Errorf("env.EVENT_TIMESTAMP = %q, want %s", factsByKey["env.EVENT_TIMESTAMP"], jsonNumber(origUnixSec+int64(delta.Seconds())))
	}
	if factsByKey["env.PORT"] != "8080" {
		t.Errorf("env.PORT = %q, want 8080 (must not change)", factsByKey["env.PORT"])
	}

	// Verify in-memory replay receives shifted timestamps and succeeds cleanly.
	var seenInputs [][]byte
	h := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			seenInputs = append(seenInputs, append([]byte(nil), in.Data...))
			if in.Source == "kafka-batch:events" {
				var recs []struct {
					TimestampMS int64  `json:"timestamp_ms"`
					ValueB64    string `json:"value_b64"`
				}
				if err := json.Unmarshal(in.Data, &recs); err != nil {
					return err
				}
				if recs[0].TimestampMS != origUnixMS+delta.Milliseconds() {
					t.Errorf("batch timestamp_ms = %d, want %d", recs[0].TimestampMS, origUnixMS+delta.Milliseconds())
				}
				rawVal, err := base64.StdEncoding.DecodeString(recs[0].ValueB64)
				if err != nil {
					return err
				}
				var inner map[string]string
				if err := json.Unmarshal(rawVal, &inner); err != nil {
					return err
				}
				if inner["ingested_at"] != "2026-12-01T11:55:22Z" {
					t.Errorf("batch value_b64 ingested_at = %q, want 2026-12-01T11:55:22Z", inner["ingested_at"])
				}
				env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"tx_b1"}`))
				return nil
			}
			var ev struct {
				TransactionID string `json:"transaction_id"`
				IngestedAt    string `json:"ingested_at"`
				CreatedAt     string `json:"created_at"`
				UpdatedAt     string `json:"updated_at"`
				OccurredAt    string `json:"occurred_at"`
				Timestamp     int64  `json:"timestamp"`
				EventTime     int64  `json:"event_time"`
				RetryTime     int64  `json:"retry_time"`
				Meta          struct {
					SentAt    string `json:"sent_at"`
					ExpiresAt string `json:"expires_at"`
				} `json:"meta"`
			}
			if err := json.Unmarshal(in.Data, &ev); err != nil {
				return err
			}
			if ev.IngestedAt != "2026-12-01T11:55:22Z" {
				t.Errorf("ingested_at = %q, want 2026-12-01T11:55:22Z", ev.IngestedAt)
			}
			if ev.CreatedAt != "2026-12-01T11:55:22" {
				t.Errorf("naive created_at = %q, want 2026-12-01T11:55:22", ev.CreatedAt)
			}
			if ev.UpdatedAt != "2026-12-01T17:25:22+05:30" {
				t.Errorf("offset updated_at = %q, want 2026-12-01T17:25:22+05:30", ev.UpdatedAt)
			}
			if ev.OccurredAt != "2026-12-01T11:55:22.123456Z" {
				t.Errorf("nano occurred_at = %q, want 2026-12-01T11:55:22.123456Z", ev.OccurredAt)
			}
			if ev.Timestamp != origUnixSec+int64(delta.Seconds()) {
				t.Errorf("unix sec timestamp = %d, want %d", ev.Timestamp, origUnixSec+int64(delta.Seconds()))
			}
			if ev.EventTime != origUnixMS+delta.Milliseconds() {
				t.Errorf("unix ms event_time = %d, want %d", ev.EventTime, origUnixMS+delta.Milliseconds())
			}
			if ev.RetryTime != 500 {
				t.Errorf("retry_time = %d, want 500 (small duration must not shift)", ev.RetryTime)
			}
			if ev.Meta.SentAt != "2026-12-01T11:55:00Z" || ev.Meta.ExpiresAt != "2026-12-02T11:55:00Z" {
				t.Errorf("nested meta = %+v", ev.Meta)
			}
			ingested, err := time.Parse(time.RFC3339, ev.IngestedAt)
			if err != nil {
				return err
			}
			if replayNow.Sub(ingested) >= 12*time.Hour {
				env.Emit("kafka:events_dead_letter", []byte(`{"reason":"expired"}`))
				return nil
			}
			env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"tx_1","ingested_at":"`+ev.IngestedAt+`"}`))
			return nil
		})
	}

	res, err := replay.RunWith(loaded, h, replay.Options{
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("RunWith rebase: %v", err)
	}
	if res.Status != replay.StatusOK {
		t.Fatalf("RunWith rebase status = %s (%s), want ok", res.Status, res.Detail)
	}
	if hasWarningCode(res.Warnings, replay.WarningClockRot) {
		t.Fatalf("rebased replay should not emit clock_rot_warning: %+v", res.Warnings)
	}
	if len(seenInputs) != 2 {
		t.Fatalf("expected 2 inputs replayed, got %d", len(seenInputs))
	}

	// Original loaded journal in memory must be untouched.
	if string(loaded.Records[1].Data) != origInputCopy {
		t.Fatalf("loaded journal was mutated in-place")
	}
	if loaded.Header.Meta.RecordedAt != recorded.Format(time.RFC3339) {
		t.Fatalf("loaded RecordedAt mutated: %q", loaded.Header.Meta.RecordedAt)
	}

	// File on disk must be byte-for-byte identical.
	diskAfter, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(diskAfter) != hashBefore {
		t.Fatalf("on-disk fixture %s was modified by RebaseTimestamps!", fixturePath)
	}
}

func TestRebaseTimestampsHostAndVerify(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// 1. Host replay with RebaseTimestamps shifts genesis env var before starting host process.
	envFacts := []journal.Fact{
		{Key: "env.KAVACH_CONF_TS", Form: journal.FactValue, Value: []byte("2026-11-25T11:55:22Z")},
	}
	hostJ := agedJournal(recorded.Format(time.RFC3339), envFacts,
		opsInput(`[{"op":"getenv","name":"KAVACH_CONF_TS"}]`),
		// Expect rebased timestamp output (trace output is not JSON so we pass a marker for lenient replay).
		marker(journal.MarkerError, "recorded"),
	)
	hres, err := replay.RunHostWith(hostJ, conformanceHost(t), replay.Options{
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("RunHostWith rebase: %v", err)
	}
	if hres.Status != replay.StatusFixed || len(hres.Steps) != 1 || len(hres.Steps[0].Outputs) != 1 {
		t.Fatalf("unexpected host rebase result: %s (%s) steps=%+v", hres, hres.Detail, hres.Steps)
	}
	if got := string(hres.Steps[0].Outputs[0].Data); got != "2026-12-01T11:55:22Z" {
		t.Fatalf("host received KAVACH_CONF_TS = %q, want 2026-12-01T11:55:22Z", got)
	}
	// Original journal env fact untouched.
	if string(hostJ.Records[0].Facts[0].Value) != "2026-11-25T11:55:22Z" {
		t.Fatalf("hostJ env fact mutated: %q", hostJ.Records[0].Facts[0].Value)
	}

	// HostPool.RunWith with RebaseTimestamps also shifts genesis env before spawning host.
	pool, err := replay.NewHostPool(conformanceHost(t))
	if err != nil {
		t.Fatalf("NewHostPool: %v", err)
	}
	defer pool.Close()
	pres, err := pool.RunWith(hostJ, replay.Options{
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("HostPool.RunWith rebase: %v", err)
	}
	if pres.Status != replay.StatusFixed || string(pres.Steps[0].Outputs[0].Data) != "2026-12-01T11:55:22Z" {
		t.Fatalf("HostPool rebase got status=%s output=%q", pres.Status, pres.Steps[0].Outputs[0].Data)
	}

	// 2. Verify without RebaseTimestamps fires clock_rot_warning; with RebaseTimestamps passes cleanly.
	makeTTLHandler := func(fixed bool) func() kavach.Handler {
		return func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ev struct {
					ID         string `json:"id"`
					IngestedAt string `json:"ingested_at"`
					Fail       bool   `json:"fail,omitempty"`
				}
				if err := json.Unmarshal(in.Data, &ev); err != nil {
					return err
				}
				ts, err := time.Parse(time.RFC3339, ev.IngestedAt)
				if err != nil {
					return err
				}
				if replayNow.Sub(ts) >= 12*time.Hour {
					env.Emit("kafka:events_dead_letter", []byte(`{"id":"`+ev.ID+`","failed_at":"`+replayNow.Format(time.RFC3339)+`"}`))
					return nil
				}
				if ev.Fail && !fixed {
					return os.ErrInvalid
				}
				env.Emit("kafka:events_enriched", []byte(`{"id":"`+ev.ID+`","ingested_at":"`+ev.IngestedAt+`"}`))
				return nil
			})
		}
	}

	incJ := agedJournal(recorded.Format(time.RFC3339), nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1","ingested_at":"2026-11-25T11:55:22Z"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1","ingested_at":"2026-11-25T11:55:22Z"}`)},
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"2","ingested_at":"2026-11-25T11:55:23Z","fail":true}`)},
		journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "invalid argument"},
	)

	vRot, err := replay.Verify(incJ, makeTTLHandler(false), makeTTLHandler(true), replay.VerifyOptions{
		MinVariants: -1,
		Now:         fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("Verify without rebase: %v", err)
	}
	if vRot.Status != replay.StatusDiverged {
		t.Fatalf("without rebase: status = %s, want diverged", vRot.Status)
	}
	if !hasWarningCode(vRot.Warnings, replay.WarningClockRot) {
		t.Fatalf("without rebase: expected clock_rot_warning in %+v", vRot.Warnings)
	}

	vRebased, err := replay.Verify(incJ, makeTTLHandler(false), makeTTLHandler(true), replay.VerifyOptions{
		MinVariants:      -1,
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("Verify with rebase: %v", err)
	}
	if vRebased.Status != replay.StatusFixed || !vRebased.Passed() {
		t.Fatalf("with rebase: status = %s (%s), want fixed", vRebased.Status, vRebased.Detail)
	}
	if hasWarningCode(vRebased.Warnings, replay.WarningClockRot) {
		t.Fatalf("with rebase: unexpected clock_rot_warning in %+v", vRebased.Warnings)
	}
}

func TestRebaseTimestampsGatewayKeyArgsAndSubsecondDelta(t *testing.T) {
	// Reproduces Lago's real Nov 25 capsule pattern:
	// - fractional-second RecordedAt and replayNow (would cause 1s skew if
	//   Unix-second timestamps rounded while RFC3339 strings truncated)
	// - Unix-second input "timestamp" queried as RFC3339 strings inside pg:select
	//   "key_args" (with a freshly hashed op_fingerprint at replay time)
	// - SQL response containing typed {"t":"time","v":"..."} cells (including
	//   zero sentinel "0001-01-01T00:00:00Z" which must NOT be shifted)
	recorded := time.Date(2026, 11, 25, 12, 21, 10, 686_441_000, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 9, 58, 912_345_000, time.UTC)
	// now - recorded = 143h48m48.225904s -> whole-second delta = 143h48m48s (517728s).
	// Wait: test a fractional part > 0.5s too (e.g. .912345 - .100000 = .812345s) so
	// math.Round would have differed from Truncate by +1s!
	recorded = time.Date(2026, 11, 25, 12, 21, 10, 100_000_000, time.UTC)
	replayNow = time.Date(2026, 12, 1, 12, 9, 58, 900_000_000, time.UTC)

	origEventTS := time.Date(2026, 1, 15, 11, 0, 10, 0, time.UTC) // 1768474810
	origStartTS := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)  // 1h before event
	wantDelta := replayNow.Sub(recorded).Truncate(time.Second)

	sqlOp := `SELECT "id","started_at","zero_ts" FROM "subscriptions" WHERE organization_id = ? AND external_id = ? AND started_at <= ? AND (terminated_at IS NULL OR terminated_at >= ?) LIMIT ?`
	recReq := `{"driver":"pg","normalized_op":` + mustJSONString(sqlOp) + `,"key_args":["org-acme","ext_sub_acme","2026-01-15T11:00:10Z","2026-01-15T11:00:10Z","1"],"op_fingerprint":"old_fp_1111"}`
	recResp := `{"columns":["id","started_at","zero_ts"],"rows":[[{"t":"string","v":"sub-acme-01"},{"t":"time","v":"2026-01-15T10:00:00Z"},{"t":"time","v":"0001-01-01T00:00:00Z"}]]}`

	j := agedJournal(recorded.Format(time.RFC3339Nano), nil,
		journal.Record{
			Type:   journal.TypeInput,
			Source: "kafka:events_raw",
			Data:   []byte(`{"organization_id":"org-acme","external_subscription_id":"ext_sub_acme","ingested_at":"2026-11-25T12:21:10","timestamp":` + jsonNumber(origEventTS.Unix()) + `,"transaction_id":"tx-acme-001"}`),
		},
		journal.Record{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  "pg:select",
			Request:  []byte(recReq),
			Response: []byte(recResp),
		},
		journal.Record{
			Type: journal.TypeOutput,
			Sink: "kafka:events_enriched",
			Data: []byte(`{"transaction_id":"tx-acme-001","timestamp":` + jsonNumber(origEventTS.Unix()) + `}`),
		},
	)

	h := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var ev struct {
				OrgID         string `json:"organization_id"`
				ExtSubID      string `json:"external_subscription_id"`
				IngestedAt    string `json:"ingested_at"`
				Timestamp     int64  `json:"timestamp"`
				TransactionID string `json:"transaction_id"`
			}
			if err := json.Unmarshal(in.Data, &ev); err != nil {
				return err
			}
			ingested, err := time.Parse("2006-01-02T15:04:05", ev.IngestedAt)
			if err != nil {
				return err
			}
			if replayNow.Sub(ingested) >= 12*time.Hour {
				env.Emit("kafka:events_dead_letter", []byte(`{"reason":"expired"}`))
				return nil
			}
			tsStr := time.Unix(ev.Timestamp, 0).UTC().Format(time.RFC3339)
			// Live host computes a fresh op_fingerprint from shifted key_args;
			// Tier 2b KeyedTemplate must match strictly with zero skew.
			liveReq := `{"driver":"pg","normalized_op":` + mustJSONString(sqlOp) + `,"key_args":["` + ev.OrgID + `","` + ev.ExtSubID + `","` + tsStr + `","` + tsStr + `","1"],"op_fingerprint":"new_fp_9999"}`
			respBytes, err := env.Query("pg:select", []byte(liveReq))
			if err != nil {
				return err
			}
			var resp struct {
				Rows [][]struct {
					T string `json:"t"`
					V string `json:"v"`
				} `json:"rows"`
			}
			if err := json.Unmarshal(respBytes, &resp); err != nil {
				return err
			}
			startedAt, err := time.Parse(time.RFC3339, resp.Rows[0][1].V)
			if err != nil {
				return err
			}
			wantStart := origStartTS.Add(wantDelta)
			if !startedAt.Equal(wantStart) {
				t.Errorf("rebased DB started_at = %s, want %s", startedAt.Format(time.RFC3339), wantStart.Format(time.RFC3339))
			}
			if !startedAt.Before(time.Unix(ev.Timestamp, 0).UTC()) {
				t.Errorf("DB started_at %s should remain before shifted event timestamp %s", startedAt, tsStr)
			}
			if resp.Rows[0][2].V != "0001-01-01T00:00:00Z" {
				t.Errorf("zero sentinel time was mutated to %q", resp.Rows[0][2].V)
			}
			env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"`+ev.TransactionID+`","timestamp":`+jsonNumber(ev.Timestamp)+`}`))
			return nil
		})
	}

	res, err := replay.RunWith(j, h, replay.Options{
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
	})
	if err != nil {
		t.Fatalf("RunWith strict rebase: %v", err)
	}
	if res.Status != replay.StatusOK {
		t.Fatalf("strict rebase status = %s (%s), want ok", res.Status, res.Detail)
	}
	if res.Steps[0].ReorderedGateways != 0 {
		t.Errorf("ReorderedGateways = %d, want 0", res.Steps[0].ReorderedGateways)
	}
	if hasWarningCode(res.Warnings, replay.WarningClockRot) {
		t.Errorf("unexpected clock_rot_warning: %+v", res.Warnings)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
