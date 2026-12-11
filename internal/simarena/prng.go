package simarena

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// SplitMix64 is a deterministic, portable 64-bit PRNG with zero external state.
type SplitMix64 struct {
	state uint64
}

// NewSplitMix64 initializes a SplitMix64 PRNG from seed.
func NewSplitMix64(seed uint64) *SplitMix64 {
	return &SplitMix64{state: seed}
}

// Next returns the next pseudo-random uint64.
func (r *SplitMix64) Next() uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Intn returns a deterministic integer in [0, n).
func (r *SplitMix64) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.Next() % uint64(n))
}

// Int64Range returns a deterministic int64 in [minVal, maxVal].
func (r *SplitMix64) Int64Range(minVal, maxVal int64) int64 {
	if maxVal <= minVal {
		return minVal
	}
	span := uint64(maxVal - minVal + 1)
	return minVal + int64(r.Next()%span)
}

// FillBytes fills p deterministically using SplitMix64 output.
func (r *SplitMix64) FillBytes(p []byte) {
	for len(p) >= 8 {
		binary.LittleEndian.PutUint64(p[:8], r.Next())
		p = p[8:]
	}
	if len(p) > 0 {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], r.Next())
		copy(p, buf[:len(p)])
	}
}

// Clone returns an exact copy of the PRNG state for snapshot/rewind fidelity.
func (r *SplitMix64) Clone() *SplitMix64 {
	if r == nil {
		return NewSplitMix64(0)
	}
	return &SplitMix64{state: r.state}
}

// ParseSeed parses a decimal string seed (or hashes an arbitrary non-empty
// string deterministically) into a uint64 and canonical decimal string.
func ParseSeed(seedStr string) (uint64, string) {
	trimmed := strings.TrimSpace(seedStr)
	if trimmed == "" {
		return 88412, "88412"
	}
	if v, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
		return v, strconv.FormatUint(v, 10)
	}
	sum := sha256.Sum256([]byte(trimmed))
	v := binary.LittleEndian.Uint64(sum[:8])
	return v, strconv.FormatUint(v, 10)
}

// computeSnapshotHash deterministically hashes all canonical world state fields
// (excluding wall-clock timings like Gauntlet.DurationMs) so identical seeds
// produce identical hashes across runs and platforms.
func computeSnapshotHash(s *WorkerSnapshot) string {
	h := sha256.New()
	writeInt64 := func(v int64) {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(v))
		h.Write(b[:])
	}
	writeUint64 := func(v uint64) {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	writeStr := func(v string) {
		writeUint64(uint64(len(v)))
		h.Write([]byte(v))
	}
	writeBool := func(v bool) {
		if v {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}

	writeInt64(int64(s.Scenario))
	writeInt64(int64(s.Tick))
	writeUint64(s.Seq)
	writeUint64(s.MaxSeq)
	writeBool(s.Rewound)
	writeStr(s.Seed)
	writeBool(s.ArmorEnabled)
	writeInt64(s.ExpectedCents)
	writeInt64(s.ActualCents)
	writeInt64(s.DriftCents)
	writeStr(s.DriftReason)
	writeBool(s.AlarmActive)
	writeInt64(s.KafkaCommitted)
	writeInt64(s.KafkaCursor)
	writeInt64(s.StripeBilledCents)
	writeInt64(s.PostgresVaultCents)
	writeStr(s.RedisState)
	writeInt64(s.ClockOffsetSec)
	writeInt64(int64(s.ProcessedCount))
	writeInt64(int64(s.BlockedCount))

	writeUint64(uint64(len(s.ActiveFaults)))
	for _, f := range s.ActiveFaults {
		writeStr(f.Kind)
		writeInt64(int64(f.TTLTicks))
		writeStr(f.Label)
	}

	writeUint64(uint64(len(s.Conveyor)))
	for _, c := range s.Conveyor {
		writeInt64(c.Offset)
		writeUint64(c.Seq)
		writeStr(c.Op)
		writeStr(c.Wallet)
		writeInt64(c.AmountCents)
		writeStr(c.State)
	}

	writeUint64(uint64(len(s.Quarantined)))
	for _, q := range s.Quarantined {
		writeStr(q.Wallet)
		writeInt64(int64(q.HeldCount))
		writeInt64(q.HeldCents)
		writeUint64(uint64(len(q.Offsets)))
		for _, off := range q.Offsets {
			writeInt64(off)
		}
		writeStr(q.Reason)
	}

	writeUint64(uint64(len(s.Reel)))
	for _, r := range s.Reel {
		writeUint64(r.Seq)
		writeInt64(int64(r.Tick))
		writeStr(r.Op)
		writeStr(r.Wallet)
		writeInt64(r.AmountCents)
		writeStr(r.Status)
		writeInt64(r.DriftCents)
		writeStr(r.Note)
	}

	if s.CapsuleCut != nil {
		writeBool(true)
		writeInt64(int64(s.CapsuleCut.Records))
		writeStr(s.CapsuleCut.Verdict)
		writeStr(s.CapsuleCut.FailureKind)
		writeStr(s.CapsuleCut.Detail)
		writeStr(s.CapsuleCut.ElleCycle)
		writeStr(s.CapsuleCut.LinearizableWitness)
		writeUint64(uint64(len(s.CapsuleCut.CausalSeqs)))
		for _, cs := range s.CapsuleCut.CausalSeqs {
			writeUint64(cs)
		}
	} else {
		writeBool(false)
	}

	if s.Gauntlet != nil {
		writeBool(true)
		writeStr(s.Gauntlet.PatchID)
		writeStr(s.Gauntlet.Verdict)
		writeBool(s.Gauntlet.Passed)
		writeInt64(int64(s.Gauntlet.TotalLanes))
		writeInt64(int64(s.Gauntlet.PassedLanes))
		writeInt64(int64(s.Gauntlet.FailedLanes))
		for _, l := range s.Gauntlet.Lanes {
			writeInt64(int64(l.ID))
			writeStr(l.Kind)
			writeStr(l.Mutation)
			writeBool(l.Passed)
			writeStr(l.Verdict)
		}
	} else {
		writeBool(false)
	}

	sum := h.Sum(nil)
	return fmt.Sprintf("sha256:%s", hex.EncodeToString(sum[:8]))
}
