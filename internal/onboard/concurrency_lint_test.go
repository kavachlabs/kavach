package onboard

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGoASTConcurrencyLinter(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "go.mod", `module github.com/acme/conc

go 1.23

require (
	github.com/jackc/pgx/v5 v5.7.0
	github.com/redis/go-redis/v9 v9.7.0
	github.com/twmb/franz-go v1.18.0
	golang.org/x/sync v0.8.0
)
`)
	writeFixtureFile(t, dir, "types.go", `package service

type AccountMap map[string]int

type BatchReq struct {
	Accounts map[string]string
	SliceIDs []string
}
`)
	writeFixtureFile(t, dir, "handler.go", `package service

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
	"golang.org/x/sync/errgroup"
)

type Service struct {
	pool     *pgxpool.Pool
	rdb      *redis.Client
	producer *kgo.Client
	routes   AccountMap
}

func (s *Service) Handle(ctx context.Context, req BatchReq, paramMap map[string]string) error {
	localMake := make(map[string]string)
	localLit := map[string]int{"a": 1}

	// 1. make(map) -> DB query (flagged: map_range)
	for k := range localMake {
		_, _ = s.pool.Query(ctx, "SELECT 1 WHERE id = $1", k)
	}

	// 2. map literal -> Redis GET (flagged: map_range)
	for k, v := range localLit {
		_ = s.rdb.Get(ctx, k)
		_ = v
	}

	// 3. map param -> HTTP Get (flagged: map_range)
	for _, endpoint := range paramMap {
		_, _ = http.Get(endpoint)
	}

	// 4. struct map field resolved from types.go -> Kafka Produce (flagged: map_range)
	for k := range req.Accounts {
		_ = s.producer.ProduceSync(ctx, &kgo.Record{Topic: "out", Key: []byte(k)})
	}

	// 5. named map type field on receiver -> Redis HGetAll (flagged: map_range)
	for k := range s.routes {
		_ = s.rdb.HGetAll(ctx, k)
	}

	// 6. errgroup.Group.Go with DB/Redis (flagged: errgroup)
	eg, gctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		return s.rdb.ZAdd(gctx, "z", redis.Z{Score: 1, Member: "m"}).Err()
	})
	_ = eg.Wait()

	// 7. go func() with Kafka produce (flagged: goroutine)
	go func() {
		_ = s.producer.ProduceSync(ctx, &kgo.Record{Topic: "audit"})
	}()

	// NEGATIVE 1: slice iteration with DB call must NOT trigger map_range.
	for _, id := range req.SliceIDs {
		_, _ = s.pool.Query(ctx, "SELECT 1 WHERE id = $1", id)
	}

	// NEGATIVE 2: map iteration with pure CPU work must NOT trigger map_range.
	sum := 0
	for _, v := range localLit {
		sum += v
	}
	_ = sum

	// NEGATIVE 3: goroutine without gateway/sink calls must NOT trigger goroutine.
	go func() {
		_ = len(req.SliceIDs)
	}()

	return nil
}
`)

	rep, err := ScanRepo(dir)
	if err != nil {
		t.Fatalf("ScanRepo: %v", err)
	}

	var mapRanges, errgroups, goroutines []CallSite
	for _, h := range rep.ConcurrencyHazards {
		switch h.Category {
		case "map_range":
			mapRanges = append(mapRanges, h)
		case "errgroup":
			errgroups = append(errgroups, h)
		case "goroutine":
			goroutines = append(goroutines, h)
		default:
			t.Errorf("unexpected Go hazard category: %+v", h)
		}
	}

	if len(mapRanges) != 5 {
		t.Fatalf("expected 5 map_range hazards (make, lit, param, struct field, named type field), got %d: %+v", len(mapRanges), mapRanges)
	}
	for _, m := range mapRanges {
		if strings.Contains(m.Symbol, "SliceIDs") {
			t.Errorf("slice iteration falsely flagged as map_range: %+v", m)
		}
	}
	if len(errgroups) != 1 || !strings.Contains(errgroups[0].Symbol, "ZAdd") {
		t.Fatalf("expected 1 errgroup hazard with ZAdd, got %+v", errgroups)
	}
	if len(goroutines) != 1 || !strings.Contains(goroutines[0].Symbol, "ProduceSync") {
		t.Fatalf("expected 1 goroutine hazard with ProduceSync, got %+v", goroutines)
	}

	// Verify JSON serialization uses `concurrency_hazards`.
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := decoded["concurrency_hazards"]; !ok {
		t.Fatalf("DoctorReport JSON missing concurrency_hazards key: %s", raw)
	}
}

func TestTypeScriptConcurrencyLinter(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "package.json", `{
  "name": "ts-conc-svc",
  "dependencies": {
    "pg": "^8.12.0",
    "ioredis": "^5.4.0",
    "@prisma/client": "^5.20.0"
  }
}`)
	writeFixtureFile(t, dir, "src/handler.ts", `import { Pool } from "pg";
import Redis from "ioredis";
import { PrismaClient } from "@prisma/client";

const pool = new Pool();
const redis = new Redis();
const prisma = new PrismaClient();

// Commented out must not trigger:
// await Promise.all([pool.query("SELECT 1")]);
/* for (const k of Object.keys(m)) { await redis.get(k); } */

export async function processBatch(req: any, itemsMap: Record<string, string>) {
  // 1. Promise.all with pg + redis
  const [pgRes, rRes] = await Promise.all([
    pool.query("SELECT balance FROM accounts WHERE id = $1", [req.id]),
    redis.get("rate:" + req.id),
  ]);

  // 2. Promise.allSettled with fetch
  await Promise.allSettled(
    req.urls.map(async (u: string) => {
      return fetch(u);
    }),
  );

  // 3. for (const k of Object.keys(...)) with redis
  for (const k of Object.keys(itemsMap)) {
    await redis.get(k);
  }

  // 4. Object.entries(...).forEach with prisma
  Object.entries(itemsMap).forEach(async ([k, v]) => {
    await prisma.order.create({ data: { k, v } });
  });

  // NEGATIVE: Promise.all with pure CPU / Map.get / Headers.get must not trigger.
  const localMap = new Map<string, string>();
  const headers = new Headers();
  await Promise.all([
    Promise.resolve(localMap.get("x")),
    Promise.resolve(headers.get("authorization")),
  ]);

  // NEGATIVE: Object.keys loop with no gateway/DB/Redis/HTTP calls.
  const keys: string[] = [];
  for (const k of Object.keys(itemsMap)) {
    keys.push(k.trim());
  }

  return { pgRes, rRes, keys };
}
`)

	rep, err := ScanRepo(dir)
	if err != nil {
		t.Fatalf("ScanRepo(TS): %v", err)
	}

	var promiseAlls, objectLoops []CallSite
	for _, h := range rep.ConcurrencyHazards {
		switch h.Category {
		case "promise_all":
			promiseAlls = append(promiseAlls, h)
		case "object_loop":
			objectLoops = append(objectLoops, h)
		default:
			t.Errorf("unexpected TS hazard category: %+v", h)
		}
	}

	if len(promiseAlls) != 2 {
		t.Fatalf("expected 2 promise_all hazards (Promise.all + Promise.allSettled), got %d: %+v", len(promiseAlls), promiseAlls)
	}
	if len(objectLoops) != 2 {
		t.Fatalf("expected 2 object_loop hazards (for Object.keys + Object.entries.forEach), got %d: %+v", len(objectLoops), objectLoops)
	}
	if !strings.Contains(promiseAlls[0].Symbol, "pool.query") || !strings.Contains(promiseAlls[0].Symbol, "redis.get") {
		t.Errorf("expected pool.query and redis.get in Promise.all symbol, got %+v", promiseAlls[0])
	}
	if !strings.Contains(promiseAlls[1].Symbol, "fetch") {
		t.Errorf("expected fetch in Promise.allSettled symbol, got %+v", promiseAlls[1])
	}
}
