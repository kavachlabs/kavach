import assert from "node:assert/strict";
import test from "node:test";
import {
  CODE_PG_40001,
  CODE_REDIS_LOADING,
  FAULT_REDIS_LOADING,
  FaultError,
  StepTable,
  UnmatchedGatewayError,
  canonicalizeGatewayCall,
  isFault,
  normalizeSQL,
} from "@kavachlabs/core";

test("normalizeSQL collapses whitespace, comments, literals, and positional placeholders", () => {
  const sql = `
    SELECT id, amount -- comment
    FROM charges /* block */
    WHERE subscription_id = $1 AND status = 'active' AND amount > 100;
  `;
  assert.equal(
    normalizeSQL(sql),
    "SELECT id, amount FROM charges WHERE subscription_id = ? AND status = ? AND amount > ?",
  );
});

test("StepTable two-tier matching: StrictSeq, KeyedTemplate fallback, separate Output stream, and UnmatchedGatewayError", () => {
  const gw1 = canonicalizeGatewayCall({
    driver: "pg",
    op: "SELECT id FROM subscriptions WHERE id = $1",
    keyArgs: ["sub_1"],
    response: Buffer.from('{"id":"sub_1"}'),
  });
  const gw2 = canonicalizeGatewayCall({
    driver: "redis",
    op: "ZADD",
    keyArgs: ["subscription_refreshed_v2"],
    response: Buffer.from('{"kind":"int","val":1}'),
  });

  const table = new StepTable(1n, [gw1, gw2], [
    { sink: "kafka:events_enriched", data: Buffer.from('{"transaction_id":"tx_1"}') },
  ]);

  // Reordered: call Redis FIRST, then PG SECOND (triggers KeyedTemplate fallback!)
  const r1 = table.matchGateway({
    driver: "redis",
    op: "ZADD",
    keyArgs: ["subscription_refreshed_v2"],
  });
  assert.equal(r1.tier, "keyed_template");
  assert.equal(r1.error, undefined);
  assert.equal(table.reorderedCount(), 1);
  assert.equal(table.telemetry()[0]?.kind, "reordered_gateway");

  // PG matches via StrictSeq now that slot 0 is still next unconsumed
  const r2 = table.matchGateway({
    driver: "pg",
    op: "SELECT   id  FROM subscriptions WHERE id = $1",
    keyArgs: ["sub_1"],
  });
  assert.equal(r2.tier, "strict_seq");
  assert.equal(Buffer.from(r2.response!).toString("utf8"), '{"id":"sub_1"}');

  // Emitting output after gateways matches recorded output stream cleanly
  table.recordOutput({ sink: "kafka:events_enriched", data: Buffer.from('{"transaction_id":"tx_1"}') });
  assert.equal(table.compareOutputs(), null);

  // Brand-new unexpected read hard-fails with UnmatchedGatewayError
  const r3 = table.matchGateway({ driver: "pg", op: "SELECT * FROM secrets", keyArgs: [] });
  assert.equal(r3.tier, "unmatched_gateway");
  assert.ok(r3.error instanceof UnmatchedGatewayError);
});

test("StepTable fault injection (REDIS_LOADING, PG_40001) with once flag", () => {
  const gw = canonicalizeGatewayCall({
    driver: "redis",
    op: "ZADD",
    keyArgs: ["refresh_key"],
    response: Buffer.from("1"),
  });
  const table = new StepTable(1n, [gw, gw]);
  table.injectFault({ driver: "redis", errString: CODE_REDIS_LOADING, once: true });

  const fail = table.matchGateway({ driver: "redis", op: "ZADD", keyArgs: ["refresh_key"] });
  assert.equal(fail.tier, "fault_injected");
  assert.ok(fail.error instanceof FaultError);
  assert.equal(fail.error.message, FAULT_REDIS_LOADING);
  assert.equal(isFault(fail.error, CODE_REDIS_LOADING), true);
  assert.equal(isFault(fail.error, CODE_PG_40001), false);

  // Second call succeeds because once: true
  const ok = table.matchGateway({ driver: "redis", op: "ZADD", keyArgs: ["refresh_key"] });
  assert.equal(ok.tier, "strict_seq");
  assert.equal(ok.error, undefined);
});

test("StepTable commutative read-span handles 50-seed randomized Promise.all order and per_key_ordinal", async () => {
  const keys = ["k1", "k2", "k3", "k4", "k5", "k6"];
  const recorded = [
    ...keys.map((k) => ({
      driver: "pg",
      op: "SELECT val FROM items WHERE id = $1",
      keyArgs: [k],
      response: Buffer.from(JSON.stringify({ id: k })),
    })),
    { driver: "pg", op: "UPDATE items SET seen = true WHERE id = $1", keyArgs: ["k1"], response: Buffer.from("ok") },
    { driver: "redis", op: "GET", keyArgs: ["done"], response: Buffer.from("yes") },
  ];

  // Deterministic LCG PRNG across 50 seeds to simulate Promise.all arrival permutations.
  for (let seed = 1; seed <= 50; seed++) {
    const table = new StepTable(BigInt(seed), recorded);
    let state = seed * 2654435761;
    const nextRand = () => {
      state = (state * 1664525 + 1013904223) >>> 0;
      return state;
    };
    const shuffled = [...keys];
    for (let i = shuffled.length - 1; i > 0; i--) {
      const j = nextRand() % (i + 1);
      [shuffled[i], shuffled[j]] = [shuffled[j], shuffled[i]];
    }

    await Promise.all(
      shuffled.map(async (k, idx) => {
        // Yield microtasks/timers variably to scramble resolution order.
        await Promise.resolve();
        if ((idx + seed) % 3 === 0) await Promise.resolve();
        const res = table.matchGateway({
          driver: "pg",
          op: "SELECT val FROM items WHERE id = $1",
          keyArgs: [k],
        });
        assert.equal(res.error, undefined);
        assert.ok(res.tier === "strict_seq" || res.tier === "read_span");
        assert.equal(Buffer.from(res.response!).toString("utf8"), JSON.stringify({ id: k }));
      }),
    );

    const bar = table.matchGateway({
      driver: "pg",
      op: "UPDATE items SET seen = true WHERE id = $1",
      keyArgs: ["k1"],
    });
    assert.equal(bar.error, undefined);

    const post = table.matchGateway({ driver: "redis", op: "GET", keyArgs: ["done"] });
    assert.equal(post.error, undefined);
    assert.equal(Buffer.from(post.response!).toString("utf8"), "yes");
  }

  // Verify per_key_ordinal distinguishes repeated reads of the same key within a span.
  const repTable = new StepTable(100n, [
    { driver: "redis", op: "HGETALL", keyArgs: ["user:1"], response: Buffer.from("v1") },
    { driver: "redis", op: "TTL", keyArgs: ["user:2"], response: Buffer.from("60") },
    { driver: "redis", op: "HGETALL", keyArgs: ["user:1"], response: Buffer.from("v2") },
  ]);
  const rTtl = repTable.matchGateway({ driver: "redis", op: "TTL", keyArgs: ["user:2"] });
  assert.equal(rTtl.tier, "read_span");
  assert.equal(Buffer.from(rTtl.response!).toString("utf8"), "60");
  const rFirst = repTable.matchGateway({ driver: "redis", op: "HGETALL", keyArgs: ["user:1"] });
  assert.equal(Buffer.from(rFirst.response!).toString("utf8"), "v1");
  const rSecond = repTable.matchGateway({ driver: "redis", op: "HGETALL", keyArgs: ["user:1"] });
  assert.equal(Buffer.from(rSecond.response!).toString("utf8"), "v2");
});

test("StepTable barrier-crossing negative tests: SQL locks, Redis writes, and HTTP writes", () => {
  // 1. Post-barrier read cannot run before SELECT ... FOR SHARE / FOR KEY SHARE barrier.
  const t1 = new StepTable(1n, [
    { driver: "pg", op: "SELECT v FROM t WHERE id = $1", keyArgs: ["a"], response: Buffer.from("1") },
    { driver: "pg", op: "SELECT v FROM t WHERE id = $1 FOR KEY SHARE", keyArgs: ["a"], response: Buffer.from("1") },
    { driver: "pg", op: "SELECT v FROM t WHERE id = $1", keyArgs: ["b"], response: Buffer.from("2") },
  ]);
  const earlyPost = t1.matchGateway({ driver: "pg", op: "SELECT v FROM t WHERE id = $1", keyArgs: ["b"] });
  assert.equal(earlyPost.tier, "unmatched_gateway");
  assert.ok(earlyPost.error instanceof UnmatchedGatewayError);

  // 2. Pre-barrier read cannot match after same-driver mutating barrier executes.
  const pairs = [
    [
      { driver: "pg", op: "SELECT v FROM t WHERE id = $1", keyArgs: ["a"], response: Buffer.from("1") },
      { driver: "pg", op: "SELECT v FROM t WHERE id = $1 FOR UPDATE", keyArgs: ["a"], response: Buffer.from("1") },
    ],
    [
      { driver: "redis", op: "SISMEMBER", keyArgs: ["s", "m"], response: Buffer.from("1") },
      { driver: "redis", op: "INCR", keyArgs: ["ctr"], response: Buffer.from("2") },
    ],
    [
      { driver: "http", op: "HEAD /v1/health", keyArgs: ["/v1/health"], response: Buffer.from("200") },
      { driver: "http", op: "DELETE /v1/item/1", keyArgs: ["/v1/item/1"], response: Buffer.from("204") },
    ],
  ] as const;

  for (const [readCall, barCall] of pairs) {
    const tbl = new StepTable(2n, [readCall, barCall]);
    const bRes = tbl.matchGateway(barCall);
    assert.equal(bRes.error, undefined);
    const rRes = tbl.matchGateway(readCall);
    assert.equal(rRes.tier, "unmatched_gateway");
    assert.ok(rRes.error instanceof UnmatchedGatewayError);
  }
});
