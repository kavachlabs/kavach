package replay_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestSchrodingerClassificationAndBundleGeneration(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http:POST /checkout", Data: []byte(`{"order_id":"ord_1","amount":2500}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:GET", Request: []byte(`{"method":"GET","url":"/v1/customers/c1"}`), Response: []byte(`{"id":"c1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord_1"},"body":{"amount":2500}}`), Response: []byte(`{"id":"ch_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "webhook:deliver", Request: []byte(`{"url":"https://hooks.example/paid","headers":{"X-Idempotency-Key":"wh_1"},"body":{"event":"paid"}}`), Response: []byte(`200`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "grpc:payments.v1.Ledger/GetBalance", Request: []byte(`{"account":"a1"}`), Response: []byte(`{"bal":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "grpc:payments.v1.Ledger/CreateCharge", Request: []byte(`{"metadata":{"idempotency-key":"rpc_1"},"body":{"amount":2500}}`), Response: []byte(`{"ok":true}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"ok":true}`)},
	)

	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`)); err != nil {
					return err
				}
				if _, err := env.Query("http:GET", []byte(`{"method":"GET","url":"/v1/customers/c1"}`)); err != nil {
					return err
				}
				if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord_1"},"body":{"amount":2500}}`)); err != nil {
					return err
				}
				if _, err := env.Query("webhook:deliver", []byte(`{"url":"https://hooks.example/paid","headers":{"X-Idempotency-Key":"wh_1"},"body":{"event":"paid"}}`)); err != nil {
					return err
				}
				if _, err := env.Query("grpc:payments.v1.Ledger/GetBalance", []byte(`{"account":"a1"}`)); err != nil {
					return err
				}
				if _, err := env.Query("grpc:payments.v1.Ledger/CreateCharge", []byte(`{"metadata":{"idempotency-key":"rpc_1"},"body":{"amount":2500}}`)); err != nil {
					return err
				}
				env.Emit("http:response", []byte(`{"ok":true}`))
				return nil
			})
		})
	}, replay.ExploreOptions{
		Budget:       32,
		Seed:         1,
		ExcludeKinds: []string{replay.KindGatewayFault},
	})
	if err != nil {
		t.Fatalf("ExploreWith safe handler: %v", err)
	}
	if !rep.Passed || rep.NewFindings != 0 {
		t.Fatalf("expected safe idempotent handler to pass all Schrodinger schedules, got findings=%+v", rep.Findings)
	}

	// Verify Schrodinger never targets read-only gateways (pg:select, http:GET, grpc:GetBalance)
	// and generates paired pre_commit/post_commit variants for mutating HTTP/webhook/gRPC calls
	// across 502 Bad Gateway, 504 Gateway Timeout, and ECONNRESET.
	muts := map[string]bool{}
	var seenPre, seenPost, seen502, seen504, seenReset bool
	var seenCharge, seenWebhook, seenGRPC bool
	vRes, err := replay.Verify(j,
		func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				_, _ = env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`))
				_, _ = env.Query("http:GET", []byte(`{"method":"GET","url":"/v1/customers/c1"}`))
				if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","body":{"amount":2500}}`)); err != nil {
					return err
				}
				if _, err := env.Query("webhook:deliver", []byte(`{"url":"https://hooks.example/paid","body":{"event":"paid"}}`)); err != nil {
					return err
				}
				_, _ = env.Query("grpc:payments.v1.Ledger/GetBalance", []byte(`{"account":"a1"}`))
				if _, err := env.Query("grpc:payments.v1.Ledger/CreateCharge", []byte(`{"body":{"amount":2500}}`)); err != nil {
					return err
				}
				env.Emit("http:response", []byte(`{"ok":true}`))
				return nil
			})
		},
		func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				_, _ = env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`))
				_, _ = env.Query("http:GET", []byte(`{"method":"GET","url":"/v1/customers/c1"}`))
				if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord_1"},"body":{"amount":2500}}`)); err != nil {
					return err
				}
				if _, err := env.Query("webhook:deliver", []byte(`{"url":"https://hooks.example/paid","headers":{"X-Idempotency-Key":"wh_1"},"body":{"event":"paid"}}`)); err != nil {
					return err
				}
				_, _ = env.Query("grpc:payments.v1.Ledger/GetBalance", []byte(`{"account":"a1"}`))
				if _, err := env.Query("grpc:payments.v1.Ledger/CreateCharge", []byte(`{"metadata":{"idempotency-key":"rpc_1"},"body":{"amount":2500}}`)); err != nil {
					return err
				}
				env.Emit("http:response", []byte(`{"ok":true}`))
				return nil
			})
		},
		replay.VerifyOptions{MinVariants: 1},
	)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if vRes.Status != replay.StatusFixed {
		t.Fatalf("expected StatusFixed when new adds Idempotency-Key, got %s (%s)", vRes.Verdict, vRes.Detail)
	}
	for _, vc := range vRes.Variants {
		if vc.Kind != replay.KindSchrodingerFault {
			continue
		}
		muts[vc.Mutation] = true
		if strings.Contains(vc.Mutation, "pg:select") || strings.Contains(vc.Mutation, "http:GET") || strings.Contains(vc.Mutation, "GetBalance") {
			t.Fatalf("Schrodinger must not inject faults on read-only/DB calls: %s", vc.Mutation)
		}
		if strings.Contains(vc.Mutation, "schrodinger_pre_commit") {
			seenPre = true
		}
		if strings.Contains(vc.Mutation, "schrodinger_post_commit") {
			seenPost = true
		}
		if strings.Contains(vc.Mutation, "502 Bad Gateway") {
			seen502 = true
		}
		if strings.Contains(vc.Mutation, "504 Gateway Timeout") {
			seen504 = true
		}
		if strings.Contains(vc.Mutation, "ECONNRESET") {
			seenReset = true
		}
		if strings.Contains(vc.Mutation, "http:POST /v1/charges") {
			seenCharge = true
		}
		if strings.Contains(vc.Mutation, "webhook:deliver") {
			seenWebhook = true
		}
		if strings.Contains(vc.Mutation, "grpc:payments.v1.Ledger/CreateCharge") {
			seenGRPC = true
		}
	}
	if !seenPre || !seenPost || !seen502 || !seen504 || !seenReset || !seenCharge || !seenWebhook || !seenGRPC {
		t.Fatalf("missing expected Schrodinger coverage: pre=%v post=%v 502=%v 504=%v reset=%v charge=%v webhook=%v grpc=%v (muts=%d)",
			seenPre, seenPost, seen502, seen504, seenReset, seenCharge, seenWebhook, seenGRPC, len(muts))
	}
}

func TestSchrodingerPostCommitModes(t *testing.T) {
	baseJournal := func(gw, reqJSON string) *journal.Journal {
		return hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "http:POST /orders", Data: []byte(`{"order_id":"ord_42","amount":1999}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: gw, Request: []byte(reqJSON), Response: []byte(`{"id":"ch_42","status":"succeeded"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"charged":true}`)},
		)
	}

	chargeReq := `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-ord_42"},"body":{"order_id":"ord_42","amount":1999}}`

	type testCase struct {
		name           string
		recordedReq    string
		inProcessRetry bool
		makeHandler    func() kavach.Handler
		wantPass       bool
		wantDetailSub  string
	}

	cases := []testCase{
		{
			name:        "missing_idempotency_key_fails",
			recordedReq: `{"method":"POST","url":"/v1/charges","body":{"order_id":"ord_42","amount":1999}}`,
			makeHandler: func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","body":{"order_id":"ord_42","amount":1999}}`)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass:      false,
			wantDetailSub: "without a non-empty Idempotency-Key",
		},
		{
			name:        "empty_idempotency_key_fails",
			recordedReq: `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"   "},"body":{"order_id":"ord_42","amount":1999}}`,
			makeHandler: func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"   "},"body":{"order_id":"ord_42","amount":1999}}`)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass:      false,
			wantDetailSub: "without a non-empty Idempotency-Key",
		},
		{
			name:        "rotating_idempotency_key_fails",
			recordedReq: `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-attempt-1"},"body":{"order_id":"ord_42","amount":1999}}`,
			makeHandler: func() kavach.Handler {
				attempt := 0
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					attempt++
					key := fmt.Sprintf("idem-attempt-%d", attempt)
					req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":%q},"body":{"order_id":"ord_42","amount":1999}}`, key)
					if _, err := env.Query("http:POST /v1/charges", []byte(req)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass:      false,
			wantDetailSub: "changed Idempotency-Key across retry",
		},
		{
			name:        "mutated_canonical_body_fails",
			recordedReq: chargeReq,
			makeHandler: func() kavach.Handler {
				attempt := 0
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					attempt++
					amt := 1999
					if attempt > 1 {
						amt = 2000 // subtle payload mutation on retry!
					}
					req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-ord_42"},"body":{"order_id":"ord_42","amount":%d}}`, amt)
					if _, err := env.Query("http:POST /v1/charges", []byte(req)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass:      false,
			wantDetailSub: "changed canonical request payload across retry",
		},
		{
			name:        "stable_key_and_canonical_json_reordered_keys_passes",
			recordedReq: chargeReq,
			makeHandler: func() kavach.Handler {
				attempt := 0
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					attempt++
					var req string
					if attempt == 1 {
						req = `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-ord_42","X-Request-Id":"req-1"},"body":{"order_id":"ord_42","amount":1999}}`
					} else {
						// Different key order + whitespace + tracing header, identical Idempotency-Key & canonical JSON body.
						req = `{"method":"POST","url":"/v1/charges","headers":{"idempotency-key":"idem-ord_42","X-Request-Id":"req-2"},"body":{ "amount" : 1999 , "order_id" : "ord_42" }}`
					}
					if _, err := env.Query("http:POST /v1/charges", []byte(req)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass: true,
		},
		{
			name:        "x_idempotency_key_and_identical_body_passes",
			recordedReq: `{"method":"POST","url":"/v1/charges","headers":{"X-Idempotency-Key":"xidem-ord_42"},"body":{"order_id":"ord_42","amount":1999}}`,
			makeHandler: func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					req := `{"method":"POST","url":"/v1/charges","headers":{"X-Idempotency-Key":"xidem-ord_42"},"body":{"order_id":"ord_42","amount":1999}}`
					if _, err := env.Query("http:POST /v1/charges", []byte(req)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"charged":true}`))
					return nil
				})
			},
			wantPass: true,
		},
		{
			name:           "in_process_retry_rotating_key_fails",
			recordedReq:    `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-1"},"body":{"order_id":"ord_42","amount":1999}}`,
			inProcessRetry: true,
			makeHandler: func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					for attempt := 1; attempt <= 2; attempt++ {
						req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-%d"},"body":{"order_id":"ord_42","amount":1999}}`, attempt)
						if _, err := env.Query("http:POST /v1/charges", []byte(req)); err == nil {
							env.Emit("http:response", []byte(`{"charged":true}`))
							return nil
						}
					}
					return fmt.Errorf("failed after retries")
				})
			},
			wantPass:      false,
			wantDetailSub: "changed Idempotency-Key across retry",
		},
		{
			name:           "in_process_retry_stable_key_passes",
			recordedReq:    chargeReq,
			inProcessRetry: true,
			makeHandler: func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					for attempt := 1; attempt <= 2; attempt++ {
						req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-ord_42","X-Request-Id":"r-%d"},"body":{"order_id":"ord_42","amount":1999}}`, attempt)
						if _, err := env.Query("http:POST /v1/charges", []byte(req)); err == nil {
							env.Emit("http:response", []byte(`{"charged":true}`))
							return nil
						}
					}
					return fmt.Errorf("failed after retries")
				})
			},
			wantPass: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := baseJournal("http:POST /v1/charges", tc.recordedReq)
			rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, tc.makeHandler)
			}, replay.ExploreOptions{
				Budget:       8,
				Seed:         1,
				ExcludeKinds: []string{replay.KindGatewayFault, replay.KindClock, replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindDuplicate},
			})
			if err != nil {
				t.Fatalf("ExploreWith: %v", err)
			}
			if tc.wantPass {
				if !rep.Passed || len(rep.Findings) != 0 {
					t.Fatalf("expected clean pass, got findings=%+v", rep.Findings)
				}
				return
			}
			if rep.Passed || len(rep.Findings) == 0 {
				t.Fatalf("expected ambiguous_double_effect finding, got passed=%v findings=%+v", rep.Passed, rep.Findings)
			}
			f := rep.Findings[0]
			if f.Result == nil || f.Result.Status != replay.StatusAmbiguousDoubleEffect {
				t.Fatalf("expected StatusAmbiguousDoubleEffect, got %+v (verdict=%s)", f.Result, f.Verdict)
			}
			if !strings.HasPrefix(f.Verdict, "ambiguous_double_effect@") {
				t.Fatalf("expected verdict ambiguous_double_effect@N, got %q", f.Verdict)
			}
			if !strings.Contains(f.Detail, tc.wantDetailSub) {
				t.Fatalf("detail %q missing %q", f.Detail, tc.wantDetailSub)
			}
			// Replaying the saved shrunk finding journal must reproduce ambiguous_double_effect@N.
			replayed, err := replay.Run(f.Journal, tc.makeHandler)
			if err != nil {
				t.Fatalf("replay finding journal: %v", err)
			}
			if replayed.Status != replay.StatusAmbiguousDoubleEffect {
				t.Fatalf("replayed finding status = %s, want %s", replayed, replay.StatusAmbiguousDoubleEffect)
			}
		})
	}
}

func TestSchrodingerReadOnlyReconciliationAndMultiCallStep(t *testing.T) {
	t.Run("read_only_lookup_reconciliation_passes", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "http:POST /orders", Data: []byte(`{"order_id":"ord_9"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:GET /v1/charges/ord_9", Request: []byte(`{"method":"GET","url":"/v1/charges/ord_9"}`), Response: []byte(`{"status":"committed","id":"ch_9"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","body":{"order_id":"ord_9"}}`), Response: []byte(`{"id":"ch_9"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"id":"ch_9"}`)},
		)
		attempt := 0
		rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
			return replay.Run(vj, func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					attempt++
					lookup, err := env.Query("http:GET /v1/charges/ord_9", []byte(`{"method":"GET","url":"/v1/charges/ord_9"}`))
					if err != nil {
						return err
					}
					if attempt == 1 {
						// Attempt 1 attempts POST and fails with 502.
						if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","body":{"order_id":"ord_9"}}`)); err != nil {
							return err
						}
					} else {
						// Attempt 2 reconciles via read-only lookup and skips re-POSTing.
						var st struct {
							Status string `json:"status"`
						}
						_ = json.Unmarshal(lookup, &st)
						if st.Status == "committed" {
							env.Emit("http:response", []byte(`{"id":"ch_9"}`))
							return nil
						}
					}
					env.Emit("http:response", []byte(`{"id":"ch_9"}`))
					return nil
				})
			})
		}, replay.ExploreOptions{
			Budget:       8,
			Seed:         1,
			ExcludeKinds: []string{replay.KindGatewayFault, replay.KindClock, replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindDuplicate},
		})
		if err != nil {
			t.Fatalf("ExploreWith read-only reconciliation: %v", err)
		}
		if !rep.Passed {
			t.Fatalf("expected clean pass when Attempt 2 reconciles via read-only lookup, got findings=%+v", rep.Findings)
		}
	})

	t.Run("multi_call_same_endpoint_pairs_exact_ordinal", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "http:POST /batch", Data: []byte(`{"batch":"b1"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-1"},"body":{"item":1}}`), Response: []byte(`{"id":"c1"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-2"},"body":{"item":2}}`), Response: []byte(`{"id":"c2"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"done":true}`)},
		)
		rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
			return replay.Run(vj, func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-1"},"body":{"item":1}}`)); err != nil {
						return err
					}
					if _, err := env.Query("http:POST /v1/charges", []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"k-2"},"body":{"item":2}}`)); err != nil {
						return err
					}
					env.Emit("http:response", []byte(`{"done":true}`))
					return nil
				})
			})
		}, replay.ExploreOptions{
			Budget:       16,
			Seed:         1,
			ExcludeKinds: []string{replay.KindGatewayFault, replay.KindClock, replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindDuplicate},
		})
		if err != nil {
			t.Fatalf("ExploreWith multi-call: %v", err)
		}
		if !rep.Passed || len(rep.Findings) > 0 {
			t.Fatalf("expected multi-call step with stable per-call keys to pass, got findings=%+v", rep.Findings)
		}
	})
}

func TestSchrodingerEndToEndHostAndCLI(t *testing.T) {
	work := t.TempDir()

	// Build a real Go host binary whose behavior is selected via KAVACH_TEST_MODE:
	//   - missing_key: omits Idempotency-Key
	//   - rotating_key: rotates Idempotency-Key using env.Read random bytes on every attempt
	//   - mutated_body: mutates request body across attempts
	//   - fixed: stable Idempotency-Key derived from order_id + identical canonical JSON body
	hostSrc := filepath.Join(work, "schrodinger_host.go")
	src := `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type handler struct {
	mode    string
	attempt int
}

func (h *handler) Handle(env kavach.Env, in kavach.Input) error {
	var ord struct {
		OrderID string ` + "`json:\"order_id\"`" + `
		Amount  int    ` + "`json:\"amount\"`" + `
	}
	if err := json.Unmarshal(in.Data, &ord); err != nil {
		return err
	}
	h.attempt++

	var reqBytes []byte
	switch h.mode {
	case "missing_key":
		reqBytes, _ = json.Marshal(map[string]any{
			"method": "POST",
			"url":    "/v1/charges",
			"body":   map[string]any{"order_id": ord.OrderID, "amount": ord.Amount},
		})
	case "rotating_key":
		reqBytes, _ = json.Marshal(map[string]any{
			"method":  "POST",
			"url":     "/v1/charges",
			"headers": map[string]string{"Idempotency-Key": fmt.Sprintf("rot-%s-%d", ord.OrderID, h.attempt)},
			"body":    map[string]any{"order_id": ord.OrderID, "amount": ord.Amount},
		})
	case "mutated_body":
		amt := ord.Amount
		if h.attempt > 1 {
			amt += 1
		}
		reqBytes, _ = json.Marshal(map[string]any{
			"method":  "POST",
			"url":     "/v1/charges",
			"headers": map[string]string{"Idempotency-Key": "idem-" + ord.OrderID},
			"body":    map[string]any{"order_id": ord.OrderID, "amount": amt},
		})
	default: // "fixed"
		reqBytes, _ = json.Marshal(map[string]any{
			"method":  "POST",
			"url":     "/v1/charges",
			"headers": map[string]string{"Idempotency-Key": "idem-" + ord.OrderID},
			"body":    map[string]any{"order_id": ord.OrderID, "amount": ord.Amount},
		})
	}

	if _, err := env.Query("http:POST /v1/charges", reqBytes); err != nil {
		if h.mode == "fixed" && strings.Contains(err.Error(), "409 Conflict") {
			env.Emit("http:response", []byte(fmt.Sprintf(` + "`{\"charged\":%d}`" + `, ord.Amount)))
			return nil
		}
		return err
	}
	env.Emit("http:response", []byte(fmt.Sprintf(` + "`{\"charged\":%d}`" + `, ord.Amount)))
	return nil
}

func main() {
	kavach.MaybeReplay(func() kavach.Handler {
		return &handler{mode: os.Getenv("KAVACH_SCH_MODE")}
	})
}
`
	if err := os.WriteFile(hostSrc, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	hostBin := filepath.Join(work, "schrodinger-host")
	buildHost := exec.Command("go", "build", "-o", hostBin, hostSrc)
	if out, err := buildHost.CombinedOutput(); err != nil {
		t.Fatalf("build host binary: %v\n%s", err, out)
	}

	cliBin := filepath.Join(work, "kavach-cli")
	buildCLI := exec.Command("go", "build", "-o", cliBin, "../cmd/kavach")
	if out, err := buildCLI.CombinedOutput(); err != nil {
		t.Fatalf("build kavach cli: %v\n%s", err, out)
	}

	writeBaseline := func(name, mode string) string {
		fx := filepath.Join(work, name+".kavach")
		req := `{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"idem-ord_100"},"body":{"order_id":"ord_100","amount":5000}}`
		if mode == "missing_key" {
			req = `{"method":"POST","url":"/v1/charges","body":{"order_id":"ord_100","amount":5000}}`
		}
		recs := []journal.Record{
			{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{
				{Key: "env.KAVACH_SCH_MODE", Form: journal.FactValue, Value: []byte(mode)},
			}},
			{Seq: 1, Type: journal.TypeInput, Source: "http:POST /checkout", Position: "1", Data: []byte(`{"order_id":"ord_100","amount":5000}`)},
			{Seq: 2, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(req), Response: []byte(`{"id":"ch_100"}`)},
			{Seq: 3, Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"charged":5000}`)},
		}
		if mode == "rotating_key" {
			recs = []journal.Record{
				recs[0],
				recs[1],
				{Seq: 2, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"rot-ord_100-1"},"body":{"order_id":"ord_100","amount":5000}}`), Response: []byte(`{"id":"ch_100"}`)},
				{Seq: 3, Type: journal.TypeOutput, Sink: "http:response", Data: []byte(`{"charged":5000}`)},
			}
		}
		meta := journal.Meta{Service: "payments", Compression: journal.CompressionNone, Start: journal.StartGenesis}
		if err := journal.WriteFile(fx, meta, recs); err != nil {
			t.Fatal(err)
		}
		return fx
	}

	runCmd := func(envMode string, args ...string) (int, string) {
		cmd := exec.Command(cliBin, args...)
		cmd.Env = append(os.Environ(), "KAVACH_NO_BANNER=1", "NO_COLOR=1", "KAVACH_SCH_MODE="+envMode)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec %v: %v", args, err)
			}
		}
		return code, string(out)
	}

	// 1. kavach explore on missing_key, rotating_key, mutated_body -> exit 1 + ambiguous_double_effect@N.
	schFileByMode := map[string]string{}
	for _, mode := range []string{"missing_key", "rotating_key", "mutated_body"} {
		t.Run("explore_"+mode, func(t *testing.T) {
			fx := writeBaseline(mode, mode)
			outDir := filepath.Join(work, "out-"+mode)
			code, out := runCmd(mode, "explore", fx, "--bin", hostBin, "--budget", "12", "--out", outDir, "--json")
			if code != 1 {
				t.Fatalf("explore (%s) exit=%d, want 1\n%s", mode, code, out)
			}
			var payload struct {
				Passed   bool `json:"passed"`
				Findings []struct {
					Kind      string `json:"kind"`
					Verdict   string `json:"verdict"`
					SavedFile string `json:"saved_file"`
				} `json:"findings"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("decode explore json: %v\n%s", err, out)
			}
			if payload.Passed || len(payload.Findings) == 0 {
				t.Fatalf("expected failing finding for %s, got %+v", mode, payload)
			}
			var foundSch bool
			for _, f := range payload.Findings {
				if f.Kind == replay.KindSchrodingerFault && strings.HasPrefix(f.Verdict, "ambiguous_double_effect@") {
					foundSch = true
					schFileByMode[mode] = f.SavedFile
					// kavach replay on saved finding must also exit 1 with ambiguous_double_effect@N.
					rc, rout := runCmd(mode, "replay", f.SavedFile, "--bin", hostBin)
					if rc != 1 || !strings.Contains(rout, "ambiguous_double_effect@") {
						t.Fatalf("replay finding (%s) exit=%d, want 1 + ambiguous_double_effect@N:\n%s", mode, rc, rout)
					}
					break
				}
			}
			if !foundSch {
				t.Fatalf("expected kind=%q verdict=ambiguous_double_effect@N for %s, got %+v", replay.KindSchrodingerFault, mode, payload.Findings)
			}

			// --without schrodinger skips Schrodinger faults cleanly.
			skipCode, skipOut := runCmd(mode, "explore", fx, "--bin", hostBin, "--budget", "12", "--without", "schrodinger,gateway_fault,clock,field,pair,move,drop,duplicate")
			if skipCode != 0 {
				t.Fatalf("explore --without schrodinger (%s) exit=%d, want 0\n%s", mode, skipCode, skipOut)
			}
		})
	}

	// 2. kavach explore on fixed mode -> exit 0!
	t.Run("explore_fixed_passes", func(t *testing.T) {
		fx := writeBaseline("fixed", "fixed")
		code, out := runCmd("fixed", "explore", fx, "--bin", hostBin, "--budget", "16")
		if code != 0 {
			t.Fatalf("explore (fixed) exit=%d, want 0\n%s", code, out)
		}
	})

	// 3. kavach diff: mutated_body -> fixed passes (exit 0), mutated_body -> mutated_body fails (exit 1),
	//    missing_key saved finding -> fixed passes (exit 0), and --without schrodinger skips Schrodinger checks.
	t.Run("diff_cli_and_without_schrodinger", func(t *testing.T) {
		fx := writeBaseline("diff_base", "mutated_body")
		oldWrap := filepath.Join(work, "old-wrap.sh")
		newWrap := filepath.Join(work, "new-wrap.sh")
		missWrap := filepath.Join(work, "miss-wrap.sh")
		if err := os.WriteFile(oldWrap, []byte(fmt.Sprintf("#!/bin/sh\nKAVACH_SCH_MODE=mutated_body exec %q \"$@\"\n", hostBin)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newWrap, []byte(fmt.Sprintf("#!/bin/sh\nKAVACH_SCH_MODE=fixed exec %q \"$@\"\n", hostBin)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(missWrap, []byte(fmt.Sprintf("#!/bin/sh\nKAVACH_SCH_MODE=missing_key exec %q \"$@\"\n", hostBin)), 0o755); err != nil {
			t.Fatal(err)
		}

		// old vs old -> fails with exit 1 and ambiguous_double_effect@N in detail.
		failCode, failOut := runCmd("", "diff", fx, "--old", oldWrap, "--new", oldWrap, "--variants", "1", "--json")
		if failCode != 1 || !strings.Contains(failOut, "ambiguous_double_effect@") {
			t.Fatalf("diff old vs old exit=%d, want 1 with ambiguous_double_effect@:\n%s", failCode, failOut)
		}

		// old vs new (with default --variants 10!) -> fixed (exit 0)!
		passCode, passOut := runCmd("", "diff", fx, "--old", oldWrap, "--new", newWrap, "--json")
		if passCode != 0 || !strings.Contains(passOut, `"verdict": "fixed"`) {
			t.Fatalf("diff old vs fixed exit=%d, want 0 (fixed):\n%s", passCode, passOut)
		}

		// Verify saved missing_key Schrodinger finding fails on missing_key (exit 1) and passes on fixed (exit 0):
		missFx := schFileByMode["missing_key"]
		missFailCode, missFailOut := runCmd("", "replay", missFx, "--bin", missWrap)
		if missFailCode != 1 || !strings.Contains(missFailOut, "ambiguous_double_effect@") {
			t.Fatalf("replay saved finding on missing_key exit=%d, want 1 (ambiguous_double_effect@):\n%s", missFailCode, missFailOut)
		}
		missPassCode, missPassOut := runCmd("", "replay", missFx, "--bin", newWrap)
		if missPassCode != 0 {
			t.Fatalf("replay saved finding on fixed exit=%d, want 0:\n%s", missPassCode, missPassOut)
		}

		// --without schrodinger omits Schrodinger variants (so old vs old has no reproducing Schrodinger variants -> ok).
		noSchCode, noSchOut := runCmd("", "diff", fx, "--old", oldWrap, "--new", oldWrap, "--without", "schrodinger", "--json")
		if noSchCode != 0 || strings.Contains(noSchOut, "schrodinger_post_commit") {
			t.Fatalf("diff --without schrodinger exit=%d, unexpected schrodinger:\n%s", noSchCode, noSchOut)
		}
	})
}
