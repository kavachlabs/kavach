package replay_test

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestReadSpanClassificationAndMultiSpanReplay(t *testing.T) {
	// Step records:
	//   Span 0 (read-only): pg:select(u1), redis:get(c1), http:GET(/fx), redis:mget(k1,k2)
	//   Barrier 0 (mutating): pg:select(FOR UPDATE)
	//   Span 1 (read-only): pg:select(u1) [repeated key across barrier], redis:hgetall(h1), http:HEAD(/health)
	//   Barrier 1 (mutating): redis:set(c1)
	//   Span 2 (read-only): redis:get(c1), http:OPTIONS(/fx)
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http:POST /checkout", Position: "1", Data: []byte(`{"user":"u1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1","args":["u1"]}`), Response: []byte(`{"balance":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"c1"}`), Response: []byte(`"cached-1"`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:GET", Request: []byte(`{"method":"GET","url":"https://fx.svc/v1/rates?ccy=USD"}`), Response: []byte(`{"rate":1.0}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:mget", Request: []byte(`{"cmd":"MGET","keys":["k1","k2"]}`), Response: []byte(`["v1","v2"]`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1 FOR UPDATE","args":["u1"]}`), Response: []byte(`{"balance":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1","args":["u1"]}`), Response: []byte(`{"balance":80}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:hgetall", Request: []byte(`{"cmd":"HGETALL","key":"h1"}`), Response: []byte(`{"a":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:HEAD", Request: []byte(`{"method":"HEAD","url":"https://fx.svc/health"}`), Response: []byte(`200`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:set", Request: []byte(`{"cmd":"SET","key":"c1","args":["c1","new"]}`), Response: []byte(`OK`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"c1"}`), Response: []byte(`"new"`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:OPTIONS", Request: []byte(`{"method":"OPTIONS","url":"https://fx.svc/v1/rates"}`), Response: []byte(`204`)},
		journal.Record{Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"ok":true}`)},
	)

	// Reorder reads within each read span (reversed within every span), keep barriers in place.
	h := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error {
			// Span 0 in reverse order.
			if r, err := env.Query("redis:mget", []byte(`{"cmd":"MGET","keys":["k1","k2"]}`)); err != nil || string(r) != `["v1","v2"]` {
				return fmt.Errorf("mget: %q %v", r, err)
			}
			if r, err := env.Query("http:GET", []byte(`{"method":"GET","url":"https://fx.svc/v1/rates?ccy=USD"}`)); err != nil || string(r) != `{"rate":1.0}` {
				return fmt.Errorf("http get: %q %v", r, err)
			}
			if r, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"c1"}`)); err != nil || string(r) != `"cached-1"` {
				return fmt.Errorf("redis get span 0: %q %v", r, err)
			}
			if r, err := env.Query("pg:select", []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1","args":["u1"]}`)); err != nil || string(r) != `{"balance":100}` {
				return fmt.Errorf("pg select span 0: %q %v", r, err)
			}

			// Barrier 0: SELECT ... FOR UPDATE.
			if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1 FOR UPDATE","args":["u1"]}`)); err != nil {
				return err
			}

			// Span 1 in reverse order.
			if _, err := env.Query("http:HEAD", []byte(`{"method":"HEAD","url":"https://fx.svc/health"}`)); err != nil {
				return err
			}
			if _, err := env.Query("redis:hgetall", []byte(`{"cmd":"HGETALL","key":"h1"}`)); err != nil {
				return err
			}
			if r, err := env.Query("pg:select", []byte(`{"sql":"SELECT balance FROM accounts WHERE id = $1","args":["u1"]}`)); err != nil || string(r) != `{"balance":80}` {
				return fmt.Errorf("pg select span 1: %q %v", r, err)
			}

			// Barrier 1: redis:set.
			if _, err := env.Query("redis:set", []byte(`{"cmd":"SET","key":"c1","args":["c1","new"]}`)); err != nil {
				return err
			}

			// Span 2 in reverse order.
			if _, err := env.Query("http:OPTIONS", []byte(`{"method":"OPTIONS","url":"https://fx.svc/v1/rates"}`)); err != nil {
				return err
			}
			if r, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"c1"}`)); err != nil || string(r) != `"new"` {
				return fmt.Errorf("redis get span 2: %q %v", r, err)
			}

			env.Emit("http:response", []byte(`{"ok":true}`))
			return nil
		})
	}

	res, err := replay.Run(j, h)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != replay.StatusOK {
		t.Fatalf("got %s (%s), want ok", res, res.Detail)
	}
	if res.Steps[0].ReorderedGateways != 0 {
		t.Fatalf("expected ReorderedGateways=0 for commutative read-span matches, got %d", res.Steps[0].ReorderedGateways)
	}
}

func TestReadSpanRepeatedSameKeyPerKeyOrdinal(t *testing.T) {
	// Repeated reads of the same key ("user:1") inside a single read span must
	// return ordinal 0 then ordinal 1 responses even when concurrent with "user:2".
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "s", Data: []byte(`{}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"user:1"}`), Response: []byte(`"first-u1"`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"user:2"}`), Response: []byte(`"only-u2"`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"user:1"}`), Response: []byte(`"second-u1"`)},
		journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(`first-u1|second-u1|only-u2`)},
	)

	res, err := replay.Run(j, func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error {
			u2, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"user:2"}`))
			if err != nil {
				return err
			}
			u1a, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"user:1"}`))
			if err != nil {
				return err
			}
			u1b, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"user:1"}`))
			if err != nil {
				return err
			}
			env.Emit("out", []byte(fmt.Sprintf("%s|%s|%s", strings.Trim(string(u1a), `"`), strings.Trim(string(u1b), `"`), strings.Trim(string(u2), `"`))))
			return nil
		})
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != replay.StatusOK {
		t.Fatalf("got %s (%s), want ok", res, res.Detail)
	}
	if res.Steps[0].ReorderedGateways != 0 {
		t.Fatalf("got ReorderedGateways=%d, want 0", res.Steps[0].ReorderedGateways)
	}
}

func TestReadSpanRandomized50SeedsMapIterationAndStrictEffectOrder(t *testing.T) {
	keys := []string{"k1", "k2", "k3", "k4", "k5", "k6"}
	recs := []journal.Record{
		{Type: journal.TypeInput, Source: "batch", Data: []byte(`{"batch":1}`)},
	}
	for _, k := range keys {
		recs = append(recs, journal.Record{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  "pg:select",
			Request:  []byte(fmt.Sprintf(`{"sql":"SELECT v FROM items WHERE id = $1","args":[%q]}`, k)),
			Response: []byte(fmt.Sprintf(`{"id":%q}`, k)),
		})
	}
	// Mutating barrier after the read span.
	recs = append(recs,
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:update", Request: []byte(`{"sql":"UPDATE items SET seen = true","args":[]}`), Response: []byte(`ok`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:done", Data: []byte(`{"done":true}`)},
	)
	j := hostJournal(nil, recs...)

	for seed := int64(1); seed <= 50; seed++ {
		rng := rand.New(rand.NewSource(seed))
		order := append([]string(nil), keys...)
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })

		// Also build a Go map to combine map-iteration randomization with seeded shuffle.
		keyMap := make(map[string]string, len(order))
		for _, k := range order {
			keyMap[k] = k
		}

		makeHandler := func(useShuffled []string) func() kavach.Handler {
			return func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error {
					if seed%2 == 0 {
						for _, k := range useShuffled {
							resp, err := env.Query("pg:select", []byte(fmt.Sprintf(`{"sql":"SELECT v FROM items WHERE id = $1","args":[%q]}`, k)))
							if err != nil {
								return err
							}
							if string(resp) != fmt.Sprintf(`{"id":%q}`, k) {
								return fmt.Errorf("seed %d: key %s got %s", seed, k, resp)
							}
						}
					} else {
						for k := range keyMap {
							resp, err := env.Query("pg:select", []byte(fmt.Sprintf(`{"sql":"SELECT v FROM items WHERE id = $1","args":[%q]}`, k)))
							if err != nil {
								return err
							}
							if string(resp) != fmt.Sprintf(`{"id":%q}`, k) {
								return fmt.Errorf("seed %d: map key %s got %s", seed, k, resp)
							}
						}
					}
					if _, err := env.Query("pg:update", []byte(`{"sql":"UPDATE items SET seen = true","args":[]}`)); err != nil {
						return err
					}
					env.Emit("kafka:done", []byte(`{"done":true}`))
					return nil
				})
			}
		}

		res, err := replay.Run(j, makeHandler(order))
		if err != nil {
			t.Fatalf("seed %d Run: %v", seed, err)
		}
		if res.Status != replay.StatusOK {
			t.Fatalf("seed %d: got %s (%s), want ok", seed, res, res.Detail)
		}
		if res.Steps[0].ReorderedGateways != 0 {
			t.Fatalf("seed %d: ReorderedGateways=%d, want 0", seed, res.Steps[0].ReorderedGateways)
		}

		// Verify --strict-effect-order stays completely happy when only read-span arrival order varies.
		v, err := replay.Verify(j, makeHandler(keys), makeHandler(order), replay.VerifyOptions{
			MinVariants:       -1,
			StrictEffectOrder: true,
		})
		if err != nil {
			t.Fatalf("seed %d Verify: %v", seed, err)
		}
		if v.Status != replay.StatusOK {
			t.Fatalf("seed %d Verify StrictEffectOrder: got %s (%s), want ok", seed, v.Status, v.Detail)
		}
	}
}

func TestReadSpanBarrierCrossingNegative(t *testing.T) {
	t.Run("post-barrier-read-cannot-match-before-barrier", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "s", Data: []byte(`{}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT v FROM t WHERE id = $1","args":["a"]}`), Response: []byte(`"v1"`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:update", Request: []byte(`{"sql":"UPDATE t SET v = $1 WHERE id = $2","args":["v2","a"]}`), Response: []byte(`ok`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT v FROM t WHERE id = $1","args":["b"]}`), Response: []byte(`"vb"`)},
		)

		// Handler tries to read "b" (recorded AFTER pg:update) BEFORE pg:update runs.
		res, err := replay.Run(j, func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error {
				_, _ = env.Query("pg:select", []byte(`{"sql":"SELECT v FROM t WHERE id = $1","args":["a"]}`))
				_, err := env.Query("pg:select", []byte(`{"sql":"SELECT v FROM t WHERE id = $1","args":["b"]}`))
				return err
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != replay.StatusNondeterministic || !strings.Contains(res.Detail, "UnmatchedGateway") {
			t.Fatalf("expected nondeterministic UnmatchedGateway, got %s (%s)", res, res.Detail)
		}
	})

	t.Run("pre-barrier-read-cannot-match-after-same-driver-barrier", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			readGW   string
			readReq  string
			barGW    string
			barReq   string
		}{
			{
				name:    "pg-select-vs-update",
				readGW:  "pg:select",
				readReq: `{"sql":"SELECT v FROM t WHERE id = $1","args":["a"]}`,
				barGW:   "pg:update",
				barReq:  `{"sql":"UPDATE t SET v = 'x' WHERE id = $1","args":["a"]}`,
			},
			{
				name:    "pg-select-vs-select-for-update",
				readGW:  "pg:select",
				readReq: `{"sql":"SELECT v FROM t WHERE id = $1","args":["a"]}`,
				barGW:   "pg:select",
				barReq:  `{"sql":"SELECT v FROM t WHERE id = $1 FOR UPDATE","args":["a"]}`,
			},
			{
				name:    "pg-select-vs-for-no-key-update",
				readGW:  "pg:select",
				readReq: `{"sql":"SELECT v FROM t WHERE id = $1","args":["a"]}`,
				barGW:   "pg:select",
				barReq:  `{"sql":"SELECT v FROM t WHERE id = $1 FOR NO KEY UPDATE","args":["a"]}`,
			},
			{
				name:    "redis-get-vs-set",
				readGW:  "redis:get",
				readReq: `{"cmd":"GET","key":"k1"}`,
				barGW:   "redis:set",
				barReq:  `{"cmd":"SET","key":"k1","args":["k1","v"]}`,
			},
			{
				name:    "redis-hget-vs-del",
				readGW:  "redis:hget",
				readReq: `{"cmd":"HGET","key":"h1","args":["h1","f"]}`,
				barGW:   "redis:del",
				barReq:  `{"cmd":"DEL","key":"h1"}`,
			},
			{
				name:    "http-get-vs-post",
				readGW:  "http:GET",
				readReq: `{"method":"GET","url":"https://api.svc/items/1"}`,
				barGW:   "http:POST",
				barReq:  `{"method":"POST","url":"https://api.svc/items/1","body":{"x":1}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				j := hostJournal(nil,
					journal.Record{Type: journal.TypeInput, Source: "s", Data: []byte(`{}`)},
					journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: tc.readGW, Request: []byte(tc.readReq), Response: []byte(`"ok"`)},
					journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: tc.barGW, Request: []byte(tc.barReq), Response: []byte(`"bar"`)},
				)

				// Handler executes barrier FIRST, then attempts pre-barrier read AFTER it.
				res, err := replay.Run(j, func() kavach.Handler {
					return kavach.HandlerFunc(func(env kavach.Env, _ kavach.Input) error {
						if _, err := env.Query(tc.barGW, []byte(tc.barReq)); err != nil {
							return err
						}
						_, err := env.Query(tc.readGW, []byte(tc.readReq))
						return err
					})
				})
				if err != nil {
					t.Fatal(err)
				}
				if res.Status != replay.StatusNondeterministic || !strings.Contains(res.Detail, "UnmatchedGateway") {
					t.Fatalf("%s: expected nondeterministic UnmatchedGateway, got %s (%s)", tc.name, res, res.Detail)
				}
			})
		}
	})
}
