package kavachkgo

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/kavachlabs/kavach-go"
	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	// SinkKafkaCommit is the structured Kavach Output sink emitted on offset commits.
	SinkKafkaCommit = "kafka:commit"
	// SinkKafkaSeek is the structured Kavach Output sink emitted on explicit SetOffsets rewinds/seeks.
	SinkKafkaSeek = "kafka:seek"
	// SinkKafkaPause is the structured Kavach Output sink emitted on PauseFetchPartitions.
	SinkKafkaPause = "kafka:pause"
	// SinkKafkaResume is the structured Kavach Output sink emitted on ResumeFetchPartitions.
	SinkKafkaResume = "kafka:resume"
	// GatewayKafkaCommit is the Kavach Gateway identifier checked/recorded for offset commits
	// so coordinator/broker commit failures can be fault-injected deterministically offline.
	GatewayKafkaCommit = "kafka:commit"
)

// PartitionKey uniquely identifies a Kafka topic partition inside PartitionLedger.
type PartitionKey struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
}

// String returns "<topic>:<partition>".
func (k PartitionKey) String() string {
	return fmt.Sprintf("%s:%d", k.Topic, k.Partition)
}

// PartitionState tracks deterministic consumer cursor, commit, pause, and
// delivery state for a single (topic, partition), mirroring franz-go's client
// fetch & offset semantics without a live broker.
type PartitionState struct {
	FetchCursor      int64   `json:"fetch_cursor"`
	CommittedOffset  int64   `json:"committed_offset"`
	HasCommitted     bool    `json:"has_committed"`
	Paused           bool    `json:"paused"`
	DeliveredMax     int64   `json:"delivered_max"` // highest offset yielded to handler in active epoch (-1 if none)
	LastBatchOffsets []int64 `json:"last_batch_offsets,omitempty"`
}

// CommitEmission describes one per-partition offset commit recorded by PartitionLedger.
type CommitEmission struct {
	Topic           string  `json:"topic"`
	Partition       int32   `json:"partition"`
	CommittedOffset int64   `json:"committed_offset"`
	RecordOffsets   []int64 `json:"record_offsets"`
}

// Output converts CommitEmission into its canonical Kavach Output envelope.
func (e CommitEmission) Output() kavach.Output {
	recs := e.RecordOffsets
	if recs == nil {
		recs = []int64{}
	}
	payload := CommitEmission{
		Topic:           e.Topic,
		Partition:       e.Partition,
		CommittedOffset: e.CommittedOffset,
		RecordOffsets:   recs,
	}
	data, _ := json.Marshal(payload)
	return kavach.Output{
		Sink: SinkKafkaCommit,
		Key:  fmt.Sprintf("%s:%d", e.Topic, e.Partition),
		Data: data,
	}
}

// SeekEmission describes one per-partition cursor seek recorded by PartitionLedger.
type SeekEmission struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
}

// Output converts SeekEmission into its canonical Kavach Output envelope.
func (e SeekEmission) Output() kavach.Output {
	data, _ := json.Marshal(e)
	return kavach.Output{
		Sink: SinkKafkaSeek,
		Key:  fmt.Sprintf("%s:%d", e.Topic, e.Partition),
		Data: data,
	}
}

// PauseEmission describes one per-topic pause or resume event recorded by PartitionLedger.
type PauseEmission struct {
	Topic      string  `json:"topic"`
	Partitions []int32 `json:"partitions"`
}

// Output converts PauseEmission into its canonical Kavach Output envelope
// for sink SinkKafkaPause or SinkKafkaResume.
func (e PauseEmission) Output(sink string) kavach.Output {
	parts := e.Partitions
	if parts == nil {
		parts = []int32{}
	}
	payload := PauseEmission{
		Topic:      e.Topic,
		Partitions: parts,
	}
	data, _ := json.Marshal(payload)
	return kavach.Output{
		Sink: sink,
		Key:  e.Topic,
		Data: data,
	}
}

// PartitionLedger is a deterministic, thread-safe virtual Kafka partition state
// machine enforcing exact franz-go fetch cursor, commit, seek, pause/resume,
// and rebalance semantics offline (and observing them in record mode).
type PartitionLedger struct {
	mu           sync.Mutex
	partitions   map[PartitionKey]*PartitionState
	hasDelivered map[PartitionKey]bool
	log          map[PartitionKey]map[int64]*kgo.Record
	held         map[PartitionKey][]*kgo.Record
	epoch        map[PartitionKey]uint64
	onRevoke     func(context.Context, *Client, map[string][]int32)
	onAssign     func(context.Context, *Client, map[string][]int32)
}

// NewPartitionLedger returns an empty initialized PartitionLedger.
func NewPartitionLedger() *PartitionLedger {
	return &PartitionLedger{
		partitions:   make(map[PartitionKey]*PartitionState),
		hasDelivered: make(map[PartitionKey]bool),
		log:          make(map[PartitionKey]map[int64]*kgo.Record),
		held:         make(map[PartitionKey][]*kgo.Record),
		epoch:        make(map[PartitionKey]uint64),
	}
}

// Reset clears all tracked partition states, virtual logs, held queues, and
// epochs while preserving registered rebalance callbacks (onRevoke/onAssign).
func (l *PartitionLedger) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.partitions = make(map[PartitionKey]*PartitionState)
	l.hasDelivered = make(map[PartitionKey]bool)
	l.log = make(map[PartitionKey]map[int64]*kgo.Record)
	l.held = make(map[PartitionKey][]*kgo.Record)
	l.epoch = make(map[PartitionKey]uint64)
}

// SetRebalanceHooks configures the onRevoke and onAssign callbacks invoked when
// a "kafka:control" rebalance event is processed.
func (l *PartitionLedger) SetRebalanceHooks(
	onRevoke func(context.Context, *Client, map[string][]int32),
	onAssign func(context.Context, *Client, map[string][]int32),
) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onRevoke = onRevoke
	l.onAssign = onAssign
}

// SetOnRevoke sets the rebalance revocation callback without modifying onAssign.
func (l *PartitionLedger) SetOnRevoke(fn func(context.Context, *Client, map[string][]int32)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onRevoke = fn
}

// SetOnAssign sets the rebalance assignment callback without modifying onRevoke.
func (l *PartitionLedger) SetOnAssign(fn func(context.Context, *Client, map[string][]int32)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onAssign = fn
}

func (l *PartitionLedger) ensureLocked(key PartitionKey) *PartitionState {
	if l.partitions == nil {
		l.partitions = make(map[PartitionKey]*PartitionState)
	}
	if l.hasDelivered == nil {
		l.hasDelivered = make(map[PartitionKey]bool)
	}
	if l.log == nil {
		l.log = make(map[PartitionKey]map[int64]*kgo.Record)
	}
	if l.held == nil {
		l.held = make(map[PartitionKey][]*kgo.Record)
	}
	if l.epoch == nil {
		l.epoch = make(map[PartitionKey]uint64)
	}
	st, ok := l.partitions[key]
	if !ok {
		st = &PartitionState{
			DeliveredMax: -1,
		}
		l.partitions[key] = st
	}
	return st
}

// State returns a value snapshot of the PartitionState for (topic, partition).
func (l *PartitionLedger) State(topic string, partition int32) (PartitionState, bool) {
	if l == nil {
		return PartitionState{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.partitions[PartitionKey{Topic: topic, Partition: partition}]
	if !ok {
		return PartitionState{}, false
	}
	return clonePartitionState(st), true
}

// Snapshot returns a deep copy of all tracked partition states.
func (l *PartitionLedger) Snapshot() map[PartitionKey]PartitionState {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[PartitionKey]PartitionState, len(l.partitions))
	for k, st := range l.partitions {
		out[k] = clonePartitionState(st)
	}
	return out
}

// Epoch returns the active rebalance epoch counter for key.
func (l *PartitionLedger) Epoch(key PartitionKey) uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.epoch[key]
}

// IsPaused reports whether fetching is currently paused on (topic, partition).
func (l *PartitionLedger) IsPaused(topic string, partition int32) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.partitions[PartitionKey{Topic: topic, Partition: partition}]
	return ok && st.Paused
}

// PausedPartitions returns all currently paused partitions grouped by topic
// (with sorted partition slices).
func (l *PartitionLedger) PausedPartitions() map[string][]int32 {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pausedPartitionsLocked()
}

func (l *PartitionLedger) pausedPartitionsLocked() map[string][]int32 {
	res := make(map[string][]int32)
	for k, st := range l.partitions {
		if st.Paused {
			res[k.Topic] = append(res[k.Topic], k.Partition)
		}
	}
	for topic := range res {
		slices.Sort(res[topic])
	}
	return res
}

// HeldRecords returns a copy of records currently held for (topic, partition)
// while fetching is paused.
func (l *PartitionLedger) HeldRecords(topic string, partition int32) []*kgo.Record {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	recs := l.held[PartitionKey{Topic: topic, Partition: partition}]
	if len(recs) == 0 {
		return nil
	}
	out := make([]*kgo.Record, len(recs))
	for i, r := range recs {
		out[i] = cloneRecord(r)
	}
	return out
}

// AllPartitions returns all known (topic, partition) keys grouped by topic
// in sorted deterministic order.
func (l *PartitionLedger) AllPartitions() map[string][]int32 {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	res := make(map[string][]int32)
	for k := range l.partitions {
		res[k.Topic] = append(res[k.Topic], k.Partition)
	}
	for topic := range res {
		slices.Sort(res[topic])
	}
	return res
}

// FilterForPoll enforces exact franz-go fetch cursor & pause semantics on an
// incoming batch of records:
//   - Incoming records are persisted in the virtual partition log.
//   - If a partition has Paused == true, records are held (not yielded) and
//     FetchCursor does not advance until resumed.
//   - Otherwise, records with offset < FetchCursor are skipped, and any
//     available records with offset >= FetchCursor (including held records
//     after resume and previously seen records after a SetOffsets/rebalance
//     rewind) are yielded in ascending offset order.
//   - Immediately upon yielding, FetchCursor advances eagerly to maxOffset + 1
//     and never auto-rewinds on application error.
//
// If records is nil/empty, FilterForPoll drains any ready unpaused records
// (held or rewound) across all tracked partitions.
func (l *PartitionLedger) FilterForPoll(records []*kgo.Record) []*kgo.Record {
	return l.FilterForPollLimit(records, 0)
}

// FilterForPollLimit behaves like FilterForPoll while yielding at most
// maxRecords total records when maxRecords > 0 (matching PollRecords).
// FetchCursor only advances past records actually yielded.
func (l *PartitionLedger) FilterForPollLimit(records []*kgo.Record, maxRecords int) []*kgo.Record {
	if l == nil {
		if maxRecords > 0 && len(records) > maxRecords {
			return records[:maxRecords]
		}
		return records
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	touched := make(map[PartitionKey]struct{})
	for _, rec := range records {
		if rec == nil {
			continue
		}
		key := PartitionKey{Topic: rec.Topic, Partition: rec.Partition}
		st := l.ensureLocked(key)
		touched[key] = struct{}{}

		cp := cloneRecord(rec)
		if l.log[key] == nil {
			l.log[key] = make(map[int64]*kgo.Record)
		}
		l.log[key][cp.Offset] = cp

		if st.Paused {
			l.appendHeldLocked(key, cp)
		}
	}

	var keys []PartitionKey
	if len(touched) > 0 {
		keys = make([]PartitionKey, 0, len(touched))
		for k := range touched {
			keys = append(keys, k)
		}
	} else {
		keys = make([]PartitionKey, 0, len(l.partitions))
		for k := range l.partitions {
			keys = append(keys, k)
		}
	}
	sortPartitionKeys(keys)

	return l.yieldForKeysLocked(keys, maxRecords)
}

// PollReady yields any unpaused records with offset >= FetchCursor across all
// tracked partitions (e.g. held records after ResumeFetchPartitions or rewound
// records after SetOffsets/Rebalance), advancing FetchCursor eagerly for
// yielded records. maxRecords <= 0 means unlimited.
func (l *PartitionLedger) PollReady(maxRecords int) []*kgo.Record {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := make([]PartitionKey, 0, len(l.partitions))
	for k := range l.partitions {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)
	return l.yieldForKeysLocked(keys, maxRecords)
}

// DrainHeld yields any ready unpaused records for (topic, partition) from the
// virtual log / held buffer with offset >= FetchCursor.
func (l *PartitionLedger) DrainHeld(topic string, partition int32) []*kgo.Record {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := PartitionKey{Topic: topic, Partition: partition}
	if _, ok := l.partitions[key]; !ok {
		return nil
	}
	return l.yieldForKeysLocked([]PartitionKey{key}, 0)
}

func (l *PartitionLedger) yieldForKeysLocked(keys []PartitionKey, maxRecords int) []*kgo.Record {
	var out []*kgo.Record
	remaining := maxRecords

	for _, key := range keys {
		st, ok := l.partitions[key]
		if !ok || st.Paused {
			continue
		}

		// Merge held records into log (ensuring held records are always present)
		// and collect all records in the virtual partition log with offset >= FetchCursor.
		if held := l.held[key]; len(held) > 0 {
			if l.log[key] == nil {
				l.log[key] = make(map[int64]*kgo.Record, len(held))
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

		var candidates []*kgo.Record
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

		if maxRecords > 0 {
			if remaining <= 0 {
				break
			}
			if len(candidates) > remaining {
				candidates = candidates[:remaining]
			}
			remaining -= len(candidates)
		}

		offsets := make([]int64, len(candidates))
		maxOff := candidates[0].Offset
		for i, rec := range candidates {
			offsets[i] = rec.Offset
			if rec.Offset > maxOff {
				maxOff = rec.Offset
			}
			out = append(out, cloneRecord(rec))
		}

		// Eagerly advance FetchCursor (matching franz-go: never auto-rewinds on handler error).
		st.FetchCursor = maxOff + 1
		if !l.hasDelivered[key] || maxOff > st.DeliveredMax {
			st.DeliveredMax = maxOff
			l.hasDelivered[key] = true
		}
		st.LastBatchOffsets = offsets
	}
	return out
}

func (l *PartitionLedger) appendHeldLocked(key PartitionKey, rec *kgo.Record) {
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

// ObserveDelivered updates FetchCursor, DeliveredMax, LastBatchOffsets, and
// the virtual log when observing records polled from a real Kafka broker in
// ModeRecord without filtering or dropping broker-delivered records.
func (l *PartitionLedger) ObserveDelivered(records []*kgo.Record) {
	if l == nil || len(records) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	grouped := make(map[PartitionKey][]*kgo.Record)
	for _, rec := range records {
		if rec == nil {
			continue
		}
		key := PartitionKey{Topic: rec.Topic, Partition: rec.Partition}
		grouped[key] = append(grouped[key], rec)
	}
	keys := make([]PartitionKey, 0, len(grouped))
	for k := range grouped {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)

	for _, key := range keys {
		st := l.ensureLocked(key)
		recs := grouped[key]
		sort.Slice(recs, func(i, j int) bool {
			return recs[i].Offset < recs[j].Offset
		})
		if l.log[key] == nil {
			l.log[key] = make(map[int64]*kgo.Record, len(recs))
		}
		offsets := make([]int64, len(recs))
		maxOff := recs[0].Offset
		for i, rec := range recs {
			l.log[key][rec.Offset] = cloneRecord(rec)
			offsets[i] = rec.Offset
			if rec.Offset > maxOff {
				maxOff = rec.Offset
			}
		}
		if maxOff+1 > st.FetchCursor {
			st.FetchCursor = maxOff + 1
		}
		if !l.hasDelivered[key] || maxOff > st.DeliveredMax {
			st.DeliveredMax = maxOff
			l.hasDelivered[key] = true
		}
		st.LastBatchOffsets = offsets
	}
}

// PlanCommitRecords computes the per-partition CommitEmissions that would
// result from committing rs without mutating the ledger (used to build the
// deterministic kafka:commit gateway request prior to applying the commit).
func (l *PartitionLedger) PlanCommitRecords(rs ...*kgo.Record) []CommitEmission {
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
	if len(byPart) == 0 {
		return nil
	}
	keys := make([]PartitionKey, 0, len(byPart))
	for k := range byPart {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)

	var current map[PartitionKey]*PartitionState
	if l != nil {
		l.mu.Lock()
		current = make(map[PartitionKey]*PartitionState, len(keys))
		for _, k := range keys {
			if st, ok := l.partitions[k]; ok {
				cp := clonePartitionState(st)
				current[k] = &cp
			}
		}
		l.mu.Unlock()
	}

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		offs := dedupSortInt64(byPart[k])
		nextOffset := offs[len(offs)-1] + 1
		if st, ok := current[k]; ok && st.HasCommitted && st.CommittedOffset > nextOffset {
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

// CommitRecords applies an offset commit for rs to PartitionLedger, setting
// CommittedOffset = max(CommittedOffset, maxCommittedOffset+1) and
// HasCommitted = true per partition, and returns the deterministic
// per-partition CommitEmissions.
func (l *PartitionLedger) CommitRecords(rs ...*kgo.Record) []CommitEmission {
	if l == nil || len(rs) == 0 {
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
	if len(byPart) == 0 {
		return nil
	}
	keys := make([]PartitionKey, 0, len(byPart))
	for k := range byPart {
		keys = append(keys, k)
	}
	sortPartitionKeys(keys)

	l.mu.Lock()
	defer l.mu.Unlock()

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		st := l.ensureLocked(k)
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

// PlanCommitOffsets computes the per-partition CommitEmissions for a
// CommitOffsets map without mutating the ledger.
// Note: per franz-go conventions, EpochOffset.Offset in CommitOffsets is
// already the next offset to consume (i.e. maxRecordOffset + 1).
func (l *PartitionLedger) PlanCommitOffsets(offsets map[string]map[int32]kgo.EpochOffset) []CommitEmission {
	if len(offsets) == 0 {
		return nil
	}
	keys := sortedOffsetKeys(offsets)
	if len(keys) == 0 {
		return nil
	}
	var current map[PartitionKey]*PartitionState
	if l != nil {
		l.mu.Lock()
		current = make(map[PartitionKey]*PartitionState, len(keys))
		for _, k := range keys {
			if st, ok := l.partitions[k]; ok {
				cp := clonePartitionState(st)
				current[k] = &cp
			}
		}
		l.mu.Unlock()
	}

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		eo := offsets[k.Topic][k.Partition]
		nextOffset := eo.Offset
		if st, ok := current[k]; ok && st.HasCommitted && st.CommittedOffset > nextOffset {
			nextOffset = st.CommittedOffset
		}
		emissions = append(emissions, CommitEmission{
			Topic:           k.Topic,
			Partition:       k.Partition,
			CommittedOffset: nextOffset,
			RecordOffsets:   []int64{},
		})
	}
	return emissions
}

// CommitOffsets applies a franz-go CommitOffsets map to PartitionLedger,
// updating CommittedOffset = max(CommittedOffset, eo.Offset) and
// HasCommitted = true per partition, and returns deterministic CommitEmissions.
func (l *PartitionLedger) CommitOffsets(offsets map[string]map[int32]kgo.EpochOffset) []CommitEmission {
	if l == nil || len(offsets) == 0 {
		return nil
	}
	keys := sortedOffsetKeys(offsets)
	if len(keys) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	emissions := make([]CommitEmission, 0, len(keys))
	for _, k := range keys {
		st := l.ensureLocked(k)
		eo := offsets[k.Topic][k.Partition]
		nextOffset := eo.Offset
		if !st.HasCommitted || nextOffset > st.CommittedOffset {
			st.CommittedOffset = nextOffset
		}
		st.HasCommitted = true
		emissions = append(emissions, CommitEmission{
			Topic:           k.Topic,
			Partition:       k.Partition,
			CommittedOffset: st.CommittedOffset,
			RecordOffsets:   []int64{},
		})
	}
	return emissions
}

// SetOffsets updates FetchCursor to the requested seek offset per partition
// and returns deterministic SeekEmissions.
func (l *PartitionLedger) SetOffsets(offsets map[string]map[int32]kgo.EpochOffset) []SeekEmission {
	if l == nil || len(offsets) == 0 {
		return nil
	}
	keys := sortedOffsetKeys(offsets)
	if len(keys) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	emissions := make([]SeekEmission, 0, len(keys))
	for _, k := range keys {
		st := l.ensureLocked(k)
		eo := offsets[k.Topic][k.Partition]
		st.FetchCursor = eo.Offset
		emissions = append(emissions, SeekEmission{
			Topic:     k.Topic,
			Partition: k.Partition,
			Offset:    eo.Offset,
		})
	}
	return emissions
}

// PauseFetchPartitions marks the specified topic partitions as paused and
// returns both the per-topic PauseEmissions (for newly passed partitions) and
// the full map of all currently paused partitions (matching franz-go).
func (l *PartitionLedger) PauseFetchPartitions(topicPartitions map[string][]int32) ([]PauseEmission, map[string][]int32) {
	if l == nil {
		return nil, map[string][]int32{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	topics := sortedTopicKeys(topicPartitions)
	var emissions []PauseEmission
	for _, topic := range topics {
		parts := dedupSortInt32(topicPartitions[topic])
		if len(parts) == 0 {
			continue
		}
		for _, p := range parts {
			st := l.ensureLocked(PartitionKey{Topic: topic, Partition: p})
			st.Paused = true
		}
		emissions = append(emissions, PauseEmission{
			Topic:      topic,
			Partitions: parts,
		})
	}
	return emissions, l.pausedPartitionsLocked()
}

// ResumeFetchPartitions clears Paused on the specified topic partitions and
// returns deterministic per-topic PauseEmissions for emitting kafka:resume.
func (l *PartitionLedger) ResumeFetchPartitions(topicPartitions map[string][]int32) []PauseEmission {
	if l == nil || len(topicPartitions) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	topics := sortedTopicKeys(topicPartitions)
	var emissions []PauseEmission
	for _, topic := range topics {
		parts := dedupSortInt32(topicPartitions[topic])
		if len(parts) == 0 {
			continue
		}
		for _, p := range parts {
			st := l.ensureLocked(PartitionKey{Topic: topic, Partition: p})
			st.Paused = false
		}
		emissions = append(emissions, PauseEmission{
			Topic:      topic,
			Partitions: parts,
		})
	}
	return emissions
}

// Rebalance executes a deterministic consumer group rebalance for
// topicPartitions:
//  1. Invokes onRevoke (if registered) without holding the ledger mutex so
//     commits or resume calls made inside onRevoke are recorded cleanly.
//  2. For each affected (topic, partition), resets FetchCursor = CommittedOffset
//     when HasCommitted == true, or to the earliest delivered offset in the
//     virtual log when !HasCommitted && records have been delivered (so Batch-1
//     commit-fault or first-record-failure rebalances redeliver cleanly without
//     clobbering undelivered partitions), resets active-epoch DeliveredMax, and
//     bumps the partition epoch.
//  3. Invokes onAssign (if registered) without holding the ledger mutex.
func (l *PartitionLedger) Rebalance(ctx context.Context, client *Client, topicPartitions map[string][]int32) {
	l.rebalanceWithAfterRevoke(ctx, client, topicPartitions, nil)
}

func (l *PartitionLedger) rebalanceWithAfterRevoke(
	ctx context.Context,
	client *Client,
	topicPartitions map[string][]int32,
	afterRevoke func(),
) {
	if l == nil {
		return
	}
	normalized := normalizeTopicPartitions(topicPartitions)

	l.mu.Lock()
	onRevoke := l.onRevoke
	onAssign := l.onAssign
	l.mu.Unlock()

	if onRevoke != nil {
		onRevoke(ctx, client, cloneTopicPartitions(normalized))
	}

	if afterRevoke != nil {
		afterRevoke()
	}

	l.mu.Lock()
	topics := sortedTopicKeys(normalized)
	for _, topic := range topics {
		for _, p := range normalized[topic] {
			key := PartitionKey{Topic: topic, Partition: p}
			st := l.ensureLocked(key)
			if st.HasCommitted {
				st.FetchCursor = st.CommittedOffset
			} else if l.hasDelivered[key] && len(l.log[key]) > 0 {
				var minOff int64
				first := true
				for off := range l.log[key] {
					if first || off < minOff {
						minOff = off
						first = false
					}
				}
				st.FetchCursor = minOff
			}
			st.DeliveredMax = -1
			l.hasDelivered[key] = false
			st.LastBatchOffsets = nil
			l.epoch[key]++
		}
	}
	l.mu.Unlock()

	if onAssign != nil {
		onAssign(ctx, client, cloneTopicPartitions(normalized))
	}
}

// RecordBatch tracks an in-flight batch of records on one partition together
// with per-record monotonic progress bitmasks (Pattern B / Lago #894 pause +
// in-place retry). Progress survives across retry rounds and is cleared when
// the partition is revoked/rebalanced.
type RecordBatch struct {
	Topic     string
	Partition int32
	Records   []*kgo.Record
	Progress  map[int64]uint64
	Completed map[int64]bool
	Epoch     uint64
}

// NewRecordBatch constructs a RecordBatch sorted by ascending offset.
func NewRecordBatch(records []*kgo.Record) *RecordBatch {
	b := &RecordBatch{
		Progress:  make(map[int64]uint64),
		Completed: make(map[int64]bool),
	}
	if len(records) == 0 {
		return b
	}
	cp := make([]*kgo.Record, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		cp = append(cp, cloneRecord(r))
	}
	sort.Slice(cp, func(i, j int) bool {
		return cp[i].Offset < cp[j].Offset
	})
	if len(cp) > 0 {
		b.Topic = cp[0].Topic
		b.Partition = cp[0].Partition
	}
	b.Records = cp
	return b
}

// Pending returns all records in the batch that have not yet been marked complete.
func (b *RecordBatch) Pending() []*kgo.Record {
	if b == nil || len(b.Records) == 0 {
		return nil
	}
	var out []*kgo.Record
	for _, r := range b.Records {
		if !b.Completed[r.Offset] {
			out = append(out, r)
		}
	}
	return out
}

// MarkStep records monotonic progress bitmask stepMask for offset.
func (b *RecordBatch) MarkStep(offset int64, stepMask uint64) {
	if b == nil {
		return
	}
	if b.Progress == nil {
		b.Progress = make(map[int64]uint64)
	}
	b.Progress[offset] |= stepMask
}

// HasStep reports whether all bits in stepMask are set for offset.
func (b *RecordBatch) HasStep(offset int64, stepMask uint64) bool {
	if b == nil || b.Progress == nil {
		return false
	}
	return (b.Progress[offset] & stepMask) == stepMask
}

// MarkComplete marks offset as finished (either succeeded or routed to DLQ).
func (b *RecordBatch) MarkComplete(offset int64) {
	if b == nil {
		return
	}
	if b.Completed == nil {
		b.Completed = make(map[int64]bool)
	}
	b.Completed[offset] = true
}

// IsComplete reports whether offset has finished processing.
func (b *RecordBatch) IsComplete(offset int64) bool {
	if b == nil || b.Completed == nil {
		return false
	}
	return b.Completed[offset]
}

// AllComplete reports whether every record in the batch is marked complete.
func (b *RecordBatch) AllComplete() bool {
	if b == nil {
		return true
	}
	for _, r := range b.Records {
		if !b.Completed[r.Offset] {
			return false
		}
	}
	return true
}

// LastCommitableBeforePending returns the highest-offset completed record
// strictly preceding the lowest-offset incomplete record (matching Lago's
// findMaxCommitableRecord / lastRecordBefore), or the final record if all
// records are complete.
func (b *RecordBatch) LastCommitableBeforePending() (*kgo.Record, bool) {
	if b == nil || len(b.Records) == 0 {
		return nil, false
	}
	var last *kgo.Record
	for _, r := range b.Records {
		if !b.Completed[r.Offset] {
			break
		}
		last = r
	}
	return last, last != nil
}

// CommitablePrefix returns the contiguous completed prefix of Records before
// the first incomplete record (or all Records when AllComplete is true).
func (b *RecordBatch) CommitablePrefix() []*kgo.Record {
	if b == nil || len(b.Records) == 0 {
		return nil
	}
	var prefix []*kgo.Record
	for _, r := range b.Records {
		if !b.Completed[r.Offset] {
			break
		}
		prefix = append(prefix, r)
	}
	return prefix
}

// Reset wipes all records, progress bitmasks, and completion flags (called on
// partition revocation/rebalance).
func (b *RecordBatch) Reset() {
	if b == nil {
		return
	}
	b.Records = nil
	b.Progress = make(map[int64]uint64)
	b.Completed = make(map[int64]bool)
}

func clonePartitionState(st *PartitionState) PartitionState {
	cp := *st
	if len(st.LastBatchOffsets) > 0 {
		cp.LastBatchOffsets = append([]int64(nil), st.LastBatchOffsets...)
	}
	return cp
}

func cloneRecord(r *kgo.Record) *kgo.Record {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Key = cloneBytes(r.Key)
	cp.Value = cloneBytes(r.Value)
	if len(r.Headers) > 0 {
		cp.Headers = make([]kgo.RecordHeader, len(r.Headers))
		for i, h := range r.Headers {
			cp.Headers[i] = kgo.RecordHeader{
				Key:   h.Key,
				Value: cloneBytes(h.Value),
			}
		}
	}
	return &cp
}

func sortPartitionKeys(keys []PartitionKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Topic != keys[j].Topic {
			return keys[i].Topic < keys[j].Topic
		}
		return keys[i].Partition < keys[j].Partition
	})
}

func sortedOffsetKeys(offsets map[string]map[int32]kgo.EpochOffset) []PartitionKey {
	var keys []PartitionKey
	for topic, parts := range offsets {
		for p := range parts {
			keys = append(keys, PartitionKey{Topic: topic, Partition: p})
		}
	}
	sortPartitionKeys(keys)
	return keys
}

func sortedTopicKeys(m map[string][]int32) []string {
	topics := make([]string, 0, len(m))
	for t := range m {
		topics = append(topics, t)
	}
	sort.Strings(topics)
	return topics
}

func dedupSortInt64(vals []int64) []int64 {
	if len(vals) == 0 {
		return nil
	}
	cp := append([]int64(nil), vals...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func dedupSortInt32(vals []int32) []int32 {
	if len(vals) == 0 {
		return nil
	}
	cp := append([]int32(nil), vals...)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func normalizeTopicPartitions(tp map[string][]int32) map[string][]int32 {
	out := make(map[string][]int32, len(tp))
	for topic, parts := range tp {
		clean := dedupSortInt32(parts)
		if len(clean) > 0 {
			out[topic] = clean
		}
	}
	return out
}

func cloneTopicPartitions(tp map[string][]int32) map[string][]int32 {
	if len(tp) == 0 {
		return map[string][]int32{}
	}
	out := make(map[string][]int32, len(tp))
	for topic, parts := range tp {
		out[topic] = append([]int32(nil), parts...)
	}
	return out
}
