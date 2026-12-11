package simarena

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// Sink constants matching sdk/kavach-go/adapters/kavachkgo/ledger.go and
// replay/invariants.go offset_safety evaluator.
const (
	SinkKafkaCommit = "kafka:commit"
	SinkKafkaSeek   = "kafka:seek"
	SinkKafkaPause  = "kafka:pause"
	SinkKafkaResume = "kafka:resume"
)

// PartitionKey uniquely identifies a (topic, partition) in PartitionLedger.
type PartitionKey struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
}

// KafkaRecord is a lightweight deterministic Kafka record with zero franz-go
// network/CGO dependencies, preserving exact PartitionLedger semantics.
type KafkaRecord struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
	Key       []byte `json:"key,omitempty"`
	Value     []byte `json:"value,omitempty"`
}

// Clone returns a deep copy of r.
func (r *KafkaRecord) Clone() *KafkaRecord {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Key != nil {
		cp.Key = append([]byte(nil), r.Key...)
	}
	if r.Value != nil {
		cp.Value = append([]byte(nil), r.Value...)
	}
	return &cp
}

// PartitionState mirrors kavachkgo.PartitionState exactly: eager FetchCursor
// advancement on poll, explicit CommittedOffset tracking, and pause flag.
type PartitionState struct {
	FetchCursor      int64   `json:"fetch_cursor"`
	CommittedOffset  int64   `json:"committed_offset"`
	HasCommitted     bool    `json:"has_committed"`
	Paused           bool    `json:"paused"`
	DeliveredMax     int64   `json:"delivered_max"`
	LastBatchOffsets []int64 `json:"last_batch_offsets,omitempty"`
}

// CommitEmission matches kavachkgo.CommitEmission JSON wire format inspected by
// replay's KindOffsetSafety invariant evaluator.
type CommitEmission struct {
	Topic           string  `json:"topic"`
	Partition       int32   `json:"partition"`
	CommittedOffset int64   `json:"committed_offset"`
	RecordOffsets   []int64 `json:"record_offsets"`
}

// Output encodes CommitEmission into a kavach.Output for SinkKafkaCommit.
func (e CommitEmission) Output() kavach.Output {
	recs := e.RecordOffsets
	if recs == nil {
		recs = []int64{}
	}
	data, _ := json.Marshal(CommitEmission{
		Topic:           e.Topic,
		Partition:       e.Partition,
		CommittedOffset: e.CommittedOffset,
		RecordOffsets:   recs,
	})
	return kavach.Output{Sink: SinkKafkaCommit, Data: data}
}

// SeekEmission matches kavachkgo.SeekEmission JSON wire format inspected by
// replay's KindOffsetSafety invariant evaluator.
type SeekEmission struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
}

// Output encodes SeekEmission into a kavach.Output for SinkKafkaSeek.
func (e SeekEmission) Output() kavach.Output {
	data, _ := json.Marshal(e)
	return kavach.Output{Sink: SinkKafkaSeek, Data: data}
}

// PauseEmission matches kavachkgo.PauseEmission JSON wire format inspected by
// replay's KindOffsetSafety invariant evaluator.
type PauseEmission struct {
	Topic      string  `json:"topic"`
	Partitions []int32 `json:"partitions"`
}

// Output encodes PauseEmission into a kavach.Output for SinkKafkaPause/Resume.
func (e PauseEmission) Output(sink string) kavach.Output {
	parts := e.Partitions
	if parts == nil {
		parts = []int32{}
	}
	data, _ := json.Marshal(PauseEmission{
		Topic:      e.Topic,
		Partitions: parts,
	})
	return kavach.Output{Sink: sink, Data: data}
}

// PartitionLedger enforces exact kavachkgo.PartitionLedger fetch-cursor,
// eager-advance, commit, seek, pause, and resume semantics offline in WASM.
type PartitionLedger struct {
	partitions   map[PartitionKey]*PartitionState
	hasDelivered map[PartitionKey]bool
	log          map[PartitionKey]map[int64]*KafkaRecord
	held         map[PartitionKey][]*KafkaRecord
}

// NewPartitionLedger returns an empty initialized PartitionLedger.
func NewPartitionLedger() *PartitionLedger {
	return &PartitionLedger{
		partitions:   make(map[PartitionKey]*PartitionState),
		hasDelivered: make(map[PartitionKey]bool),
		log:          make(map[PartitionKey]map[int64]*KafkaRecord),
		held:         make(map[PartitionKey][]*KafkaRecord),
	}
}

// Clone returns a deep deterministic copy of the ledger for time-travel rewind.
func (l *PartitionLedger) Clone() *PartitionLedger {
	cp := NewPartitionLedger()
	if l == nil {
		return cp
	}
	for k, st := range l.partitions {
		stCp := *st
		if st.LastBatchOffsets != nil {
			stCp.LastBatchOffsets = append([]int64(nil), st.LastBatchOffsets...)
		}
		cp.partitions[k] = &stCp
	}
	for k, v := range l.hasDelivered {
		cp.hasDelivered[k] = v
	}
	for k, m := range l.log {
		mCp := make(map[int64]*KafkaRecord, len(m))
		for off, rec := range m {
			mCp[off] = rec.Clone()
		}
		cp.log[k] = mCp
	}
	for k, recs := range l.held {
		rCp := make([]*KafkaRecord, len(recs))
		for i, r := range recs {
			rCp[i] = r.Clone()
		}
		cp.held[k] = rCp
	}
	return cp
}

func (l *PartitionLedger) ensure(key PartitionKey) *PartitionState {
	st, ok := l.partitions[key]
	if !ok {
		st = &PartitionState{DeliveredMax: -1}
		l.partitions[key] = st
	}
	return st
}

// State returns a value snapshot of PartitionState for (topic, partition).
func (l *PartitionLedger) State(topic string, partition int32) (PartitionState, bool) {
	st, ok := l.partitions[PartitionKey{Topic: topic, Partition: partition}]
	if !ok {
		return PartitionState{}, false
	}
	cp := *st
	if st.LastBatchOffsets != nil {
		cp.LastBatchOffsets = append([]int64(nil), st.LastBatchOffsets...)
	}
	return cp, true
}

// FilterForPoll enforces exact franz-go fetch cursor & pause semantics:
//   - Incoming records are persisted in the virtual partition log.
//   - If Paused == true, records are held and FetchCursor does not advance.
//   - Otherwise, records with offset >= FetchCursor are yielded in ascending
//     offset order and FetchCursor advances eagerly to maxOffset + 1 (never
//     auto-rewinding on application error).
func (l *PartitionLedger) FilterForPoll(records []*KafkaRecord) []*KafkaRecord {
	touched := make(map[PartitionKey]struct{})
	for _, rec := range records {
		if rec == nil {
			continue
		}
		key := PartitionKey{Topic: rec.Topic, Partition: rec.Partition}
		st := l.ensure(key)
		touched[key] = struct{}{}

		cp := rec.Clone()
		if l.log[key] == nil {
			l.log[key] = make(map[int64]*KafkaRecord)
		}
		l.log[key][cp.Offset] = cp

		if st.Paused {
			l.appendHeld(key, cp)
		}
	}

	var keys []PartitionKey
	if len(touched) > 0 {
		for k := range touched {
			keys = append(keys, k)
		}
	} else {
		for k := range l.partitions {
			keys = append(keys, k)
		}
	}
	sortPartitionKeys(keys)

	var out []*KafkaRecord
	for _, key := range keys {
		st, ok := l.partitions[key]
		if !ok || st.Paused {
			continue
		}
		if held := l.held[key]; len(held) > 0 {
			if l.log[key] == nil {
				l.log[key] = make(map[int64]*KafkaRecord, len(held))
			}
			for _, h := range held {
				if _, exists := l.log[key][h.Offset]; !exists {
					l.log[key][h.Offset] = h
				}
			}
			delete(l.held, key)
		}
		partLog := l.log[key]
		if len(partLog) == 0 {
			continue
		}
		var candidates []*KafkaRecord
		for off, rec := range partLog {
			if off >= st.FetchCursor {
				candidates = append(candidates, rec)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].Offset < candidates[j].Offset
		})
		offsets := make([]int64, len(candidates))
		maxOff := candidates[0].Offset
		for i, rec := range candidates {
			offsets[i] = rec.Offset
			if rec.Offset > maxOff {
				maxOff = rec.Offset
			}
			out = append(out, rec.Clone())
		}
		// Eagerly advance FetchCursor (matching franz-go: never auto-rewinds on error).
		st.FetchCursor = maxOff + 1
		if !l.hasDelivered[key] || maxOff > st.DeliveredMax {
			st.DeliveredMax = maxOff
			l.hasDelivered[key] = true
		}
		st.LastBatchOffsets = offsets
	}
	return out
}

func (l *PartitionLedger) appendHeld(key PartitionKey, rec *KafkaRecord) {
	existing := l.held[key]
	for i, cur := range existing {
		if cur.Offset == rec.Offset {
			existing[i] = rec
			return
		}
	}
	existing = append(existing, rec)
	sort.Slice(existing, func(i, j int) bool {
		return existing[i].Offset < existing[j].Offset
	})
	l.held[key] = existing
}

// PlanCommitRecords computes deterministic per-partition CommitEmissions without
// mutating CommittedOffset (used prior to querying the kafka:commit gateway).
func (l *PartitionLedger) PlanCommitRecords(rs ...*KafkaRecord) []CommitEmission {
	if len(rs) == 0 {
		return nil
	}
	byPart := make(map[PartitionKey][]int64)
	for _, r := range rs {
		if r == nil {
			continue
		}
		key := PartitionKey{Topic: r.Topic, Partition: r.Partition}
		byPart[key] = append(byPart[key], r.Offset)
	}
	keys := make([]PartitionKey, 0, len(byPart))
	for k := range byPart {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		offs := dedupSortInt64(byPart[k])
		nextOffset := offs[len(offs)-1] + 1
		if st, ok := l.partitions[k]; ok && st.HasCommitted && st.CommittedOffset > nextOffset {
			nextOffset = st.CommittedOffset
		}
		emissions = append(emissions, CommitEmission{
			Topic:           k.Topic,
			Partition:       k.Partition,
			CommittedOffset: nextOffset,
			RecordOffsets:   offs,
		})
	}
	return emissions
}

// CommitRecords commits rs, setting CommittedOffset = max(CommittedOffset, maxOff+1).
func (l *PartitionLedger) CommitRecords(rs ...*KafkaRecord) []CommitEmission {
	if len(rs) == 0 {
		return nil
	}
	byPart := make(map[PartitionKey][]int64)
	for _, r := range rs {
		if r == nil {
			continue
		}
		key := PartitionKey{Topic: r.Topic, Partition: r.Partition}
		byPart[key] = append(byPart[key], r.Offset)
	}
	keys := make([]PartitionKey, 0, len(byPart))
	for k := range byPart {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		st := l.ensure(k)
		offs := dedupSortInt64(byPart[k])
		nextOffset := offs[len(offs)-1] + 1
		if !st.HasCommitted || nextOffset > st.CommittedOffset {
			st.CommittedOffset = nextOffset
		}
		st.HasCommitted = true
		emissions = append(emissions, CommitEmission{
			Topic:           k.Topic,
			Partition:       k.Partition,
			CommittedOffset: st.CommittedOffset,
			RecordOffsets:   offs,
		})
	}
	return emissions
}

// SetOffset rewinds/seeks FetchCursor to offset for (topic, partition).
func (l *PartitionLedger) SetOffset(topic string, partition int32, offset int64) SeekEmission {
	key := PartitionKey{Topic: topic, Partition: partition}
	st := l.ensure(key)
	st.FetchCursor = offset
	return SeekEmission{
		Topic:     topic,
		Partition: partition,
		Offset:    offset,
	}
}

// PauseFetchPartitions marks the given partition paused.
func (l *PartitionLedger) PauseFetchPartitions(topic string, partitions ...int32) PauseEmission {
	parts := dedupSortInt32(partitions)
	for _, p := range parts {
		st := l.ensure(PartitionKey{Topic: topic, Partition: p})
		st.Paused = true
	}
	return PauseEmission{Topic: topic, Partitions: parts}
}

// ResumeFetchPartitions unpauses the given partition.
func (l *PartitionLedger) ResumeFetchPartitions(topic string, partitions ...int32) PauseEmission {
	parts := dedupSortInt32(partitions)
	for _, p := range parts {
		st := l.ensure(PartitionKey{Topic: topic, Partition: p})
		st.Paused = false
	}
	return PauseEmission{Topic: topic, Partitions: parts}
}

func sortPartitionKeys(keys []PartitionKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Topic != keys[j].Topic {
			return keys[i].Topic < keys[j].Topic
		}
		return keys[i].Partition < keys[j].Partition
	})
}

func dedupSortInt64(in []int64) []int64 {
	cp := append([]int64(nil), in...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func dedupSortInt32(in []int32) []int32 {
	cp := append([]int32(nil), in...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

// FormatBatchPosition formats a canonical Kafka batch position string "part:first-last".
func FormatBatchPosition(partition int32, offsets []int64) string {
	if len(offsets) == 0 {
		return fmt.Sprintf("%d:0-0", partition)
	}
	return fmt.Sprintf("%d:%d-%d", partition, offsets[0], offsets[len(offsets)-1])
}
