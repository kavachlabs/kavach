package contract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestMatchSinkPatterns(t *testing.T) {
	cases := []struct {
		pattern string
		sink    string
		want    bool
	}{
		{"kafka:billing.events", "kafka:billing.events", true},
		{"kafka:billing.events", "kafka:orders.events", false},
		{"kafka:*", "kafka:billing.events", true},
		{"kafka:*", "http:POST /webhooks", false},
		{"http:*", "http:POST /api/v1/webhooks/billing", true},
		{"webhook:*", "webhook:https://hooks.example.com/v1/charge", true},
		{"kafka:*.events", "kafka:billing.events", true},
		{"kafka:*.events", "kafka:billing.dlq", false},
		{"*", "anything:at/all", true},
		{"", "kafka:billing.events", false},
	}
	for _, tc := range cases {
		if got := MatchSink(tc.pattern, tc.sink); got != tc.want {
			t.Errorf("MatchSink(%q, %q) = %v, want %v", tc.pattern, tc.sink, got, tc.want)
		}
	}
}

type billingProducer struct {
	version string // "v1", "v2-break", "v2-drop"
}

func (p *billingProducer) Handle(env kavach.Env, in kavach.Input) error {
	var req struct {
		Op          string `json:"op"`
		InvoiceID   string `json:"invoice_id"`
		AmountCents int64  `json:"amount_cents"`
	}
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return err
	}
	// Unrelated internal output should be filtered out by --sink kafka:billing.events.
	env.Emit("pg:exec", []byte("INSERT INTO invoices VALUES ('"+req.InvoiceID+"')"))
	if p.version == "v2-drop" && req.Op == "PAY" {
		return nil
	}
	if req.Op == "PAY" {
		var payload []byte
		if p.version == "v2-break" && req.InvoiceID == "inv-2" {
			// Breaking schema change: renames amount_cents -> total_cents.
			payload, _ = json.Marshal(map[string]any{
				"event":       "invoice.paid",
				"invoice_id":  req.InvoiceID,
				"total_cents": req.AmountCents,
			})
		} else {
			payload, _ = json.Marshal(map[string]any{
				"event":        "invoice.paid",
				"invoice_id":   req.InvoiceID,
				"amount_cents": req.AmountCents,
			})
		}
		env.Emit("kafka:billing.events", payload)
		env.Emit("webhook:https://hooks.example.com/billing", payload)
	}
	return nil
}

type billingConsumer struct {
	seen []string
}

func (c *billingConsumer) Handle(env kavach.Env, in kavach.Input) error {
	var evt struct {
		Event       string `json:"event"`
		InvoiceID   string `json:"invoice_id"`
		AmountCents *int64 `json:"amount_cents"`
	}
	if err := json.Unmarshal(in.Data, &evt); err != nil {
		return fmt.Errorf("invalid billing event JSON: %w", err)
	}
	if evt.AmountCents == nil {
		return fmt.Errorf("missing required field amount_cents for %s", evt.InvoiceID)
	}
	c.seen = append(c.seen, fmt.Sprintf("%s:%d", evt.InvoiceID, *evt.AmountCents))
	out, _ := json.Marshal(map[string]any{
		"invoice_id": evt.InvoiceID,
		"credited":   *evt.AmountCents,
	})
	env.Emit("ledger:credit", out)
	return nil
}

func writeBillingProducerCapsule(t *testing.T, path string) {
	t.Helper()
	step1, _ := json.Marshal(map[string]any{"op": "PAY", "invoice_id": "inv-1", "amount_cents": 1200})
	step2, _ := json.Marshal(map[string]any{"op": "PAY", "invoice_id": "inv-2", "amount_cents": 2500})
	v1Out1, _ := json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": "inv-1", "amount_cents": 1200})
	v1Out2, _ := json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": "inv-2", "amount_cents": 2500})
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "http:POST /pay", Data: step1},
		{Seq: 2, Type: journal.TypeOutput, Sink: "pg:exec", Data: []byte("INSERT INTO invoices VALUES ('inv-1')")},
		{Seq: 3, Type: journal.TypeOutput, Sink: "kafka:billing.events", Data: v1Out1},
		{Seq: 4, Type: journal.TypeInput, Source: "http:POST /pay", Data: step2},
		{Seq: 5, Type: journal.TypeOutput, Sink: "pg:exec", Data: []byte("INSERT INTO invoices VALUES ('inv-2')")},
		{Seq: 6, Type: journal.TypeOutput, Sink: "kafka:billing.events", Data: v1Out2},
	}
	meta := journal.Meta{Service: "billing-producer", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func TestLinkV1PassesAndBreakingV2Fails(t *testing.T) {
	work := t.TempDir()
	capPath := filepath.Join(work, "producer.kavach")
	writeBillingProducerCapsule(t, capPath)

	pipedV1 := filepath.Join(work, "out", "piped-v1.kavach")
	repV1, err := Link(LinkOptions{
		ProducerCapsule: capPath,
		ProducerNew:     "producer-v1",
		ProducerOld:     "producer-v1",
		ConsumerBin:     "consumer",
		SinkPatterns:    []string{"kafka:billing.events"},
		OutCapsule:      pipedV1,
		ProducerNewRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v1"} }, o)
		},
		ProducerOldRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v1"} }, o)
		},
		ConsumerRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingConsumer{} }, o)
		},
	})
	if err != nil {
		t.Fatalf("v1 Link error: %v", err)
	}
	if !repV1.Passed || repV1.Verdict != "pass" {
		t.Fatalf("v1 expected pass, got verdict=%q detail=%q", repV1.Verdict, repV1.Detail)
	}
	if repV1.MatchedOutputs != 2 {
		t.Fatalf("v1 MatchedOutputs = %d, want 2", repV1.MatchedOutputs)
	}
	if repV1.Piped[0].ProducerSeq != 1 || repV1.Piped[1].ProducerSeq != 4 {
		t.Fatalf("unexpected causal producer seqs: %+v", repV1.Piped)
	}

	// Verify the piped .kavach file is valid and preserves causal order.
	pj, err := journal.ReadFile(pipedV1)
	if err != nil {
		t.Fatalf("ReadFile(pipedV1): %v", err)
	}
	if len(pj.Records) != 3 || pj.Records[1].Source != "kafka:billing.events" || pj.Records[2].Source != "kafka:billing.events" {
		t.Fatalf("unexpected piped records: %+v", pj.Records)
	}
	if !strings.Contains(string(pj.Records[1].Data), "inv-1") || !strings.Contains(string(pj.Records[2].Data), "inv-2") {
		t.Fatalf("causal order lost in piped records: %s, %s", pj.Records[1].Data, pj.Records[2].Data)
	}

	// Now test breaking-v2 on step 2 (producer input seq 4).
	repV2, err := Link(LinkOptions{
		ProducerCapsule: capPath,
		ProducerNew:     "producer-v2-break",
		ProducerOld:     "producer-v1",
		ConsumerBin:     "consumer",
		SinkPatterns:    []string{"webhook:*"},
		ConsumerSource:  "webhook:billing",
		ProducerNewRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v2-break"} }, o)
		},
		ProducerOldRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v1"} }, o)
		},
		ConsumerRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingConsumer{} }, o)
		},
	})
	if err != nil {
		t.Fatalf("v2 Link error: %v", err)
	}
	if repV2.Passed || repV2.Verdict != "cross_service_break@4" {
		t.Fatalf("v2 expected cross_service_break@4, got passed=%v verdict=%q detail=%q", repV2.Passed, repV2.Verdict, repV2.Detail)
	}
	if repV2.Break == nil || repV2.Break.ProducerSeq != 4 || repV2.Break.ProducerStep != 2 ||
		!strings.HasPrefix(repV2.Break.Sink, "webhook:") || repV2.Break.ConsumerSeq != 2 {
		t.Fatalf("unexpected break metadata: %+v", repV2.Break)
	}
	if !strings.Contains(repV2.Detail, "amount_cents") {
		t.Fatalf("expected consumer failure detail in %q", repV2.Detail)
	}

	// Test silent drop caught when --producer-old emitted outputs and --producer-new dropped them.
	repDrop, err := Link(LinkOptions{
		ProducerCapsule: capPath,
		ProducerNew:     "producer-v2-drop",
		ProducerOld:     "producer-v1",
		ConsumerBin:     "consumer",
		SinkPatterns:    []string{"kafka:billing.events"},
		ProducerNewRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v2-drop"} }, o)
		},
		ProducerOldRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v1"} }, o)
		},
		ConsumerRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingConsumer{} }, o)
		},
	})
	if err != nil {
		t.Fatalf("drop Link error: %v", err)
	}
	if repDrop.Passed || repDrop.Verdict != "cross_service_break@1" {
		t.Fatalf("drop expected cross_service_break@1, got passed=%v verdict=%q", repDrop.Passed, repDrop.Verdict)
	}
}

func TestLinkConsumerInvariantsYAML(t *testing.T) {
	work := t.TempDir()
	capPath := filepath.Join(work, "producer.kavach")
	writeBillingProducerCapsule(t, capPath)

	invPath := filepath.Join(work, "consumer-invariants.yaml")
	invYAML := `version: 1
invariants:
  - name: credited_positive
    kind: non_negative
    sink: ledger:credit
    field: $.credited
`
	if err := os.WriteFile(invPath, []byte(invYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Producer emits negative amount on step 1 -> Consumer emits {"credited": -50} -> YAML invariant catches it.
	stepNeg, _ := json.Marshal(map[string]any{"op": "PAY", "invoice_id": "inv-neg", "amount_cents": -50})
	negCap := filepath.Join(work, "neg.kavach")
	if err := journal.WriteFile(negCap, journal.Meta{
		Service: "billing-producer", Compression: journal.CompressionNone, Start: journal.StartGenesis,
	}, []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "http:POST /pay", Data: stepNeg},
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := Link(LinkOptions{
		ProducerCapsule:    negCap,
		ProducerNew:        "producer-v1",
		ConsumerBin:        "consumer",
		SinkPatterns:       []string{"kafka:*"},
		ConsumerInvariants: invPath,
		ProducerNewRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingProducer{version: "v1"} }, o)
		},
		ConsumerRun: func(j *journal.Journal, o replay.Options) (*replay.Result, error) {
			return replay.RunWith(j, func() kavach.Handler { return &billingConsumer{} }, o)
		},
	})
	if err != nil {
		t.Fatalf("Link error: %v", err)
	}
	if rep.Passed || rep.Verdict != "cross_service_break@1" {
		t.Fatalf("expected cross_service_break@1 on consumer invariant breach, got passed=%v verdict=%q detail=%q", rep.Passed, rep.Verdict, rep.Detail)
	}
	if rep.Break == nil || rep.Break.Invariant != "credited_positive" {
		t.Fatalf("expected Break.Invariant=credited_positive, got %+v", rep.Break)
	}
}
