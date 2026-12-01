package kavachkgo_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kavachlabs/kavach-go"
	"github.com/kavachlabs/kavach-go/adapters/kavachkgo"
	"github.com/kavachlabs/kavach-go/matcher"
	"github.com/kavachlabs/kavach-go/ring"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func decodeStream(t *testing.T, path string) []ring.Record {
	t.Helper()
	var raw []byte
	if r, err := ring.Open(path); err == nil {
		defer r.Close()
		raw, err = r.PollOnce()
		if err != nil {
			t.Fatalf("poll ring: %v", err)
		}
	} else {
		raw, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
	}
	var dec ring.FrameDecoder
	if _, err := dec.Feed(raw); err != nil {
		t.Fatalf("feed stream: %v", err)
	}
	var out []ring.Record
	for _, f := range dec.FinishEOF().Frames {
		if f.Kind == ring.FrameRecord {
			r, err := ring.DecodeRecord(f.Payload)
			if err != nil {
				t.Fatalf("decode record: %v", err)
			}
			out = append(out, r)
		}
	}
	return out
}

func TestKafkaOfflineClientAndBatchConsumerServeOrReplay(t *testing.T) {
	// 1. NewClient in ModeReplay with unreachable brokers MUST succeed offline!
	var inBuf bytes.Buffer
	var outBuf bytes.Buffer
	replayKV := kavach.Init(kavach.Config{
		Service: "events-processor",
		Mode:    kavach.ModeReplay,
		Stdin:   &inBuf,
		Stdout:  &outBuf,
	})

	producer, err := kavachkgo.NewClient(replayKV, kgo.SeedBrokers("192.0.2.1:9092"))
	if err != nil {
		t.Fatalf("NewClient in ModeReplay failed: %v", err)
	}
	defer producer.Close()

	// Startup Ping & CommitRecords must succeed offline!
	if err := producer.Ping(context.Background()); err != nil {
		t.Fatalf("Ping in replay failed: %v", err)
	}
	if err := producer.CommitRecords(context.Background(), &kgo.Record{Topic: "events_raw", Offset: 1}); err != nil {
		t.Fatalf("CommitRecords in replay failed: %v", err)
	}

	// Lago-style batch processor: produces to events_enriched + events_charged_in_advance.
	processRecords := func(ctx context.Context, records []*kgo.Record) []*kgo.Record {
		var committed []*kgo.Record
		for _, rec := range records {
			var ev struct {
				OrgID         string `json:"organization_id"`
				TransactionID string `json:"transaction_id"`
				PayInAdvance  bool   `json:"pay_in_advance"`
			}
			if err := json.Unmarshal(rec.Value, &ev); err != nil {
				continue
			}
			outBytes, _ := json.Marshal(map[string]any{
				"organization_id": ev.OrgID,
				"transaction_id":  ev.TransactionID,
				"enriched":        true,
			})
			res := producer.ProduceSync(ctx, &kgo.Record{
				Topic: "events_enriched",
				Key:   []byte(ev.OrgID + "-" + ev.TransactionID),
				Value: outBytes,
			})
			if res.FirstErr() != nil {
				continue
			}
			if ev.PayInAdvance {
				var wg sync.WaitGroup
				wg.Add(1)
				producer.Produce(ctx, &kgo.Record{
					Topic: "events_charged_in_advance",
					Key:   []byte(ev.OrgID + "-" + ev.TransactionID),
					Value: outBytes,
				}, func(_ *kgo.Record, pErr error) {
					if pErr != nil {
						t.Errorf("async Produce failed: %v", pErr)
					}
					wg.Done()
				})
				wg.Wait()
			}
			committed = append(committed, rec)
		}
		return committed
	}

	consumer := kavachkgo.WrapBatchConsumer(replayKV, "events_raw", processRecords, func(context.Context) {
		t.Fatal("liveStart MUST NOT run in ModeReplay")
	})

	// Drive kv.ServeOrReplay(consumer) via SPEC §9 stdio protocol!
	writeMsg := func(m map[string]any) {
		b, _ := json.Marshal(m)
		inBuf.Write(append(b, '\n'))
	}
	rawEvent := []byte(`{"organization_id":"org-1","transaction_id":"tx-100","pay_in_advance":true}`)
	writeMsg(map[string]any{"t": "hello", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{
		"t":        "step",
		"seq":      1,
		"source":   "kafka:events_raw",
		"position": "0:42",
		"data":     base64.StdEncoding.EncodeToString(rawEvent),
	})
	writeMsg(map[string]any{"t": "end"})

	if err := replayKV.ServeOrReplay(consumer); err != nil {
		t.Fatalf("ServeOrReplay failed: %v", err)
	}

	// Verify both kafka:* emits were sent to the replay driver with top-level transaction_id!
	sinks := map[string]string{}
	sawDoneOK := false
	for _, line := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("invalid host json %q: %v", line, err)
		}
		if msg["t"] == "emit" {
			data, _ := base64.StdEncoding.DecodeString(msg["data"].(string))
			sinks[msg["sink"].(string)] = string(data)
		}
		if msg["t"] == "done" && msg["outcome"] == "ok" {
			sawDoneOK = true
		}
	}
	if !sawDoneOK {
		t.Fatalf("expected done ok, got:\n%s", outBuf.String())
	}
	for _, wantSink := range []string{"kafka:events_enriched", "kafka:events_charged_in_advance"} {
		body, ok := sinks[wantSink]
		if !ok {
			t.Fatalf("missing emit for sink %q; got sinks=%v", wantSink, sinks)
		}
		if !strings.Contains(body, `"transaction_id":"tx-100"`) {
			t.Fatalf("sink %q payload missing transaction_id: %s", wantSink, body)
		}
	}
}

func TestKafkaBatchConsumerRecordModeAndUncommittedError(t *testing.T) {
	streamPath := filepath.Join(t.TempDir(), "kgo.stream")
	recKV := kavach.Init(kavach.Config{
		Service:  "events-processor",
		RingPath: streamPath,
		Mode:     kavach.ModeRecord,
	})

	hook := kavachkgo.NewRecordHook(recKV).(kgo.HookProduceRecordUnbuffered)

	// Simulate a batch of 2 records: first succeeds and produces an output; second fails (uncommitted).
	bc := kavachkgo.WrapBatchHandler(recKV, "events_raw", func(ctx context.Context, recs []*kgo.Record) []*kgo.Record {
		rec := recs[0]
		if string(rec.Key) == "fail-key" {
			return nil // uncommitted -> ErrRecordNotCommitted
		}
		// Simulate hook firing on produced record during the active step.
		hook.OnProduceRecordUnbuffered(&kgo.Record{
			Topic: "events_enriched",
			Key:   rec.Key,
			Value: []byte(`{"transaction_id":"tx-ok"}`),
		}, nil)
		return recs
	})

	batch := []*kgo.Record{
		{Topic: "events_raw", Partition: 1, Offset: 10, Key: []byte("ok-key"), Value: []byte(`{"transaction_id":"tx-ok"}`)},
		{Topic: "events_raw", Partition: 1, Offset: 11, Key: []byte("fail-key"), Value: []byte(`{"transaction_id":"tx-fail"}`)},
	}
	committed := bc.ProcessBatch(context.Background(), batch)
	if len(committed) != 1 || string(committed[0].Key) != "ok-key" {
		t.Fatalf("expected only ok-key committed, got %+v", committed)
	}
	_ = recKV.Close()

	recs := decodeStream(t, streamPath)
	inputs, outputs, markers := 0, 0, 0
	for _, r := range recs {
		switch r.Type {
		case ring.RecordInput:
			inputs++
			if r.Source != "kafka:events_raw" {
				t.Fatalf("unexpected Input source %q", r.Source)
			}
		case ring.RecordOutput:
			outputs++
			if r.Sink != "kafka:events_enriched" {
				t.Fatalf("unexpected Output sink %q", r.Sink)
			}
		case ring.RecordMarker:
			markers++
			if r.Kind != ring.MarkerError || !strings.Contains(r.Message, "not committed") {
				t.Fatalf("unexpected failure marker: %+v", r)
			}
		}
	}
	if inputs != 2 || outputs != 1 || markers != 1 {
		t.Fatalf("expected 2 inputs, 1 output, 1 error marker; got %d, %d, %d", inputs, outputs, markers)
	}
}

func TestKafkaLagoL1ReorderedGatewayAndRetryIdempotency(t *testing.T) {
	// Proves the complete Lago L1 scenario end-to-end with kavachkgo + Gateway fault injection:
	// - Unpatched handler emits Kafka Output BEFORE Redis ZADD -> fails invariant on retry!
	// - Patched handler runs Redis ZADD Gateway BEFORE Kafka Output -> Attempt 1 fails cleanly
	//   with 0 emits, Attempt 2 succeeds cleanly even with Gateway reordered ahead of Output!
	runScenario := func(patched bool) (attempt1Err, attempt2Err error, attempt1Emits, attempt2Emits int) {
		kv := kavach.Init(kavach.Config{Service: "lago-events", Mode: kavach.ModeReplay})
		kv.Invariant("atomic_single_emit_on_retry", func(s kavach.Step) error {
			return s.AssertAtMostOnceEmit("kafka:events_charged_in_advance", "$.transaction_id")
		})
		prod := kavachkgo.Wrap(kv, nil)

		redisCall := kavach.GatewayCall{
			Driver:       "redis",
			Gateway:      "redis:zadd",
			Op:           "ZADD",
			NormalizedOp: "ZADD",
			KeyArgs:      []string{"subscription_refreshed_v2"},
			Response:     []byte(`{"kind":"int","int":1}`),
		}
		payload := []byte(`{"organization_id":"org-v","transaction_id":"tx-vertex-003"}`)

		handler := kavachkgo.WrapBatchHandler(kv, "events_raw", func(ctx context.Context, recs []*kgo.Record) []*kgo.Record {
			if !patched {
				// BUGGY ORDER: produce BEFORE retryable Redis check.
				prod.ProduceSync(ctx, &kgo.Record{Topic: "events_charged_in_advance", Value: payload})
				if _, err := kv.ReplayGateway(ctx, redisCall); err != nil {
					return nil // uncommitted!
				}
				return recs
			}
			// PATCHED ORDER: check Redis Gateway BEFORE producing to Kafka.
			if _, err := kv.ReplayGateway(ctx, redisCall); err != nil {
				return nil // uncommitted, 0 emits leaked!
			}
			prod.ProduceSync(ctx, &kgo.Record{Topic: "events_charged_in_advance", Value: payload})
			return recs
		})

		in := kavach.Input{Source: "kafka:events_raw", Position: "0:9", Data: payload}
		recordedOuts := []matcher.OutputRecord{{Sink: "kafka:events_charged_in_advance", Data: payload}}

		// Attempt 1: transient REDIS_LOADING fault.
		tbl1 := matcher.NewStepTable(1, []kavach.GatewayCall{redisCall}, recordedOuts)
		tbl1.InjectFault(kavach.FaultRule{
			Driver:    "redis",
			Gateway:   "redis:zadd",
			ErrString: kavach.CodeRedisLoading,
			Once:      true,
		})
		sc1, err1 := kv.RunStepWithTable(context.Background(), in, tbl1, handler)

		// Attempt 2: redelivery after Redis recovers.
		tbl2 := matcher.NewStepTable(2, []kavach.GatewayCall{redisCall}, recordedOuts)
		sc2, err2 := kv.RunStepWithTable(context.Background(), in, tbl2, handler)
		return err1, err2, len(sc1.Outputs()), len(sc2.Outputs())
	}

	// Unpatched: leaks emit on Attempt 1 AND violates atomic_single_emit_on_retry!
	uErr1, uErr2, uEmits1, uEmits2 := runScenario(false)
	if uEmits1 != 1 || uEmits2 != 1 {
		t.Fatalf("unpatched expected 1+1 double emits, got %d+%d", uEmits1, uEmits2)
	}
	var invErr *kavach.InvariantError
	if !errors.As(uErr1, &invErr) && !errors.As(uErr2, &invErr) {
		t.Fatalf("expected unpatched build to trigger InvariantError, got err1=%v err2=%v", uErr1, uErr2)
	}

	// Patched: Attempt 1 returns ErrRecordNotCommitted with 0 emits; Attempt 2 succeeds cleanly!
	pErr1, pErr2, pEmits1, pEmits2 := runScenario(true)
	if !errors.Is(pErr1, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("patched attempt 1 expected ErrRecordNotCommitted, got %v", pErr1)
	}
	if pEmits1 != 0 {
		t.Fatalf("patched attempt 1 expected 0 emits, got %d", pEmits1)
	}
	if pErr2 != nil || pEmits2 != 1 {
		t.Fatalf("patched attempt 2 expected nil err & 1 emit, got err=%v emits=%d", pErr2, pEmits2)
	}
}

func TestKafkaOfflineRecordClientAndRecordConsumer(t *testing.T) {
	ringPath := filepath.Join(t.TempDir(), "offline-rec.shm")
	recKV := kavach.Init(kavach.Config{
		Service:  "events-processor",
		RingPath: ringPath,
		Mode:     kavach.ModeRecord,
	})
	prod := kavachkgo.NewOfflineClient(recKV)
	if err := prod.Ping(context.Background()); err != nil {
		t.Fatalf("offline Ping: %v", err)
	}

	rc := kavachkgo.WrapHandler(recKV, "events_raw", func(ctx context.Context, rec *kgo.Record) error {
		res := prod.ProduceSync(ctx, &kgo.Record{
			Topic: "events_enriched",
			Key:   rec.Key,
			Value: rec.Value,
		})
		return res.FirstErr()
	}, nil)

	if err := rc.HandleRecord(context.Background(), &kgo.Record{
		Topic:     "events_raw",
		Partition: 0,
		Offset:    7,
		Key:       []byte("k-7"),
		Value:     []byte(`{"transaction_id":"tx-7"}`),
	}); err != nil {
		t.Fatalf("HandleRecord: %v", err)
	}
	_ = recKV.Close()

	recs := decodeStream(t, ringPath)
	var sawIn, sawOut bool
	for _, r := range recs {
		if r.Type == ring.RecordInput && r.Source == "kafka:events_raw" && r.Position == "0:7" {
			sawIn = true
		}
		if r.Type == ring.RecordOutput && r.Sink == "kafka:events_enriched" && strings.Contains(string(r.Data), `"transaction_id":"tx-7"`) {
			sawOut = true
		}
	}
	if !sawIn || !sawOut {
		t.Fatalf("missing expected offline recorded input/output: sawIn=%v sawOut=%v", sawIn, sawOut)
	}
}

func findOutputsBySink(outs []kavach.Output, sink string) []kavach.Output {
	var res []kavach.Output
	for _, o := range outs {
		if o.Sink == sink {
			res = append(res, o)
		}
	}
	return res
}

func decodeCommitPayload(t *testing.T, out kavach.Output) kavachkgo.CommitEmission {
	t.Helper()
	var em kavachkgo.CommitEmission
	if err := json.Unmarshal(out.Data, &em); err != nil {
		t.Fatalf("unmarshal commit output %q: %v", string(out.Data), err)
	}
	return em
}

func decodeSeekPayload(t *testing.T, out kavach.Output) kavachkgo.SeekEmission {
	t.Helper()
	var em kavachkgo.SeekEmission
	if err := json.Unmarshal(out.Data, &em); err != nil {
		t.Fatalf("unmarshal seek output %q: %v", string(out.Data), err)
	}
	return em
}

func decodePausePayload(t *testing.T, out kavach.Output) kavachkgo.PauseEmission {
	t.Helper()
	var em kavachkgo.PauseEmission
	if err := json.Unmarshal(out.Data, &em); err != nil {
		t.Fatalf("unmarshal pause/resume output %q: %v", string(out.Data), err)
	}
	return em
}

func makeEventRecord(topic string, partition int32, offset int64, txID string) *kgo.Record {
	val, _ := json.Marshal(map[string]any{
		"organization_id": "org-1",
		"transaction_id":  txID,
		"offset":          offset,
	})
	return &kgo.Record{
		Topic:     topic,
		Partition: partition,
		Offset:    offset,
		Key:       []byte("org-1-" + txID),
		Value:     val,
		Headers:   []kgo.RecordHeader{{Key: "traceparent", Value: []byte("00-abc-" + txID)}},
		Timestamp: time.UnixMilli(1733011200000 + offset).UTC(),
	}
}

func TestPartitionLedgerEagerCursorAndBatchCodec(t *testing.T) {
	// 1. Multi-record batch input round-trip ("kafka-batch:<topic>").
	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	in := kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11})
	if in.Source != "kafka-batch:events" {
		t.Fatalf("want source kafka-batch:events, got %q", in.Source)
	}
	if in.Position != "0:10-11" {
		t.Fatalf("want position 0:10-11, got %q", in.Position)
	}
	decoded, err := kavachkgo.InputToRecords(in, "fallback")
	if err != nil {
		t.Fatalf("InputToRecords(batch): %v", err)
	}
	if len(decoded) != 2 || decoded[0].Offset != 10 || decoded[1].Offset != 11 {
		t.Fatalf("unexpected decoded batch: %+v", decoded)
	}
	if string(decoded[0].Key) != "org-1-tx-10" || !strings.Contains(string(decoded[0].Value), `"tx-10"`) {
		t.Fatalf("decoded[0] key/value mismatch: key=%q val=%q", decoded[0].Key, decoded[0].Value)
	}
	if decoded[0].Timestamp.UnixMilli() != 1733011200010 {
		t.Fatalf("decoded[0] timestamp mismatch: %v", decoded[0].Timestamp)
	}
	if len(decoded[0].Headers) != 1 || decoded[0].Headers[0].Key != "traceparent" {
		t.Fatalf("decoded[0] headers mismatch: %+v", decoded[0].Headers)
	}

	// 2. Single-record "kafka:<topic>" input decodes into a 1-element slice (100% backwards-compatible).
	singleIn := kavachkgo.RecordToInput(r10)
	singleRecs, err := kavachkgo.InputToRecords(singleIn, "fallback")
	if err != nil {
		t.Fatalf("InputToRecords(single): %v", err)
	}
	if len(singleRecs) != 1 || singleRecs[0].Topic != "events" || singleRecs[0].Offset != 10 {
		t.Fatalf("unexpected single decoded records: %+v", singleRecs)
	}

	// 3. Eager FetchCursor advancement & skipping offsets < FetchCursor (including offset 0).
	ledger := kavachkgo.NewPartitionLedger()
	r0 := makeEventRecord("events", 2, 0, "tx-0")
	y0 := ledger.FilterForPoll([]*kgo.Record{r0})
	if len(y0) != 1 || y0[0].Offset != 0 {
		t.Fatalf("expected offset 0 yielded, got %+v", y0)
	}
	st0, ok := ledger.State("events", 2)
	if !ok || st0.FetchCursor != 1 || st0.DeliveredMax != 0 {
		t.Fatalf("unexpected state for offset 0: %+v (ok=%v)", st0, ok)
	}

	y1 := ledger.FilterForPoll([]*kgo.Record{r10, r11})
	if len(y1) != 2 || y1[0].Offset != 10 || y1[1].Offset != 11 {
		t.Fatalf("expected [10, 11] yielded, got %+v", y1)
	}
	st, _ := ledger.State("events", 0)
	if st.FetchCursor != 12 || st.DeliveredMax != 11 || !slices.Equal(st.LastBatchOffsets, []int64{10, 11}) {
		t.Fatalf("unexpected eager cursor state: %+v", st)
	}

	// Polling stale offset 10 (< FetchCursor 12) must be skipped.
	stale := ledger.FilterForPoll([]*kgo.Record{r10})
	if len(stale) != 0 {
		t.Fatalf("expected stale offset 10 skipped (< cursor 12), got %+v", stale)
	}

	// CommitRecords / CommitOffsets update CommittedOffset monotonically.
	ems := ledger.CommitRecords(r10)
	if len(ems) != 1 || ems[0].CommittedOffset != 11 || !slices.Equal(ems[0].RecordOffsets, []int64{10}) {
		t.Fatalf("unexpected CommitRecords emission: %+v", ems)
	}
	// Committing an older offset must NOT rewind CommittedOffset.
	ems2 := ledger.CommitOffsets(map[string]map[int32]kgo.EpochOffset{
		"events": {0: {Offset: 5}},
	})
	if len(ems2) != 1 || ems2[0].CommittedOffset != 11 {
		t.Fatalf("CommittedOffset must remain max(11, 5)=11, got %+v", ems2)
	}
	// Committing a newer offset via CommitOffsets advances CommittedOffset.
	ems3 := ledger.CommitOffsets(map[string]map[int32]kgo.EpochOffset{
		"events": {0: {Offset: 13}},
	})
	if len(ems3) != 1 || ems3[0].CommittedOffset != 13 {
		t.Fatalf("CommittedOffset should advance to 13, got %+v", ems3)
	}
}

func TestWrapCommitLoopPre894LagoSilentSkip(t *testing.T) {
	// Proves the pre-#894 Lago bug faithfully offline:
	// - Batch 1 [10, 11]: 10 succeeds, 11 fails retryably on redis:zadd.
	// - Prefix commit commits 10 (committed_offset=11); NO SetOffsets -> cursor stays 12.
	// - Batch 2 [12]: succeeds and commits 12 (committed_offset=13) -> SILENTLY SKIPS 11!
	kv := kavach.Init(kavach.Config{Service: "lago-events", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)

	redisZadd := kavach.GatewayCall{
		Driver:       "redis",
		Gateway:      "redis:zadd",
		Op:           "ZADD",
		NormalizedOp: "ZADD",
		KeyArgs:      []string{"subscription_refreshed_v2"},
		Response:     []byte(`{"kind":"int","int":1}`),
	}

	var processedOffsets []int64
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", func(ctx context.Context, records []*kgo.Record) error {
		var okRecs []*kgo.Record
		for _, rec := range records {
			if _, err := kv.ReplayGateway(ctx, redisZadd); err != nil {
				// Retryable failure: leave rec uncommitted (do NOT rewind or pause).
				continue
			}
			processedOffsets = append(processedOffsets, rec.Offset)
			okRecs = append(okRecs, rec)
		}
		if len(okRecs) == len(records) {
			return client.CommitRecords(ctx, records...)
		}
		// Pre-#894 Lago findMaxCommitableRecord prefix commit without SetOffsets rewind:
		batch := kavachkgo.NewRecordBatch(records)
		for _, r := range okRecs {
			batch.MarkComplete(r.Offset)
		}
		if maxCommitable, ok := batch.LastCommitableBeforePending(); ok {
			if err := client.CommitRecords(ctx, maxCommitable); err != nil {
				return err
			}
		}
		return kavachkgo.ErrRecordNotCommitted
	})

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	// Step 1: Batch [10, 11]; 1st redis:zadd succeeds (rec 10), 2nd fails (rec 11).
	tbl1 := matcher.NewStepTable(1, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	tbl1.InjectFault(kavach.FaultRule{
		Driver:    "redis",
		Gateway:   "redis:zadd",
		ErrString: kavach.CodeRedisLoading,
		Nth:       2,
	})
	sc1, err1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), tbl1, loop)
	if !errors.Is(err1, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("step 1 expected ErrRecordNotCommitted, got %v", err1)
	}

	commits1 := findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits1) != 1 {
		t.Fatalf("step 1 expected 1 kafka:commit output, got %d (%+v)", len(commits1), sc1.Outputs())
	}
	if commits1[0].Key != "events:0" {
		t.Fatalf("step 1 commit key = %q, want events:0", commits1[0].Key)
	}
	c1 := decodeCommitPayload(t, commits1[0])
	if c1.Topic != "events" || c1.Partition != 0 || c1.CommittedOffset != 11 || !slices.Equal(c1.RecordOffsets, []int64{10}) {
		t.Fatalf("step 1 commit payload mismatch: %+v", c1)
	}
	st1, _ := client.Ledger().State("events", 0)
	if st1.FetchCursor != 12 || st1.CommittedOffset != 11 || !st1.HasCommitted {
		t.Fatalf("step 1 expected cursor=12 committed=11, got %+v", st1)
	}

	// Step 2: Batch [12]; cursor stayed at 12, so 12 is delivered and commits past failed 11!
	tbl2 := matcher.NewStepTable(2, []kavach.GatewayCall{redisZadd}, nil)
	sc2, err2 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), tbl2, loop)
	if err2 != nil {
		t.Fatalf("step 2 expected nil err, got %v", err2)
	}

	commits2 := findOutputsBySink(sc2.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits2) != 1 {
		t.Fatalf("step 2 expected 1 kafka:commit output, got %d", len(commits2))
	}
	c2 := decodeCommitPayload(t, commits2[0])
	if c2.CommittedOffset != 13 || !slices.Equal(c2.RecordOffsets, []int64{12}) {
		t.Fatalf("step 2 expected committed_offset=13 record_offsets=[12], got %+v", c2)
	}
	st2, _ := client.Ledger().State("events", 0)
	if st2.FetchCursor != 13 || st2.CommittedOffset != 13 {
		t.Fatalf("step 2 expected cursor=13 committed=13 (skipping 11), got %+v", st2)
	}
	if !slices.Equal(processedOffsets, []int64{10, 12}) {
		t.Fatalf("expected offset 11 silently skipped (processed [10, 12]), got %v", processedOffsets)
	}
}

func TestWrapCommitLoopPatternASetOffsetsRewind(t *testing.T) {
	// Proves Pattern A (explicit SetOffsets rewind):
	// - Batch 1 [10, 11]: 10 succeeds, 11 fails retryably -> commits 10 AND calls SetOffsets(11).
	// - Cursor rewinds to 11 and emits kafka:seek.
	// - Batch 2 [12]: next poll redelivers 11 (along with 12) -> both succeed and commit!
	kv := kavach.Init(kavach.Config{Service: "lago-events", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)

	redisZadd := kavach.GatewayCall{
		Driver:       "redis",
		Gateway:      "redis:zadd",
		Op:           "ZADD",
		NormalizedOp: "ZADD",
		KeyArgs:      []string{"subscription_refreshed_v2"},
		Response:     []byte(`{"kind":"int","int":1}`),
	}

	var deliveredPerStep [][]int64
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", func(ctx context.Context, records []*kgo.Record) error {
		var seen []int64
		for _, r := range records {
			seen = append(seen, r.Offset)
		}
		deliveredPerStep = append(deliveredPerStep, seen)

		batch := kavachkgo.NewRecordBatch(records)
		for _, rec := range records {
			if _, err := kv.ReplayGateway(ctx, redisZadd); err != nil {
				continue
			}
			batch.MarkComplete(rec.Offset)
		}
		if batch.AllComplete() {
			return client.CommitRecords(ctx, records...)
		}
		if maxCommitable, ok := batch.LastCommitableBeforePending(); ok {
			if err := client.CommitRecords(ctx, maxCommitable); err != nil {
				return err
			}
		}
		// Pattern A: explicitly rewind FetchCursor to first failed offset!
		firstPending := batch.Pending()[0]
		client.SetOffsets(map[string]map[int32]kgo.EpochOffset{
			firstPending.Topic: {
				firstPending.Partition: {Offset: firstPending.Offset},
			},
		})
		return kavachkgo.ErrRecordNotCommitted
	})

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	// Step 1: [10, 11] with fault on 11 -> commit 10, seek back to 11.
	tbl1 := matcher.NewStepTable(1, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	tbl1.InjectFault(kavach.FaultRule{
		Driver:    "redis",
		Gateway:   "redis:zadd",
		ErrString: kavach.CodeRedisLoading,
		Nth:       2,
	})
	sc1, err1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), tbl1, loop)
	if !errors.Is(err1, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("step 1 expected ErrRecordNotCommitted, got %v", err1)
	}
	seeks := findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaSeek)
	if len(seeks) != 1 || seeks[0].Key != "events:0" {
		t.Fatalf("step 1 expected 1 kafka:seek output for events:0, got %+v", seeks)
	}
	seekEm := decodeSeekPayload(t, seeks[0])
	if seekEm.Topic != "events" || seekEm.Partition != 0 || seekEm.Offset != 11 {
		t.Fatalf("step 1 seek payload mismatch: %+v", seekEm)
	}
	st1, _ := client.Ledger().State("events", 0)
	if st1.FetchCursor != 11 || st1.CommittedOffset != 11 {
		t.Fatalf("step 1 expected cursor=11 committed=11 after rewind, got %+v", st1)
	}

	// Step 2: [12] arrives -> because cursor rewound to 11, poll redelivers [11, 12]!
	tbl2 := matcher.NewStepTable(2, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	sc2, err2 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), tbl2, loop)
	if err2 != nil {
		t.Fatalf("step 2 expected nil err, got %v", err2)
	}
	if len(deliveredPerStep) != 2 || !slices.Equal(deliveredPerStep[0], []int64{10, 11}) || !slices.Equal(deliveredPerStep[1], []int64{11, 12}) {
		t.Fatalf("expected deliveries [[10 11] [11 12]], got %v", deliveredPerStep)
	}
	commits2 := findOutputsBySink(sc2.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits2) != 1 {
		t.Fatalf("step 2 expected 1 commit output, got %+v", commits2)
	}
	c2 := decodeCommitPayload(t, commits2[0])
	if c2.CommittedOffset != 13 || !slices.Equal(c2.RecordOffsets, []int64{11, 12}) {
		t.Fatalf("step 2 expected committed_offset=13 record_offsets=[11 12], got %+v", c2)
	}
}

func TestWrapCommitLoopPatternBLago894PauseAndInPlaceRetry(t *testing.T) {
	// Proves Pattern B (Lago #894 PauseFetchPartitions + stateful in-place RecordBatch retry):
	// - Batch 1 [10, 11]: 10 completes; 11 emits enriched + charged then fails redis:zadd.
	//   Handler pauses partition 0, commits prefix 10 (committed_offset=11), keeps Progress[11].
	// - Batch 2 [12] arrives while paused -> HELD by ledger (not processed, committed stays 11).
	// - In-place retry finishes 11 preserving Progress (ZERO duplicate enriched/charged emits!),
	//   commits 11 (committed_offset=12), calls ResumeFetchPartitions -> drains held Batch 2 [12]
	//   -> processes 12 and commits 12 (committed_offset=13)!
	const (
		stepEnriched       uint64 = 1 << 0
		stepChargedInAdv   uint64 = 1 << 1
		stepFlaggedInRedis uint64 = 1 << 2
	)

	kv := kavach.Init(kavach.Config{Service: "lago-events", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)

	redisZadd := kavach.GatewayCall{
		Driver:       "redis",
		Gateway:      "redis:zadd",
		Op:           "ZADD",
		NormalizedOp: "ZADD",
		KeyArgs:      []string{"subscription_refreshed_v2"},
		Response:     []byte(`{"kind":"int","int":1}`),
	}

	enrichedCount := map[int64]int{}
	chargedCount := map[int64]int{}

	handleInPlace := func(ctx context.Context, batch *kavachkgo.RecordBatch) error {
		for _, rec := range batch.Pending() {
			if !batch.HasStep(rec.Offset, stepEnriched) {
				client.ProduceSync(ctx, &kgo.Record{Topic: "events_enriched", Key: rec.Key, Value: rec.Value})
				batch.MarkStep(rec.Offset, stepEnriched)
				enrichedCount[rec.Offset]++
			}
			if !batch.HasStep(rec.Offset, stepChargedInAdv) {
				client.ProduceSync(ctx, &kgo.Record{Topic: "events_charged_in_advance", Key: rec.Key, Value: rec.Value})
				batch.MarkStep(rec.Offset, stepChargedInAdv)
				chargedCount[rec.Offset]++
			}
			if !batch.HasStep(rec.Offset, stepFlaggedInRedis) {
				if _, err := kv.ReplayGateway(ctx, redisZadd); err != nil {
					continue // retryable: preserve Progress[rec.Offset]!
				}
				batch.MarkStep(rec.Offset, stepFlaggedInRedis)
			}
			batch.MarkComplete(rec.Offset)
		}

		if !batch.AllComplete() {
			if !client.Ledger().IsPaused(batch.Topic, batch.Partition) {
				client.PauseFetchPartitions(map[string][]int32{batch.Topic: {batch.Partition}})
			}
			if prefixLast, ok := batch.LastCommitableBeforePending(); ok {
				if err := client.CommitRecords(ctx, prefixLast); err != nil {
					return err
				}
			}
			return kavachkgo.ErrRecordNotCommitted
		}

		// Batch finished: commit the remaining/final record and resume if paused.
		lastRec := batch.Records[len(batch.Records)-1]
		if err := client.CommitRecords(ctx, lastRec); err != nil {
			return err
		}
		if client.Ledger().IsPaused(batch.Topic, batch.Partition) {
			client.ResumeFetchPartitions(map[string][]int32{batch.Topic: {batch.Partition}})
		}
		return nil
	}

	loop := kavachkgo.WrapCommitLoop(kv, client, "events", nil).WithInPlaceHandler(handleInPlace)

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	// Step 1: Batch 1 [10, 11] with transient redis:zadd failure on 11.
	tbl1 := matcher.NewStepTable(1, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	tbl1.InjectFault(kavach.FaultRule{
		Driver:    "redis",
		Gateway:   "redis:zadd",
		ErrString: kavach.CodeRedisLoading,
		Nth:       2,
	})
	sc1, err1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), tbl1, loop)
	if !errors.Is(err1, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("step 1 expected ErrRecordNotCommitted, got %v", err1)
	}
	pauses := findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaPause)
	if len(pauses) != 1 || pauses[0].Key != "events" {
		t.Fatalf("step 1 expected 1 kafka:pause output, got %+v", pauses)
	}
	pEm := decodePausePayload(t, pauses[0])
	if pEm.Topic != "events" || !slices.Equal(pEm.Partitions, []int32{0}) {
		t.Fatalf("step 1 pause payload mismatch: %+v", pEm)
	}
	commits1 := findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits1) != 1 || decodeCommitPayload(t, commits1[0]).CommittedOffset != 11 {
		t.Fatalf("step 1 expected prefix commit=11, got %+v", commits1)
	}
	if !client.Ledger().IsPaused("events", 0) {
		t.Fatalf("expected partition 0 paused after step 1")
	}

	// Step 2: Batch 2 [12] arrives while paused -> MUST be held, NOT processed or committed!
	tbl2 := matcher.NewStepTable(2, nil, nil)
	sc2, err2 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), tbl2, loop)
	if err2 != nil {
		t.Fatalf("step 2 expected nil while holding batch 2, got %v", err2)
	}
	if len(sc2.Outputs()) != 0 {
		t.Fatalf("step 2 must emit 0 outputs while partition is paused, got %+v", sc2.Outputs())
	}
	st2, _ := client.Ledger().State("events", 0)
	if st2.CommittedOffset != 11 || st2.FetchCursor != 12 || !st2.Paused {
		t.Fatalf("step 2 expected committed=11 cursor=12 paused=true, got %+v", st2)
	}
	held := client.Ledger().HeldRecords("events", 0)
	if len(held) != 1 || held[0].Offset != 12 {
		t.Fatalf("expected offset 12 held while paused, got %+v", held)
	}

	// Step 3: In-place retry finishes 11 (preserving Progress -> 0 duplicate emits!),
	// commits 11 (committed_offset=12), resumes, then drains & commits held Batch 2 [12] (committed_offset=13)!
	tbl3 := matcher.NewStepTable(3, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	sc3, err3 := kv.RunStepWithTable(context.Background(), kavachkgo.ControlRetryInput("events", 0), tbl3, loop)
	if err3 != nil {
		t.Fatalf("step 3 retry expected nil err, got %v", err3)
	}

	// Verify exact sequence of transport outputs: commit(12), resume(0), then commit(13).
	var commitOffsets []int64
	for _, co := range findOutputsBySink(sc3.Outputs(), kavachkgo.SinkKafkaCommit) {
		commitOffsets = append(commitOffsets, decodeCommitPayload(t, co).CommittedOffset)
	}
	if !slices.Equal(commitOffsets, []int64{12, 13}) {
		t.Fatalf("step 3 expected commit sequence [12, 13], got %v", commitOffsets)
	}
	resumes := findOutputsBySink(sc3.Outputs(), kavachkgo.SinkKafkaResume)
	if len(resumes) != 1 {
		t.Fatalf("step 3 expected 1 kafka:resume output, got %+v", resumes)
	}
	rEm := decodePausePayload(t, resumes[0])
	if rEm.Topic != "events" || !slices.Equal(rEm.Partitions, []int32{0}) {
		t.Fatalf("step 3 resume payload mismatch: %+v", rEm)
	}

	// Verify ZERO duplicate emits for offset 11 across in-place retry rounds!
	for _, off := range []int64{10, 11, 12} {
		if enrichedCount[off] != 1 || chargedCount[off] != 1 {
			t.Fatalf("offset %d expected exactly 1 enriched + 1 charged emit, got enriched=%d charged=%d",
				off, enrichedCount[off], chargedCount[off])
		}
	}
	st3, _ := client.Ledger().State("events", 0)
	if st3.Paused || st3.CommittedOffset != 13 || st3.FetchCursor != 13 {
		t.Fatalf("step 3 expected unpaused committed=13 cursor=13, got %+v", st3)
	}
	if len(client.Ledger().HeldRecords("events", 0)) != 0 {
		t.Fatalf("expected held queue drained after resume")
	}

	// Also verify WithAutoRetry(true) completes the 2-step trace (Batch 1 [10, 11] -> Batch 2 [12])
	// and rebalance clears in-memory RecordBatch Progress!
	client.Reset()
	loop.Reset()
	loop.WithAutoRetry(true)
	tblA1 := matcher.NewStepTable(4, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	tblA1.InjectFault(kavach.FaultRule{Driver: "redis", Gateway: "redis:zadd", ErrString: kavach.CodeRedisLoading, Nth: 2})
	_, errA1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), tblA1, loop)
	if !errors.Is(errA1, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("auto-retry step 1 expected ErrRecordNotCommitted, got %v", errA1)
	}
	if loop.ActiveBatch("events", 0) == nil {
		t.Fatalf("expected retained ActiveBatch before rebalance")
	}
	// Rebalance before retry must wipe ActiveBatch & Progress!
	_, errReb := kv.RunStepWithTable(context.Background(), kavachkgo.ControlRebalanceInput("events", 0), matcher.NewStepTable(5, nil, nil), loop)
	if errReb != nil {
		t.Fatalf("rebalance error: %v", errReb)
	}
	if loop.ActiveBatch("events", 0) != nil {
		t.Fatalf("expected ActiveBatch cleared on rebalance revocation")
	}
}

func TestRebalanceControlInputHooksAndCursorReset(t *testing.T) {
	kv := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")

	var events []string
	var assignSawCursor int64 = -1

	client.SetRebalanceHooks(
		func(ctx context.Context, c *kavachkgo.Client, revoked map[string][]int32) {
			events = append(events, "revoke")
			// Commit inside onRevoke MUST be recorded and reflected before cursor reset!
			if err := c.CommitRecords(ctx, r10); err != nil {
				t.Errorf("commit inside onRevoke failed: %v", err)
			}
		},
		func(ctx context.Context, c *kavachkgo.Client, assigned map[string][]int32) {
			events = append(events, "assign")
			st, _ := c.Ledger().State("events", 0)
			assignSawCursor = st.FetchCursor
		},
	)

	var polledOffsets [][]int64
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", func(ctx context.Context, records []*kgo.Record) error {
		var offs []int64
		for _, r := range records {
			offs = append(offs, r.Offset)
		}
		polledOffsets = append(polledOffsets, offs)
		return nil
	})

	// Step 1: Deliver [10, 11] without committing -> FetchCursor advances eagerly to 12.
	_, err1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), matcher.NewStepTable(1, nil, nil), loop)
	if err1 != nil {
		t.Fatalf("step 1: %v", err1)
	}
	st1, _ := client.Ledger().State("events", 0)
	if st1.FetchCursor != 12 || st1.HasCommitted {
		t.Fatalf("step 1 expected cursor=12 HasCommitted=false, got %+v", st1)
	}

	// Step 2: kafka:control rebalance -> invokes onRevoke (commits 10 -> CommittedOffset=11),
	// resets FetchCursor = CommittedOffset = 11, invokes onAssign!
	ctrlIn := kavach.Input{
		Source: "kafka:control",
		Data:   []byte(`{"op":"rebalance","topic":"events","partition":0}`),
	}
	sc2, err2 := kv.RunStepWithTable(context.Background(), ctrlIn, matcher.NewStepTable(2, nil, nil), loop)
	if err2 != nil {
		t.Fatalf("step 2 rebalance: %v", err2)
	}
	if !slices.Equal(events, []string{"revoke", "assign"}) {
		t.Fatalf("expected [revoke assign] callback order, got %v", events)
	}
	if assignSawCursor != 11 {
		t.Fatalf("expected onAssign to see FetchCursor reset to CommittedOffset=11, got %d", assignSawCursor)
	}
	commits := findOutputsBySink(sc2.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits) != 1 || decodeCommitPayload(t, commits[0]).CommittedOffset != 11 {
		t.Fatalf("expected commit inside onRevoke recorded as kafka:commit(11), got %+v", commits)
	}
	st2, _ := client.Ledger().State("events", 0)
	if st2.FetchCursor != 11 || st2.CommittedOffset != 11 || !st2.HasCommitted || st2.DeliveredMax != -1 {
		t.Fatalf("unexpected post-rebalance state: %+v", st2)
	}
	if client.Ledger().Epoch(kavachkgo.PartitionKey{Topic: "events", Partition: 0}) != 1 {
		t.Fatalf("expected partition epoch bumped to 1")
	}

	// Step 3: Next batch [12] redelivers uncommitted 11 + 12 because cursor reset to 11!
	r12 := makeEventRecord("events", 0, 12, "tx-12")
	_, err3 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), matcher.NewStepTable(3, nil, nil), loop)
	if err3 != nil {
		t.Fatalf("step 3: %v", err3)
	}
	if len(polledOffsets) != 2 || !slices.Equal(polledOffsets[1], []int64{11, 12}) {
		t.Fatalf("expected post-rebalance delivery [11, 12], got %v", polledOffsets)
	}

	// Verify rebalance when HasCommitted == false after Batch 1 delivery resets
	// FetchCursor to the earliest uncommitted offset in the log (10, not 0).
	l2 := kavachkgo.NewPartitionLedger()
	l2.FilterForPoll([]*kgo.Record{r10, r11}) // FetchCursor = 12, HasCommitted = false
	l2.Rebalance(context.Background(), nil, map[string][]int32{"events": {0}})
	stUncommitted, _ := l2.State("events", 0)
	if stUncommitted.HasCommitted || stUncommitted.FetchCursor != 10 {
		t.Fatalf("expected FetchCursor reset to earliest delivered offset 10 when HasCommitted=false, got %+v", stUncommitted)
	}

	// Verify rebalance on an undelivered partition with explicit SetOffsets leaves
	// FetchCursor untouched when HasCommitted == false.
	l3 := kavachkgo.NewPartitionLedger()
	l3.SetOffsets(map[string]map[int32]kgo.EpochOffset{"events": {0: {Offset: 50}}})
	l3.Rebalance(context.Background(), nil, map[string][]int32{"events": {0}})
	stUndelivered, _ := l3.State("events", 0)
	if stUndelivered.HasCommitted || stUndelivered.FetchCursor != 50 {
		t.Fatalf("expected FetchCursor preserved at 50 when nothing delivered yet, got %+v", stUndelivered)
	}
}

func TestCommitFaultInjectionPreventsAdvance(t *testing.T) {
	r10 := makeEventRecord("events", 0, 10, "tx-10")

	// 1. Session-level kv.InjectFault on kafka:commit fails CommitRecords without advancing CommittedOffset.
	kv := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})
	kv.InjectFault(kavach.FaultRule{
		Driver:    "kafka",
		Gateway:   "kafka:commit",
		ErrString: "COORDINATOR_NOT_AVAILABLE",
		Once:      true,
	})
	client := kavachkgo.NewOfflineClient(kv)
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", func(ctx context.Context, records []*kgo.Record) error {
		return client.CommitRecords(ctx, records...)
	})

	sc1, err1 := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10}), matcher.NewStepTable(1, nil, nil), loop)
	if err1 == nil || !strings.Contains(err1.Error(), "COORDINATOR_NOT_AVAILABLE") {
		t.Fatalf("expected injected commit fault error, got %v", err1)
	}
	if len(findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaCommit)) != 0 {
		t.Fatalf("failed commit must NOT emit kafka:commit output, got %+v", sc1.Outputs())
	}
	st1, _ := client.Ledger().State("events", 0)
	if st1.HasCommitted || st1.CommittedOffset != 0 {
		t.Fatalf("failed commit must NOT advance CommittedOffset, got %+v", st1)
	}

	// 2. StepTable recorded kafka:commit error fails CommitOffsetsSync without advancing CommittedOffset.
	commitErrCall := kavach.GatewayCall{
		Driver:       "kafka",
		Gateway:      "kafka:commit",
		Op:           "COMMIT",
		NormalizedOp: "COMMIT",
		KeyArgs:      []string{"events:0"},
		Error:        "REBALANCE_IN_PROGRESS",
	}
	tbl2 := matcher.NewStepTable(2, []kavach.GatewayCall{commitErrCall}, nil)
	var onDoneErr error
	sc2, err2 := kv.RunStepWithTable(context.Background(), kavachkgo.ControlDrainInput("events", 0), tbl2, kavach.StepFunc(func(ctx context.Context, _ kavach.Input) error {
		client.CommitOffsetsSync(ctx, map[string]map[int32]kgo.EpochOffset{
			"events": {0: {Offset: 11}},
		}, func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, _ *kmsg.OffsetCommitResponse, err error) {
			onDoneErr = err
		})
		return onDoneErr
	}))
	if err2 == nil || !strings.Contains(err2.Error(), "REBALANCE_IN_PROGRESS") {
		t.Fatalf("expected recorded REBALANCE_IN_PROGRESS error from CommitOffsetsSync, got %v", err2)
	}
	if len(findOutputsBySink(sc2.Outputs(), kavachkgo.SinkKafkaCommit)) != 0 {
		t.Fatalf("failed CommitOffsetsSync must NOT emit kafka:commit output")
	}
	st2, _ := client.Ledger().State("events", 0)
	if st2.HasCommitted || st2.CommittedOffset != 0 {
		t.Fatalf("failed CommitOffsetsSync must NOT advance CommittedOffset, got %+v", st2)
	}

	// 3. Subsequent clean commit succeeds and advances CommittedOffset to 11.
	sc3, err3 := kv.RunStepWithTable(context.Background(), kavachkgo.ControlDrainInput("events", 0), matcher.NewStepTable(3, nil, nil), kavach.StepFunc(func(ctx context.Context, _ kavach.Input) error {
		return client.CommitRecords(ctx, r10)
	}))
	if err3 != nil {
		t.Fatalf("clean retry commit failed: %v", err3)
	}
	commits3 := findOutputsBySink(sc3.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits3) != 1 || decodeCommitPayload(t, commits3[0]).CommittedOffset != 11 {
		t.Fatalf("expected clean commit=11, got %+v", commits3)
	}
	st3, _ := client.Ledger().State("events", 0)
	if !st3.HasCommitted || st3.CommittedOffset != 11 {
		t.Fatalf("expected CommittedOffset=11 after clean commit, got %+v", st3)
	}

	// 4. Host protocol (ServeOrReplay) gateway error injection for kafka:commit.
	var inBuf, outBuf bytes.Buffer
	hostKV := kavach.Init(kavach.Config{
		Service: "events-processor",
		Mode:    kavach.ModeReplay,
		Stdin:   &inBuf,
		Stdout:  &outBuf,
	})
	hostClient := kavachkgo.NewOfflineClient(hostKV)
	hostLoop := kavachkgo.WrapCommitLoop(hostKV, hostClient, "events", func(ctx context.Context, records []*kgo.Record) error {
		return hostClient.CommitRecords(ctx, records...)
	})
	writeMsg := func(m map[string]any) {
		b, _ := json.Marshal(m)
		inBuf.Write(append(b, '\n'))
	}
	batchIn := kavachkgo.RecordsToBatchInput([]*kgo.Record{r10})
	writeMsg(map[string]any{"t": "hello", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{
		"t":        "step",
		"seq":      1,
		"source":   batchIn.Source,
		"position": batchIn.Position,
		"data":     base64.StdEncoding.EncodeToString(batchIn.Data),
	})
	// Driver responds to host's kafka:commit gateway query with an injected broker error.
	writeMsg(map[string]any{"t": "gateway", "error": "BROKER_NOT_AVAILABLE"})
	writeMsg(map[string]any{"t": "end"})

	if err := hostKV.ServeOrReplay(hostLoop); err != nil {
		t.Fatalf("ServeOrReplay: %v", err)
	}
	if !strings.Contains(outBuf.String(), `"gateway":"kafka:commit"`) || !strings.Contains(outBuf.String(), "BROKER_NOT_AVAILABLE") {
		t.Fatalf("expected kafka:commit gateway fault in host output, got:\n%s", outBuf.String())
	}
	hostSt, _ := hostClient.Ledger().State("events", 0)
	if hostSt.HasCommitted || hostSt.CommittedOffset != 0 {
		t.Fatalf("host commit fault must NOT advance CommittedOffset, got %+v", hostSt)
	}
}

func TestWrapPollClientModeBFullConsumerLoop(t *testing.T) {
	// Proves Mode B (WrapPollClient + step-driven PollFetches / PollRecords)
	// exercising unreachable brokers offline, PollRecords limit, PauseFetchPartitions,
	// ResumeFetchPartitions, SetOffsets, CommitRecords, OnPartitionsRevoked/Assigned,
	// and ServeOrReplay session reset!
	kv := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})

	var hookLog []string
	var seenBatches [][]int64

	pc, err := kavachkgo.WrapPollClient(
		kv,
		kavachkgo.WithTopic("events"),
		kavachkgo.WithKgoOpts(kgo.SeedBrokers("192.0.2.1:9092")), // MUST NOT dial in ModeReplay!
		kavachkgo.OnPartitionsRevoked(func(ctx context.Context, c *kavachkgo.Client, revoked map[string][]int32) {
			hookLog = append(hookLog, "revoked")
		}),
		kavachkgo.OnPartitionsAssigned(func(ctx context.Context, c *kavachkgo.Client, assigned map[string][]int32) {
			hookLog = append(hookLog, "assigned")
		}),
		kavachkgo.WithPollStep(func(ctx context.Context, c *kavachkgo.Client) error {
			fetches := c.PollRecords(ctx, 2)
			if fetches.Empty() {
				return nil
			}
			var got []int64
			fetches.EachPartition(func(p kgo.FetchTopicPartition) {
				for _, r := range p.Records {
					got = append(got, r.Offset)
				}
			})
			seenBatches = append(seenBatches, got)
			// Commit only first record (offset 10) when batch is [10, 11], then pause!
			recs := fetches.Records()
			if len(recs) == 2 && recs[0].Offset == 10 && recs[1].Offset == 11 {
				if err := c.CommitRecords(ctx, recs[0]); err != nil {
					return err
				}
				c.PauseFetchPartitions(map[string][]int32{"events": {0}})
				return nil
			}
			return c.CommitRecords(ctx, recs...)
		}),
	)
	if err != nil {
		t.Fatalf("WrapPollClient in ModeReplay failed: %v", err)
	}
	defer pc.Close()

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	// Step 1: Stage [10, 11, 12]; PollRecords(ctx, 2) yields ONLY [10, 11], commits 10, pauses partition 0.
	_, err = kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11, r12}), matcher.NewStepTable(1, nil, nil), pc)
	if err != nil {
		t.Fatalf("step 1: %v", err)
	}
	st1, _ := pc.Ledger().State("events", 0)
	if st1.FetchCursor != 12 || st1.CommittedOffset != 11 || !st1.Paused {
		t.Fatalf("step 1 expected cursor=12 committed=11 paused=true, got %+v", st1)
	}

	// Step 2: Poll while paused returns empty fetches (offset 12 not delivered while paused).
	_, err = kv.RunStepWithTable(context.Background(), kavachkgo.ControlDrainInput("events", 0), matcher.NewStepTable(2, nil, nil), pc)
	if err != nil {
		t.Fatalf("step 2: %v", err)
	}
	if len(seenBatches) != 1 {
		t.Fatalf("expected no delivery while paused, got %v", seenBatches)
	}

	// Step 3: Resume + Rebalance resets cursor to CommittedOffset=11 and invokes hooks.
	pc.ResumeFetchPartitions(map[string][]int32{"events": {0}})
	_, err = kv.RunStepWithTable(context.Background(), kavachkgo.ControlRebalanceInput("events", 0), matcher.NewStepTable(3, nil, nil), pc)
	if err != nil {
		t.Fatalf("step 3 rebalance: %v", err)
	}
	if !slices.Equal(hookLog, []string{"revoked", "assigned"}) {
		t.Fatalf("expected [revoked assigned] hooks, got %v", hookLog)
	}

	// Step 4: Next poll yields rewound [11, 12] and commits 12 (committed_offset=13)!
	_, err = kv.RunStepWithTable(context.Background(), kavachkgo.ControlDrainInput("events", 0), matcher.NewStepTable(4, nil, nil), pc)
	if err != nil {
		t.Fatalf("step 4 drain: %v", err)
	}
	if len(seenBatches) != 2 || !slices.Equal(seenBatches[0], []int64{10, 11}) || !slices.Equal(seenBatches[1], []int64{11, 12}) {
		t.Fatalf("expected seenBatches [[10 11] [11 12]], got %v", seenBatches)
	}
	st4, _ := pc.Ledger().State("events", 0)
	if st4.CommittedOffset != 13 || st4.FetchCursor != 13 {
		t.Fatalf("step 4 expected committed=13 cursor=13, got %+v", st4)
	}

	// Step 5: Verify PollStep direct helper + SetOffsets rewind works cleanly.
	pc.SetOffsets(map[string]map[int32]kgo.EpochOffset{"events": {0: {Offset: 12}}})
	fetches, err := pc.PollStep(context.Background(), kavachkgo.ControlDrainInput("events", 0))
	if err != nil {
		t.Fatalf("PollStep after SetOffsets: %v", err)
	}
	if len(fetches.Records()) != 1 || fetches.Records()[0].Offset != 12 {
		t.Fatalf("expected PollStep to redeliver offset 12, got %+v", fetches.Records())
	}
}

func TestBatchConsumerRunStepWithLedgerAndBatchInput(t *testing.T) {
	kv := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)

	var seen [][]int64
	bc := kavachkgo.WrapBatchHandler(kv, "events", func(ctx context.Context, recs []*kgo.Record) []*kgo.Record {
		var offs []int64
		for _, r := range recs {
			offs = append(offs, r.Offset)
		}
		seen = append(seen, offs)
		return recs
	}).WithClient(client)

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	// Batch 1 [10, 11] -> yielded; cursor advances eagerly to 12.
	if _, err := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), matcher.NewStepTable(1, nil, nil), bc); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	// Stale single-record offset 10 (< cursor 12) is filtered out by ledger.FilterForPoll!
	if _, err := kv.RunStepWithTable(context.Background(), kavachkgo.RecordToInput(r10), matcher.NewStepTable(2, nil, nil), bc); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	// Pause -> Batch 2 [12] is held, not delivered.
	client.PauseFetchPartitions(map[string][]int32{"events": {0}})
	if _, err := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), matcher.NewStepTable(3, nil, nil), bc); err != nil {
		t.Fatalf("step 3: %v", err)
	}
	if len(seen) != 1 || !slices.Equal(seen[0], []int64{10, 11}) {
		t.Fatalf("expected only batch 1 delivered while stale skipped and paused held, got %v", seen)
	}
}

func TestCommitLoopModeRecordRingCapture(t *testing.T) {
	streamPath := filepath.Join(t.TempDir(), "commit-loop.stream")
	recKV := kavach.Init(kavach.Config{
		Service:  "events-processor",
		RingPath: streamPath,
		Mode:     kavach.ModeRecord,
	})
	client := kavachkgo.NewOfflineClient(recKV)

	loop := kavachkgo.WrapCommitLoop(recKV, client, "events", func(ctx context.Context, recs []*kgo.Record) error {
		client.PauseFetchPartitions(map[string][]int32{"events": {0}})
		if err := client.CommitRecords(ctx, recs[0]); err != nil {
			return err
		}
		client.SetOffsets(map[string]map[int32]kgo.EpochOffset{"events": {0: {Offset: 11}}})
		client.ResumeFetchPartitions(map[string][]int32{"events": {0}})
		return nil
	})

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	if err := loop.ProcessAndCommit(context.Background(), []*kgo.Record{r10, r11}); err != nil {
		t.Fatalf("ProcessAndCommit: %v", err)
	}
	_ = recKV.Close()

	recs := decodeStream(t, streamPath)
	var sawBatchInput, sawCommitGW bool
	sinks := map[string]int{}
	for _, r := range recs {
		switch r.Type {
		case ring.RecordInput:
			if r.Source == "kafka-batch:events" && r.Position == "0:10-11" {
				sawBatchInput = true
			}
		case ring.RecordGateway:
			if r.Gateway == "kafka:commit" {
				sawCommitGW = true
			}
		case ring.RecordOutput:
			sinks[r.Sink]++
		}
	}
	if !sawBatchInput || !sawCommitGW {
		t.Fatalf("missing recorded batch input or commit gateway: input=%v gw=%v", sawBatchInput, sawCommitGW)
	}
	for _, want := range []string{"kafka:pause", "kafka:commit", "kafka:seek", "kafka:resume"} {
		if sinks[want] != 1 {
			t.Fatalf("expected 1 %s output in recorded stream, got %v", want, sinks)
		}
	}
}

func TestServeOrReplayResetAndAutoRetryTwoStep(t *testing.T) {
	// 1. Verify WithAutoRetry(true) resolves Pattern B on a 2-step trace:
	//    Step 1 [10, 11] pauses on 11; Step 2 [12] holds 12, retries 11 in-place,
	//    commits 11, resumes, then drains & commits 12.
	const stepWork uint64 = 1 << 0
	kv := kavach.Init(kavach.Config{Service: "lago-events", Mode: kavach.ModeReplay})
	client := kavachkgo.NewOfflineClient(kv)
	redisZadd := kavach.GatewayCall{
		Driver:       "redis",
		Gateway:      "redis:zadd",
		Op:           "ZADD",
		NormalizedOp: "ZADD",
		KeyArgs:      []string{"sub"},
		Response:     []byte(`{"kind":"int","int":1}`),
	}
	emitsByOff := map[int64]int{}
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", nil).
		WithAutoRetry(true).
		WithInPlaceHandler(func(ctx context.Context, batch *kavachkgo.RecordBatch) error {
			for _, rec := range batch.Pending() {
				if !batch.HasStep(rec.Offset, stepWork) {
					emitsByOff[rec.Offset]++
					batch.MarkStep(rec.Offset, stepWork)
				}
				if _, err := kv.ReplayGateway(ctx, redisZadd); err != nil {
					continue
				}
				batch.MarkComplete(rec.Offset)
			}
			if !batch.AllComplete() {
				if !client.Ledger().IsPaused(batch.Topic, batch.Partition) {
					client.PauseFetchPartitions(map[string][]int32{batch.Topic: {batch.Partition}})
				}
				if p, ok := batch.LastCommitableBeforePending(); ok {
					_ = client.CommitRecords(ctx, p)
				}
				return kavachkgo.ErrRecordNotCommitted
			}
			if err := client.CommitRecords(ctx, batch.Records[len(batch.Records)-1]); err != nil {
				return err
			}
			if client.Ledger().IsPaused(batch.Topic, batch.Partition) {
				client.ResumeFetchPartitions(map[string][]int32{batch.Topic: {batch.Partition}})
			}
			return nil
		})

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	r12 := makeEventRecord("events", 0, 12, "tx-12")

	tbl1 := matcher.NewStepTable(1, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	tbl1.InjectFault(kavach.FaultRule{Driver: "redis", Gateway: "redis:zadd", ErrString: kavach.CodeRedisLoading, Nth: 2})
	if _, err := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11}), tbl1, loop); !errors.Is(err, kavachkgo.ErrRecordNotCommitted) {
		t.Fatalf("auto-retry step 1 expected ErrRecordNotCommitted, got %v", err)
	}
	tbl2 := matcher.NewStepTable(2, []kavach.GatewayCall{redisZadd, redisZadd}, nil)
	if _, err := kv.RunStepWithTable(context.Background(), kavachkgo.RecordsToBatchInput([]*kgo.Record{r12}), tbl2, loop); err != nil {
		t.Fatalf("auto-retry step 2 failed: %v", err)
	}
	st, _ := client.Ledger().State("events", 0)
	if st.Paused || st.CommittedOffset != 13 || st.FetchCursor != 13 {
		t.Fatalf("expected auto-retry final state unpaused committed=13 cursor=13, got %+v", st)
	}
	for _, off := range []int64{10, 11, 12} {
		if emitsByOff[off] != 1 {
			t.Fatalf("offset %d expected 1 emit across auto-retry, got %d", off, emitsByOff[off])
		}
	}

	// 2. Verify ServeOrReplay "reset" clears PartitionLedger state across variant sessions!
	var inBuf, outBuf bytes.Buffer
	hostKV := kavach.Init(kavach.Config{
		Service: "events-processor",
		Mode:    kavach.ModeReplay,
		Stdin:   &inBuf,
		Stdout:  &outBuf,
	})
	hostClient := kavachkgo.NewOfflineClient(hostKV)
	hostClient.SetCommitGatewayCheck(false)
	var sessionDeliveries [][]int64
	hostLoop := kavachkgo.WrapCommitLoop(hostKV, hostClient, "events", func(ctx context.Context, records []*kgo.Record) error {
		var offs []int64
		for _, r := range records {
			offs = append(offs, r.Offset)
		}
		sessionDeliveries = append(sessionDeliveries, offs)
		return hostClient.CommitRecords(ctx, records...)
	})
	writeMsg := func(m map[string]any) {
		b, _ := json.Marshal(m)
		inBuf.Write(append(b, '\n'))
	}
	bIn := kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11})
	writeMsg(map[string]any{"t": "hello", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{"t": "step", "seq": 1, "source": bIn.Source, "position": bIn.Position, "data": base64.StdEncoding.EncodeToString(bIn.Data)})
	writeMsg(map[string]any{"t": "reset", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{"t": "step", "seq": 1, "source": bIn.Source, "position": bIn.Position, "data": base64.StdEncoding.EncodeToString(bIn.Data)})
	writeMsg(map[string]any{"t": "end"})

	if err := hostKV.ServeOrReplay(hostLoop); err != nil {
		t.Fatalf("ServeOrReplay with reset failed: %v", err)
	}
	if len(sessionDeliveries) != 2 || !slices.Equal(sessionDeliveries[0], []int64{10, 11}) || !slices.Equal(sessionDeliveries[1], []int64{10, 11}) {
		t.Fatalf("expected reset session to redeliver [10 11] in both sessions, got %v", sessionDeliveries)
	}
}

func TestCommitFaultThenRebalanceBatch1(t *testing.T) {
	// Proves Section 6.1 Schedule Variant C (commit_fault_then_rebalance) on Batch 1:
	// - Step 1: Batch 1 [10, 11] hits an injected kafka:commit fault -> FetchCursor
	//   eagerly advanced to 12, HasCommitted remains false.
	// - Step 2: kafka:control rebalance -> resets FetchCursor to earliest uncommitted
	//   logged offset 10 (not 0 and not stuck at 12).
	// - Step 3: Redelivery of Batch 1 [10, 11] yields both records cleanly and commits
	//   CommittedOffset=12!
	kv := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})
	kv.InjectFault(kavach.FaultRule{
		Driver:    "kafka",
		Gateway:   "kafka:commit",
		ErrString: "COORDINATOR_NOT_AVAILABLE",
		Once:      true,
	})
	client := kavachkgo.NewOfflineClient(kv)

	var delivered [][]int64
	loop := kavachkgo.WrapCommitLoop(kv, client, "events", func(ctx context.Context, records []*kgo.Record) error {
		var offs []int64
		for _, r := range records {
			offs = append(offs, r.Offset)
		}
		delivered = append(delivered, offs)
		return client.CommitRecords(ctx, records...)
	})

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	batch1In := kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11})

	// Step 1: Batch 1 commit fails -> FetchCursor=12, HasCommitted=false.
	sc1, err1 := kv.RunStepWithTable(context.Background(), batch1In, matcher.NewStepTable(1, nil, nil), loop)
	if err1 == nil || !strings.Contains(err1.Error(), "COORDINATOR_NOT_AVAILABLE") {
		t.Fatalf("step 1 expected commit fault error, got %v", err1)
	}
	if len(findOutputsBySink(sc1.Outputs(), kavachkgo.SinkKafkaCommit)) != 0 {
		t.Fatalf("step 1 must emit 0 kafka:commit outputs on fault")
	}
	st1, _ := client.Ledger().State("events", 0)
	if st1.FetchCursor != 12 || st1.HasCommitted {
		t.Fatalf("step 1 expected cursor=12 HasCommitted=false, got %+v", st1)
	}

	// Step 2: Rebalance resets FetchCursor back to 10 (earliest uncommitted offset).
	if _, err2 := kv.RunStepWithTable(context.Background(), kavachkgo.ControlRebalanceInput("events", 0), matcher.NewStepTable(2, nil, nil), loop); err2 != nil {
		t.Fatalf("step 2 rebalance failed: %v", err2)
	}
	st2, _ := client.Ledger().State("events", 0)
	if st2.FetchCursor != 10 || st2.HasCommitted {
		t.Fatalf("step 2 expected cursor=10 HasCommitted=false after Batch-1 rebalance, got %+v", st2)
	}

	// Step 3: Batch 1 redelivered cleanly -> yields [10, 11] and commits CommittedOffset=12!
	sc3, err3 := kv.RunStepWithTable(context.Background(), batch1In, matcher.NewStepTable(3, nil, nil), loop)
	if err3 != nil {
		t.Fatalf("step 3 redelivery failed: %v", err3)
	}
	if len(delivered) != 2 || !slices.Equal(delivered[0], []int64{10, 11}) || !slices.Equal(delivered[1], []int64{10, 11}) {
		t.Fatalf("expected Batch 1 redelivered after commit fault + rebalance, got %v", delivered)
	}
	commits3 := findOutputsBySink(sc3.Outputs(), kavachkgo.SinkKafkaCommit)
	if len(commits3) != 1 || decodeCommitPayload(t, commits3[0]).CommittedOffset != 12 {
		t.Fatalf("step 3 expected kafka:commit(12), got %+v", commits3)
	}
	st3, _ := client.Ledger().State("events", 0)
	if !st3.HasCommitted || st3.CommittedOffset != 12 || st3.FetchCursor != 12 {
		t.Fatalf("step 3 expected committed=12 cursor=12, got %+v", st3)
	}
}

func TestBatchConsumerServeOrReplayReset(t *testing.T) {
	// Verifies BatchConsumer resets its PartitionLedger on warm HostPool "reset"
	// so subsequent variant sessions replaying kafka-batch: inputs do not inherit
	// stale FetchCursor/Paused state and drop records.
	var inBuf, outBuf bytes.Buffer
	hostKV := kavach.Init(kavach.Config{
		Service: "events-processor",
		Mode:    kavach.ModeReplay,
		Stdin:   &inBuf,
		Stdout:  &outBuf,
	})
	client := kavachkgo.NewOfflineClient(hostKV)

	var deliveries [][]int64
	bc := kavachkgo.WrapBatchHandler(hostKV, "events", func(ctx context.Context, recs []*kgo.Record) []*kgo.Record {
		var offs []int64
		for _, r := range recs {
			offs = append(offs, r.Offset)
		}
		deliveries = append(deliveries, offs)
		// Pause partition in Session 1 to prove "reset" clears both FetchCursor and Paused.
		client.PauseFetchPartitions(map[string][]int32{"events": {0}})
		return recs
	}).WithClient(client)

	r10 := makeEventRecord("events", 0, 10, "tx-10")
	r11 := makeEventRecord("events", 0, 11, "tx-11")
	bIn := kavachkgo.RecordsToBatchInput([]*kgo.Record{r10, r11})

	writeMsg := func(m map[string]any) {
		b, _ := json.Marshal(m)
		inBuf.Write(append(b, '\n'))
	}
	writeMsg(map[string]any{"t": "hello", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{"t": "step", "seq": 1, "source": bIn.Source, "position": bIn.Position, "data": base64.StdEncoding.EncodeToString(bIn.Data)})
	writeMsg(map[string]any{"t": "reset", "protocol": 1, "service": "events-processor", "start": "genesis"})
	writeMsg(map[string]any{"t": "step", "seq": 1, "source": bIn.Source, "position": bIn.Position, "data": base64.StdEncoding.EncodeToString(bIn.Data)})
	writeMsg(map[string]any{"t": "end"})

	if err := hostKV.ServeOrReplay(bc); err != nil {
		t.Fatalf("ServeOrReplay(BatchConsumer) with reset failed: %v", err)
	}
	if len(deliveries) != 2 || !slices.Equal(deliveries[0], []int64{10, 11}) || !slices.Equal(deliveries[1], []int64{10, 11}) {
		t.Fatalf("expected BatchConsumer to deliver [10 11] in both sessions across reset, got %v", deliveries)
	}

	// Also verify explicit bc.Reset() clears lazily-created ledger state when no Client is attached.
	bcNoClient := kavachkgo.WrapBatchHandler(hostKV, "events", func(ctx context.Context, recs []*kgo.Record) []*kgo.Record {
		return recs
	})
	if err := bcNoClient.RunStep(context.Background(), bIn); err != nil {
		t.Fatalf("bcNoClient step 1: %v", err)
	}
	if st, ok := bcNoClient.Ledger().State("events", 0); !ok || st.FetchCursor != 12 {
		t.Fatalf("expected lazy ledger cursor=12 before Reset, got %+v (ok=%v)", st, ok)
	}
	bcNoClient.Reset()
	if _, ok := bcNoClient.Ledger().State("events", 0); ok {
		t.Fatalf("expected lazy ledger cleared after Reset()")
	}
}

func TestBatchModeRecordPIIScrubbing(t *testing.T) {
	piiKey := []byte("0123456789abcdef0123456789abcdef")
	rawVal := []byte(`{"organization_id":"org-vertex","transaction_id":"tx-pii-1","customer_email":"billing@vertex-ai.example"}`)
	rawKey := []byte("alice@secret.example")
	rawAuth := "Bearer super-secret-tok"

	// 1. CommitLoop.ProcessAndCommit in ModeRecord with ScrubStandard must scrub
	//    PII inside key_b64, value_b64, and headers without mutating caller records,
	//    and recorded Input/Output tokens must match byte-for-byte on replay!
	streamPath := filepath.Join(t.TempDir(), "pii-batch.stream")
	recKV := kavach.Init(kavach.Config{
		Service:  "events-processor",
		RingPath: streamPath,
		Mode:     kavach.ModeRecord,
		PII:      kavach.ScrubStandard,
		PIIKey:   piiKey,
	})
	recClient := kavachkgo.NewOfflineClient(recKV)
	recLoop := kavachkgo.WrapCommitLoop(recKV, recClient, "events", func(ctx context.Context, recs []*kgo.Record) error {
		for _, r := range recs {
			recClient.ProduceSync(ctx, &kgo.Record{
				Topic: "events_enriched",
				Key:   r.Key,
				Value: r.Value,
			})
		}
		return recClient.CommitRecords(ctx, recs...)
	})

	rec := &kgo.Record{
		Topic:     "events",
		Partition: 0,
		Offset:    10,
		Key:       append([]byte(nil), rawKey...),
		Value:     append([]byte(nil), rawVal...),
		Headers:   []kgo.RecordHeader{{Key: "Authorization", Value: []byte(rawAuth)}},
	}
	if err := recLoop.ProcessAndCommit(context.Background(), []*kgo.Record{rec}); err != nil {
		t.Fatalf("ProcessAndCommit: %v", err)
	}
	_ = recKV.Close()

	// Caller's in-memory record MUST remain unmutated.
	if !bytes.Equal(rec.Value, rawVal) || !bytes.Equal(rec.Key, rawKey) {
		t.Fatalf("ProcessAndCommit mutated caller record: key=%q val=%q", rec.Key, rec.Value)
	}

	frames := decodeStream(t, streamPath)
	var recordedIn kavach.Input
	var recordedEnriched []byte
	for _, f := range frames {
		switch f.Type {
		case ring.RecordInput:
			recordedIn = kavach.Input{Source: f.Source, Position: f.Position, Data: f.Data}
		case ring.RecordOutput:
			if f.Sink == "kafka:events_enriched" {
				recordedEnriched = f.Data
			}
		}
	}
	if recordedIn.Source != "kafka-batch:events" || len(recordedEnriched) == 0 {
		t.Fatalf("missing recorded batch input or enriched output: in=%+v out=%q", recordedIn, recordedEnriched)
	}

	// Raw PII MUST NOT appear anywhere in recorded Input JSON or decoded base64 fields!
	if bytes.Contains(recordedIn.Data, []byte("billing@vertex-ai.example")) ||
		bytes.Contains(recordedIn.Data, []byte("alice@secret.example")) ||
		bytes.Contains(recordedIn.Data, []byte(rawAuth)) {
		t.Fatalf("raw PII leaked into recorded kafka-batch Input JSON: %s", recordedIn.Data)
	}
	decodedRecs, err := kavachkgo.InputToRecords(recordedIn, "events")
	if err != nil || len(decodedRecs) != 1 {
		t.Fatalf("InputToRecords(recordedIn): err=%v len=%d", err, len(decodedRecs))
	}
	if bytes.Contains(decodedRecs[0].Value, []byte("billing@vertex-ai.example")) {
		t.Fatalf("raw email leaked inside decoded value_b64: %s", decodedRecs[0].Value)
	}
	if bytes.Contains(decodedRecs[0].Key, []byte("alice@secret.example")) {
		t.Fatalf("raw email leaked inside decoded key_b64: %s", decodedRecs[0].Key)
	}
	for _, h := range decodedRecs[0].Headers {
		if strings.Contains(string(h.Value), rawAuth) {
			t.Fatalf("raw Authorization header leaked: %q", string(h.Value))
		}
	}

	// Decoded scrubbed value_b64 MUST match the once-scrubbed Output byte-for-byte!
	if !bytes.Equal(decodedRecs[0].Value, recordedEnriched) {
		t.Fatalf("HMAC parity mismatch between scrubbed input value_b64 and recorded output:\n  input:  %s\n  output: %s",
			decodedRecs[0].Value, recordedEnriched)
	}

	// Replaying recordedIn must produce the exact recorded enriched output bytes!
	replayKV := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeReplay})
	replayClient := kavachkgo.NewOfflineClient(replayKV)
	replayLoop := kavachkgo.WrapCommitLoop(replayKV, replayClient, "events", func(ctx context.Context, recs []*kgo.Record) error {
		for _, r := range recs {
			replayClient.ProduceSync(ctx, &kgo.Record{Topic: "events_enriched", Key: r.Key, Value: r.Value})
		}
		return replayClient.CommitRecords(ctx, recs...)
	})
	sc, err := replayKV.RunStepWithTable(context.Background(), recordedIn, matcher.NewStepTable(1, nil, nil), replayLoop)
	if err != nil {
		t.Fatalf("replay of scrubbed batch failed: %v", err)
	}
	outs := findOutputsBySink(sc.Outputs(), "kafka:events_enriched")
	if len(outs) != 1 || !bytes.Equal(outs[0].Data, recordedEnriched) {
		t.Fatalf("replayed output differs from recorded scrubbed output: got=%q want=%q", outs, recordedEnriched)
	}

	// 2. PollClient.RecordBatchStep in ModeRecord also scrubs value_b64 / key_b64 cleanly.
	pollStream := filepath.Join(t.TempDir(), "pii-poll.stream")
	pollKV := kavach.Init(kavach.Config{
		Service:  "events-processor",
		RingPath: pollStream,
		Mode:     kavach.ModeRecord,
		PII:      kavach.ScrubStandard,
		PIIKey:   piiKey,
	})
	pc, err := kavachkgo.WrapPollClient(pollKV, kavachkgo.WithOffline(true), kavachkgo.WithTopic("events"))
	if err != nil {
		t.Fatalf("WrapPollClient: %v", err)
	}
	if err := pc.RecordBatchStep(context.Background(), []*kgo.Record{rec}, func(ctx context.Context, recs []*kgo.Record) error {
		return pc.CommitRecords(ctx, recs...)
	}); err != nil {
		t.Fatalf("RecordBatchStep: %v", err)
	}
	_ = pollKV.Close()
	for _, f := range decodeStream(t, pollStream) {
		if f.Type == ring.RecordInput {
			dec, err := kavachkgo.InputToRecords(kavach.Input{Source: f.Source, Position: f.Position, Data: f.Data}, "events")
			if err != nil || len(dec) != 1 {
				t.Fatalf("decode poll batch: err=%v len=%d", err, len(dec))
			}
			if bytes.Contains(dec[0].Value, []byte("billing@vertex-ai.example")) ||
				bytes.Contains(dec[0].Key, []byte("alice@secret.example")) {
				t.Fatalf("raw PII leaked in PollClient.RecordBatchStep: key=%q val=%q", dec[0].Key, dec[0].Value)
			}
		}
	}

	// 3. With ScrubOff, RecordsToScrubbedBatchInput preserves raw values unchanged.
	offKV := kavach.Init(kavach.Config{Service: "events-processor", Mode: kavach.ModeRecord, PII: kavach.ScrubOff})
	rawBatchIn := kavachkgo.RecordsToScrubbedBatchInput(offKV, []*kgo.Record{rec})
	offDec, err := kavachkgo.InputToRecords(rawBatchIn, "events")
	if err != nil || len(offDec) != 1 || !bytes.Equal(offDec[0].Value, rawVal) {
		t.Fatalf("ScrubOff should preserve raw value, got err=%v dec=%+v", err, offDec)
	}
}
