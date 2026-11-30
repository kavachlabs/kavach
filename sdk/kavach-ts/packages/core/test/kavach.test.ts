import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  FrameDecoder,
  FrameKind,
  INVARIANT_STATUS_HOLDS,
  KIND_EVENTUALLY,
  KIND_SOMETIMES,
  KIND_VALUE_KEEP,
  MARKER_ASSERT,
  RecordType,
  ReplayClockProvider,
  Ring,
  StepTable,
  decodeRecord,
  init,
} from "@kavachlabs/core";

test("Kavach AsyncLocalStorage step propagation across async/await & Promise.all + PII-scrubbed ring capture", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "kavach-ts-core-"));
  const ringPath = path.join(dir, "app.shm");
  try {
    const kv = init({
      service: "als-service",
      ringPath,
      pii: "standard",
      mode: "record",
    });
    assert.equal(kv.mode(), "record");

    await kv.runStep(
      {
        source: "http:POST /bill",
        data: Buffer.from('{"transaction_id":"tx_1","email":"secret@corp.example"}'),
      },
      async () => {
        const t = kv.now();
        assert.ok(t instanceof Date);
        const id = kv.rand().uuidv4();
        assert.match(id, /^[0-9a-f-]{36}$/);

        const [a, b] = await Promise.all([
          (async () => {
            await new Promise((r) => setTimeout(r, 5));
            return kv.doGateway(
              { driver: "pg", op: "SELECT 1", keyArgs: ["k1"] },
              async () => Buffer.from('{"v":1}'),
            );
          })(),
          (async () => {
            await new Promise((r) => setTimeout(r, 2));
            return kv.doGateway(
              { driver: "redis", op: "GET", keyArgs: ["k2"] },
              async () => Buffer.from('{"v":2}'),
            );
          })(),
        ]);
        assert.equal(Buffer.from(a).toString("utf8"), '{"v":1}');
        assert.equal(Buffer.from(b).toString("utf8"), '{"v":2}');

        kv.recordOutput({
          sink: "kafka:charged",
          data: Buffer.from('{"transaction_id":"tx_1","email":"secret@corp.example"}'),
        });
      },
    );
    await kv.close();

    // Verify ring decoded cleanly and PII was scrubbed
    const reader = Ring.open(ringPath);
    const bytes = reader.pollOnce();
    assert.ok(bytes);
    const dec = new FrameDecoder();
    dec.feed(bytes);
    const res = dec.finishEOF();
    assert.equal(res.cleanClose, true);
    assert.equal(res.discardedTornBytes, 0);

    const inputRec = decodeRecord(res.frames[1].payload);
    assert.equal(inputRec.type, RecordType.Input);
    const inputText = Buffer.from(inputRec.data!).toString("utf8");
    assert.equal(inputText.includes("secret@corp.example"), false);
    assert.match(inputText, /u_[0-9a-f]{16}@redacted\.invalid/);
    reader.close();
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("Kavach mode auto-detection honors KAVACH_HOST=1 and trailing kavach-host argv", () => {
  const k1 = init({ argv: ["node", "app.js", "kavach-host"], env: {} });
  assert.equal(k1.mode(), "replay");

  const k2 = init({ argv: ["node", "app.js"], env: { KAVACH_HOST: "1" } });
  assert.equal(k2.mode(), "replay");

  const k3 = init({ argv: ["node", "app.js"], env: {} });
  assert.equal(k3.mode(), "off");
});

test("Kavach runStepWithTable replays deterministic clock, rand, and reordered gateways", async () => {
  const kv = init({ service: "replay-svc", mode: "replay" });
  const table = new StepTable(1n, [
    { driver: "pg", op: "SELECT 1", keyArgs: ["a"], response: Buffer.from("pg-ok") },
  ]);
  const clockProv = new ReplayClockProvider({
    stepSeq: 1n,
    clocks: [1_700_000_000_000_000_000n],
  });
  const { result, error } = await kv.runStepWithTable(
    { source: "test", data: Buffer.from("{}") },
    table,
    async () => {
      const now = kv.now();
      const uuid = kv.rand().uuidv4();
      const gw = await kv.doGateway({ driver: "pg", op: "SELECT 1", keyArgs: ["a"] }, async () => {
        throw new Error("must never call liveFn in replay");
      });
      return { iso: now.toISOString(), uuid, gw: Buffer.from(gw).toString("utf8") };
    },
    clockProv,
  );
  assert.equal(error, undefined);
  assert.equal(result?.iso, "2023-11-14T22:13:20.000Z");
  assert.equal(result?.gw, "pg-ok");
  assert.match(result!.uuid, /^[0-9a-f-]{36}$/);
});

test("Kavach sometimes, reachable, and unreachable emit v0.2 TypeMarker(assert) in record and replay", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "kavach-ts-assert-"));
  const ringPath = path.join(dir, "assert.shm");
  try {
    const kv = init({
      service: "assert-svc",
      ringPath,
      mode: "record",
    });

    await kv.runStep({ source: "http:POST /pay", data: Buffer.from('{"amount":100}') }, async () => {
      kv.sometimes("high_amount", true);
      kv.sometimes("zero_amount", false);
      kv.reachable("charge_path");
      kv.unreachable("impossible_branch");
    });
    await kv.close();

    const reader = Ring.open(ringPath);
    const bytes = reader.pollOnce();
    assert.ok(bytes);
    const dec = new FrameDecoder();
    dec.feed(bytes);
    const res = dec.finishEOF();
    assert.equal(res.cleanClose, true);

    const markers = res.frames
      .filter((f) => f.kind === FrameKind.Record)
      .map((f) => decodeRecord(f.payload))
      .filter((r) => r.type === RecordType.Marker);
    assert.equal(markers.length, 4);

    const expected = [
      { assert: "sometimes", id: "high_amount", cond: true },
      { assert: "sometimes", id: "zero_amount", cond: false },
      { assert: "reachable", id: "charge_path", cond: true },
      { assert: "unreachable", id: "impossible_branch", cond: false },
    ];
    for (let i = 0; i < expected.length; i++) {
      assert.equal(markers[i].kind, MARKER_ASSERT);
      assert.equal(markers[i].flags, 0);
      assert.equal(markers[i].message, expected[i].id);
      const parsed = JSON.parse(Buffer.from(markers[i].data!).toString("utf8"));
      assert.deepEqual(parsed, expected[i]);
    }
    reader.close();

    // Replay mode records markers on StepContext without failing the step.
    const kvRep = init({ service: "assert-svc", mode: "replay" });
    const { step, error } = await kvRep.runStepWithTable(
      { source: "q", data: Buffer.from("{}") },
      new StepTable(1n, []),
      async () => {
        kvRep.sometimes("rep_some", true);
        kvRep.reachable("rep_reach");
        kvRep.unreachable("rep_unreach");
      },
    );
    assert.equal(error, undefined);
    assert.equal(step.markers().length, 3);
    assert.equal(step.markers()[0].kind, MARKER_ASSERT);
    assert.equal(step.markers()[2].message, "rep_unreach");

    // Off mode is a no-op.
    const kvOff = init({ service: "assert-svc", mode: "off" });
    const scOff = kvOff.beginStep({ source: "q", data: Buffer.from("{}") });
    kvOff.sometimes("ignored", true);
    kvOff.reachable("ignored");
    kvOff.unreachable("ignored");
    kvOff.endStepSync();
    assert.equal(scOff.markers().length, 0);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("Kavach runStepWithTable enforces declarative eventually/sometimes/value_keep and exposes stats()", async () => {
  const kv = init({ service: "order-svc", mode: "replay" });
  kv.addInvariantRule({
    name: "saw_settled",
    kind: KIND_SOMETIMES,
    sink: "kafka:orders",
    match: '$.status == "settled"',
  });
  kv.addInvariantRule({
    name: "settles_within_5s",
    kind: KIND_EVENTUALLY,
    anchor: 'input:$.cmd == "create"',
    target: '$.status == "settled"',
    within_steps: 2,
    within_ms: 5000,
  });
  kv.addInvariantRule({
    name: "currency_keep",
    kind: KIND_VALUE_KEEP,
    key: "$.id",
    field: "$.currency",
    once_set: true,
  });

  const c1 = new ReplayClockProvider({ stepSeq: 1n, clocks: [1_000_000_000n] });
  const r1 = await kv.runStepWithTable(
    { source: "q", data: Buffer.from('{"cmd":"create"}') },
    new StepTable(1n, []),
    async () => {
      kv.now();
      kv.recordOutput({ sink: "kafka:orders", data: Buffer.from('{"id":"o1","currency":"USD","status":"pending"}') });
    },
    c1,
  );
  assert.equal(r1.error, undefined);

  const c2 = new ReplayClockProvider({ stepSeq: 2n, clocks: [3_000_000_000n] });
  const r2 = await kv.runStepWithTable(
    { source: "q", data: Buffer.from('{"cmd":"settle"}') },
    new StepTable(2n, []),
    async () => {
      kv.now();
      kv.recordOutput({ sink: "kafka:orders", data: Buffer.from('{"id":"o1","currency":"USD","status":"settled"}') });
    },
    c2,
  );
  assert.equal(r2.error, undefined);
  assert.equal(kv.evaluatorInstance().checkSession(), null);

  for (const st of kv.evaluatorInstance().stats()) {
    assert.equal(st.status, INVARIANT_STATUS_HOLDS);
    assert.equal(st.vacuous, false);
    assert.ok(st.cases > 0);
  }
});
