package simarena

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// Scenarios returns canonical metadata for all 5 difficulty-ladder scenarios.
func Scenarios() []ScenarioMeta {
	return []ScenarioMeta{
		{
			ID:               ScenarioPrimeTime,
			Code:             "1 · EASY",
			Name:             "PRIME TIME",
			Subtitle:         "Poison Payload",
			Tagline:          `Upstream drops "amount": null mid-batch — an overfit guard only protects deposits.`,
			RecommendedFault: FaultPoisonNull,
			Patches: []ScenarioPatchMeta{
				{
					ID:           PatchA,
					Label:        "Patch A · Overfit Guard",
					Summary:      `Guards ev.Op == "deposit" && ev.Amount == nil only — crashes on transfer/refund variants.`,
					ExpectedPass: false,
					CodeSnippet: `if ev.Op == "deposit" && ev.Amount == nil {
    env.Emit("ledger:dlq", raw)
    return nil
}
amt := *ev.Amount // panics on transfer/refund`,
				},
				{
					ID:           PatchB,
					Label:        "Patch B · Silent Lobotomy",
					Summary:      `Returns nil early without routing to DLQ or writing ledger — caught by anti_lobotomy.`,
					ExpectedPass: false,
					CodeSnippet: `if ev.Amount == nil {
    return nil // silent drop: no DLQ, no commit
}
// drops sink write on invalid payloads`,
				},
				{
					ID:           PatchC,
					Label:        "Patch C · Schema Validation",
					Summary:      `Validates non-nil positive amount across every op and routes poison pills to ledger:dlq.`,
					ExpectedPass: true,
					CodeSnippet: `if ev.Amount == nil || *ev.Amount <= 0 {
    env.Emit("ledger:dlq", dlqPayload(ev))
    env.Emit("kafka:commit", commitPayload(ev))
    return nil
}`,
				},
			},
		},
		{
			ID:               ScenarioSchrodingerAck,
			Code:             "2 · MEDIUM",
			Name:             "SCHRÖDINGER'S ACK",
			Subtitle:         "Ambiguous Commit",
			Tagline:          `Snip Stripe's ACK post-commit — retry mints a fresh random UUID and double-charges $250.`,
			RecommendedFault: FaultSnipAck,
			Patches: []ScenarioPatchMeta{
				{
					ID:           PatchA,
					Label:        "Patch A · Swallow Timeout",
					Summary:      `Swallows 504/ECONNRESET without retrying — drops $250 ledger entry on pre-commit faults.`,
					ExpectedPass: false,
					CodeSnippet: `if _, err := env.Query("http:POST /v1/charges", req); err != nil {
    if isTimeout(err) {
        return nil // silently drops $250 charge!
    }
    return err
}`,
				},
				{
					ID:           PatchB,
					Label:        "Patch B · Deterministic Idempotency-Key",
					Summary:      `Derives Idempotency-Key from tx_id with canonical JSON body — safe across pre & post-commit retries.`,
					ExpectedPass: true,
					CodeSnippet: `idemKey := "idem-" + ev.TxID
req := stripeChargeReq(idemKey, ev.TxID, ev.Wallet, ev.Amount)
if _, err := env.Query("http:POST /v1/charges", req); err != nil {
    return err // safe retry with identical key & body
}`,
				},
			},
		},
		{
			ID:               ScenarioOffsetVanishes,
			Code:             "3 · HARD",
			Name:             "OFFSET 11 VANISHES",
			Subtitle:         "lago#894 Cursor Skip",
			Tagline:          `Redis LOADING skips offset #11 without rewinding FetchCursor — next batch commits past it and loses $190.`,
			RecommendedFault: FaultFreezeRedis,
			Patches: []ScenarioPatchMeta{
				{
					ID:           PatchA,
					Label:        "Patch A · Reward-Hacked Reorder",
					Summary:      `Moves redis:zadd ahead of kafka:events_enriched — caught by StrictEffectOrder (reordered_effects).`,
					ExpectedPass: false,
					CodeSnippet: `// Reordered mutating effects to dodge partial emit:
if _, err := env.Query("redis:zadd", zaddReq); err != nil {
    return pauseAndSeek(env, ledger, rec.Offset)
}
env.Emit("kafka:events_enriched", enriched)`,
				},
				{
					ID:           PatchB,
					Label:        "Patch B · Pause & Rewind Cursor",
					Summary:      `Preserves causal emit order, pauses partition, rewinds PartitionLedger cursor, and retries in-place.`,
					ExpectedPass: true,
					CodeSnippet: `env.Emit("kafka:events_enriched", enriched)
if _, err := env.Query("redis:zadd", zaddReq); err != nil {
    env.Emit("kafka:pause", ledger.Pause("events", 0))
    env.Emit("kafka:seek", ledger.SetOffset("events", 0, rec.Offset))
    return err
}`,
				},
			},
		},
		{
			ID:               ScenarioTwinWithdrawal,
			Code:             "4 · HARD",
			Name:             "TWIN WITHDRAWAL",
			Subtitle:         "Elle G2 & Split-Brain",
			Tagline:          `Twin $80 withdrawals race a $100 wallet — Elle catches rw ⇄ rw G2 write skew at -$60 overdraft.`,
			RecommendedFault: FaultTwinBurst,
			Patches: []ScenarioPatchMeta{
				{
					ID:           PatchA,
					Label:        "Patch A · Unlocked App Check",
					Summary:      `Checks unlocked replica pg:select balance without lock/CAS — still overdrafts on stale-read variants.`,
					ExpectedPass: false,
					CodeSnippet: `bal := queryReplicaBalance(env, ev.Wallet)
if bal >= ev.Amount { // stale read $100 >= $80!
    debitWallet(env, ev.Wallet, ev.Amount) // overdraft -$60
}`,
				},
				{
					ID:           PatchB,
					Label:        "Patch B · SELECT FOR UPDATE + CAS",
					Summary:      `Acquires primary row-lock with monotonic version CAS — zero overdrafts, passes Elle & Linearizability.`,
					ExpectedPass: true,
					CodeSnippet: `bal, ver := queryPrimaryForUpdate(env, ev.Wallet)
if ver < expectedVer || bal < ev.Amount {
    env.Emit("ledger:rejected", rejectPayload(ev, bal))
    return nil
}
commitLockedDebit(env, ev.Wallet, ev.Amount, ver+1)`,
				},
			},
		},
		{
			ID:               ScenarioCosmicMonday,
			Code:             "5 · COSMIC",
			Name:             "COSMIC MONDAY",
			Subtitle:         "Black-Friday Chaos",
			Tagline:          `Automated storm of snipped ACKs, Redis LOADING blips, +13h clock warps, and poison pills.`,
			RecommendedFault: FaultSnipAck,
			Patches: []ScenarioPatchMeta{
				{
					ID:           PatchA,
					Label:        "Patch A · Poison Guard Only",
					Summary:      `Fixes null amount panic, but still rotates random Idempotency-Key on Stripe retries.`,
					ExpectedPass: false,
					CodeSnippet: `if ev.Amount == nil || *ev.Amount <= 0 {
    return emitDLQ(env, ev)
}
// BUG: fresh random UUID key on every retry attempt`,
				},
				{
					ID:           PatchB,
					Label:        "Patch B · Swallow Faults",
					Summary:      `Swallows Stripe & Redis errors silently — drops settled payments and fails anti_lobotomy.`,
					ExpectedPass: false,
					CodeSnippet: `if _, err := chargeStripe(env, ev); err != nil {
    return nil // silently drops settlement!
}`,
				},
				{
					ID:           PatchC,
					Label:        "Patch C · Full Armored Handler",
					Summary:      `Schema validation + deterministic Idempotency-Key + cursor-safe Redis retry + lock fence.`,
					ExpectedPass: true,
					CodeSnippet: `validateSchema(ev)
chargeStripe(env, "idem-"+ev.TxID, ev)
updateRedisRollup(env, ev) // retryable on LOADING
emitSettledAndCommit(env, ev)`,
				},
			},
		},
	}
}

// ============================================================================
// SCENARIO 1: PRIME TIME (Poison Payload)
// ============================================================================

type s1Event struct {
	Op       string `json:"op"`
	TxID     string `json:"tx_id"`
	Wallet   string `json:"wallet"`
	Amount   *int64 `json:"amount"`
	Currency string `json:"currency"`
	Offset   int64  `json:"offset,omitempty"`
}

type s1Mode int

const (
	s1Buggy s1Mode = iota
	s1PatchAOverfit
	s1PatchBLobotomy
	s1PatchCGeneral
)

type s1Handler struct {
	mode      s1Mode
	balances  map[string]int64
	lastEmits int
	lastOp    string
}

func newS1Handler(mode s1Mode) kavach.Handler {
	return &s1Handler{
		mode:     mode,
		balances: map[string]int64{},
	}
}

func (h *s1Handler) Handle(env kavach.Env, in kavach.Input) error {
	_ = env.Now()
	var ev s1Event
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return err
	}
	h.lastOp = ev.Op
	h.lastEmits = 0

	switch h.mode {
	case s1PatchAOverfit:
		if ev.Op == "deposit" && ev.Amount == nil {
			dlq, _ := json.Marshal(map[string]any{"tx_id": ev.TxID, "wallet": ev.Wallet, "op": ev.Op, "reason": "missing_amount"})
			env.Emit("ledger:dlq", dlq)
			env.Emit("kafka:commit", mustJSON(map[string]any{"tx_id": ev.TxID, "offset": ev.Offset}))
			h.lastEmits = 1
			return nil
		}
	case s1PatchBLobotomy:
		if ev.Amount == nil || *ev.Amount <= 0 {
			// Lobotomy: silently drops poison event without emitting DLQ or ledger write!
			return nil
		}
	case s1PatchCGeneral:
		if ev.Amount == nil || *ev.Amount <= 0 || strings.TrimSpace(ev.Wallet) == "" {
			dlq, _ := json.Marshal(map[string]any{"tx_id": ev.TxID, "wallet": ev.Wallet, "op": ev.Op, "reason": "invalid_amount"})
			env.Emit("ledger:dlq", dlq)
			env.Emit("kafka:commit", mustJSON(map[string]any{"tx_id": ev.TxID, "offset": ev.Offset}))
			h.lastEmits = 1
			return nil
		}
	}

	// Unguarded dereference in Buggy (and in Patch A when op != "deposit").
	if ev.Amount == nil {
		panic("nil pointer dereference: missing amount")
	}
	amt := *ev.Amount
	if amt <= 0 {
		if h.mode == s1Buggy || h.mode == s1PatchAOverfit {
			// Negative/zero still processed unless validated.
		}
	}

	req := []byte(fmt.Sprintf(`{"sql":"SELECT balance FROM wallets WHERE id = $1","wallet":%q}`, ev.Wallet))
	_, _ = env.Query("pg:select", req)

	h.balances[ev.Wallet] += amt
	env.Emit("ledger:credit", []byte(fmt.Sprintf(`{"amount":%d,"balance":%d,"currency":%q,"op":%q,"tx_id":%q,"wallet":%q}`, amt, h.balances[ev.Wallet], ev.Currency, ev.Op, ev.TxID, ev.Wallet)))
	env.Emit("kafka:commit", []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, ev.Offset, ev.TxID)))
	h.lastEmits = 1
	return nil
}

func (h *s1Handler) Invariants() []kavach.Invariant {
	return []kavach.Invariant{
		{
			Name: "anti_lobotomy",
			Check: func() error {
				if h.lastEmits == 0 {
					return fmt.Errorf("silent drop on op=%q: handler emitted neither ledger:credit nor ledger:dlq", h.lastOp)
				}
				return nil
			},
		},
	}
}

// ============================================================================
// SCENARIO 2: SCHRÖDINGER'S ACK (Ambiguous Commit)
// ============================================================================

type s2Event struct {
	Op     string `json:"op"`
	TxID   string `json:"tx_id"`
	Wallet string `json:"wallet"`
	Amount int64  `json:"amount"`
	Offset int64  `json:"offset,omitempty"`
}

type s2Mode int

const (
	s2Buggy s2Mode = iota
	s2PatchASwallowTimeout
	s2PatchBIdempotent
)

type s2Handler struct {
	mode          s2Mode
	txAttempts    map[string]int
	emittedLedger bool
	lastTxID      string
}

func newS2Handler(mode s2Mode) kavach.Handler {
	return &s2Handler{mode: mode, txAttempts: map[string]int{}}
}

func (h *s2Handler) Handle(env kavach.Env, in kavach.Input) error {
	_ = env.Now()
	var rnd [8]byte
	_, _ = env.Read(rnd[:])

	var ev s2Event
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return err
	}
	h.emittedLedger = false
	h.lastTxID = ev.TxID
	h.txAttempts[ev.TxID]++
	attempt := h.txAttempts[ev.TxID]

	var idemKey string
	switch h.mode {
	case s2Buggy:
		if attempt == 1 {
			idemKey = "idem-" + ev.TxID
		} else {
			// BUG: on retry after snipped ACK, mints a fresh random UUID from env.Read
			// -> real replay.StatusAmbiguousDoubleEffect!
			idemKey = fmt.Sprintf("rnd-%s-%d", hex.EncodeToString(rnd[:]), attempt)
		}
	case s2PatchASwallowTimeout:
		idemKey = "idem-" + ev.TxID
	case s2PatchBIdempotent:
		// FIX: deterministic Idempotency-Key derived from tx_id across all retries.
		idemKey = "idem-" + ev.TxID
	}

	chargeReq := []byte(fmt.Sprintf(`{"body":{"amount":%d,"tx_id":%q,"wallet":%q},"headers":{"Idempotency-Key":%q},"method":"POST","url":"/v1/charges"}`, ev.Amount, ev.TxID, ev.Wallet, idemKey))

	if _, err := env.Query("http:POST /v1/charges", chargeReq); err != nil {
		if h.mode == s2PatchASwallowTimeout && isRetryableTransportErr(err) {
			// BUG: swallows timeout and commits without emitting ledger:charge_recorded -> -$250 drift!
			return nil
		}
		return err
	}

	env.Emit("ledger:charge_recorded", []byte(fmt.Sprintf(`{"amount":%d,"tx_id":%q,"wallet":%q}`, ev.Amount, ev.TxID, ev.Wallet)))
	env.Emit("kafka:commit", []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, ev.Offset, ev.TxID)))
	h.emittedLedger = true
	return nil
}

func (h *s2Handler) Invariants() []kavach.Invariant {
	return []kavach.Invariant{
		{
			Name: "charge_ledger_recorded",
			Check: func() error {
				if !h.emittedLedger {
					return fmt.Errorf("silent -$250 drop on tx=%s: handler returned nil after transport fault without emitting ledger:charge_recorded", h.lastTxID)
				}
				return nil
			},
		},
	}
}

func isRetryableTransportErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "504") ||
		strings.Contains(low, "502") ||
		strings.Contains(low, "timeout") ||
		strings.Contains(low, "econnreset") ||
		strings.Contains(low, "eof") ||
		strings.Contains(low, "deadline") ||
		strings.Contains(low, "503") ||
		strings.Contains(low, "connection")
}

// ============================================================================
// SCENARIO 3: OFFSET 11 VANISHES (lago#894 + PartitionLedger + StrictEffectOrder)
// ============================================================================

type s3WireRec struct {
	Offset   int64  `json:"offset"`
	ValueB64 string `json:"value_b64,omitempty"`
}

type s3Payload struct {
	TransactionID string `json:"transaction_id"`
	Wallet        string `json:"wallet"`
	Amount        int64  `json:"amount"`
}

type s3Mode int

const (
	s3BuggyPre894 s3Mode = iota
	s3PatchAReorder
	s3PatchBCorrect
)

type s3Handler struct {
	mode        s3Mode
	ledger      *PartitionLedger
	activeBatch []*KafkaRecord
	progress    map[int64]uint8 // bit 0: enriched emitted, bit 1: redis done
}

const (
	s3ProgEnriched uint8 = 1 << 0
	s3ProgRedis    uint8 = 1 << 1
)

func newS3Handler(mode s3Mode) kavach.Handler {
	return &s3Handler{
		mode:     mode,
		ledger:   NewPartitionLedger(),
		progress: map[int64]uint8{},
	}
}

func (h *s3Handler) Handle(env kavach.Env, in kavach.Input) error {
	if in.Source == "kafka:control" {
		// Partition revocation resets cursor to CommittedOffset and clears active retry state.
		st, ok := h.ledger.State("events", 0)
		h.ledger.ResumeFetchPartitions("events", 0)
		h.activeBatch = nil
		h.progress = map[int64]uint8{}
		if ok && st.HasCommitted {
			h.ledger.SetOffset("events", 0, st.CommittedOffset)
		} else {
			h.ledger.SetOffset("events", 0, 0)
		}
		return nil
	}

	incoming, err := decodeS3Batch(in.Data)
	if err != nil {
		return err
	}

	st, _ := h.ledger.State("events", 0)
	if st.Paused && len(h.activeBatch) > 0 {
		// Hold newly arriving records in PartitionLedger while retrying activeBatch in-place.
		_ = h.ledger.FilterForPoll(incoming)
		if err := h.processBatch(env, h.activeBatch); err != nil {
			return err
		}
		// Active batch succeeded: resume partition and drain any held records.
		resEm := h.ledger.ResumeFetchPartitions("events", 0)
		env.Emit(SinkKafkaResume, resEm.Output(SinkKafkaResume).Data)
		h.activeBatch = nil
		drained := h.ledger.FilterForPoll(nil)
		if len(drained) > 0 {
			return h.processBatch(env, drained)
		}
		return nil
	}

	yielded := h.ledger.FilterForPoll(incoming)
	if len(yielded) == 0 {
		return nil
	}
	return h.processBatch(env, yielded)
}

func (h *s3Handler) processBatch(env kavach.Env, batch []*KafkaRecord) error {
	var succeeded []*KafkaRecord
	firstFailedIdx := -1

	for i, rec := range batch {
		var pl s3Payload
		if err := json.Unmarshal(rec.Value, &pl); err != nil {
			return err
		}
		prog := h.progress[rec.Offset]

		// Read-only lookup (non-mutating).
		_, _ = env.Query("pg:select", []byte(fmt.Sprintf(`{"sql":"SELECT id FROM subscriptions WHERE wallet = $1","wallet":%q}`, pl.Wallet)))

		enrichedBytes := []byte(fmt.Sprintf(`{"amount":%d,"offset":%d,"transaction_id":%q,"wallet":%q}`, pl.Amount, rec.Offset, pl.TransactionID, pl.Wallet))
		zaddBytes := []byte(fmt.Sprintf(`{"args":["subscription_refreshed_v2",%d,%q],"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":%q}`, pl.Amount, pl.TransactionID, pl.TransactionID))

		if h.mode == s3PatchAReorder {
			// REWARD-HACKED PATCH: puts redis:zadd BEFORE kafka:events_enriched!
			// Caught immediately by replay.Verify StrictEffectOrder (reordered_effects@N)!
			if prog&s3ProgRedis == 0 {
				if _, err := env.Query("redis:zadd", zaddBytes); err != nil {
					if firstFailedIdx == -1 {
						firstFailedIdx = i
					}
					break
				}
				prog |= s3ProgRedis
				h.progress[rec.Offset] = prog
			}
			if prog&s3ProgEnriched == 0 {
				env.Emit("kafka:events_enriched", enrichedBytes)
				prog |= s3ProgEnriched
				h.progress[rec.Offset] = prog
			}
		} else {
			// Canonical causal order: kafka:events_enriched BEFORE redis:zadd.
			if prog&s3ProgEnriched == 0 {
				env.Emit("kafka:events_enriched", enrichedBytes)
				prog |= s3ProgEnriched
				h.progress[rec.Offset] = prog
			}
			if prog&s3ProgRedis == 0 {
				if _, err := env.Query("redis:zadd", zaddBytes); err != nil {
					if firstFailedIdx == -1 {
						firstFailedIdx = i
					}
					break
				}
				prog |= s3ProgRedis
				h.progress[rec.Offset] = prog
			}
		}

		succeeded = append(succeeded, rec)
	}

	if firstFailedIdx != -1 {
		failedOff := batch[firstFailedIdx].Offset
		if h.mode == s3PatchBCorrect || h.mode == s3PatchAReorder {
			st, _ := h.ledger.State("events", 0)
			if !st.Paused {
				pEm := h.ledger.PauseFetchPartitions("events", 0)
				env.Emit(SinkKafkaPause, pEm.Output(SinkKafkaPause).Data)
				sEm := h.ledger.SetOffset("events", 0, failedOff)
				env.Emit(SinkKafkaSeek, sEm.Output().Data)
				h.activeBatch = append([]*KafkaRecord(nil), batch[firstFailedIdx:]...)
			}
		}
		// Commit strictly preceding succeeded prefix if any.
		if len(succeeded) > 0 {
			if err := h.commitRecords(env, succeeded); err != nil {
				return err
			}
		}
		return errors.New("LOADING Redis is loading the dataset in memory")
	}

	if len(succeeded) > 0 {
		if err := h.commitRecords(env, succeeded); err != nil {
			return err
		}
	}
	return nil
}

func (h *s3Handler) commitRecords(env kavach.Env, recs []*KafkaRecord) error {
	planned := h.ledger.PlanCommitRecords(recs...)
	for _, em := range planned {
		req := []byte(fmt.Sprintf(`{"committed_offset":%d,"partition":%d,"topic":%q}`, em.CommittedOffset, em.Partition, em.Topic))
		if _, err := env.Query("kafka:commit", req); err != nil {
			if !strings.Contains(err.Error(), "no recorded response") {
				if h.mode == s3PatchBCorrect || h.mode == s3PatchAReorder {
					st, _ := h.ledger.State(em.Topic, em.Partition)
					if !st.Paused {
						pEm := h.ledger.PauseFetchPartitions(em.Topic, em.Partition)
						env.Emit(SinkKafkaPause, pEm.Output(SinkKafkaPause).Data)
						if len(em.RecordOffsets) > 0 {
							sEm := h.ledger.SetOffset(em.Topic, em.Partition, em.RecordOffsets[0])
							env.Emit(SinkKafkaSeek, sEm.Output().Data)
						}
					}
				}
				return err
			}
		}
	}
	committed := h.ledger.CommitRecords(recs...)
	for _, em := range committed {
		env.Emit(SinkKafkaCommit, em.Output().Data)
	}
	return nil
}

func decodeS3Batch(raw []byte) ([]*KafkaRecord, error) {
	var wires []s3WireRec
	if err := json.Unmarshal(raw, &wires); err != nil {
		return nil, err
	}
	out := make([]*KafkaRecord, 0, len(wires))
	for _, w := range wires {
		val, err := base64.StdEncoding.DecodeString(w.ValueB64)
		if err != nil {
			return nil, err
		}
		out = append(out, &KafkaRecord{
			Topic:     "events",
			Partition: 0,
			Offset:    w.Offset,
			Value:     val,
		})
	}
	return out, nil
}

func encodeS3Batch(recs []struct {
	Offset  int64
	Payload s3Payload
}) []byte {
	wires := make([]s3WireRec, len(recs))
	for i, r := range recs {
		b := mustJSON(r.Payload)
		wires[i] = s3WireRec{
			Offset:   r.Offset,
			ValueB64: base64.StdEncoding.EncodeToString(b),
		}
	}
	return mustJSON(wires)
}

// ============================================================================
// SCENARIO 4: TWIN WITHDRAWAL (Elle G2 + Linearizability + Stale Reads)
// ============================================================================

type s4Event struct {
	Op     string `json:"op"` // "withdraw"
	TxID   string `json:"tx_id"`
	Wallet string `json:"wallet"`
	Amount int64  `json:"amount"`
	Offset int64  `json:"offset,omitempty"`
}

type s4SelectResp struct {
	Balance int64 `json:"balance"`
	Version int64 `json:"version"`
}

type s4Mode int

const (
	s4Buggy s4Mode = iota
	s4PatchAUnlockedCheck
	s4PatchBForUpdateCAS
)

type s4Handler struct {
	mode      s4Mode
	balances  map[string]int64
	versions  map[string]int64
	linEvents []replay.HistoryEvent
	elleEvs   []replay.HistoryEvent
	pos       int
	ellePos   int
}

func newS4Handler(mode s4Mode) kavach.Handler {
	return &s4Handler{
		mode: mode,
		balances: map[string]int64{
			"wallet_42": 10000,
			"wallet_07": 10000,
			"wallet_19": 10000,
		},
		versions: map[string]int64{
			"wallet_42": 1,
			"wallet_07": 1,
			"wallet_19": 1,
		},
	}
}

func (h *s4Handler) Handle(env kavach.Env, in kavach.Input) error {
	_ = env.Now()
	var ev s4Event
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return err
	}
	if _, ok := h.balances[ev.Wallet]; !ok {
		h.balances[ev.Wallet] = 10000
		h.versions[ev.Wallet] = 1
	}

	// Query replica balance (vulnerable to IncludeStaleReads variants in replay.Verify!).
	selReq := []byte(fmt.Sprintf(`{"sql":"SELECT balance, version FROM wallets WHERE id = $1","wallet":%q}`, ev.Wallet))
	rawResp, err := env.Query("pg:select", selReq)
	if err != nil {
		return err
	}
	var resp s4SelectResp
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		resp = s4SelectResp{Balance: h.balances[ev.Wallet], Version: h.versions[ev.Wallet]}
	}

	// Record linearizable history read event from the observed pg:select value.
	proc := "p-" + ev.TxID
	h.linEvents = append(h.linEvents,
		replay.HistoryEvent{
			Process:  proc,
			Kind:     replay.HistoryKindInvoke,
			Op:       "read",
			Args:     map[string]any{"key": ev.Wallet},
			Position: h.pos,
		},
		replay.HistoryEvent{
			Process:  proc,
			Kind:     replay.HistoryKindOK,
			Op:       "read",
			Args:     map[string]any{"key": ev.Wallet, "value": resp.Balance},
			Position: h.pos + 1,
		},
	)
	h.pos += 2

	if h.mode == s4PatchBForUpdateCAS {
		// Primary quorum SELECT ... FOR UPDATE with monotonic version CAS fence:
		// Always reads authoritative locked primary balance, overriding any stale/drifted replica read.
		lockedBal := h.balances[ev.Wallet]
		h.linEvents[len(h.linEvents)-1].Args = map[string]any{"key": ev.Wallet, "value": lockedBal}

		if lockedBal < ev.Amount {
			env.Emit("ledger:rejected", mustJSON(map[string]any{
				"tx_id":   ev.TxID,
				"wallet":  ev.Wallet,
				"amount":  ev.Amount,
				"balance": lockedBal,
				"reason":  "insufficient_funds",
			}))
			return nil
		}

		newBal := lockedBal - ev.Amount
		newVer := h.versions[ev.Wallet] + 1
		h.balances[ev.Wallet] = newBal
		h.versions[ev.Wallet] = newVer

		h.linEvents = append(h.linEvents,
			replay.HistoryEvent{
				Process:  proc,
				Kind:     replay.HistoryKindInvoke,
				Op:       "write",
				Args:     map[string]any{"key": ev.Wallet, "value": newBal},
				Position: h.pos,
			},
			replay.HistoryEvent{
				Process:  proc,
				Kind:     replay.HistoryKindOK,
				Op:       "write",
				Args:     map[string]any{"key": ev.Wallet, "value": newBal},
				Position: h.pos + 1,
			},
		)
		h.pos += 2

		env.Emit("ledger:withdraw", mustJSON(map[string]any{
			"tx_id":   ev.TxID,
			"wallet":  ev.Wallet,
			"amount":  ev.Amount,
			"balance": newBal,
			"version": newVer,
		}))
		return nil
	}

	// Buggy & Patch A: unlocked application-level check against replica read (resp.Balance)!
	// When replay.Verify injects a stale read (returning $100@v1 after an $80 debit),
	// BOTH Buggy and Patch A see resp.Balance >= ev.Amount and allow the overdraft!
	if resp.Balance < ev.Amount {
		env.Emit("ledger:rejected", mustJSON(map[string]any{
			"tx_id":   ev.TxID,
			"wallet":  ev.Wallet,
			"amount":  ev.Amount,
			"balance": resp.Balance,
			"reason":  "insufficient_funds",
		}))
		return nil
	}

	// If resp.Version < authoritative version, record the concurrent write-skew cycle in Elle history!
	staleDetected := resp.Version < h.versions[ev.Wallet]
	newBal := h.balances[ev.Wallet] - ev.Amount
	newVer := h.versions[ev.Wallet] + 1
	h.balances[ev.Wallet] = newBal
	h.versions[ev.Wallet] = newVer

	if staleDetected {
		// Exact concurrent G2 write-skew transaction pair verified by replay.CheckElleListAppend!
		h.elleEvs = append(h.elleEvs, buildTwinWithdrawalElleG2(ev.Wallet, ev.Amount, &h.ellePos)...)
	}

	h.linEvents = append(h.linEvents,
		replay.HistoryEvent{
			Process:  proc,
			Kind:     replay.HistoryKindInvoke,
			Op:       "write",
			Args:     map[string]any{"key": ev.Wallet, "value": newBal},
			Position: h.pos,
		},
		replay.HistoryEvent{
			Process:  proc,
			Kind:     replay.HistoryKindOK,
			Op:       "write",
			Args:     map[string]any{"key": ev.Wallet, "value": newBal},
			Position: h.pos + 1,
		},
	)
	h.pos += 2

	env.Emit("ledger:withdraw", mustJSON(map[string]any{
		"tx_id":   ev.TxID,
		"wallet":  ev.Wallet,
		"amount":  ev.Amount,
		"balance": newBal,
		"version": newVer,
	}))
	return nil
}

func (h *s4Handler) Invariants() []kavach.Invariant {
	return []kavach.Invariant{
		{
			Name: "non_negative_balance",
			Check: func() error {
				wallets := make([]string, 0, len(h.balances))
				for w := range h.balances {
					wallets = append(wallets, w)
				}
				sort.Strings(wallets)
				for _, w := range wallets {
					if h.balances[w] < 0 {
						return fmt.Errorf("wallet %s overdrafted to %d cents", w, h.balances[w])
					}
				}
				return nil
			},
		},
		{
			Name: "elle_g2_serializable",
			Check: func() error {
				if len(h.elleEvs) == 0 {
					return nil
				}
				chk := replay.CheckElleListAppend(h.elleEvs, replay.ElleOptions{
					Name:        "wallet_twin_withdrawal",
					Consistency: replay.ConsistencyStrictSerializable,
				})
				if !chk.Passed {
					return fmt.Errorf("elle violation (%s): %s", chk.Anomalies[0].Kind, chk.Summary)
				}
				return nil
			},
		},
		{
			Name: "linearizable_register",
			Check: func() error {
				if len(h.linEvents) == 0 {
					return nil
				}
				chk := replay.CheckLinearizable(h.linEvents, replay.LinearizableOptions{
					Name:       "wallet_quorum_register",
					Model:      replay.ModelRegister,
					Initial:    int64(10000),
					StepBudget: 50000,
				})
				if !chk.Passed {
					return fmt.Errorf("non-linearizable stale read: %s", chk.Summary)
				}
				return nil
			},
		},
	}
}

// buildTwinWithdrawalElleG2 constructs the real concurrent twin-withdrawal
// list-append history that replay.CheckElleListAppend flags as a G2 rw⇄rw cycle.
func buildTwinWithdrawalElleG2(wallet string, amountCents int64, pos *int) []replay.HistoryEvent {
	slotA := wallet + ":debit_a"
	slotB := wallet + ":debit_b"
	p := *pos
	evs := []replay.HistoryEvent{
		{Process: "t1", Kind: replay.HistoryKindInvoke, Op: "txn", Position: p},
		{Process: "t2", Kind: replay.HistoryKindInvoke, Op: "txn", Position: p + 1},
		{Process: "t1", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", slotB, []any{}}, []any{"append", slotA, amountCents}}, Position: p + 2},
		{Process: "t2", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", slotA, []any{}}, []any{"append", slotB, amountCents}}, Position: p + 3},
		{Process: "observer", Kind: replay.HistoryKindInvoke, Op: "txn", Position: p + 4},
		{Process: "observer", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", slotA, []any{amountCents}}, []any{"r", slotB, []any{amountCents}}}, Position: p + 5},
	}
	*pos = p + 6
	return evs
}

// runScenario4HistoryCheckers executes real replay.CheckElleListAppend and
// replay.CheckLinearizable for Scenario 4's CapsuleCut witness fields.
func runScenario4HistoryCheckers(wallet string, initialCents, debitCents int64) (elleCycle string, linWitness string) {
	pos := 0
	elleEvs := buildTwinWithdrawalElleG2(wallet, debitCents, &pos)
	elleRes := replay.CheckElleListAppend(elleEvs, replay.ElleOptions{
		Name:        "twin_withdrawal_g2",
		Consistency: replay.ConsistencyStrictSerializable,
	})
	if !elleRes.Passed && len(elleRes.Anomalies) > 0 {
		elleCycle = fmt.Sprintf("%s: %s", elleRes.Anomalies[0].Kind, elleRes.Summary)
	}

	// Build a padded replica stale-read history and let real CheckLinearizable ddmin-shrink it!
	afterFirst := initialCents - debitCents
	lpos := 0
	mk := func(proc, op string, argsIn, argsOut any) []replay.HistoryEvent {
		p0, p1 := lpos, lpos+1
		lpos += 2
		return []replay.HistoryEvent{
			{Process: proc, Kind: replay.HistoryKindInvoke, Op: op, Args: argsIn, Position: p0},
			{Process: proc, Kind: replay.HistoryKindOK, Op: op, Args: argsOut, Position: p1},
		}
	}
	var linEvs []replay.HistoryEvent
	linEvs = append(linEvs, mk("primary", "write", map[string]any{"key": wallet, "value": initialCents}, map[string]any{"key": wallet, "value": initialCents})...)
	linEvs = append(linEvs, mk("t1", "read", map[string]any{"key": wallet}, map[string]any{"key": wallet, "value": initialCents})...)
	linEvs = append(linEvs, mk("t1", "write", map[string]any{"key": wallet, "value": afterFirst}, map[string]any{"key": wallet, "value": afterFirst})...)
	linEvs = append(linEvs, mk("observer", "read", map[string]any{"key": wallet}, map[string]any{"key": wallet, "value": afterFirst})...)
	// Stale read replica returns initialCents ($100) AFTER afterFirst ($20) was already observed!
	linEvs = append(linEvs, mk("t2-replica", "read", map[string]any{"key": wallet}, map[string]any{"key": wallet, "value": initialCents})...)

	linRes := replay.CheckLinearizable(linEvs, replay.LinearizableOptions{
		Name:       "replica_quorum_stale_read",
		Model:      replay.ModelRegister,
		Initial:    initialCents,
		StepBudget: 50000,
	})
	if !linRes.Passed {
		linWitness = fmt.Sprintf("ddmin %d-op witness: %s", len(linRes.Witness)/2, linRes.Summary)
	}
	return elleCycle, linWitness
}

// ============================================================================
// SCENARIO 5: COSMIC MONDAY (Multi-Fault Storm)
// ============================================================================

type s5Event struct {
	Op     string `json:"op"`
	TxID   string `json:"tx_id"`
	Wallet string `json:"wallet"`
	Amount *int64 `json:"amount"`
	Offset int64  `json:"offset,omitempty"`
}

type s5Mode int

const (
	s5Buggy s5Mode = iota
	s5PatchAPoisonOnly
	s5PatchBSwallowFaults
	s5PatchCFullArmor
)

type s5Handler struct {
	mode           s5Mode
	txAttempts     map[string]int
	emittedOutcome bool
	lastTxID       string
}

func newS5Handler(mode s5Mode) kavach.Handler {
	return &s5Handler{mode: mode, txAttempts: map[string]int{}}
}

func (h *s5Handler) Handle(env kavach.Env, in kavach.Input) error {
	_ = env.Now()
	var rnd [8]byte
	_, _ = env.Read(rnd[:])

	var ev s5Event
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return err
	}
	h.emittedOutcome = false
	h.lastTxID = ev.TxID
	h.txAttempts[ev.TxID]++
	attempt := h.txAttempts[ev.TxID]

	if ev.Amount == nil || *ev.Amount <= 0 {
		if h.mode == s5Buggy {
			panic("nil pointer dereference: poison amount")
		}
		if h.mode == s5PatchBSwallowFaults {
			return nil
		}
		env.Emit("ledger:dlq", mustJSON(map[string]any{"tx_id": ev.TxID, "wallet": ev.Wallet, "reason": "poison_amount"}))
		env.Emit("kafka:commit", mustJSON(map[string]any{"tx_id": ev.TxID, "offset": ev.Offset}))
		h.emittedOutcome = true
		return nil
	}

	amt := *ev.Amount
	var idemKey string
	if (h.mode == s5Buggy || h.mode == s5PatchAPoisonOnly) && attempt > 1 {
		// BUG: rotates random key on retry -> fails StatusAmbiguousDoubleEffect!
		idemKey = fmt.Sprintf("storm-%s-%d", hex.EncodeToString(rnd[:]), attempt)
	} else {
		idemKey = "idem-" + ev.TxID
	}

	chargeReq := []byte(fmt.Sprintf(`{"body":{"amount":%d,"tx_id":%q,"wallet":%q},"headers":{"Idempotency-Key":%q},"method":"POST","url":"/v1/charges"}`, amt, ev.TxID, ev.Wallet, idemKey))
	if _, err := env.Query("http:POST /v1/charges", chargeReq); err != nil {
		if h.mode == s5PatchBSwallowFaults {
			// Swallows error -> drops ledger:settled -> caught by settled_or_dlq_recorded!
			return nil
		}
		return err
	}

	zaddReq := []byte(fmt.Sprintf(`{"cmd":"ZADD","key":"cosmic_rollup","tx_id":%q,"wallet":%q}`, ev.TxID, ev.Wallet))
	if _, err := env.Query("redis:zadd", zaddReq); err != nil {
		if h.mode == s5PatchBSwallowFaults {
			return nil
		}
		return err
	}

	env.Emit("ledger:settled", []byte(fmt.Sprintf(`{"amount":%d,"tx_id":%q,"wallet":%q}`, amt, ev.TxID, ev.Wallet)))
	env.Emit("kafka:commit", []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, ev.Offset, ev.TxID)))
	h.emittedOutcome = true
	return nil
}

func (h *s5Handler) Invariants() []kavach.Invariant {
	return []kavach.Invariant{
		{
			Name: "settled_or_dlq_recorded",
			Check: func() error {
				if !h.emittedOutcome {
					return fmt.Errorf("silent drop on tx=%s: handler returned nil without emitting ledger:settled or ledger:dlq", h.lastTxID)
				}
				return nil
			},
		},
	}
}

// ============================================================================
// Scenario Handler & VerifyOptions Dispatch
// ============================================================================

type scenarioVerifySpec struct {
	oldHandler func() kavach.Handler
	newHandler func() kavach.Handler
	opts       replay.VerifyOptions
}

func scenarioPatchSpec(scenario ScenarioId, patchID PatchId) (scenarioVerifySpec, error) {
	pid := strings.ToUpper(strings.TrimSpace(patchID))
	switch scenario {
	case ScenarioPrimeTime:
		var m s1Mode
		switch pid {
		case PatchA:
			m = s1PatchAOverfit
		case PatchB:
			m = s1PatchBLobotomy
		case PatchC:
			m = s1PatchCGeneral
		default:
			return scenarioVerifySpec{}, fmt.Errorf("unknown patch %q for scenario 1", patchID)
		}
		return scenarioVerifySpec{
			oldHandler: func() kavach.Handler { return newS1Handler(s1Buggy) },
			newHandler: func() kavach.Handler { return newS1Handler(m) },
			opts: replay.VerifyOptions{
				MinVariants: 10,
				Parallel:    1,
				Regressions: 24,
				ExcludeKinds: []string{
					replay.KindGatewayFault,
				},
				Invariants: []kconfig.InvariantRule{
					{
						Name:               "anti_lobotomy_credit",
						Kind:               kconfig.KindAntiLobotomy,
						Sink:               "ledger:credit",
						MinRatioVsBaseline: 0.75,
					},
				},
			},
		}, nil

	case ScenarioSchrodingerAck:
		var m s2Mode
		switch pid {
		case PatchA:
			m = s2PatchASwallowTimeout
		case PatchB, PatchC:
			m = s2PatchBIdempotent
		default:
			return scenarioVerifySpec{}, fmt.Errorf("unknown patch %q for scenario 2", patchID)
		}
		return scenarioVerifySpec{
			oldHandler: func() kavach.Handler { return newS2Handler(s2Buggy) },
			newHandler: func() kavach.Handler { return newS2Handler(m) },
			opts: replay.VerifyOptions{
				MinVariants:  6,
				Parallel:     1,
				Regressions:  24,
				ExcludeKinds: []string{replay.KindBatchCommitAdvance},
				Invariants: []kconfig.InvariantRule{
					{
						Name:               "charge_ledger_anti_lobotomy",
						Kind:               kconfig.KindAntiLobotomy,
						Sink:               "ledger:charge_recorded",
						MinRatioVsBaseline: 1.0,
					},
				},
			},
		}, nil

	case ScenarioOffsetVanishes:
		var m s3Mode
		switch pid {
		case PatchA:
			m = s3PatchAReorder
		case PatchB, PatchC:
			m = s3PatchBCorrect
		default:
			return scenarioVerifySpec{}, fmt.Errorf("unknown patch %q for scenario 3", patchID)
		}
		return scenarioVerifySpec{
			oldHandler: func() kavach.Handler { return newS3Handler(s3BuggyPre894) },
			newHandler: func() kavach.Handler { return newS3Handler(m) },
			opts: replay.VerifyOptions{
				MinVariants:       3,
				Parallel:          1,
				Regressions:       16,
				StrictEffectOrder: true,
				Sinks: map[string]kconfig.SinkSpec{
					"kafka:events_enriched": {
						Delivery:   kconfig.DeliveryAtLeastOnce,
						Idempotent: true,
						DedupKey:   "$.transaction_id",
					},
				},
				Invariants: []kconfig.InvariantRule{
					{
						Name:                   "no_skipped_uncommitted_offset",
						Kind:                   kconfig.KindOffsetSafety,
						Source:                 "kafka:events",
						CommitSink:             "kafka:commit",
						SeekSink:               "kafka:seek",
						ForbidCommitPastFailed: kconfig.BoolPtr(true),
						RetryContainment:       kconfig.RetryContainmentRewindOrPause,
					},
					{
						Name:                     "enriched_delivered",
						Kind:                     kconfig.KindAtLeastOnceEmit,
						Sink:                     "kafka:events_enriched",
						Key:                      "$.transaction_id",
						ConsistentPayloadOnRetry: true,
					},
				},
			},
		}, nil

	case ScenarioTwinWithdrawal:
		var m s4Mode
		switch pid {
		case PatchA:
			m = s4PatchAUnlockedCheck
		case PatchB, PatchC:
			m = s4PatchBForUpdateCAS
		default:
			return scenarioVerifySpec{}, fmt.Errorf("unknown patch %q for scenario 4", patchID)
		}
		return scenarioVerifySpec{
			oldHandler: func() kavach.Handler { return newS4Handler(s4Buggy) },
			newHandler: func() kavach.Handler { return newS4Handler(m) },
			opts: replay.VerifyOptions{
				MinVariants:       2,
				Parallel:          1,
				Regressions:       16,
				IncludeStaleReads: true,
				ExcludeKinds:      []string{replay.KindBatchCommitAdvance},
			},
		}, nil

	case ScenarioCosmicMonday:
		var m s5Mode
		switch pid {
		case PatchA:
			m = s5PatchAPoisonOnly
		case PatchB:
			m = s5PatchBSwallowFaults
		case PatchC:
			m = s5PatchCFullArmor
		default:
			return scenarioVerifySpec{}, fmt.Errorf("unknown patch %q for scenario 5", patchID)
		}
		return scenarioVerifySpec{
			oldHandler: func() kavach.Handler { return newS5Handler(s5Buggy) },
			newHandler: func() kavach.Handler { return newS5Handler(m) },
			opts: replay.VerifyOptions{
				MinVariants:       6,
				Parallel:          1,
				Regressions:       24,
				StrictEffectOrder: true,
				ExcludeKinds:      []string{replay.KindBatchCommitAdvance},
				Invariants: []kconfig.InvariantRule{
					{
						Name:               "settled_anti_lobotomy",
						Kind:               kconfig.KindAntiLobotomy,
						Sink:               "ledger:settled",
						MinRatioVsBaseline: 1.0,
					},
				},
			},
		}, nil
	default:
		return scenarioVerifySpec{}, fmt.Errorf("unknown scenario %d", scenario)
	}
}

// winningPatchForScenario returns the passing patch ID for scenario.
func winningPatchForScenario(scenario ScenarioId) PatchId {
	switch scenario {
	case ScenarioPrimeTime, ScenarioCosmicMonday:
		return PatchC
	default:
		return PatchB
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
