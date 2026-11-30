import assert from "node:assert/strict";
import test from "node:test";
import {
  INVARIANT_STATUS_HOLDS,
  INVARIANT_STATUS_NOT_EXERCISED,
  INVARIANT_STATUS_VACUOUS,
  InvariantEvaluator,
  KIND_CONSERVATION,
  KIND_EVENTUALLY,
  KIND_NON_NEGATIVE,
  KIND_SOMETIMES,
  KIND_VALUE_KEEP,
  parseInvariantsYAML,
} from "@kavachlabs/core";

test("zero-dep invariants.yaml parser and evaluator enforce all 4 invariant kinds", () => {
  const yaml = `
# Kavach billing invariants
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

  - name: non_negative_charge
    kind: non_negative
    sink: kafka:events_charged_in_advance
    field: $.amount_cents

  - name: double_entry_conservation
    kind: conservation
    sink: ledger:entries
    field: $.entries[*].delta
`;

  const parsed = parseInvariantsYAML(yaml);
  assert.equal(parsed.service, "events-processor");
  assert.equal(parsed.invariants.length, 4);
  assert.equal(parsed.invariants[0].on_error_emit_count, 0);
  assert.deepEqual(parsed.invariants[1].sinks, ["kafka:events_enriched", "kafka:events_charged_in_advance"]);

  const ev = new InvariantEvaluator(parsed.invariants);

  // Failing step emitting to events_charged_in_advance violates on_error_emit_count: 0
  const vErr = ev.checkStep({
    seq: 1n,
    attempt: 1,
    err: new Error("LOADING Redis is loading"),
    outputs: [
      {
        sink: "kafka:events_charged_in_advance",
        data: Buffer.from('{"transaction_id":"tx_1","amount_cents":500}'),
      },
    ],
  });
  assert.ok(vErr);
  assert.equal(vErr.name, "atomic_single_emit_on_retry");

  // Retry emitting duplicate transaction_id violates at_most_once_emit even on success
  const vDup = ev.checkStep({
    seq: 2n,
    attempt: 2,
    outputs: [
      {
        sink: "kafka:events_charged_in_advance",
        data: Buffer.from('{"transaction_id":"tx_1","amount_cents":500}'),
      },
    ],
  });
  assert.ok(vDup);
  assert.equal(vDup.name, "atomic_single_emit_on_retry");

  // Fresh session: negative amount violates non_negative
  ev.reset();
  const vNeg = ev.checkStep({
    seq: 1n,
    attempt: 1,
    outputs: [
      {
        sink: "kafka:events_charged_in_advance",
        data: Buffer.from('{"transaction_id":"tx_2","amount_cents":-10}'),
      },
    ],
  });
  assert.ok(vNeg);
  assert.equal(vNeg.name, "non_negative_charge");

  // Conservation violation
  ev.reset();
  const vCons = ev.checkStep({
    seq: 1n,
    attempt: 1,
    outputs: [
      {
        sink: "ledger:entries",
        data: Buffer.from('{"entries":[{"delta":100},{"delta":-90}]}'),
      },
    ],
  });
  assert.ok(vCons);
  assert.equal(vCons.name, "double_entry_conservation");

  // Balanced conservation + anti_lobotomy checkSession
  ev.reset();
  ev.setBaselineCounts({ "kafka:events_enriched": 1, "kafka:events_charged_in_advance": 1 });
  const vOk = ev.checkStep({
    seq: 1n,
    attempt: 1,
    outputs: [
      { sink: "kafka:events_enriched", data: Buffer.from('{"transaction_id":"tx_3"}') },
      { sink: "ledger:entries", data: Buffer.from('{"entries":[{"delta":100},{"delta":-100}]}') },
    ],
  });
  assert.equal(vOk, null);
  const vLobotomy = ev.checkSession();
  assert.ok(vLobotomy);
  assert.equal(vLobotomy.name, "no_silent_billing_drop");
});

test("declarative parity: sometimes, eventually, value_keep, keyed conservation, and vacuity telemetry", () => {
  const yaml = `
service: billing
invariants:
  - name: saw_settled
    kind: sometimes
    sink: kafka:orders
    match: $.status == "settled"

  - name: never_voided
    kind: sometimes
    sink: kafka:orders
    match: $.status == "voided"

  - name: order_settles_quickly
    kind: eventually
    anchor: 'input:$.cmd == "create"'
    target: '$.status == "settled"'
    within_steps: 2
    within_ms: 5000

  - name: currency_keep
    kind: value_keep
    key: $.order_id
    field: $.currency
    once_set: true
    value: USD

  - name: typo_vacuous
    kind: non_negative
    sink: kafka:orders
    field: $.typo_field

  - name: tx_conserve
    kind: conservation
    key: $.tx
    field: $.delta
`;

  const parsed = parseInvariantsYAML(yaml);
  assert.equal(parsed.invariants.length, 6);
  assert.equal(parsed.invariants[0].kind, KIND_SOMETIMES);
  assert.equal(parsed.invariants[2].kind, KIND_EVENTUALLY);
  assert.equal(parsed.invariants[2].within_steps, 2);
  assert.equal(parsed.invariants[2].within_ms, 5000);
  assert.equal(parsed.invariants[3].kind, KIND_VALUE_KEEP);
  assert.equal(parsed.invariants[3].once_set, true);
  assert.equal(parsed.invariants[3].value, "USD");
  assert.equal(parsed.invariants[4].kind, KIND_NON_NEGATIVE);
  assert.equal(parsed.invariants[5].kind, KIND_CONSERVATION);

  assert.throws(() => parseInvariantsYAML("invariants:\n  - name: x\n    kind: eventually\n    within_steps: -1\n"));
  assert.throws(() => parseInvariantsYAML("invariants:\n  - name: x\n    kind: value_keep\n    once_set: maybe\n"));

  const ev = new InvariantEvaluator(parsed.invariants);
  assert.equal(
    ev.checkStep({
      seq: 1n,
      attempt: 1,
      hasClock: true,
      timeNanos: 1_000_000_000n,
      input: { source: "q", data: Buffer.from('{"cmd":"create"}') },
      outputs: [
        { sink: "kafka:orders", data: Buffer.from('{"order_id":"o1","currency":"USD","status":"pending"}') },
        { sink: "ledger:post", data: Buffer.from('{"tx":"t1","delta":-50}') },
      ],
    }),
    null,
  );
  assert.equal(
    ev.checkStep({
      seq: 2n,
      attempt: 1,
      hasClock: true,
      timeNanos: 4_000_000_000n,
      input: { source: "q", data: Buffer.from('{"cmd":"settle"}') },
      outputs: [
        { sink: "kafka:orders", data: Buffer.from('{"order_id":"o1","currency":"USD","status":"settled"}') },
        { sink: "ledger:post", data: Buffer.from('{"tx":"t1","delta":50}') },
      ],
    }),
    null,
  );
  assert.equal(ev.checkSession(), null);

  const stats = ev.stats();
  assert.equal(stats.length, 6);
  assert.deepEqual(
    stats.map((s) => [s.name, s.status, s.cases, s.vacuous]),
    [
      ["saw_settled", INVARIANT_STATUS_HOLDS, 1, false],
      ["never_voided", INVARIANT_STATUS_NOT_EXERCISED, 0, true],
      ["order_settles_quickly", INVARIANT_STATUS_HOLDS, 1, false],
      ["currency_keep", INVARIANT_STATUS_HOLDS, 2, false],
      ["typo_vacuous", INVARIANT_STATUS_VACUOUS, 0, true],
      ["tx_conserve", INVARIANT_STATUS_HOLDS, 2, false],
    ],
  );

  // Silent mutation triggers value_keep with lineage.
  const vMut = ev.checkStep({
    seq: 3n,
    attempt: 1,
    outputs: [{ sink: "kafka:orders", data: Buffer.from('{"order_id":"o1","currency":"EUR"}') }],
  });
  assert.ok(vMut);
  assert.equal(vMut.name, "currency_keep");
  assert.match(vMut.detail, /lineage:/);

  // within_ms expiration check.
  ev.reset();
  assert.equal(
    ev.checkStep({
      seq: 1n,
      attempt: 1,
      hasClock: true,
      timeNanos: 1_000_000_000n,
      input: { source: "q", data: Buffer.from('{"cmd":"create"}') },
      outputs: [],
    }),
    null,
  );
  const vMS = ev.checkStep({
    seq: 2n,
    attempt: 1,
    hasClock: true,
    timeNanos: 6_001_000_000n,
    input: { source: "q", data: Buffer.from('{"cmd":"settle"}') },
    outputs: [{ sink: "kafka:orders", data: Buffer.from('{"status":"settled"}') }],
  });
  assert.ok(vMS);
  assert.equal(vMS.name, "order_settles_quickly");
  assert.match(vMS.detail, /within_ms=5000/);

  // Unresolved anchor caught by checkSession.
  ev.reset();
  assert.equal(
    ev.checkStep({
      seq: 1n,
      attempt: 1,
      input: { source: "q", data: Buffer.from('{"cmd":"create"}') },
      outputs: [],
    }),
    null,
  );
  const vEnd = ev.checkSession();
  assert.ok(vEnd);
  assert.equal(vEnd.name, "order_settles_quickly");
  assert.match(vEnd.detail, /before end of trace/);
});
