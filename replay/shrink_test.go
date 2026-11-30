package replay_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestShrinkWithMinimizesStepsAndFieldsDeterministically(t *testing.T) {
	// 8 steps: only step index 2 ("set-flag") and step index 6 ("boom" with trigger=true)
	// are needed to cause the panic. Payload also has many extraneous fields.
	handler := func() kavach.Handler {
		armed := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			_ = env.Now()
			var msg struct {
				Cmd     string `json:"cmd"`
				Trigger *bool  `json:"trigger"`
				Meta    struct {
					Keep bool `json:"keep"`
				} `json:"meta"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Cmd {
			case "arm":
				armed = true
			case "boom":
				if armed && msg.Trigger != nil && *msg.Trigger && msg.Meta.Keep {
					panic("armed boom triggered")
				}
			}
			return nil
		})
	}

	var recs []journal.Record
	t0 := int64(1_700_000_000_000_000_000)
	for i := 0; i < 8; i++ {
		var payload string
		switch i {
		case 2:
			payload = `{"cmd":"arm","user_id":"u-123","region":"us-east","extra1":"aaa","extra2":42}`
		case 6:
			payload = `{"cmd":"boom","trigger":true,"meta":{"keep":true,"unused":"xyz","count":99},"note":"long padding","arr":[1,2,3,4]}`
		default:
			payload = fmt.Sprintf(`{"cmd":"noop","seq_num":%d,"pad":"filler"}`, i)
		}
		recs = append(recs,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(payload)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t0 + int64(i)*int64(time.Second)},
		)
	}
	recs = append(recs, journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "armed boom triggered"})
	j := hostJournal(nil, recs...)

	replayFn := func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}

	sr1, err := replay.ShrinkWith(j, replayFn, replay.ShrinkOptions{ShrinkFields: true})
	if err != nil {
		t.Fatal(err)
	}
	sr2, err := replay.ShrinkWith(j, replayFn, replay.ShrinkOptions{ShrinkFields: true})
	if err != nil {
		t.Fatal(err)
	}

	if sr1.OriginalSteps != 8 || sr1.ShrunkSteps != 2 {
		t.Fatalf("got shrunk steps %d -> %d, want 8 -> 2", sr1.OriginalSteps, sr1.ShrunkSteps)
	}
	if !sr1.MinimizedSteps || !sr1.MinimizedFields || !sr1.MinimizedClocks {
		t.Fatalf("expected MinimizedSteps, MinimizedFields, MinimizedClocks; got %+v", sr1)
	}
	if sr1.Evaluations != sr2.Evaluations || len(sr1.Shrunk.Records) != len(sr2.Shrunk.Records) {
		t.Fatalf("non-deterministic shrink: run1=%+v run2=%+v", sr1, sr2)
	}

	// Inspect the shrunk payloads to verify extraneous fields were removed.
	var inputs []string
	for _, r := range sr1.Shrunk.Records {
		if r.Type == journal.TypeInput {
			inputs = append(inputs, string(r.Data))
		}
	}
	if len(inputs) != 2 {
		t.Fatalf("expected 2 inputs, got %v", inputs)
	}
	if inputs[0] != `{"cmd":"arm"}` {
		t.Fatalf("shrunk step 0 = %s, want {\"cmd\":\"arm\"}", inputs[0])
	}
	if strings.Contains(inputs[1], "unused") || strings.Contains(inputs[1], "note") || strings.Contains(inputs[1], "arr") {
		t.Fatalf("expected unused fields removed from step 1, got %s", inputs[1])
	}
	if !strings.Contains(inputs[1], `"trigger":true`) || !strings.Contains(inputs[1], `"keep":true`) {
		t.Fatalf("expected required fields preserved in step 1, got %s", inputs[1])
	}

	// Replaying the shrunk journal must still reproduce the exact panic.
	checkRes, err := replayFn(sr1.Shrunk)
	if err != nil {
		t.Fatal(err)
	}
	if checkRes.Status != replay.StatusStillFailing || !strings.Contains(checkRes.Detail, "armed boom triggered") {
		t.Fatalf("replaying shrunk journal got %s (%s)", checkRes, checkRes.Detail)
	}
}

func TestShrinkWithMinimizesRedundantFaultsAndPreservesNecessaryClockSkew(t *testing.T) {
	// Handler fails with invariant violation ONLY when:
	// 1) step 1's clock is < step 0's clock (necessary backward skew), OR
	// 2) step 0 had a healthy gateway call and step 1 had a faulted gateway call (actually step 0's fault is redundant!).
	t0 := int64(1_700_000_000_000_000_000)

	handler := func() kavach.Handler {
		var tAcquire time.Time
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			now := env.Now()
			var msg struct {
				Op string `json:"op"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			_, err := env.Query("pg:db", []byte("SELECT 1"))
			switch msg.Op {
			case "acquire":
				tAcquire = now
				_ = err
			case "renew":
				if err != nil && now.Before(tAcquire) {
					return errors.New("negative elapsed on faulted renew")
				}
			}
			return nil
		})
	}

	// Construct a variant journal with:
	// - Step 0: acquire (redundant gateway fault + clock t0)
	// - Step 1: renew (necessary gateway fault + backward clock t0 - 5s)
	// - Step 2: healthy acquire (provides healthy response for pg:db SELECT 1!)
	j := &journal.Journal{
		Header: journal.Header{
			Major: journal.Major,
			Minor: journal.Minor,
			Meta: journal.Meta{
				Service: "lease",
				Start:   journal.StartGenesis,
				Variant: &journal.Variant{
					ID:       1,
					Kind:     replay.KindGatewayFault,
					Mutation: "compound fault",
					Failure:  "error: negative elapsed on faulted renew",
				},
			},
		},
		Records: []journal.Record{
			{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
			{Seq: 1, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"acquire"}`)},
			{Seq: 2, Type: journal.TypeClock, UnixNanos: t0},
			{Seq: 3, Type: journal.TypeGateway, Gateway: "pg:db", Request: []byte("SELECT 1"), Error: "redundant timeout"},
			{Seq: 4, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"renew"}`)},
			{Seq: 5, Type: journal.TypeClock, UnixNanos: t0 - int64(5*time.Second)},
			{Seq: 6, Type: journal.TypeGateway, Gateway: "pg:db", Request: []byte("SELECT 1"), Error: "connection reset"},
			{Seq: 7, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop"}`)},
			{Seq: 8, Type: journal.TypeClock, UnixNanos: t0 + int64(time.Second)},
			{Seq: 9, Type: journal.TypeGateway, Gateway: "pg:db", Request: []byte("SELECT 1"), Response: []byte(`[{"ok":1}]`)},
		},
	}

	sr, err := replay.ShrinkWith(j, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ShrinkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sr.ShrunkSteps != 2 {
		t.Fatalf("got %d steps, want 2 (noop dropped)", sr.ShrunkSteps)
	}
	if !sr.MinimizedFaults {
		t.Fatalf("expected redundant gateway fault on step 0 to be restored")
	}
	if sr.MinimizedClocks {
		t.Fatalf("expected necessary backward clock skew to be preserved (MinimizedClocks should be false)")
	}
	// Verify step 0's gateway call has no error while step 1's still has an error.
	var gwErrors []string
	for _, r := range sr.Shrunk.Records {
		if r.Type == journal.TypeGateway {
			gwErrors = append(gwErrors, r.Error)
		}
	}
	if len(gwErrors) != 2 || gwErrors[0] != "" || gwErrors[1] == "" {
		t.Fatalf("expected [\"\", non-empty] gateway errors after shrink, got %v", gwErrors)
	}
}

func TestShrinkWithPreservesExactFailureAndRespectsDeclarativeInvariants(t *testing.T) {
	// Removing "amount" causes a parse/validation error ("missing amount"), NOT the
	// invariant violation (non_negative balance). ShrinkWith must NOT accept
	// the different failure!
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op     string `json:"op"`
				Amount *int   `json:"amount"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Amount == nil {
				return errors.New("missing amount")
			}
			if msg.Op == "debit" {
				env.Emit("ledger:bal", []byte(fmt.Sprintf(`{"balance":%d}`, 100-*msg.Amount)))
			}
			return nil
		})
	}
	rules := []kconfig.InvariantRule{
		{Name: "bal_non_neg", Kind: kconfig.KindNonNegative, Sink: "ledger:bal", Field: "$.balance"},
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","amount":10,"unused":"x"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"debit","amount":150,"unused":"y"}`)},
	)

	sr, err := replay.ShrinkWith(j, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ShrinkOptions{
		Invariants:   rules,
		ShrinkFields: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sr.ShrunkSteps != 1 {
		t.Fatalf("got %d steps, want 1", sr.ShrunkSteps)
	}
	if sr.Result.Status != replay.StatusInvariantViolated || sr.Result.Invariant != "bal_non_neg" {
		t.Fatalf("expected invariant_violated(bal_non_neg), got %s (%s)", sr.Result, sr.Result.Detail)
	}
}
