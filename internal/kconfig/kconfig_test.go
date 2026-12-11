package kconfig_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
)

func TestParseAndMarshalConfigRoundTrip(t *testing.T) {
	raw := `
# Kavach service config
---
service: events-processor
mode: driver # zero-memrepo driver wrapping
pii: standard
ring_path: /dev/shm/kavach/events.shm
vault_path: .kavach/capsules
variants: 25
drivers: [pgx, go-redis, franz-go, net/http]
`
	cfg, err := kconfig.ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}
	want := &kconfig.Config{
		Service:   "events-processor",
		Mode:      kconfig.ModeDriver,
		PII:       kconfig.PIIScrubStandard,
		RingPath:  "/dev/shm/kavach/events.shm",
		VaultPath: ".kavach/capsules",
		Variants:  25,
		Drivers:   []string{"pgx", "go-redis", "franz-go", "net/http"},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}

	out, err := kconfig.MarshalConfig(cfg)
	if err != nil {
		t.Fatalf("MarshalConfig failed: %v", err)
	}
	back, err := kconfig.ParseConfig(out)
	if err != nil {
		t.Fatalf("ParseConfig(MarshalConfig) failed: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v\nyaml:\n%s", back, want, out)
	}
}

func TestParseConfigBlockDriversAndFileIO(t *testing.T) {
	raw := "service: \"ledger:v2 #main\"\r\nmode: scoped\r\npii: strict\r\ndrivers:\r\n  - pgx/v5\r\n  - 'go-redis/v9'\r\n"
	cfg, err := kconfig.ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}
	if cfg.Service != "ledger:v2 #main" || cfg.Mode != "scoped" || cfg.PII != "strict" ||
		!reflect.DeepEqual(cfg.Drivers, []string{"pgx/v5", "go-redis/v9"}) {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, kconfig.DefaultConfigFile)
	if err := kconfig.WriteConfig(path, cfg); err != nil {
		t.Fatalf("WriteConfig failed: %v", err)
	}
	loaded, err := kconfig.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if !reflect.DeepEqual(loaded, cfg) {
		t.Fatalf("LoadConfig mismatch:\ngot  %+v\nwant %+v", loaded, cfg)
	}
}

func TestParseAndMarshalSpecInvariants(t *testing.T) {
	// Exact example from frictionless-onboarding-spec.md §4 + non_negative & conservation.
	raw := `
service: events-processor
invariants:
  - name: atomic_single_emit_on_retry
    kind: at_most_once_emit
    sink: kafka:events_charged_in_advance
    key: $.transaction_id
    on_error_emit_count: 0

  - name: no_silent_billing_drop
    kind: anti_lobotomy
    sinks: [kafka:events_enriched, kafka:events_charged_in_advance]
    min_ratio_vs_baseline: 1.0

  - name: balance_never_negative
    kind: non_negative
    sinks:
      - pg:exec
      - kafka:balances
    field: $.balance

  - name: double_entry_zero_sum
    kind: conservation
    sink: ledger:entries
    key: $.tx_id
    field: $.delta
    expr: "sum(delta) == 0"
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v", err)
	}
	want := &kconfig.InvariantsFile{
		Service: "events-processor",
		Invariants: []kconfig.InvariantRule{
			{
				Name:             "atomic_single_emit_on_retry",
				Kind:             kconfig.KindAtMostOnceEmit,
				Sink:             "kafka:events_charged_in_advance",
				Key:              "$.transaction_id",
				OnErrorEmitCount: kconfig.IntPtr(0),
			},
			{
				Name:               "no_silent_billing_drop",
				Kind:               kconfig.KindAntiLobotomy,
				Sinks:              []string{"kafka:events_enriched", "kafka:events_charged_in_advance"},
				MinRatioVsBaseline: 1.0,
			},
			{
				Name:  "balance_never_negative",
				Kind:  kconfig.KindNonNegative,
				Sinks: []string{"pg:exec", "kafka:balances"},
				Field: "$.balance",
			},
			{
				Name:  "double_entry_zero_sum",
				Kind:  kconfig.KindConservation,
				Sink:  "ledger:entries",
				Key:   "$.tx_id",
				Field: "$.delta",
				Expr:  "sum(delta) == 0",
			},
		},
	}
	if !reflect.DeepEqual(inv, want) {
		t.Fatalf("parsed mismatch:\ngot  %+v\nwant %+v", inv, want)
	}

	// Ensure on_error_emit_count: 0 is preserved distinctly from nil!
	if inv.Invariants[0].OnErrorEmitCount == nil || *inv.Invariants[0].OnErrorEmitCount != 0 {
		t.Fatalf("expected OnErrorEmitCount=0, got %v", inv.Invariants[0].OnErrorEmitCount)
	}
	if inv.Invariants[1].OnErrorEmitCount != nil {
		t.Fatalf("expected nil OnErrorEmitCount on rule 1, got %v", inv.Invariants[1].OnErrorEmitCount)
	}

	b, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("MarshalInvariants failed: %v", err)
	}
	if !strings.Contains(string(b), "on_error_emit_count: 0\n") {
		t.Errorf("expected explicit on_error_emit_count: 0 in YAML:\n%s", b)
	}
	if !strings.Contains(string(b), "min_ratio_vs_baseline: 1.0\n") {
		t.Errorf("expected min_ratio_vs_baseline: 1.0 in YAML:\n%s", b)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, kconfig.DefaultInvariantsFile)
	if err := kconfig.WriteInvariants(path, inv); err != nil {
		t.Fatalf("WriteInvariants failed: %v", err)
	}
	if found := kconfig.FindInvariantsFile(dir); found != path {
		t.Fatalf("FindInvariantsFile = %q, want %q", found, path)
	}
	back, err := kconfig.LoadInvariants(path)
	if err != nil {
		t.Fatalf("LoadInvariants failed: %v", err)
	}
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v\nyaml:\n%s", back, want, b)
	}
}

func TestParseEmptyInvariantsAndValidationErrors(t *testing.T) {
	inv, err := kconfig.ParseInvariants([]byte("service: demo\ninvariants: []\n"))
	if err != nil || inv.Service != "demo" || len(inv.Invariants) != 0 {
		t.Fatalf("empty invariants failed: %+v, %v", inv, err)
	}
	if found := kconfig.FindInvariantsFile(t.TempDir()); found != "" {
		t.Fatalf("expected empty FindInvariantsFile, got %q", found)
	}

	badConfigs := []string{
		"mode: bogus\n",
		"pii: unknown\n",
		"variants: -3\n",
		"variants: notanumber\n",
		"\tservice: tabbed\n",
		"drivers: [unclosed\n",
	}
	for _, s := range badConfigs {
		if _, err := kconfig.ParseConfig([]byte(s)); err == nil {
			t.Errorf("expected error for config %q", s)
		}
	}

	badInvs := []string{
		"invariants:\n  - kind: at_most_once_emit\n", // missing name
		"invariants:\n  - name: a\n    kind: bogus\n",
		"invariants:\n  - name: a\n    kind: at_most_once_emit\n    on_error_emit_count: -1\n",
		"invariants:\n  - name: a\n    kind: anti_lobotomy\n    min_ratio_vs_baseline: -0.5\n",
		"invariants:\n  - name: a\n    kind: non_negative\n", // missing field
		"invariants:\n  - name: a\n    kind: conservation\n", // missing field
		"invariants:\n  - name: dup\n    kind: at_most_once_emit\n  - name: dup\n    kind: anti_lobotomy\n",
	}
	for _, s := range badInvs {
		if _, err := kconfig.ParseInvariants([]byte(s)); err == nil {
			t.Errorf("expected error for invariants %q", s)
		}
	}
	// Verify os.Stat missing file returns error.
	if _, err := kconfig.LoadInvariants(filepath.Join(t.TempDir(), "missing.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected not-exist error, got %v", err)
	}
}

func TestParseAndMarshalNewInvariantModalities(t *testing.T) {
	raw := `
service: payments
invariants:
  - name: refund_sometimes_seen
    kind: sometimes
    sink: kafka:events
    match: '$.type == "refund"'
    value: refund

  - name: order_eventually_settled
    kind: eventually
    sinks: [kafka:orders, kafka:settlements]
    anchor: '$.status == "created"'
    target: '$.status == "settled"'
    within_steps: 5
    within_ms: 15000

  - name: currency_never_changes
    kind: value_keep
    sink: ledger:entries
    key: $.order_id
    field: $.currency
    once_set: true
    value: USD
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v", err)
	}
	want := &kconfig.InvariantsFile{
		Service: "payments",
		Invariants: []kconfig.InvariantRule{
			{
				Name:  "refund_sometimes_seen",
				Kind:  kconfig.KindSometimes,
				Sink:  "kafka:events",
				Match: `$.type == "refund"`,
				Value: "refund",
			},
			{
				Name:        "order_eventually_settled",
				Kind:        kconfig.KindEventually,
				Sinks:       []string{"kafka:orders", "kafka:settlements"},
				Anchor:      `$.status == "created"`,
				Target:      `$.status == "settled"`,
				WithinSteps: 5,
				WithinMS:    15000,
			},
			{
				Name:    "currency_never_changes",
				Kind:    kconfig.KindValueKeep,
				Sink:    "ledger:entries",
				Key:     "$.order_id",
				Field:   "$.currency",
				OnceSet: true,
				Value:   "USD",
			},
		},
	}
	if !reflect.DeepEqual(inv, want) {
		t.Fatalf("parsed mismatch:\ngot  %+v\nwant %+v", inv, want)
	}

	b, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("MarshalInvariants failed: %v", err)
	}
	back, err := kconfig.ParseInvariants(b)
	if err != nil {
		t.Fatalf("round-trip ParseInvariants failed: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v\nyaml:\n%s", back, want, b)
	}

	badNew := []string{
		"invariants:\n  - name: s\n    kind: sometimes\n",
		"invariants:\n  - name: s\n    kind: sometimes\n    match: ok\n    within_steps: -1\n",
		"invariants:\n  - name: e\n    kind: eventually\n    target: done\n",
		"invariants:\n  - name: e\n    kind: eventually\n    anchor: start\n",
		"invariants:\n  - name: e\n    kind: eventually\n    anchor: start\n    target: done\n    within_ms: -5\n",
		"invariants:\n  - name: e\n    kind: eventually\n    anchor: start\n    target: done\n    within_steps: -2\n",
		"invariants:\n  - name: v\n    kind: value_keep\n",
		"invariants:\n  - name: v\n    kind: value_keep\n    field: $.a\n    once_set: maybe\n",
		"invariants:\n  - name: e\n    kind: eventually\n    anchor: a\n    target: b\n    within_ms: notnum\n",
	}
	for _, s := range badNew {
		if _, err := kconfig.ParseInvariants([]byte(s)); err == nil {
			t.Errorf("expected error for invalid new invariant %q", s)
		}
	}
}

func TestKnownFindingsParseMarshalAndIO(t *testing.T) {
	raw := `
service: ledger
findings:
  - signature: "clock:wall_ttl:lease.go:42"
    reason: "Legacy metrics timestamp only, not used for lease expiry"
    added_at: "2026-11-30T10:00:00Z"
    fixture: testdata/lease.kavach

  - signature: "writes:no_idempotency:handler.go:88"
    reason: "Read-only webhook validation endpoint"
    added_at: "2026-11-30T10:05:00Z"
`
	kf, err := kconfig.ParseKnownFindings([]byte(raw))
	if err != nil {
		t.Fatalf("ParseKnownFindings failed: %v", err)
	}
	want := &kconfig.KnownFindingsFile{
		Service: "ledger",
		Findings: []kconfig.KnownFinding{
			{
				Signature: "clock:wall_ttl:lease.go:42",
				Reason:    "Legacy metrics timestamp only, not used for lease expiry",
				AddedAt:   "2026-11-30T10:00:00Z",
				Fixture:   "testdata/lease.kavach",
			},
			{
				Signature: "writes:no_idempotency:handler.go:88",
				Reason:    "Read-only webhook validation endpoint",
				AddedAt:   "2026-11-30T10:05:00Z",
			},
		},
	}
	if !reflect.DeepEqual(kf, want) {
		t.Fatalf("parsed mismatch:\ngot  %+v\nwant %+v", kf, want)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, kconfig.DefaultKnownFindingsFile)
	if err := kconfig.WriteKnownFindings(path, kf); err != nil {
		t.Fatalf("WriteKnownFindings failed: %v", err)
	}
	if found := kconfig.FindKnownFindingsFile(dir); found != path {
		t.Fatalf("FindKnownFindingsFile = %q, want %q", found, path)
	}
	loaded, err := kconfig.LoadKnownFindings(path)
	if err != nil {
		t.Fatalf("LoadKnownFindings failed: %v", err)
	}
	if !reflect.DeepEqual(loaded, want) {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v", loaded, want)
	}

	// Empty findings round-trip.
	empty, err := kconfig.ParseKnownFindings([]byte("service: demo\nfindings: []\n"))
	if err != nil || empty.Service != "demo" || len(empty.Findings) != 0 {
		t.Fatalf("empty known findings failed: %+v, %v", empty, err)
	}

	// Validation errors.
	badKF := []string{
		"findings:\n  - reason: missing sig\n",
		"findings:\n  - signature: dup\n  - signature: dup\n",
		"\tservice: bad\n",
	}
	for _, s := range badKF {
		if _, err := kconfig.ParseKnownFindings([]byte(s)); err == nil {
			t.Errorf("expected error for known findings %q", s)
		}
	}
	if _, err := kconfig.LoadKnownFindings(filepath.Join(t.TempDir(), "missing.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected not-exist error, got %v", err)
	}
}

func TestParseAndMarshalV05LagoContractRoundTrip(t *testing.T) {
	// Full Lago v0.5 contract combining sinks:, causal_order, offset_safety,
	// at_least_once_emit, and at_most_once_emit with retry_scope.
	raw := `
# Lago events-processor v0.5 distributed contract
service: events-processor
sinks:
  # ClickHouse ReplacingMergeTree deduplicates on transaction_id
  kafka:events_enriched:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.transaction_id
    downstream: clickhouse ReplacingMergeTree
  kafka:events_charged_in_advance:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.transaction_id
    downstream: lago-api fee table (unique pay_in_advance_event_transaction_id)
  kafka:events_dead_letter:
    delivery: at_least_once
    idempotent: false
    downstream: dead-letter topic
  "kafka:audit:v2":
    delivery: exactly_once
    idempotent: true
    dedup_key: $.event_id
invariants:
  - name: enriched_before_api_triggers
    kind: causal_order
    before: kafka:events_enriched
    after:
      - kafka:events_charged_in_advance
      - redis:zadd
    key: $.transaction_id
    scope: step
    require_before_present: true

  - name: outbox_before_webhook
    kind: causal_order
    before: pg:insert
    after: [http:POST, kafka:webhooks]
    key: $.order_id
    scope: trace
    require_before_present: false

  - name: no_skipped_uncommitted_offset
    kind: offset_safety
    source: kafka:events
    commit_sink: kafka:commit
    seek_sink: kafka:seek
    dlq_sink: kafka:events_dead_letter
    forbid_commit_past_failed: true
    retry_containment: rewind_or_pause

  - name: enriched_delivered_or_dlq
    kind: at_least_once_emit
    sink: kafka:events_enriched
    dlq_sink: kafka:events_dead_letter
    key: $.transaction_id
    consistent_payload_on_retry: true
    ignore_fields: [$.ingested_at, $.traced_at]

  - name: no_in_process_duplicate_emit
    kind: at_most_once_emit
    sink: kafka:events_charged_in_advance
    key: $.transaction_id
    retry_scope: in_process
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v", err)
	}

	want := &kconfig.InvariantsFile{
		Service: "events-processor",
		Sinks: map[string]kconfig.SinkSpec{
			"kafka:events_enriched": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: true,
				DedupKey:   "$.transaction_id",
				Downstream: "clickhouse ReplacingMergeTree",
			},
			"kafka:events_charged_in_advance": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: true,
				DedupKey:   "$.transaction_id",
				Downstream: "lago-api fee table (unique pay_in_advance_event_transaction_id)",
			},
			"kafka:events_dead_letter": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: false,
				Downstream: "dead-letter topic",
			},
			"kafka:audit:v2": {
				Delivery:   kconfig.DeliveryExactlyOnce,
				Idempotent: true,
				DedupKey:   "$.event_id",
			},
		},
		Invariants: []kconfig.InvariantRule{
			{
				Name:                 "enriched_before_api_triggers",
				Kind:                 kconfig.KindCausalOrder,
				Before:               "kafka:events_enriched",
				After:                []string{"kafka:events_charged_in_advance", "redis:zadd"},
				Key:                  "$.transaction_id",
				Scope:                kconfig.ScopeStep,
				RequireBeforePresent: kconfig.BoolPtr(true),
			},
			{
				Name:                 "outbox_before_webhook",
				Kind:                 kconfig.KindCausalOrder,
				Before:               "pg:insert",
				After:                []string{"http:POST", "kafka:webhooks"},
				Key:                  "$.order_id",
				Scope:                kconfig.ScopeTrace,
				RequireBeforePresent: kconfig.BoolPtr(false),
			},
			{
				Name:                   "no_skipped_uncommitted_offset",
				Kind:                   kconfig.KindOffsetSafety,
				Source:                 "kafka:events",
				CommitSink:             "kafka:commit",
				SeekSink:               "kafka:seek",
				DLQSink:                "kafka:events_dead_letter",
				ForbidCommitPastFailed: kconfig.BoolPtr(true),
				RetryContainment:       kconfig.RetryContainmentRewindOrPause,
			},
			{
				Name:                     "enriched_delivered_or_dlq",
				Kind:                     kconfig.KindAtLeastOnceEmit,
				Sink:                     "kafka:events_enriched",
				DLQSink:                  "kafka:events_dead_letter",
				Key:                      "$.transaction_id",
				ConsistentPayloadOnRetry: true,
				IgnoreFields:             []string{"$.ingested_at", "$.traced_at"},
			},
			{
				Name:       "no_in_process_duplicate_emit",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_charged_in_advance",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
		},
	}

	if !reflect.DeepEqual(inv, want) {
		t.Fatalf("parsed mismatch:\ngot  %+v\nwant %+v", inv, want)
	}

	// Verify explicit pointer bools are preserved distinctly (true vs false).
	if inv.Invariants[0].RequireBeforePresent == nil || !*inv.Invariants[0].RequireBeforePresent {
		t.Fatalf("expected RequireBeforePresent=true on rule 0, got %v", inv.Invariants[0].RequireBeforePresent)
	}
	if inv.Invariants[1].RequireBeforePresent == nil || *inv.Invariants[1].RequireBeforePresent {
		t.Fatalf("expected RequireBeforePresent=false on rule 1, got %v", inv.Invariants[1].RequireBeforePresent)
	}
	if inv.Invariants[1].EffectiveRequireBeforePresent() {
		t.Fatalf("expected EffectiveRequireBeforePresent()=false when explicitly set to false")
	}

	// Verify deterministic YAML marshaling and file round-trip.
	out1, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("MarshalInvariants failed: %v", err)
	}
	out2, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("second MarshalInvariants failed: %v", err)
	}
	if string(out1) != string(out2) {
		t.Fatalf("MarshalInvariants is not deterministic:\n--- out1 ---\n%s\n--- out2 ---\n%s", out1, out2)
	}
	if !strings.Contains(string(out1), "require_before_present: false\n") {
		t.Errorf("expected explicit require_before_present: false in marshaled YAML:\n%s", out1)
	}
	if !strings.Contains(string(out1), "kafka:events_enriched:\n") {
		t.Errorf("expected unquoted colon sink key in marshaled YAML:\n%s", out1)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, kconfig.DefaultInvariantsFile)
	if err := kconfig.WriteInvariants(path, inv); err != nil {
		t.Fatalf("WriteInvariants failed: %v", err)
	}
	back, err := kconfig.LoadInvariants(path)
	if err != nil {
		t.Fatalf("LoadInvariants failed: %v", err)
	}
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("YAML round-trip mismatch:\ngot  %+v\nwant %+v\nyaml:\n%s", back, want, out1)
	}

	// Verify JSON round-trip matches all schema tags.
	jb, err := json.Marshal(inv)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var fromJSON kconfig.InvariantsFile
	if err := json.Unmarshal(jb, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(&fromJSON, want) {
		t.Fatalf("JSON round-trip mismatch:\ngot  %+v\nwant %+v\njson: %s", &fromJSON, want, jb)
	}
}

func TestV05FlowMappingsBlockListsAndSpecialKeys(t *testing.T) {
	raw := `
service: billing-worker
sinks:
  kafka:events_enriched: {delivery: at_least_once, idempotent: true, dedup_key: $.transaction_id}
  "kafka:trailing:": {delivery: at_most_once, downstream: "ClickHouse: table"}
  'http://hook.local:8080/v1': {"delivery":"at_least_once","idempotent":true,"dedup_key":"$.id"}
invariants:
  - name: block_ignore_fields
    kind: at_least_once_emit
    sink: kafka:events_enriched
    consistent_payload_on_retry: true
    ignore_fields:
      - $.ingested_at
      - $.traced_at

  - {name: flow_causal, kind: causal_order, before: kafka:a, after: [kafka:b, redis:zadd]}

  - name: explicit_forbid_false
    kind: offset_safety
    source: kafka:events
    commit_sink: kafka:commit
    forbid_commit_past_failed: false
    retry_containment: pause
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v", err)
	}
	if len(inv.Sinks) != 3 {
		t.Fatalf("expected 3 sinks, got %d: %+v", len(inv.Sinks), inv.Sinks)
	}
	if got := inv.Sinks["kafka:events_enriched"]; got.Delivery != kconfig.DeliveryAtLeastOnce || !got.Idempotent || got.DedupKey != "$.transaction_id" {
		t.Fatalf("unexpected inline flow sink: %+v", got)
	}
	if got := inv.Sinks["kafka:trailing:"]; got.Delivery != kconfig.DeliveryAtMostOnce || got.Downstream != "ClickHouse: table" {
		t.Fatalf("unexpected trailing-colon sink: %+v", got)
	}
	if got := inv.Sinks["http://hook.local:8080/v1"]; got.Delivery != kconfig.DeliveryAtLeastOnce || !got.Idempotent || got.DedupKey != "$.id" {
		t.Fatalf("unexpected URL sink: %+v", got)
	}

	if !reflect.DeepEqual(inv.Invariants[0].IgnoreFields, []string{"$.ingested_at", "$.traced_at"}) {
		t.Fatalf("unexpected block ignore_fields: %+v", inv.Invariants[0].IgnoreFields)
	}
	if inv.Invariants[1].Before != "kafka:a" || !reflect.DeepEqual(inv.Invariants[1].After, []string{"kafka:b", "redis:zadd"}) {
		t.Fatalf("unexpected flow_causal rule: %+v", inv.Invariants[1])
	}
	if inv.Invariants[2].ForbidCommitPastFailed == nil || *inv.Invariants[2].ForbidCommitPastFailed {
		t.Fatalf("expected explicit ForbidCommitPastFailed=false, got %v", inv.Invariants[2].ForbidCommitPastFailed)
	}
	if inv.Invariants[2].EffectiveForbidCommitPastFailed() {
		t.Fatalf("expected EffectiveForbidCommitPastFailed()=false")
	}

	// Marshal and re-parse to verify special keys (including trailing colon) round-trip cleanly.
	b, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("MarshalInvariants failed: %v", err)
	}
	back, err := kconfig.ParseInvariants(b)
	if err != nil {
		t.Fatalf("re-parse failed: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(back, inv) {
		t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v\nyaml:\n%s", back, inv, b)
	}

	// Empty flow sinks map and sinks-only file (zero invariants).
	emptySinks, err := kconfig.ParseInvariants([]byte("service: demo\nsinks: {}\ninvariants: []\n"))
	if err != nil || len(emptySinks.Sinks) != 0 || len(emptySinks.Invariants) != 0 {
		t.Fatalf("empty sinks map failed: %+v, %v", emptySinks, err)
	}
	sinksOnly := &kconfig.InvariantsFile{
		Service: "sinks-only",
		Sinks: map[string]kconfig.SinkSpec{
			"kafka:events": {Delivery: kconfig.DeliveryAtLeastOnce, Idempotent: true},
		},
	}
	sb, err := kconfig.MarshalInvariants(sinksOnly)
	if err != nil {
		t.Fatalf("MarshalInvariants(sinksOnly) failed: %v", err)
	}
	sinksOnlyBack, err := kconfig.ParseInvariants(sb)
	if err != nil {
		t.Fatalf("ParseInvariants(sinksOnly) failed: %v\n%s", err, sb)
	}
	if !reflect.DeepEqual(sinksOnlyBack, sinksOnly) {
		t.Fatalf("sinksOnly round-trip mismatch:\ngot  %+v\nwant %+v", sinksOnlyBack, sinksOnly)
	}
}

func TestV05HelpersAndDefaults(t *testing.T) {
	raw := `
service: defaults-demo
sinks:
  kafka:events:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.id
  kafka:raw:
    delivery: at_most_once
invariants:
  - name: default_causal
    kind: causal_order
    before: kafka:a
    after: [kafka:b]
    require_before_present: null

  - name: default_offset
    kind: offset_safety
    source: kafka:events
    commit_sink: kafka:commit
    forbid_commit_past_failed: ~

  - name: default_at_most_once
    kind: at_most_once_emit
    sink: kafka:raw
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v", err)
	}

	// InvariantsFile sink helpers.
	if spec, ok := inv.SinkSpecFor("kafka:events"); !ok || spec.DedupKey != "$.id" {
		t.Fatalf("SinkSpecFor(kafka:events) = (%+v, %v)", spec, ok)
	}
	if _, ok := inv.SinkSpecFor("kafka:unknown"); ok {
		t.Fatalf("expected SinkSpecFor(kafka:unknown) == false")
	}
	if !inv.IsIdempotentSink("kafka:events") {
		t.Fatalf("expected IsIdempotentSink(kafka:events) == true")
	}
	if inv.IsIdempotentSink("kafka:raw") || inv.IsIdempotentSink("kafka:unknown") {
		t.Fatalf("expected non-idempotent/unknown sinks to return false")
	}
	var nilInv *kconfig.InvariantsFile
	if nilInv.IsIdempotentSink("kafka:events") {
		t.Fatalf("expected nil InvariantsFile IsIdempotentSink == false")
	}

	// causal_order defaults.
	cRule := inv.Invariants[0]
	if cRule.Scope != "" || cRule.EffectiveScope() != kconfig.ScopeStep {
		t.Fatalf("EffectiveScope = %q (raw %q), want %q", cRule.EffectiveScope(), cRule.Scope, kconfig.ScopeStep)
	}
	if cRule.RequireBeforePresent != nil || !cRule.EffectiveRequireBeforePresent() {
		t.Fatalf("EffectiveRequireBeforePresent = %v (raw %v), want true", cRule.EffectiveRequireBeforePresent(), cRule.RequireBeforePresent)
	}

	// offset_safety defaults & source matching.
	oRule := inv.Invariants[1]
	if oRule.SeekSink != "" || oRule.EffectiveSeekSink() != kconfig.DefaultSeekSink {
		t.Fatalf("EffectiveSeekSink = %q, want %q", oRule.EffectiveSeekSink(), kconfig.DefaultSeekSink)
	}
	if oRule.ForbidCommitPastFailed != nil || !oRule.EffectiveForbidCommitPastFailed() {
		t.Fatalf("EffectiveForbidCommitPastFailed = %v, want true", oRule.EffectiveForbidCommitPastFailed())
	}
	if oRule.RetryContainment != "" || oRule.EffectiveRetryContainment() != kconfig.RetryContainmentRewindOrPause {
		t.Fatalf("EffectiveRetryContainment = %q, want %q", oRule.EffectiveRetryContainment(), kconfig.RetryContainmentRewindOrPause)
	}
	if !oRule.MatchesOffsetSource("kafka:events") || !oRule.MatchesOffsetSource("kafka-batch:events") {
		t.Fatalf("expected kafka:events source to match both kafka:events and kafka-batch:events")
	}
	if oRule.MatchesOffsetSource("kafka:other") || oRule.MatchesOffsetSource("kafka:control") || oRule.MatchesOffsetSource("") {
		t.Fatalf("unexpected MatchesOffsetSource positive")
	}
	batchRule := kconfig.InvariantRule{Source: "kafka-batch:orders"}
	if !batchRule.MatchesOffsetSource("kafka:orders") || !batchRule.MatchesOffsetSource("kafka-batch:orders") || batchRule.MatchesOffsetSource("kafka:events") {
		t.Fatalf("unexpected MatchesOffsetSource behavior for kafka-batch source")
	}
	natsRule := kconfig.InvariantRule{Source: "nats:jobs"}
	if !natsRule.MatchesOffsetSource("nats:jobs") || natsRule.MatchesOffsetSource("nats:other") {
		t.Fatalf("unexpected MatchesOffsetSource behavior for nats source")
	}
	anyKafka := kconfig.InvariantRule{}
	if !anyKafka.MatchesOffsetSource("kafka:any") || !anyKafka.MatchesOffsetSource("kafka-batch:any") || anyKafka.MatchesOffsetSource("http:req") {
		t.Fatalf("unexpected MatchesOffsetSource behavior for empty source")
	}

	// at_most_once_emit defaults.
	amoRule := inv.Invariants[2]
	if amoRule.RetryScope != "" || amoRule.EffectiveRetryScope() != kconfig.RetryScopeAll {
		t.Fatalf("EffectiveRetryScope = %q, want %q", amoRule.EffectiveRetryScope(), kconfig.RetryScopeAll)
	}

	// Verify explicit non-default values override defaults.
	override := kconfig.InvariantRule{
		Scope:                  kconfig.ScopeTrace,
		RequireBeforePresent:   kconfig.BoolPtr(false),
		SeekSink:               "nats:seek",
		ForbidCommitPastFailed: kconfig.BoolPtr(false),
		RetryContainment:       kconfig.RetryContainmentRewind,
		RetryScope:             kconfig.RetryScopeRebalance,
	}
	if override.EffectiveScope() != kconfig.ScopeTrace ||
		override.EffectiveRequireBeforePresent() ||
		override.EffectiveSeekSink() != "nats:seek" ||
		override.EffectiveForbidCommitPastFailed() ||
		override.EffectiveRetryContainment() != kconfig.RetryContainmentRewind ||
		override.EffectiveRetryScope() != kconfig.RetryScopeRebalance {
		t.Fatalf("explicit overrides not respected: %+v", override)
	}
}

func TestV05ValidationErrors(t *testing.T) {
	badCases := []struct {
		name string
		yaml string
	}{
		{"sinks_not_map", "sinks:\n  - kafka:events\n"},
		{"sink_entry_not_map", "sinks:\n  kafka:events: at_least_once\n"},
		{"sink_entry_empty", "sinks:\n  kafka:events:\ninvariants: []\n"},
		{"sink_missing_delivery", "sinks:\n  kafka:events:\n    idempotent: true\n"},
		{"sink_invalid_delivery", "sinks:\n  kafka:events:\n    delivery: best_effort\n"},
		{"sink_invalid_idempotent", "sinks:\n  kafka:events:\n    delivery: at_least_once\n    idempotent: maybe\n"},
		{"sink_empty_name", "sinks:\n  \"\":\n    delivery: at_least_once\n"},
		{"sink_unterminated_flow", "sinks:\n  kafka:events: {delivery: at_least_once\n"},
		{"sink_bad_flow_entry", "sinks:\n  kafka:events: {not_a_pair}\n"},

		{"causal_missing_before", "invariants:\n  - name: c\n    kind: causal_order\n    after: [redis:zadd]\n"},
		{"causal_missing_after", "invariants:\n  - name: c\n    kind: causal_order\n    before: kafka:a\n"},
		{"causal_empty_after_list", "invariants:\n  - name: c\n    kind: causal_order\n    before: kafka:a\n    after: []\n"},
		{"causal_empty_after_item", "invariants:\n  - name: c\n    kind: causal_order\n    before: kafka:a\n    after: [\"\"]\n"},
		{"causal_invalid_scope", "invariants:\n  - name: c\n    kind: causal_order\n    before: kafka:a\n    after: [kafka:b]\n    scope: global\n"},
		{"causal_invalid_require_before", "invariants:\n  - name: c\n    kind: causal_order\n    before: kafka:a\n    after: [kafka:b]\n    require_before_present: maybe\n"},

		{"offset_missing_source", "invariants:\n  - name: o\n    kind: offset_safety\n    commit_sink: kafka:commit\n"},
		{"offset_missing_commit_sink", "invariants:\n  - name: o\n    kind: offset_safety\n    source: kafka:events\n"},
		{"offset_invalid_containment", "invariants:\n  - name: o\n    kind: offset_safety\n    source: kafka:events\n    commit_sink: kafka:commit\n    retry_containment: drop\n"},
		{"offset_invalid_forbid_bool", "invariants:\n  - name: o\n    kind: offset_safety\n    source: kafka:events\n    commit_sink: kafka:commit\n    forbid_commit_past_failed: nah\n"},

		{"at_least_once_missing_sink", "invariants:\n  - name: a\n    kind: at_least_once_emit\n    key: $.id\n"},
		{"at_least_once_whitespace_sink", "invariants:\n  - name: a\n    kind: at_least_once_emit\n    sink: \"   \"\n"},
		{"at_least_once_empty_ignore", "invariants:\n  - name: a\n    kind: at_least_once_emit\n    sink: kafka:events\n    ignore_fields: [$.ts, \"\"]\n"},
		{"at_least_once_bad_consistent_bool", "invariants:\n  - name: a\n    kind: at_least_once_emit\n    sink: kafka:events\n    consistent_payload_on_retry: nope\n"},

		{"at_most_once_invalid_retry_scope", "invariants:\n  - name: m\n    kind: at_most_once_emit\n    sink: kafka:events\n    retry_scope: global\n"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := kconfig.ParseInvariants([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected error for %s, got nil\nyaml:\n%s", tc.name, tc.yaml)
			}
		})
	}
}

func TestV04BackwardsCompatibility(t *testing.T) {
	// Existing v0.4 file without sinks: or v0.5 fields must parse and marshal cleanly
	// without emitting any spurious v0.5 fields.
	v04 := &kconfig.InvariantsFile{
		Service: "events-processor",
		Invariants: []kconfig.InvariantRule{
			{
				Name:             "atomic_single_emit_on_retry",
				Kind:             kconfig.KindAtMostOnceEmit,
				Sink:             "kafka:events_charged_in_advance",
				Key:              "$.transaction_id",
				OnErrorEmitCount: kconfig.IntPtr(0),
			},
			{
				Name:               "no_silent_billing_drop",
				Kind:               kconfig.KindAntiLobotomy,
				Sinks:              []string{"kafka:events_enriched", "kafka:events_charged_in_advance"},
				MinRatioVsBaseline: 1.0,
			},
		},
	}
	b, err := kconfig.MarshalInvariants(v04)
	if err != nil {
		t.Fatalf("MarshalInvariants failed: %v", err)
	}
	s := string(b)
	for _, unexpected := range []string{"sinks:\n", "retry_scope:", "retry_containment:", "require_before_present:", "forbid_commit_past_failed:", "consistent_payload_on_retry:"} {
		if strings.Contains(s, unexpected) {
			t.Errorf("unexpected v0.5 key %q emitted for v0.4 invariants:\n%s", unexpected, s)
		}
	}
	back, err := kconfig.ParseInvariants(b)
	if err != nil {
		t.Fatalf("ParseInvariants failed: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(back, v04) {
		t.Fatalf("v0.4 round-trip mismatch:\ngot  %+v\nwant %+v", back, v04)
	}
}

func TestMetamorphicRuleRoundTripAndValidation(t *testing.T) {
	raw := `
service: billing-worker
invariants:
  - name: batch_eq
    kind: batch_framing_equivalence
    source: kafka:events
    sinks: [kafka:events_enriched, kafka:ledger]
    ignore_fields: [$.processed_at, $.meta.trace_id]
    commit_sink: kafka:commit

  - name: fault_eq
    kind: fault_absorption_equivalence
    sinks: [kafka:events_enriched]
    ignore_fields: [$.processed_at]
    gateways: [redis:zadd, "http:POST /v1/charges"]
    commit_sink: kafka:commit
`
	inv, err := kconfig.ParseInvariants([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInvariants valid metamorphic rules: %v", err)
	}
	if len(inv.Invariants) != 2 {
		t.Fatalf("expected 2 invariants, got %d", len(inv.Invariants))
	}
	if inv.Invariants[0].Kind != kconfig.KindBatchFramingEquivalence || inv.Invariants[0].Source != "kafka:events" || inv.Invariants[0].CommitSink != "kafka:commit" {
		t.Fatalf("unexpected batch_framing_equivalence rule: %+v", inv.Invariants[0])
	}
	if inv.Invariants[1].Kind != kconfig.KindFaultAbsorptionEquivalence || len(inv.Invariants[1].Gateways) != 2 {
		t.Fatalf("unexpected fault_absorption_equivalence rule: %+v", inv.Invariants[1])
	}
	marshaled, err := kconfig.MarshalInvariants(inv)
	if err != nil {
		t.Fatalf("MarshalInvariants: %v", err)
	}
	back, err := kconfig.ParseInvariants(marshaled)
	if err != nil {
		t.Fatalf("ParseInvariants round-trip: %v\n%s", err, marshaled)
	}
	if !reflect.DeepEqual(back, inv) {
		t.Fatalf("metamorphic round-trip mismatch:\ngot  %+v\nwant %+v", back, inv)
	}

	// Minimal defaults (only required fields) must parse cleanly.
	minimal := `
invariants:
  - name: batch_min
    kind: batch_framing_equivalence
    source: kafka-batch:orders

  - name: fault_min
    kind: fault_absorption_equivalence
`
	minInv, err := kconfig.ParseInvariants([]byte(minimal))
	if err != nil {
		t.Fatalf("ParseInvariants minimal metamorphic rules: %v", err)
	}
	if len(minInv.Invariants) != 2 {
		t.Fatalf("expected 2 minimal invariants, got %d", len(minInv.Invariants))
	}

	badCases := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name:    "batch_missing_source",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n",
			wantSub: "requires source",
		},
		{
			name:    "batch_non_kafka_source",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: http:POST\n",
			wantSub: "kafka:<topic>",
		},
		{
			name:    "batch_control_source",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: kafka:control\n",
			wantSub: "kafka:<topic>",
		},
		{
			name:    "batch_empty_topic",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: \"kafka:\"\n",
			wantSub: "kafka:<topic>",
		},
		{
			name:    "batch_empty_sink_entry",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: kafka:events\n    sinks: [kafka:out, \"\"]\n",
			wantSub: "sinks entry must not be empty",
		},
		{
			name:    "batch_empty_ignore_field",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: kafka:events\n    ignore_fields: [$.ts, \"   \"]\n",
			wantSub: "ignore_fields entry must not be empty",
		},
		{
			name:    "batch_whitespace_commit_sink",
			yaml:    "invariants:\n  - name: b\n    kind: batch_framing_equivalence\n    source: kafka:events\n    commit_sink: \"   \"\n",
			wantSub: "commit_sink must not be empty",
		},
		{
			name:    "fault_empty_gateway_entry",
			yaml:    "invariants:\n  - name: f\n    kind: fault_absorption_equivalence\n    gateways: [redis:zadd, \"\"]\n",
			wantSub: "gateways entry must not be empty",
		},
		{
			name:    "fault_empty_sink_entry",
			yaml:    "invariants:\n  - name: f\n    kind: fault_absorption_equivalence\n    sinks: [\"\"]\n",
			wantSub: "sinks entry must not be empty",
		},
		{
			name:    "fault_empty_ignore_field",
			yaml:    "invariants:\n  - name: f\n    kind: fault_absorption_equivalence\n    ignore_fields: [\"\"]\n",
			wantSub: "ignore_fields entry must not be empty",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := kconfig.ParseInvariants([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}
}

func TestParseYAMLAnchorsMergesFlowAndBlockScalars(t *testing.T) {
	raw := `
# Anchors, aliases, merge keys, multi-line flow, and block scalars
base: &base
  a: 1
  b: from-base
  nested:
    x: 10
extra: &extra
  b: from-extra
  c: 3
item_anchor: &item_val hello

merged_single:
  <<: *base
  a: override

merged_multi:
  <<: [*base, *extra]
  c: explicit

seq_items:
  - &seq_map
    <<: *base
    d: 4
  - *seq_map
  - *item_val
  - [
      "one",
      "two",
    ]
  -
    sub: yes

flow_multiline:
  [
    "CMD-SHELL",
    "pg_isready -U postgres",
  ]

flow_map_merge: {<<: *base, a: 99, empty_val: }

literal_block: |
  line 1
    indented 2
  line 3

folded_block: >-
  part one
  part two

null_val: null
tilde_val: ~
quoted_null: "null"
`
	root, err := kconfig.ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML failed: %v", err)
	}
	if root.Kind != kconfig.YAMLMap {
		t.Fatalf("expected root map, got %v", root.Kind)
	}

	ms := root.Field("merged_single")
	if ms.Field("a").StringValue() != "override" || ms.Field("b").StringValue() != "from-base" ||
		ms.Field("nested").Field("x").StringValue() != "10" {
		t.Fatalf("unexpected merged_single: %+v", ms)
	}

	mm := root.Field("merged_multi")
	if mm.Field("a").StringValue() != "1" || mm.Field("b").StringValue() != "from-base" || mm.Field("c").StringValue() != "explicit" {
		t.Fatalf("unexpected merged_multi: %+v", mm)
	}

	seq := root.Field("seq_items")
	if seq == nil || seq.Kind != kconfig.YAMLSeq || len(seq.Items) != 5 {
		t.Fatalf("unexpected seq_items: %+v", seq)
	}
	if seq.Items[0].Field("d").StringValue() != "4" || seq.Items[0].Field("b").StringValue() != "from-base" {
		t.Fatalf("unexpected seq_items[0]: %+v", seq.Items[0])
	}
	if seq.Items[1].Field("d").StringValue() != "4" {
		t.Fatalf("unexpected aliased seq_items[1]: %+v", seq.Items[1])
	}
	if seq.Items[2].StringValue() != "hello" {
		t.Fatalf("unexpected aliased scalar seq_items[2]: %+v", seq.Items[2])
	}
	if got, err := seq.Items[3].AsStringSlice(); err != nil || !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Fatalf("unexpected multiline flow seq item: %v, %v", got, err)
	}
	if b, err := seq.Items[4].Field("sub").AsBool(); err != nil || !b {
		t.Fatalf("unexpected nested block seq item: %v, %v", b, err)
	}

	if got, err := root.Field("flow_multiline").AsStringSlice(); err != nil || !reflect.DeepEqual(got, []string{"CMD-SHELL", "pg_isready -U postgres"}) {
		t.Fatalf("unexpected flow_multiline: %v, %v", got, err)
	}

	fm := root.Field("flow_map_merge")
	if fm.Field("a").StringValue() != "99" || fm.Field("b").StringValue() != "from-base" || !fm.Field("empty_val").IsNull() {
		t.Fatalf("unexpected flow_map_merge: %+v", fm)
	}

	if got := root.Field("literal_block").StringValue(); got != "line 1\n  indented 2\nline 3" {
		t.Fatalf("unexpected literal_block: %q", got)
	}
	if got := root.Field("folded_block").StringValue(); got != "part one part two" {
		t.Fatalf("unexpected folded_block: %q", got)
	}
	if !root.Field("null_val").IsNull() || !root.Field("tilde_val").IsNull() || root.Field("quoted_null").IsNull() || root.Field("quoted_null").StringValue() != "null" {
		t.Fatalf("unexpected null handling")
	}

	// Error cases for anchors, merges, and flow syntax.
	badYAML := []string{
		"a: *missing\n",
		"x: &s scalar\nm:\n  <<: *s\n",
		"m: [\n  1,\n  2\n",
		"m: [1, 2]]\n",
		"a: 'unterminated\n",
		"a: \"unterminated\n",
	}
	for _, s := range badYAML {
		if _, err := kconfig.ParseYAML([]byte(s)); err == nil {
			t.Errorf("expected ParseYAML error for %q", s)
		}
	}

	// Cover DefaultConfig, IsMetamorphicKind, and YAMLWriter helpers.
	dc := kconfig.DefaultConfig("billing")
	if dc.Service != "billing" || dc.Mode != kconfig.ModeDriver || dc.Variants != 25 {
		t.Fatalf("unexpected DefaultConfig: %+v", dc)
	}
	if !kconfig.IsMetamorphicKind(kconfig.KindBatchFramingEquivalence) ||
		!kconfig.IsMetamorphicKind(kconfig.KindFaultAbsorptionEquivalence) ||
		kconfig.IsMetamorphicKind(kconfig.KindNonNegative) {
		t.Fatalf("unexpected IsMetamorphicKind results")
	}
}
