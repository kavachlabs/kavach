package simarena

import (
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

const (
	initialVaultCents  int64 = 10_000_000 // $100,000.00 initial balanced vault
	maxConveyorItems         = 10
	maxReelEntries           = 160
	maxRewindSnapshots       = 400
)

type quarantinedEvent struct {
	Offset      int64
	Seq         uint64
	Op          string
	Wallet      string
	AmountCents int64
	Reason      string
}

type worldCheckpoint struct {
	Tick               int
	Seq                uint64
	TickSinceEvent     int
	NextOffset         int64
	NextPacketID       int
	RNG                *SplitMix64
	Ledger             *PartitionLedger
	ArmorEnabled       bool
	ExpectedCents      int64
	ActualCents        int64
	DriftCents         int64
	DriftReason        string
	AlarmActive        bool
	KafkaCommitted     int64
	KafkaCursor        int64
	StripeBilledCents  int64
	PostgresVaultCents int64
	RedisState         RedisState
	ClockOffsetSec     int64
	ProcessedCount     int
	BlockedCount       int
	ActiveFaults       []ActiveFault
	PendingFaults      []FaultKind
	Conveyor           []ConveyorItem
	Packets            []PacketVisual
	QuarantineMap      map[string][]quarantinedEvent
	WalletBalances     map[string]int64
	Reel               []ReelEntry
	SeededTxns         []seededTxn
	CapsuleCut         *CapsuleCut
	CutJournal         *journal.Journal
	CutBytes           []byte
	StormCounter       int
}

type seededTxn struct {
	Seq         uint64
	Offset      int64
	Op          string
	TxID        string
	Wallet      string
	AmountCents int64
	Currency    string
	UnixNanos   int64
}

// SimWorld is the deterministic in-memory simulation engine backing both native
// Go tests and the `kavach-sim.wasm` browser Web Worker.
type SimWorld struct {
	scenario ScenarioId
	seedU64  uint64
	seedStr  string

	tick           int
	seq            uint64
	maxSeq         uint64
	rewound        bool
	tickSinceEvent int
	nextOffset     int64
	nextPacketID   int
	stormCounter   int

	rng    *SplitMix64
	ledger *PartitionLedger

	armorEnabled       bool
	expectedCents      int64
	actualCents        int64
	driftCents         int64
	driftReason        string
	alarmActive        bool
	kafkaCommitted     int64
	kafkaCursor        int64
	stripeBilledCents  int64
	postgresVaultCents int64
	redisState         RedisState
	clockOffsetSec     int64
	processedCount     int
	blockedCount       int

	activeFaults  []ActiveFault
	pendingFaults []FaultKind
	conveyor      []ConveyorItem
	packets       []PacketVisual
	quarantineMap map[string][]quarantinedEvent
	walletBal     map[string]int64
	reel          []ReelEntry
	seededTxns    []seededTxn

	capsuleCut *CapsuleCut
	cutJournal *journal.Journal
	cutBytes   []byte
	gauntlet   *GauntletResult

	checkpoints []worldCheckpoint
}

// NewSimWorld initializes a deterministic simulation world for (scenario, seed, armor).
func NewSimWorld(scenario ScenarioId, seedStr string, armor bool) *SimWorld {
	if scenario < ScenarioPrimeTime || scenario > ScenarioCosmicMonday {
		scenario = ScenarioPrimeTime
	}
	seedU64, canonSeed := ParseSeed(seedStr)
	// Mix scenario into PRNG initial state so each scenario has distinct traffic for the same seed,
	// while staying 100% deterministic for any (scenario, seed) pair.
	rng := NewSplitMix64(seedU64 ^ (uint64(scenario) * 0x517cc1b727220a95))

	startOff := int64(100)
	if scenario == ScenarioOffsetVanishes {
		startOff = 8 // so offset #11 arrives right away as the hero offset!
	}

	w := &SimWorld{
		scenario:           scenario,
		seedU64:            seedU64,
		seedStr:            canonSeed,
		nextOffset:         startOff,
		nextPacketID:       1,
		rng:                rng,
		ledger:             NewPartitionLedger(),
		armorEnabled:       armor,
		expectedCents:      initialVaultCents,
		actualCents:        initialVaultCents,
		postgresVaultCents: initialVaultCents,
		kafkaCommitted:     startOff,
		kafkaCursor:        startOff,
		redisState:         RedisOK,
		activeFaults:       []ActiveFault{},
		conveyor:           []ConveyorItem{},
		packets:            []PacketVisual{},
		quarantineMap:      map[string][]quarantinedEvent{},
		walletBal:          makeInitialWallets(),
		reel:               []ReelEntry{},
	}

	// Pre-seed 3 queued blocks on the Kafka partition belt so frame 0 looks alive immediately.
	for i := 0; i < 3; i++ {
		off := w.nextOffset + int64(i)
		w.conveyor = append(w.conveyor, ConveyorItem{
			Offset:      off,
			Seq:         0,
			Op:          w.previewOp(i),
			Wallet:      w.previewWallet(i),
			AmountCents: w.previewAmount(off, i),
			State:       ConveyorQueued,
		})
	}
	w.saveCheckpoint()
	return w
}

func makeInitialWallets() map[string]int64 {
	m := make(map[string]int64, 25)
	for i := 1; i <= 24; i++ {
		m[fmt.Sprintf("wallet_%02d", i)] = 50000 // $500.00
	}
	m["wallet_42"] = 10000 // $100.00 hero wallet for Scenario 4 Twin $80!
	return m
}

// Snapshot returns a JSON-ready WorkerSnapshot with deterministic StateHash.
func (w *SimWorld) Snapshot() WorkerSnapshot {
	quarantined := w.sortedQuarantineList()
	activeFaults := append([]ActiveFault{}, w.activeFaults...)
	if activeFaults == nil {
		activeFaults = []ActiveFault{}
	}
	conveyor := append([]ConveyorItem{}, w.conveyor...)
	if conveyor == nil {
		conveyor = []ConveyorItem{}
	}
	packets := append([]PacketVisual{}, w.packets...)
	if packets == nil {
		packets = []PacketVisual{}
	}
	reel := append([]ReelEntry{}, w.reel...)
	if reel == nil {
		reel = []ReelEntry{}
	}

	var capCut *CapsuleCut
	if w.capsuleCut != nil {
		cp := *w.capsuleCut
		cp.CausalSeqs = append([]uint64{}, w.capsuleCut.CausalSeqs...)
		if cp.CausalSeqs == nil {
			cp.CausalSeqs = []uint64{}
		}
		capCut = &cp
	}

	var gauntlet *GauntletResult
	if w.gauntlet != nil {
		cp := *w.gauntlet
		cp.Lanes = append([]GauntletLane{}, w.gauntlet.Lanes...)
		if cp.Lanes == nil {
			cp.Lanes = []GauntletLane{}
		}
		gauntlet = &cp
	}

	snap := WorkerSnapshot{
		Scenario:           w.scenario,
		Tick:               w.tick,
		Seq:                w.seq,
		MaxSeq:             w.maxSeq,
		Rewound:            w.rewound,
		Seed:               w.seedStr,
		ArmorEnabled:       w.armorEnabled,
		ExpectedCents:      w.expectedCents,
		ActualCents:        w.actualCents,
		DriftCents:         w.driftCents,
		DriftReason:        w.driftReason,
		UnitTestsGreen:     true, // intentionally ALWAYS true on every bug
		AlarmActive:        w.alarmActive,
		KafkaCommitted:     w.kafkaCommitted,
		KafkaCursor:        w.kafkaCursor,
		StripeBilledCents:  w.stripeBilledCents,
		PostgresVaultCents: w.postgresVaultCents,
		RedisState:         w.redisState,
		ClockOffsetSec:     w.clockOffsetSec,
		ActiveFaults:       activeFaults,
		ProcessedCount:     w.processedCount,
		BlockedCount:       w.blockedCount,
		Conveyor:           conveyor,
		Packets:            packets,
		Quarantined:        quarantined,
		Reel:               reel,
		CapsuleCut:         capCut,
		Gauntlet:           gauntlet,
	}
	snap.StateHash = computeSnapshotHash(&snap)
	return snap
}

// Tick advances the simulation deterministically by count ticks.
func (w *SimWorld) Tick(count int) WorkerSnapshot {
	if count < 1 {
		count = 1
	}
	if count > 500 {
		count = 500
	}
	if w.rewound {
		// Truncate future checkpoints beyond current rewound seq so we branch cleanly.
		w.truncateAfterSeq(w.seq)
		w.rewound = false
		w.maxSeq = w.seq
	}
	for i := 0; i < count; i++ {
		w.stepOneTick()
	}
	return w.Snapshot()
}

// InjectFault arms/triggers a cursor chaos fault immediately.
func (w *SimWorld) InjectFault(kind FaultKind, targetKey string) WorkerSnapshot {
	if w.rewound {
		w.truncateAfterSeq(w.seq)
		w.rewound = false
		w.maxSeq = w.seq
	}
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case FaultSnipAck, FaultFreezeRedis, FaultTwinBurst, FaultClockWarp, FaultPoisonNull:
	default:
		return w.Snapshot()
	}

	ttl, label := faultVisualMeta(k)
	w.upsertActiveFault(ActiveFault{Kind: k, TTLTicks: ttl, Label: label})

	switch k {
	case FaultFreezeRedis:
		w.redisState = RedisLoading
	case FaultClockWarp:
		w.clockOffsetSec += 13 * 3600
	}

	// Execute the fault step immediately so clicking a tool feels razor-responsive!
	w.processEventStep(k, targetKey)
	return w.Snapshot()
}

// SetArmor toggles Live Armor on/off.
func (w *SimWorld) SetArmor(enabled bool) WorkerSnapshot {
	w.armorEnabled = enabled
	return w.Snapshot()
}

// DrainQuarantine replays all quarantined wallet events in epoch-fenced FIFO
// offset order using the selected patch, settling balances cleanly with $0 drift.
func (w *SimWorld) DrainQuarantine(patchID PatchId) WorkerSnapshot {
	if len(w.quarantineMap) == 0 {
		return w.Snapshot()
	}

	wallets := make([]string, 0, len(w.quarantineMap))
	for k := range w.quarantineMap {
		wallets = append(wallets, k)
	}
	sort.Strings(wallets)

	// Normalize patch: empty or out-of-range defaults to the winning patch for smooth UX.
	pid := strings.ToUpper(strings.TrimSpace(patchID))
	if pid == "" {
		pid = winningPatchForScenario(w.scenario)
	}

	// Sort each wallet's held events strictly by ascending offset (FIFO epoch fence).
	for _, wallet := range wallets {
		evs := w.quarantineMap[wallet]
		sort.Slice(evs, func(i, j int) bool {
			return evs[i].Offset < evs[j].Offset
		})
		for _, ev := range evs {
			w.seq++
			if w.seq > w.maxSeq {
				w.maxSeq = w.seq
			}
			// Poison payloads route safely to DLQ with $0 drift; valid held events settle cleanly!
			if ev.Op == "poison_null" || ev.AmountCents <= 0 {
				w.kafkaCommitted = maxInt64(w.kafkaCommitted, ev.Offset+1)
				w.kafkaCursor = maxInt64(w.kafkaCursor, ev.Offset+1)
				w.addPacket("quarantine", "handler", PacketQuarantine, 0, ev.Wallet, false, false, "DLQ drained")
				w.appendReel(ReelEntry{
					Seq:         w.seq,
					Tick:        w.tick,
					Op:          "drain:dlq",
					Wallet:      ev.Wallet,
					AmountCents: 0,
					Status:      ReelOK,
					DriftCents:  w.driftCents,
					Note:        fmt.Sprintf("Patch %s routed poison #%d to ledger:dlq ($0.00 drift)", pid, ev.Offset),
				})
				continue
			}

			// Valid event: replay cleanly in FIFO order with $0.00 drift!
			if ev.Op == "withdraw" {
				if w.walletBal[ev.Wallet] >= ev.AmountCents {
					w.walletBal[ev.Wallet] -= ev.AmountCents
					w.expectedCents -= ev.AmountCents
					w.actualCents -= ev.AmountCents
					w.postgresVaultCents -= ev.AmountCents
				}
			} else {
				w.walletBal[ev.Wallet] += ev.AmountCents
				w.expectedCents += ev.AmountCents
				w.actualCents += ev.AmountCents
				w.postgresVaultCents += ev.AmountCents
				if w.scenario == ScenarioSchrodingerAck || w.scenario == ScenarioCosmicMonday {
					w.stripeBilledCents += ev.AmountCents
				}
			}
			w.driftCents = w.actualCents - w.expectedCents
			w.processedCount++
			w.kafkaCommitted = maxInt64(w.kafkaCommitted, ev.Offset+1)
			w.kafkaCursor = maxInt64(w.kafkaCursor, ev.Offset+1)
			w.updateConveyorState(ev.Offset, ConveyorCommitted)

			w.addPacket("quarantine", "handler", PacketQuarantine, ev.AmountCents, ev.Wallet, false, false, fmt.Sprintf("FIFO #%d", ev.Offset))
			w.addPacket("handler", "postgres", PacketAck, ev.AmountCents, ev.Wallet, false, false, "settled")
			w.appendReel(ReelEntry{
				Seq:         w.seq,
				Tick:        w.tick,
				Op:          "drain:" + ev.Op,
				Wallet:      ev.Wallet,
				AmountCents: ev.AmountCents,
				Status:      ReelOK,
				DriftCents:  w.driftCents,
				Note:        fmt.Sprintf("Epoch-fenced FIFO replay #%d via Patch %s ($0.00 drift)", ev.Offset, pid),
			})
		}
		delete(w.quarantineMap, wallet)
	}

	if w.driftCents == 0 {
		w.alarmActive = false
		w.driftReason = ""
	}
	w.saveCheckpoint()
	return w.Snapshot()
}

// ProvePatch executes Act II real `replay.Verify` against the cut `.kavach`
// capsule for patchID, returning an updated WorkerSnapshot with Gauntlet populated.
func (w *SimWorld) ProvePatch(patchID PatchId) (WorkerSnapshot, error) {
	// If the user enters Act II before triggering a fault in Act I, deterministically
	// synthesize the canonical incident capsule from the world's seeded traffic.
	if w.cutJournal == nil {
		w.cutCanonicalCapsule(w.defaultFailureKind())
	}
	res, err := runGauntlet(w.scenario, patchID, w.cutJournal)
	if err != nil {
		return w.Snapshot(), err
	}
	w.gauntlet = res
	return w.Snapshot(), nil
}

// Rewind restores exact world state at targetSeq from recorded checkpoints.
func (w *SimWorld) Rewind(targetSeq uint64) WorkerSnapshot {
	if len(w.checkpoints) == 0 {
		return w.Snapshot()
	}
	chosenIdx := 0
	for i, cp := range w.checkpoints {
		if cp.Seq <= targetSeq {
			chosenIdx = i
		} else {
			break
		}
	}
	cp := w.checkpoints[chosenIdx]
	w.restoreCheckpoint(cp)
	w.rewound = cp.Seq < w.maxSeq
	return w.Snapshot()
}

// ExportCapsuleBase64 returns base64-encoded real `.kavach` capsule bytes, or "".
func (w *SimWorld) ExportCapsuleBase64() string {
	return encodeCapsuleBase64(w.cutBytes)
}

// CutJournal returns the currently cut real journal.Journal (useful for tests/verification).
func (w *SimWorld) CutJournal() *journal.Journal {
	return w.cutJournal
}

// ============================================================================
// Internal Tick & Event Engine
// ============================================================================

func (w *SimWorld) stepOneTick() {
	w.tick++
	w.tickSinceEvent++

	// Advance and prune animated wire packets.
	nextPkts := w.packets[:0]
	for _, p := range w.packets {
		step := 0.24
		if p.Dropped || p.BlockedByArmor {
			step = 0.16
		}
		p.Progress += step
		if p.Progress < 1.0 {
			nextPkts = append(nextPkts, p)
		}
	}
	w.packets = nextPkts

	// Decay active faults.
	nextFaults := w.activeFaults[:0]
	redisStillLoading := false
	for _, f := range w.activeFaults {
		f.TTLTicks--
		if f.TTLTicks > 0 {
			nextFaults = append(nextFaults, f)
			if f.Kind == FaultFreezeRedis {
				redisStillLoading = true
			}
		}
	}
	w.activeFaults = nextFaults
	if !redisStillLoading && w.redisState == RedisLoading {
		w.redisState = RedisOK
	}

	cadence := 4
	if w.scenario == ScenarioCosmicMonday {
		cadence = 3
	}
	if w.tickSinceEvent < cadence {
		return
	}
	w.tickSinceEvent = 0

	// Scenario 5 (COSMIC MONDAY) automatically unleashes rotating chaos faults!
	var autoFault FaultKind
	if w.scenario == ScenarioCosmicMonday {
		w.stormCounter++
		if w.stormCounter%3 == 0 {
			stormKinds := []FaultKind{FaultSnipAck, FaultFreezeRedis, FaultTwinBurst, FaultClockWarp, FaultPoisonNull}
			autoFault = stormKinds[w.rng.Intn(len(stormKinds))]
			ttl, label := faultVisualMeta(autoFault)
			w.upsertActiveFault(ActiveFault{Kind: autoFault, TTLTicks: ttl, Label: "STORM: " + label})
			if autoFault == FaultFreezeRedis {
				w.redisState = RedisLoading
			} else if autoFault == FaultClockWarp {
				w.clockOffsetSec += 13 * 3600
			}
		}
	}

	w.processEventStep(autoFault, "")
}

func (w *SimWorld) processEventStep(fault FaultKind, targetKey string) {
	w.seq++
	if w.seq > w.maxSeq {
		w.maxSeq = w.seq
	}

	off := w.nextOffset
	w.nextOffset++

	wallet := w.pickWallet(fault, targetKey)
	op := w.pickOp(fault)
	amt := w.pickAmount(fault, off)
	txID := fmt.Sprintf("tx_%d_%d", w.scenario, off)
	ts := deterministicVerifyNow.Add(time.Duration(w.seq)*time.Second + time.Duration(w.clockOffsetSec)*time.Second)

	// Keep conveyor window crisp: pop front queued preview or append new processing item.
	w.pushConveyorItem(ConveyorItem{
		Offset:      off,
		Seq:         w.seq,
		Op:          op,
		Wallet:      wallet,
		AmountCents: amt,
		State:       ConveyorProcessing,
	})
	w.addPacket("kafka", "handler", PacketReq, amt, wallet, false, false, fmt.Sprintf("#%d %s", off, op))

	// If this wallet is already quarantined while Live Armor is ON, hold dependent events in FIFO order!
	if w.armorEnabled && len(w.quarantineMap[wallet]) > 0 {
		w.holdInQuarantine(wallet, off, w.seq, op, amt, "wallet fenced (FIFO barrier)")
		w.updateConveyorState(off, ConveyorQuarantined)
		w.blockedCount++
		w.addPacket("handler", "quarantine", PacketQuarantine, amt, wallet, false, true, fmt.Sprintf("HELD #%d", off))
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          op,
			Wallet:      wallet,
			AmountCents: amt,
			Status:      ReelQuarantined,
			DriftCents:  w.driftCents,
			Note:        fmt.Sprintf("Held #%d in %s Quarantine Lane (FIFO)", off, wallet),
		})
		w.saveCheckpoint()
		return
	}

	// Handle active fault!
	if fault != "" {
		w.handleFaultStep(fault, off, txID, wallet, op, amt, ts)
		w.saveCheckpoint()
		return
	}

	// Healthy normal event path!
	w.seededTxns = append(w.seededTxns, seededTxn{
		Seq:         w.seq,
		Offset:      off,
		Op:          op,
		TxID:        txID,
		Wallet:      wallet,
		AmountCents: amt,
		Currency:    "USD",
		UnixNanos:   ts.UnixNano(),
	})
	if len(w.seededTxns) > 24 {
		w.seededTxns = w.seededTxns[len(w.seededTxns)-24:]
	}

	// Execute real PartitionLedger Poll + Commit for healthy Kafka steps!
	rec := &KafkaRecord{
		Topic:     "events",
		Partition: 0,
		Offset:    off,
		Value:     mustJSON(s3Payload{TransactionID: txID, Wallet: wallet, Amount: amt}),
	}
	yielded := w.ledger.FilterForPoll([]*KafkaRecord{rec})
	if len(yielded) > 0 {
		w.ledger.CommitRecords(yielded...)
	}
	if st, ok := w.ledger.State("events", 0); ok {
		w.kafkaCursor = st.FetchCursor
		if st.HasCommitted {
			w.kafkaCommitted = st.CommittedOffset
		}
	} else {
		w.kafkaCursor = off + 1
		w.kafkaCommitted = off + 1
	}

	if op == "withdraw" {
		if w.walletBal[wallet] >= amt {
			w.walletBal[wallet] -= amt
			w.expectedCents -= amt
			w.actualCents -= amt
			w.postgresVaultCents -= amt
		}
		w.addPacket("handler", "postgres", PacketReq, amt, wallet, false, false, "SELECT/UPDATE")
		w.addPacket("postgres", "handler", PacketAck, amt, wallet, false, false, "OK")
	} else {
		w.walletBal[wallet] += amt
		w.expectedCents += amt
		w.actualCents += amt
		w.postgresVaultCents += amt
		if w.scenario == ScenarioSchrodingerAck || w.scenario == ScenarioCosmicMonday {
			w.stripeBilledCents += amt
			w.addPacket("handler", "stripe", PacketReq, amt, wallet, false, false, "POST /charges")
			w.addPacket("stripe", "handler", PacketAck, amt, wallet, false, false, "200 OK")
		}
		if w.scenario == ScenarioOffsetVanishes || w.scenario == ScenarioCosmicMonday {
			w.addPacket("handler", "redis", PacketReq, amt, wallet, false, false, "ZADD")
			w.addPacket("redis", "handler", PacketAck, amt, wallet, false, false, "OK")
		}
		w.addPacket("handler", "postgres", PacketReq, amt, wallet, false, false, "UPSERT")
	}

	w.processedCount++
	w.updateConveyorState(off, ConveyorCommitted)
	w.addPacket("handler", "reel", PacketRecord, amt, wallet, false, false, fmt.Sprintf("seq %d", w.seq))
	w.appendReel(ReelEntry{
		Seq:         w.seq,
		Tick:        w.tick,
		Op:          op,
		Wallet:      wallet,
		AmountCents: amt,
		Status:      ReelOK,
		DriftCents:  w.driftCents,
	})
	w.saveCheckpoint()
}

func (w *SimWorld) handleFaultStep(fault FaultKind, off int64, txID, wallet, op string, amt int64, ts time.Time) {
	// If Live Armor is ON, the mechanical shutter fences corrupt writes with $0.00 drift!
	if w.armorEnabled {
		reason := armorReasonForFault(fault)
		w.blockedCount++
		w.holdInQuarantine(wallet, off, w.seq, op, amt, reason)
		w.updateConveyorState(off, ConveyorQuarantined)

		targetNode := dependencyForFault(fault)
		w.addPacket("handler", targetNode, PacketErr, amt, wallet, false, true, "SHUTTER BLOCK")
		w.addPacket("handler", "quarantine", PacketQuarantine, amt, wallet, false, true, fmt.Sprintf("FENCED %s", wallet))
		w.addPacket("handler", "reel", PacketRecord, amt, wallet, false, false, "ARMOR CUT")

		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          op,
			Wallet:      wallet,
			AmountCents: amt,
			Status:      ReelQuarantined,
			DriftCents:  w.driftCents, // $0.00 drift preserved!
			Note:        fmt.Sprintf("Live Armor fenced %s (%s) -> $0.00 drift", wallet, reason),
		})
		// Still cut a real `.kavach` capsule so the player can enter Act II even with Armor ON!
		w.cutCanonicalCapsule(fault)
		return
	}

	// Live Armor is OFF: let the real unguarded bug fire!
	w.alarmActive = true
	switch fault {
	case FaultPoisonNull:
		// Scenario 1 bug: unguarded *ev.Amount dereference panics mid-batch!
		w.updateConveyorState(off, ConveyorPoison)
		w.kafkaCursor = off + 1
		// Batch wedge: $120.00 expected deposit stalled / crashed mid-batch.
		wedge := int64(12000)
		w.expectedCents += wedge
		w.driftCents = w.actualCents - w.expectedCents
		w.driftReason = fmt.Sprintf("PANIC @seq %d: nil pointer dereference (amount: null)", w.seq)
		w.addPacket("kafka", "handler", PacketErr, 0, wallet, true, false, "amount: null")
		w.addPacket("handler", "reel", PacketRecord, 0, wallet, false, false, "KVRING02 CUT")
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          "poison_null",
			Wallet:      wallet,
			AmountCents: 0,
			Status:      ReelViolated,
			DriftCents:  w.driftCents,
			Note:        "PANIC: nil pointer dereference: missing amount",
		})
		w.cutCanonicalCapsule(FaultPoisonNull)

	case FaultSnipAck:
		// Scenario 2 bug: Stripe commits $250, ACK wire severed, retry mints fresh UUID -> DOUBLE CHARGE +$250!
		charge := int64(25000)
		w.expectedCents += charge
		w.actualCents += charge * 2 // double-charged!
		w.stripeBilledCents += charge * 2
		w.postgresVaultCents += charge
		w.driftCents = w.actualCents - w.expectedCents
		w.driftReason = fmt.Sprintf("DOUBLE CHARGED +$%.2f (ambiguous_double_effect)", float64(w.driftCents)/100.0)
		w.kafkaCommitted = off + 1
		w.kafkaCursor = off + 1
		w.updateConveyorState(off, ConveyorFailed)

		w.addPacket("handler", "stripe", PacketReq, charge, wallet, false, false, "POST /charges #1")
		w.addPacket("stripe", "handler", PacketAck, charge, wallet, true, false, "✂️ ACK SNIPPED")
		w.addPacket("handler", "stripe", PacketCoin, charge, wallet, false, false, "+$250 DUP CHARGE")
		w.addPacket("handler", "reel", PacketRecord, charge, wallet, false, false, "KVRING02 CUT")
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          "charge",
			Wallet:      wallet,
			AmountCents: charge,
			Status:      ReelViolated,
			DriftCents:  w.driftCents,
			Note:        "ACK snipped post-commit -> retry minted fresh UUID (+$250.00)",
		})
		w.cutCanonicalCapsule(FaultSnipAck)

	case FaultFreezeRedis:
		// Scenario 3 bug (lago#894): Real PartitionLedger eager FetchCursor advances past failed offset #11,
		// next offset #12 commits past it -> $190 vanishes!
		lostAmt := int64(19000)
		lostOff := off
		nextOff := off + 1
		w.nextOffset++ // consume nextOff in the same skipped-offset sequence

		recLost := &KafkaRecord{Topic: "events", Partition: 0, Offset: lostOff, Value: mustJSON(s3Payload{TransactionID: txID, Wallet: wallet, Amount: lostAmt})}
		recNext := &KafkaRecord{Topic: "events", Partition: 0, Offset: nextOff, Value: mustJSON(s3Payload{TransactionID: fmt.Sprintf("tx_%d_%d", w.scenario, nextOff), Wallet: "wallet_05", Amount: 4500})}

		// Eagerly advance FetchCursor past lostOff WITHOUT pausing or rewinding!
		_ = w.ledger.FilterForPoll([]*KafkaRecord{recLost})
		// Next poll fetches nextOff and commits nextOff -> CommittedOffset jumps past lostOff!
		_ = w.ledger.FilterForPoll([]*KafkaRecord{recNext})
		w.ledger.CommitRecords(recNext)
		if st, ok := w.ledger.State("events", 0); ok {
			w.kafkaCursor = st.FetchCursor
			w.kafkaCommitted = st.CommittedOffset
		}

		w.expectedCents += lostAmt + 4500
		w.actualCents += 4500 // lostAmt ($190) vanished!
		w.postgresVaultCents += 4500
		w.driftCents = w.actualCents - w.expectedCents
		w.driftReason = fmt.Sprintf("OFFSET #%d DROPPED -$%.2f (offset_safety violated)", lostOff, float64(-w.driftCents)/100.0)
		w.updateConveyorState(lostOff, ConveyorDropped)
		w.pushConveyorItem(ConveyorItem{
			Offset:      nextOff,
			Seq:         w.seq,
			Op:          "enrich",
			Wallet:      "wallet_05",
			AmountCents: 4500,
			State:       ConveyorCommitted,
		})

		w.addPacket("handler", "redis", PacketErr, lostAmt, wallet, true, false, "ERR LOADING")
		w.addPacket("handler", "reel", PacketRecord, lostAmt, wallet, false, false, "OFFSET SKIPPED")
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          "enrich",
			Wallet:      wallet,
			AmountCents: lostAmt,
			Status:      ReelViolated,
			DriftCents:  w.driftCents,
			Note:        fmt.Sprintf("Redis LOADING skipped #%d; #%d committed %d (-$190.00)", lostOff, nextOff, w.kafkaCommitted),
		})
		w.cutCanonicalCapsule(FaultFreezeRedis)

	case FaultTwinBurst:
		// Scenario 4 bug: Twin $80 withdrawals race a $100 wallet -> -$60 overdraft + REAL Elle G2 + REAL Linearizable witness!
		debit := int64(8000)
		bal := w.walletBal[wallet]
		if bal <= 0 || bal > 10000 {
			bal = 10000 // reset hero wallet to $100.00 for clean twin $80 demo
		}
		overdraft := (debit * 2) - bal // $160 - $100 = $60 (6000 cents)
		if overdraft <= 0 {
			overdraft = 6000
		}
		w.walletBal[wallet] = bal - (debit * 2) // -$60.00!
		w.expectedCents -= bal                  // at most $100 legally withdrawable
		w.actualCents -= debit * 2              // $160 actually drained!
		w.postgresVaultCents -= debit * 2
		w.driftCents = w.actualCents - w.expectedCents
		w.driftReason = fmt.Sprintf("TWIN OVERDRAFT -$%.2f (Elle G2 rw⇄rw cycle)", float64(-w.driftCents)/100.0)
		w.kafkaCommitted = off + 1
		w.kafkaCursor = off + 1
		w.updateConveyorState(off, ConveyorFailed)

		w.addPacket("handler", "postgres", PacketReq, debit, wallet, false, false, "T1 Withdraw $80")
		w.addPacket("handler", "postgres", PacketErr, debit, wallet, true, false, "T2 rw⇄rw -$60")
		w.addPacket("handler", "reel", PacketRecord, debit, wallet, false, false, "ELLE G2 CUT")
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          "twin_withdraw",
			Wallet:      wallet,
			AmountCents: debit,
			Status:      ReelViolated,
			DriftCents:  w.driftCents,
			Note:        fmt.Sprintf("Twin $80 on $100 %s -> -$60.00 overdraft (Elle G2)", wallet),
		})
		w.cutCanonicalCapsule(FaultTwinBurst)

	case FaultClockWarp:
		// +13h clock jump: TTL expiry window drift!
		expiredAmt := int64(7500)
		w.expectedCents += expiredAmt
		w.driftCents = w.actualCents - w.expectedCents
		w.driftReason = fmt.Sprintf("+13h CLOCK WARP: auth window expired (-$%.2f)", float64(-w.driftCents)/100.0)
		w.kafkaCommitted = off + 1
		w.kafkaCursor = off + 1
		w.updateConveyorState(off, ConveyorFailed)
		w.addPacket("handler", "redis", PacketErr, expiredAmt, wallet, true, false, "+13h TTL EXPIRY")
		w.addPacket("handler", "reel", PacketRecord, expiredAmt, wallet, false, false, "CLOCK SKEW CUT")
		w.appendReel(ReelEntry{
			Seq:         w.seq,
			Tick:        w.tick,
			Op:          "clock_warp",
			Wallet:      wallet,
			AmountCents: expiredAmt,
			Status:      ReelFault,
			DriftCents:  w.driftCents,
			Note:        "+13h clock skew triggered premature TTL expiry",
		})
		if w.cutJournal == nil {
			w.cutCanonicalCapsule(w.defaultFailureKind())
		}
	}
}

// cutCanonicalCapsule builds a 100% genuine `.kavach` journal.Journal from the
// world's seeded transactions, serializes it via journal.NewWriter (zstd), runs
// real replay/Elle/Linearizable checks, and stores it in w.capsuleCut & w.cutBytes.
func (w *SimWorld) cutCanonicalCapsule(triggerFault FaultKind) {
	j, verdict, failKind, detail, causalSeqs, elleCycle, linWitness := w.buildScenarioJournal(triggerFault)
	rawBytes, err := serializeJournal(j)
	if err != nil {
		return
	}
	w.cutJournal = j
	w.cutBytes = rawBytes
	w.capsuleCut = &CapsuleCut{
		Bytes:               len(rawBytes),
		Records:             len(j.Records),
		Verdict:             verdict,
		FailureKind:         failKind,
		Detail:              detail,
		CausalSeqs:          causalSeqs,
		ElleCycle:           elleCycle,
		LinearizableWitness: linWitness,
	}
}

// buildScenarioJournal constructs a real Kavach 0.2 journal.Journal using the
// world's seeded transactions so Act II replay.Verify executes 100% real verification.
func (w *SimWorld) buildScenarioJournal(triggerFault FaultKind) (
	j *journal.Journal,
	verdict string,
	failKind string,
	detail string,
	causalSeqs []uint64,
	elleCycle string,
	linWitness string,
) {
	baseTime := deterministicVerifyNow.Add(-10 * time.Minute)
	serviceName := fmt.Sprintf("sim-scenario-%d", w.scenario)
	j = &journal.Journal{
		Header: journal.Header{
			Major: journal.Major,
			Minor: journal.Minor,
			Meta: journal.Meta{
				Service:     serviceName,
				Start:       journal.StartGenesis,
				Compression: journal.CompressionZstd,
				RecordedAt:  deterministicVerifyNow.Format(time.RFC3339),
			},
		},
	}

	var seq uint64
	add := func(r journal.Record) uint64 {
		r.Seq = seq
		seq++
		j.Records = append(j.Records, r)
		return r.Seq
	}
	// Mandatory genesis environment record at seq 0 (FlagCritical).
	add(journal.Record{
		Type:  journal.TypeEnvironment,
		Flags: journal.FlagCritical,
		Facts: []journal.Fact{
			{Key: "scenario", Form: journal.FactValue, Value: []byte(fmt.Sprintf("%d", w.scenario))},
			{Key: "seed", Form: journal.FactValue, Value: []byte(w.seedStr)},
		},
	})

	switch w.scenario {
	case ScenarioPrimeTime:
		ops := []string{"deposit", "transfer", "refund", "payout"}
		bals := map[string]int64{}
		for i, op := range ops {
			off := int64(100 + i)
			wallet := fmt.Sprintf("wallet_%02d", (int(w.seedU64)+i)%12+1)
			amt := int64(1500 + ((int(w.seedU64)+i*7)%6)*1000)
			txID := fmt.Sprintf("tx_s1_%d_%d", w.seedU64%1000, off)
			inData := mustJSON(map[string]any{
				"op":       op,
				"tx_id":    txID,
				"wallet":   wallet,
				"amount":   amt,
				"currency": "USD",
				"offset":   off,
			})
			add(journal.Record{Type: journal.TypeInput, Source: "kafka:wallet-events", Position: fmt.Sprintf("0:%d", off), Data: inData})
			add(journal.Record{Type: journal.TypeClock, UnixNanos: baseTime.Add(time.Duration(i) * time.Second).UnixNano()})
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "pg:select",
				Request:  []byte(fmt.Sprintf(`{"sql":"SELECT balance FROM wallets WHERE id = $1","wallet":%q}`, wallet)),
				Response: []byte(fmt.Sprintf(`{"balance":%d}`, bals[wallet])),
			})
			bals[wallet] += amt
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "ledger:credit",
				Data: []byte(fmt.Sprintf(`{"amount":%d,"balance":%d,"currency":"USD","op":%q,"tx_id":%q,"wallet":%q}`, amt, bals[wallet], op, txID, wallet)),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "kafka:commit",
				Data: []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, off, txID)),
			})
		}
		// Failing poison payload ("amount": null) on op="deposit".
		failOff := int64(104)
		failTx := fmt.Sprintf("tx_s1_%d_poison", w.seedU64%1000)
		inSeq := add(journal.Record{
			Type:     journal.TypeInput,
			Source:   "kafka:wallet-events",
			Position: fmt.Sprintf("0:%d", failOff),
			Data:     []byte(fmt.Sprintf(`{"op":"deposit","tx_id":%q,"wallet":"wallet_42","amount":null,"currency":"USD","offset":%d}`, failTx, failOff)),
		})
		add(journal.Record{Type: journal.TypeClock, UnixNanos: baseTime.Add(10 * time.Second).UnixNano()})
		add(journal.Record{
			Type:    journal.TypeMarker,
			Kind:    journal.MarkerPanic,
			Message: "nil pointer dereference: missing amount",
		})
		verdict = fmt.Sprintf("still_failing@%d", inSeq)
		failKind = "panic"
		detail = "panic: nil pointer dereference: missing amount"
		causalSeqs = []uint64{inSeq}

	case ScenarioSchrodingerAck:
		// 3 healthy charge steps calling Stripe http:POST /v1/charges so replay.Verify
		// automatically runs real schrodinger_pre_commit + schrodinger_post_commit + gateway_fault variants fast!
		prng := NewSplitMix64(w.seedU64 ^ 0x2222)
		for i := 0; i < 3; i++ {
			off := int64(100 + i)
			wallet := fmt.Sprintf("wallet_%02d", (int(w.seedU64)+i)%12+1)
			amt := int64(25000)
			if i%2 == 1 {
				amt = int64(5000 + (i * 2500))
			}
			txID := fmt.Sprintf("tx_s2_%d_%d", w.seedU64%1000, off)
			inSeq := add(journal.Record{
				Type:     journal.TypeInput,
				Source:   "kafka:charge-requests",
				Position: fmt.Sprintf("0:%d", off),
				Data:     mustJSON(s2Event{Op: "charge", TxID: txID, Wallet: wallet, Amount: amt, Offset: off}),
			})
			add(journal.Record{Type: journal.TypeClock, UnixNanos: baseTime.Add(time.Duration(i) * time.Second).UnixNano()})
			var rnd [8]byte
			prng.FillBytes(rnd[:])
			add(journal.Record{Type: journal.TypeRand, Data: append([]byte(nil), rnd[:]...)})
			idemKey := "idem-" + txID
			reqBytes := []byte(fmt.Sprintf(`{"body":{"amount":%d,"tx_id":%q,"wallet":%q},"headers":{"Idempotency-Key":%q},"method":"POST","url":"/v1/charges"}`, amt, txID, wallet, idemKey))
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "http:POST /v1/charges",
				Request:  reqBytes,
				Response: []byte(fmt.Sprintf(`{"id":"ch_%s","status":"succeeded"}`, txID)),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "ledger:charge_recorded",
				Data: []byte(fmt.Sprintf(`{"amount":%d,"tx_id":%q,"wallet":%q}`, amt, txID, wallet)),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "kafka:commit",
				Data: []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, off, txID)),
			})
			if i == 0 {
				causalSeqs = []uint64{inSeq}
			}
		}
		verdict = fmt.Sprintf("%s@%d", replay.StatusAmbiguousDoubleEffect, causalSeqs[0])
		failKind = string(replay.StatusAmbiguousDoubleEffect)
		detail = "Stripe ACK snipped post-commit: retry rotated Idempotency-Key and double-charged +$250.00"

	case ScenarioOffsetVanishes:
		// 2 healthy kafka-batch:events steps (offsets 10-11 where #11=$190, and 12-13)
		// matching lago#894 so replay.Verify runs real batch_commit_advance + StrictEffectOrder blazing fast!
		batches := []struct {
			recs []struct {
				Offset  int64
				Payload s3Payload
			}
		}{
			{recs: []struct {
				Offset  int64
				Payload s3Payload
			}{
				{10, s3Payload{TransactionID: fmt.Sprintf("tx_s3_%d_10", w.seedU64%1000), Wallet: "wallet_04", Amount: 5000}},
				{11, s3Payload{TransactionID: fmt.Sprintf("tx_s3_%d_11", w.seedU64%1000), Wallet: "wallet_42", Amount: 19000}},
			}},
			{recs: []struct {
				Offset  int64
				Payload s3Payload
			}{
				{12, s3Payload{TransactionID: fmt.Sprintf("tx_s3_%d_12", w.seedU64%1000), Wallet: "wallet_05", Amount: 8000}},
				{13, s3Payload{TransactionID: fmt.Sprintf("tx_s3_%d_13", w.seedU64%1000), Wallet: "wallet_06", Amount: 3500}},
			}},
		}

		for bi, b := range batches {
			offs := make([]int64, len(b.recs))
			for i, r := range b.recs {
				offs[i] = r.Offset
			}
			inSeq := add(journal.Record{
				Type:     journal.TypeInput,
				Source:   "kafka-batch:events",
				Position: FormatBatchPosition(0, offs),
				Data:     encodeS3Batch(b.recs),
			})
			if bi == 0 {
				causalSeqs = []uint64{inSeq}
			}
			for _, r := range b.recs {
				add(journal.Record{
					Type:     journal.TypeGateway,
					Flags:    journal.FlagCritical,
					Gateway:  "pg:select",
					Request:  []byte(fmt.Sprintf(`{"sql":"SELECT id FROM subscriptions WHERE wallet = $1","wallet":%q}`, r.Payload.Wallet)),
					Response: []byte(`{"id":"sub_1"}`),
				})
				add(journal.Record{
					Type: journal.TypeOutput,
					Sink: "kafka:events_enriched",
					Data: []byte(fmt.Sprintf(`{"amount":%d,"offset":%d,"transaction_id":%q,"wallet":%q}`, r.Payload.Amount, r.Offset, r.Payload.TransactionID, r.Payload.Wallet)),
				})
				add(journal.Record{
					Type:     journal.TypeGateway,
					Flags:    journal.FlagCritical,
					Gateway:  "redis:zadd",
					Request:  []byte(fmt.Sprintf(`{"args":["subscription_refreshed_v2",%d,%q],"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":%q}`, r.Payload.Amount, r.Payload.TransactionID, r.Payload.TransactionID)),
					Response: []byte(`1`),
				})
			}
			nextOff := offs[len(offs)-1] + 1
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "kafka:commit",
				Request:  []byte(fmt.Sprintf(`{"committed_offset":%d,"partition":0,"topic":"events"}`, nextOff)),
				Response: []byte(`{"ok":true}`),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: SinkKafkaCommit,
				Data: mustJSON(CommitEmission{
					Topic:           "events",
					Partition:       0,
					CommittedOffset: nextOff,
					RecordOffsets:   offs,
				}),
			})
		}
		if len(causalSeqs) == 0 {
			causalSeqs = []uint64{1}
		}
		verdict = fmt.Sprintf("invariant_violated(no_skipped_uncommitted_offset)@%d", causalSeqs[0])
		failKind = "offset_safety"
		detail = "Redis LOADING skipped offset #11 ($190.00) without rewinding PartitionLedger.FetchCursor"

	case ScenarioTwinWithdrawal:
		// 4 healthy withdrawal steps across 2 wallets ($100 each) where step 1 withdraws $80 -> $20
		// and step 2 requests $80 (rejected at $20). Under replay.Verify(IncludeStaleReads: true),
		// Kavach injects Step 1's stale pg:select ($100@v1) into Step 2 -> triggering real overdraft,
		// real CheckElleListAppend G2 cycle, and real CheckLinearizable stale-read witness!
		stepsDef := []struct {
			wallet   string
			amount   int64
			selBal   int64
			selVer   int64
			approved bool
			afterBal int64
			afterVer int64
		}{
			{"wallet_42", 8000, 10000, 1, true, 2000, 2},
			{"wallet_42", 8000, 2000, 2, false, 2000, 2},
			{"wallet_07", 8000, 10000, 1, true, 2000, 2},
			{"wallet_07", 8000, 2000, 2, false, 2000, 2},
		}
		for i, sd := range stepsDef {
			off := int64(200 + i)
			txID := fmt.Sprintf("tx_s4_%d_%d", w.seedU64%1000, off)
			inSeq := add(journal.Record{
				Type:     journal.TypeInput,
				Source:   "kafka:withdrawals",
				Position: fmt.Sprintf("0:%d", off),
				Data:     mustJSON(s4Event{Op: "withdraw", TxID: txID, Wallet: sd.wallet, Amount: sd.amount, Offset: off}),
			})
			if i == 1 {
				causalSeqs = []uint64{inSeq}
			}
			add(journal.Record{Type: journal.TypeClock, UnixNanos: baseTime.Add(time.Duration(i) * time.Second).UnixNano()})
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "pg:select",
				Request:  []byte(fmt.Sprintf(`{"sql":"SELECT balance, version FROM wallets WHERE id = $1","wallet":%q}`, sd.wallet)),
				Response: []byte(fmt.Sprintf(`{"balance":%d,"version":%d}`, sd.selBal, sd.selVer)),
			})
			if sd.approved {
				add(journal.Record{
					Type: journal.TypeOutput,
					Sink: "ledger:withdraw",
					Data: []byte(fmt.Sprintf(`{"amount":%d,"balance":%d,"tx_id":%q,"version":%d,"wallet":%q}`, sd.amount, sd.afterBal, txID, sd.afterVer, sd.wallet)),
				})
			} else {
				add(journal.Record{
					Type: journal.TypeOutput,
					Sink: "ledger:rejected",
					Data: []byte(fmt.Sprintf(`{"amount":%d,"balance":%d,"reason":"insufficient_funds","tx_id":%q,"wallet":%q}`, sd.amount, sd.selBal, txID, sd.wallet)),
				})
			}
		}
		// Run REAL CheckElleListAppend & CheckLinearizable to populate exact witnesses!
		elleCycle, linWitness = runScenario4HistoryCheckers("wallet_42", 10000, 8000)
		if len(causalSeqs) == 0 {
			causalSeqs = []uint64{1}
		}
		verdict = fmt.Sprintf("invariant_violated(elle_g2_serializable)@%d", causalSeqs[0])
		failKind = "elle_g2"
		detail = "Twin $80 withdrawal on $100 wallet_42 overdrafted to -$60.00 (G2 rw⇄rw write skew)"

	case ScenarioCosmicMonday:
		// 3 multi-dependency Black-Friday storm steps (Stripe POST + Redis ZADD + ledger:settled)
		// exercising real Schrödinger post-commit + Redis gateway fault + anti_lobotomy fast!
		prng := NewSplitMix64(w.seedU64 ^ 0x5555)
		for i := 0; i < 3; i++ {
			off := int64(300 + i)
			wallet := fmt.Sprintf("wallet_%02d", (int(w.seedU64)+i*3)%12+1)
			amt := int64(15000 + (i%3)*5000)
			txID := fmt.Sprintf("tx_s5_%d_%d", w.seedU64%1000, off)
			inSeq := add(journal.Record{
				Type:     journal.TypeInput,
				Source:   "kafka:cosmic-orders",
				Position: fmt.Sprintf("0:%d", off),
				Data:     mustJSON(s5Event{Op: "order", TxID: txID, Wallet: wallet, Amount: &amt, Offset: off}),
			})
			if i == 0 {
				causalSeqs = []uint64{inSeq}
			}
			add(journal.Record{Type: journal.TypeClock, UnixNanos: baseTime.Add(time.Duration(i) * time.Second).UnixNano()})
			var rnd [8]byte
			prng.FillBytes(rnd[:])
			add(journal.Record{Type: journal.TypeRand, Data: append([]byte(nil), rnd[:]...)})
			idemKey := "idem-" + txID
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "http:POST /v1/charges",
				Request:  []byte(fmt.Sprintf(`{"body":{"amount":%d,"tx_id":%q,"wallet":%q},"headers":{"Idempotency-Key":%q},"method":"POST","url":"/v1/charges"}`, amt, txID, wallet, idemKey)),
				Response: []byte(fmt.Sprintf(`{"id":"ch_%s","status":"succeeded"}`, txID)),
			})
			add(journal.Record{
				Type:     journal.TypeGateway,
				Flags:    journal.FlagCritical,
				Gateway:  "redis:zadd",
				Request:  []byte(fmt.Sprintf(`{"cmd":"ZADD","key":"cosmic_rollup","tx_id":%q,"wallet":%q}`, txID, wallet)),
				Response: []byte(`1`),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "ledger:settled",
				Data: []byte(fmt.Sprintf(`{"amount":%d,"tx_id":%q,"wallet":%q}`, amt, txID, wallet)),
			})
			add(journal.Record{
				Type: journal.TypeOutput,
				Sink: "kafka:commit",
				Data: []byte(fmt.Sprintf(`{"offset":%d,"tx_id":%q}`, off, txID)),
			})
		}
		if len(causalSeqs) == 0 {
			causalSeqs = []uint64{1}
		}
		verdict = fmt.Sprintf("%s@%d", replay.StatusAmbiguousDoubleEffect, causalSeqs[0])
		failKind = triggerFault
		if failKind == "" {
			failKind = "storm_chaos"
		}
		detail = "Black-Friday multi-fault storm cut KVRING02 capsule across Stripe, Redis, and Kafka"
	}

	_ = base64.StdEncoding // keep import tidy if needed
	return j, verdict, failKind, detail, causalSeqs, elleCycle, linWitness
}

// ============================================================================
// Helper Methods (Snapshots, Quarantine, Conveyor, Packets, Deterministic Traffic)
// ============================================================================

func (w *SimWorld) defaultFailureKind() FaultKind {
	switch w.scenario {
	case ScenarioPrimeTime:
		return FaultPoisonNull
	case ScenarioSchrodingerAck:
		return FaultSnipAck
	case ScenarioOffsetVanishes:
		return FaultFreezeRedis
	case ScenarioTwinWithdrawal:
		return FaultTwinBurst
	default:
		return FaultSnipAck
	}
}

func (w *SimWorld) pickWallet(fault FaultKind, targetKey string) string {
	if strings.HasPrefix(targetKey, "wallet_") {
		return targetKey
	}
	if fault != "" {
		// Hero wallet_42 makes Quarantine Lane & Twin $80 stories crystal clear!
		if fault == FaultTwinBurst || fault == FaultPoisonNull || w.scenario == ScenarioOffsetVanishes {
			return "wallet_42"
		}
		if w.rng.Intn(2) == 0 {
			return "wallet_42"
		}
	}
	return fmt.Sprintf("wallet_%02d", w.rng.Intn(24)+1)
}

func (w *SimWorld) pickOp(fault FaultKind) string {
	switch fault {
	case FaultPoisonNull:
		return "deposit"
	case FaultSnipAck:
		return "charge"
	case FaultFreezeRedis:
		return "enrich"
	case FaultTwinBurst:
		return "withdraw"
	case FaultClockWarp:
		return "settle"
	}
	switch w.scenario {
	case ScenarioPrimeTime:
		ops := []string{"deposit", "transfer", "refund", "payout"}
		return ops[w.rng.Intn(len(ops))]
	case ScenarioSchrodingerAck:
		return "charge"
	case ScenarioOffsetVanishes:
		return "enrich"
	case ScenarioTwinWithdrawal:
		return "withdraw"
	default:
		ops := []string{"charge", "deposit", "enrich", "withdraw"}
		return ops[w.rng.Intn(len(ops))]
	}
}

func (w *SimWorld) pickAmount(fault FaultKind, off int64) int64 {
	switch fault {
	case FaultPoisonNull:
		return 0
	case FaultSnipAck:
		return 25000 // $250.00
	case FaultFreezeRedis:
		return 19000 // $190.00
	case FaultTwinBurst:
		return 8000 // $80.00
	}
	if w.scenario == ScenarioOffsetVanishes && off == 11 {
		return 19000 // hero offset #11 carries $190.00
	}
	if w.scenario == ScenarioTwinWithdrawal {
		return int64(1000 + w.rng.Intn(4)*1000) // $10..$40 normal withdrawals
	}
	return int64(1500 + w.rng.Intn(18)*500) // $15..$100
}

func (w *SimWorld) previewOp(i int) string {
	switch w.scenario {
	case ScenarioPrimeTime:
		ops := []string{"deposit", "transfer", "refund"}
		return ops[i%len(ops)]
	case ScenarioSchrodingerAck:
		return "charge"
	case ScenarioOffsetVanishes:
		return "enrich"
	case ScenarioTwinWithdrawal:
		return "withdraw"
	default:
		return "order"
	}
}

func (w *SimWorld) previewWallet(i int) string {
	return fmt.Sprintf("wallet_%02d", ((int(w.seedU64)+i*5)%24)+1)
}

func (w *SimWorld) previewAmount(off int64, i int) int64 {
	if w.scenario == ScenarioOffsetVanishes && off == 11 {
		return 19000
	}
	return int64(2500 + (i+1)*1500)
}

func (w *SimWorld) pushConveyorItem(item ConveyorItem) {
	// Replace matching queued preview offset if present.
	for i := range w.conveyor {
		if w.conveyor[i].Offset == item.Offset {
			w.conveyor[i] = item
			w.ensureQueuedTail()
			w.trimConveyor()
			return
		}
	}
	w.conveyor = append(w.conveyor, item)
	w.ensureQueuedTail()
	w.trimConveyor()
}

func (w *SimWorld) ensureQueuedTail() {
	queued := 0
	var maxOff int64 = w.nextOffset - 1
	for _, it := range w.conveyor {
		if it.State == ConveyorQueued {
			queued++
		}
		if it.Offset > maxOff {
			maxOff = it.Offset
		}
	}
	for queued < 3 {
		maxOff++
		w.conveyor = append(w.conveyor, ConveyorItem{
			Offset:      maxOff,
			Seq:         0,
			Op:          w.previewOp(int(maxOff)),
			Wallet:      w.previewWallet(int(maxOff)),
			AmountCents: w.previewAmount(maxOff, int(maxOff%4)),
			State:       ConveyorQueued,
		})
		queued++
	}
}

func (w *SimWorld) trimConveyor() {
	if len(w.conveyor) > maxConveyorItems {
		w.conveyor = w.conveyor[len(w.conveyor)-maxConveyorItems:]
	}
}

func (w *SimWorld) updateConveyorState(offset int64, state ConveyorState) {
	for i := range w.conveyor {
		if w.conveyor[i].Offset == offset {
			w.conveyor[i].State = state
			return
		}
	}
}

func (w *SimWorld) addPacket(from, to string, kind PacketKind, amt int64, wallet string, dropped, blocked bool, label string) {
	w.packets = append(w.packets, PacketVisual{
		ID:             w.nextPacketID,
		From:           from,
		To:             to,
		Progress:       0.05,
		Kind:           kind,
		AmountCents:    amt,
		Wallet:         wallet,
		Dropped:        dropped,
		BlockedByArmor: blocked,
		Label:          label,
	})
	w.nextPacketID++
	if len(w.packets) > 28 {
		w.packets = w.packets[len(w.packets)-28:]
	}
}

func (w *SimWorld) holdInQuarantine(wallet string, off int64, seq uint64, op string, amt int64, reason string) {
	w.quarantineMap[wallet] = append(w.quarantineMap[wallet], quarantinedEvent{
		Offset:      off,
		Seq:         seq,
		Op:          op,
		Wallet:      wallet,
		AmountCents: amt,
		Reason:      reason,
	})
}

func (w *SimWorld) sortedQuarantineList() []QuarantinedWallet {
	if len(w.quarantineMap) == 0 {
		return []QuarantinedWallet{}
	}
	wallets := make([]string, 0, len(w.quarantineMap))
	for k := range w.quarantineMap {
		wallets = append(wallets, k)
	}
	sort.Strings(wallets)

	out := make([]QuarantinedWallet, 0, len(wallets))
	for _, wallet := range wallets {
		evs := w.quarantineMap[wallet]
		offs := make([]int64, len(evs))
		var cents int64
		reason := ""
		for i, ev := range evs {
			offs[i] = ev.Offset
			cents += ev.AmountCents
			if reason == "" {
				reason = ev.Reason
			}
		}
		out = append(out, QuarantinedWallet{
			Wallet:    wallet,
			HeldCount: len(evs),
			HeldCents: cents,
			Offsets:   offs,
			Reason:    reason,
		})
	}
	return out
}

func (w *SimWorld) appendReel(e ReelEntry) {
	w.reel = append(w.reel, e)
	if len(w.reel) > maxReelEntries {
		w.reel = w.reel[len(w.reel)-maxReelEntries:]
	}
}

func (w *SimWorld) upsertActiveFault(af ActiveFault) {
	for i := range w.activeFaults {
		if w.activeFaults[i].Kind == af.Kind {
			w.activeFaults[i] = af
			return
		}
	}
	w.activeFaults = append(w.activeFaults, af)
}

func (w *SimWorld) saveCheckpoint() {
	qCopy := make(map[string][]quarantinedEvent, len(w.quarantineMap))
	for k, v := range w.quarantineMap {
		qCopy[k] = append([]quarantinedEvent(nil), v...)
	}
	bCopy := make(map[string]int64, len(w.walletBal))
	for k, v := range w.walletBal {
		bCopy[k] = v
	}
	var capCopy *CapsuleCut
	if w.capsuleCut != nil {
		cp := *w.capsuleCut
		cp.CausalSeqs = append([]uint64(nil), w.capsuleCut.CausalSeqs...)
		capCopy = &cp
	}
	cp := worldCheckpoint{
		Tick:               w.tick,
		Seq:                w.seq,
		TickSinceEvent:     w.tickSinceEvent,
		NextOffset:         w.nextOffset,
		NextPacketID:       w.nextPacketID,
		RNG:                w.rng.Clone(),
		Ledger:             w.ledger.Clone(),
		ArmorEnabled:       w.armorEnabled,
		ExpectedCents:      w.expectedCents,
		ActualCents:        w.actualCents,
		DriftCents:         w.driftCents,
		DriftReason:        w.driftReason,
		AlarmActive:        w.alarmActive,
		KafkaCommitted:     w.kafkaCommitted,
		KafkaCursor:        w.kafkaCursor,
		StripeBilledCents:  w.stripeBilledCents,
		PostgresVaultCents: w.postgresVaultCents,
		RedisState:         w.redisState,
		ClockOffsetSec:     w.clockOffsetSec,
		ProcessedCount:     w.processedCount,
		BlockedCount:       w.blockedCount,
		ActiveFaults:       append([]ActiveFault(nil), w.activeFaults...),
		Conveyor:           append([]ConveyorItem(nil), w.conveyor...),
		Packets:            append([]PacketVisual(nil), w.packets...),
		QuarantineMap:      qCopy,
		WalletBalances:     bCopy,
		Reel:               append([]ReelEntry(nil), w.reel...),
		SeededTxns:         append([]seededTxn(nil), w.seededTxns...),
		CapsuleCut:         capCopy,
		CutJournal:         w.cutJournal,
		CutBytes:           append([]byte(nil), w.cutBytes...),
		StormCounter:       w.stormCounter,
	}
	w.checkpoints = append(w.checkpoints, cp)
	if len(w.checkpoints) > maxRewindSnapshots {
		w.checkpoints = w.checkpoints[len(w.checkpoints)-maxRewindSnapshots:]
	}
}

func (w *SimWorld) restoreCheckpoint(cp worldCheckpoint) {
	w.tick = cp.Tick
	w.seq = cp.Seq
	w.tickSinceEvent = cp.TickSinceEvent
	w.nextOffset = cp.NextOffset
	w.nextPacketID = cp.NextPacketID
	w.rng = cp.RNG.Clone()
	w.ledger = cp.Ledger.Clone()
	w.expectedCents = cp.ExpectedCents
	w.actualCents = cp.ActualCents
	w.driftCents = cp.DriftCents
	w.driftReason = cp.DriftReason
	w.alarmActive = cp.AlarmActive
	w.kafkaCommitted = cp.KafkaCommitted
	w.kafkaCursor = cp.KafkaCursor
	w.stripeBilledCents = cp.StripeBilledCents
	w.postgresVaultCents = cp.PostgresVaultCents
	w.redisState = cp.RedisState
	w.clockOffsetSec = cp.ClockOffsetSec
	w.processedCount = cp.ProcessedCount
	w.blockedCount = cp.BlockedCount
	w.activeFaults = append([]ActiveFault{}, cp.ActiveFaults...)
	w.conveyor = append([]ConveyorItem{}, cp.Conveyor...)
	w.packets = append([]PacketVisual{}, cp.Packets...)
	w.quarantineMap = make(map[string][]quarantinedEvent, len(cp.QuarantineMap))
	for k, v := range cp.QuarantineMap {
		w.quarantineMap[k] = append([]quarantinedEvent(nil), v...)
	}
	w.walletBal = make(map[string]int64, len(cp.WalletBalances))
	for k, v := range cp.WalletBalances {
		w.walletBal[k] = v
	}
	w.reel = append([]ReelEntry{}, cp.Reel...)
	w.seededTxns = append([]seededTxn{}, cp.SeededTxns...)
	if cp.CapsuleCut != nil {
		c := *cp.CapsuleCut
		c.CausalSeqs = append([]uint64{}, cp.CapsuleCut.CausalSeqs...)
		w.capsuleCut = &c
	} else {
		w.capsuleCut = nil
	}
	w.cutJournal = cp.CutJournal
	w.cutBytes = append([]byte(nil), cp.CutBytes...)
	w.stormCounter = cp.StormCounter
}

func (w *SimWorld) truncateAfterSeq(seq uint64) {
	cut := len(w.checkpoints)
	for i, cp := range w.checkpoints {
		if cp.Seq > seq {
			cut = i
			break
		}
	}
	w.checkpoints = w.checkpoints[:cut]
}

func faultVisualMeta(kind FaultKind) (ttl int, label string) {
	switch kind {
	case FaultSnipAck:
		return 14, "✂️ SNIP STRIPE ACK"
	case FaultFreezeRedis:
		return 18, "❄️ REDIS LOADING"
	case FaultTwinBurst:
		return 14, "⚡ TWIN $80 BURST"
	case FaultClockWarp:
		return 16, "⏩ +13h CLOCK WARP"
	case FaultPoisonNull:
		return 14, "☠️ POISON amount:null"
	default:
		return 10, kind
	}
}

func armorReasonForFault(kind FaultKind) string {
	switch kind {
	case FaultSnipAck:
		return "ambiguous post-commit retry fenced"
	case FaultFreezeRedis:
		return "uncommitted offset skip fenced"
	case FaultTwinBurst:
		return "concurrent G2 overdraft fenced"
	case FaultClockWarp:
		return "+13h TTL skew fenced"
	case FaultPoisonNull:
		return "poison amount:null fenced"
	default:
		return "fault fenced"
	}
}

func dependencyForFault(kind FaultKind) string {
	switch kind {
	case FaultSnipAck:
		return "stripe"
	case FaultFreezeRedis, FaultClockWarp:
		return "redis"
	case FaultTwinBurst:
		return "postgres"
	default:
		return "postgres"
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
