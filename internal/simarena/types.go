package simarena

// ScenarioId identifies one of the 5 playable difficulty scenarios.
type ScenarioId = int

const (
	ScenarioPrimeTime      ScenarioId = 1 // 1 · EASY — Poison Payload
	ScenarioSchrodingerAck ScenarioId = 2 // 2 · MEDIUM — Ambiguous Commit
	ScenarioOffsetVanishes ScenarioId = 3 // 3 · HARD — lago#894 Skipped Offset
	ScenarioTwinWithdrawal ScenarioId = 4 // 4 · HARD — Elle G2 & Stale Read
	ScenarioCosmicMonday   ScenarioId = 5 // 5 · COSMIC — Black-Friday Chaos Storm
)

// FaultKind identifies an injectable pipeline chaos fault.
type FaultKind = string

const (
	FaultSnipAck     FaultKind = "snip_ack"
	FaultFreezeRedis FaultKind = "freeze_redis"
	FaultTwinBurst   FaultKind = "twin_burst"
	FaultClockWarp   FaultKind = "clock_warp"
	FaultPoisonNull  FaultKind = "poison_null"
)

// PatchId identifies a candidate AI patch in Act II / Quarantine drain.
type PatchId = string

const (
	PatchA PatchId = "A"
	PatchB PatchId = "B"
	PatchC PatchId = "C"
)

// RedisState represents the visual/runtime health of the Redis dependency.
type RedisState = string

const (
	RedisOK       RedisState = "ok"
	RedisLoading  RedisState = "loading"
	RedisDegraded RedisState = "degraded"
)

// ConveyorState represents an event block's state on the Kafka partition belt.
type ConveyorState = string

const (
	ConveyorQueued      ConveyorState = "queued"
	ConveyorProcessing  ConveyorState = "processing"
	ConveyorCommitted   ConveyorState = "committed"
	ConveyorDropped     ConveyorState = "dropped"
	ConveyorQuarantined ConveyorState = "quarantined"
	ConveyorPoison      ConveyorState = "poison"
	ConveyorFailed      ConveyorState = "failed"
)

// PacketKind represents the visual category of an in-flight wire packet.
type PacketKind = string

const (
	PacketReq        PacketKind = "req"
	PacketAck        PacketKind = "ack"
	PacketErr        PacketKind = "err"
	PacketCoin       PacketKind = "coin"
	PacketQuarantine PacketKind = "quarantine"
	PacketRecord     PacketKind = "record"
)

// ReelStatus represents a KVRING02 flight-reel entry status.
type ReelStatus = string

const (
	ReelOK          ReelStatus = "ok"
	ReelFault       ReelStatus = "fault"
	ReelQuarantined ReelStatus = "quarantined"
	ReelViolated    ReelStatus = "violated"
)

// GauntletLaneKind identifies the origin class of an Act II verification lane.
type GauntletLaneKind = string

const (
	LaneRecorded    GauntletLaneKind = "recorded"
	LaneVariant     GauntletLaneKind = "variant"
	LaneRegression  GauntletLaneKind = "regression"
	LaneEffectOrder GauntletLaneKind = "effect_order"
)

// ScenarioPatchMeta describes a selectable candidate patch for a scenario.
type ScenarioPatchMeta struct {
	ID           PatchId `json:"id"`
	Label        string  `json:"label"`
	Summary      string  `json:"summary"`
	CodeSnippet  string  `json:"codeSnippet"`
	ExpectedPass bool    `json:"expectedPass"`
}

// ScenarioMeta describes one scenario in the 1..5 difficulty ladder.
type ScenarioMeta struct {
	ID               ScenarioId          `json:"id"`
	Code             string              `json:"code"`
	Name             string              `json:"name"`
	Subtitle         string              `json:"subtitle"`
	Tagline          string              `json:"tagline"`
	RecommendedFault FaultKind           `json:"recommendedFault"`
	Patches          []ScenarioPatchMeta `json:"patches"`
}

// ActiveFault describes a currently armed or decaying fault on the pipeline.
type ActiveFault struct {
	Kind     FaultKind `json:"kind"`
	TTLTicks int       `json:"ttlTicks"`
	Label    string    `json:"label"`
}

// ConveyorItem represents one Kafka offset item on the animated partition belt.
type ConveyorItem struct {
	Offset      int64         `json:"offset"`
	Seq         uint64        `json:"seq"`
	Op          string        `json:"op"`
	Wallet      string        `json:"wallet"`
	AmountCents int64         `json:"amountCents"`
	State       ConveyorState `json:"state"`
}

// PacketVisual represents an animated packet traveling along a pipeline wire.
type PacketVisual struct {
	ID             int        `json:"id"`
	From           string     `json:"from"`
	To             string     `json:"to"`
	Progress       float64    `json:"progress"`
	Kind           PacketKind `json:"kind"`
	AmountCents    int64      `json:"amountCents,omitempty"`
	Wallet         string     `json:"wallet,omitempty"`
	Dropped        bool       `json:"dropped,omitempty"`
	BlockedByArmor bool       `json:"blockedByArmor,omitempty"`
	Label          string     `json:"label,omitempty"`
}

// QuarantinedWallet tracks held events for a wallet fenced by Live Armor.
type QuarantinedWallet struct {
	Wallet    string  `json:"wallet"`
	HeldCount int     `json:"heldCount"`
	HeldCents int64   `json:"heldCents"`
	Offsets   []int64 `json:"offsets"`
	Reason    string  `json:"reason"`
}

// ReelEntry is one frame on the KVRING02 flight-recorder scrub timeline.
type ReelEntry struct {
	Seq         uint64     `json:"seq"`
	Tick        int        `json:"tick"`
	Op          string     `json:"op"`
	Wallet      string     `json:"wallet"`
	AmountCents int64      `json:"amountCents"`
	Status      ReelStatus `json:"status"`
	DriftCents  int64      `json:"driftCents"`
	Note        string     `json:"note,omitempty"`
}

// CapsuleCut summarizes the real serialized `.kavach` capsule cut by KVRING02.
type CapsuleCut struct {
	Bytes               int      `json:"bytes"`
	Records             int      `json:"records"`
	Verdict             string   `json:"verdict"`
	FailureKind         string   `json:"failureKind"`
	Detail              string   `json:"detail"`
	CausalSeqs          []uint64 `json:"causalSeqs"`
	ElleCycle           string   `json:"elleCycle,omitempty"`
	LinearizableWitness string   `json:"linearizableWitness,omitempty"`
}

// GauntletLane represents a single verified timeline in the Act II multiverse grid.
type GauntletLane struct {
	ID         int              `json:"id"`
	Kind       GauntletLaneKind `json:"kind"`
	Mutation   string           `json:"mutation"`
	Passed     bool             `json:"passed"`
	Verdict    string           `json:"verdict"`
	Detail     string           `json:"detail,omitempty"`
	FailSeq    *uint64          `json:"failSeq,omitempty"`
	OldOutputs []string         `json:"oldOutputs,omitempty"`
	NewOutputs []string         `json:"newOutputs,omitempty"`
}

// GauntletResult is the real output of Act II replay.Verify across all lanes.
type GauntletResult struct {
	PatchID     PatchId        `json:"patchId"`
	Verdict     string         `json:"verdict"`
	Passed      bool           `json:"passed"`
	DurationMs  float64        `json:"durationMs"`
	TotalLanes  int            `json:"totalLanes"`
	PassedLanes int            `json:"passedLanes"`
	FailedLanes int            `json:"failedLanes"`
	Lanes       []GauntletLane `json:"lanes"`
}

// WorkerSnapshot is the canonical frame state returned to the Web Worker / Canvas.
type WorkerSnapshot struct {
	Scenario           ScenarioId          `json:"scenario"`
	Tick               int                 `json:"tick"`
	Seq                uint64              `json:"seq"`
	MaxSeq             uint64              `json:"maxSeq"`
	Rewound            bool                `json:"rewound"`
	Seed               string              `json:"seed"`
	ArmorEnabled       bool                `json:"armorEnabled"`
	ExpectedCents      int64               `json:"expectedCents"`
	ActualCents        int64               `json:"actualCents"`
	DriftCents         int64               `json:"driftCents"`
	DriftReason        string              `json:"driftReason,omitempty"`
	UnitTestsGreen     bool                `json:"unitTestsGreen"`
	AlarmActive        bool                `json:"alarmActive"`
	KafkaCommitted     int64               `json:"kafkaCommitted"`
	KafkaCursor        int64               `json:"kafkaCursor"`
	StripeBilledCents  int64               `json:"stripeBilledCents"`
	PostgresVaultCents int64               `json:"postgresVaultCents"`
	RedisState         RedisState          `json:"redisState"`
	ClockOffsetSec     int64               `json:"clockOffsetSec"`
	ActiveFaults       []ActiveFault       `json:"activeFaults"`
	ProcessedCount     int                 `json:"processedCount"`
	BlockedCount       int                 `json:"blockedCount"`
	Conveyor           []ConveyorItem      `json:"conveyor"`
	Packets            []PacketVisual      `json:"packets"`
	Quarantined        []QuarantinedWallet `json:"quarantined"`
	Reel               []ReelEntry         `json:"reel"`
	CapsuleCut         *CapsuleCut         `json:"capsuleCut,omitempty"`
	Gauntlet           *GauntletResult     `json:"gauntlet,omitempty"`
	StateHash          string              `json:"stateHash"`
}
