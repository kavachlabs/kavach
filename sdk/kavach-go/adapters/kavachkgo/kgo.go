// Package kavachkgo provides Kavach record/replay adapters for
// github.com/twmb/franz-go/pkg/kgo (Kafka consumers and producers) with ZERO
// live Kafka broker connection in Replay mode and faithful offline partition
// cursor, offset commit, seek, pause/resume, and rebalance semantics.
package kavachkgo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kavachlabs/kavach-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	// BatchSourcePrefix is the Input.Source prefix for multi-record Kafka batch steps.
	BatchSourcePrefix = "kafka-batch:"
	// ControlSource is the Input.Source used for synthetic Kafka transport control
	// events such as rebalances ({"op":"rebalance","topic":"...","partition":0}).
	ControlSource = "kafka:control"
)

// ErrRecordNotCommitted is returned by BatchConsumer.RunStep (and recorded as a
// step error in ModeRecord) when a batch handler like Lago's ProcessEvents leaves
// a record uncommitted (e.g. on a retryable downstream failure).
var ErrRecordNotCommitted = errors.New("kavachkgo: record not committed")

// BatchRecord is the JSON wire representation of one record inside a
// multi-record "kafka-batch:<topic>" Kavach Input payload.
type BatchRecord struct {
	Offset      int64             `json:"offset"`
	Partition   *int32            `json:"partition,omitempty"`
	KeyB64      string            `json:"key_b64,omitempty"`
	ValueB64    string            `json:"value_b64,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	TimestampMS int64             `json:"timestamp_ms,omitempty"`
}

// ControlEvent is the JSON payload for Source "kafka:control" inputs.
type ControlEvent struct {
	Op              string             `json:"op"`
	Topic           string             `json:"topic,omitempty"`
	Partition       *int32             `json:"partition,omitempty"`
	Partitions      []int32            `json:"partitions,omitempty"`
	TopicPartitions map[string][]int32 `json:"topic_partitions,omitempty"`
}

// EffectivePartitions resolves the map of topic -> partitions targeted by this
// control event, falling back to ledger-known partitions when omitted.
func (e ControlEvent) EffectivePartitions(ledger *PartitionLedger) map[string][]int32 {
	out := make(map[string][]int32)
	for topic, parts := range e.TopicPartitions {
		if clean := dedupSortInt32(parts); len(clean) > 0 {
			out[topic] = clean
		}
	}
	if e.Topic != "" {
		var parts []int32
		if e.Partition != nil {
			parts = append(parts, *e.Partition)
		}
		parts = append(parts, e.Partitions...)
		if len(parts) == 0 && ledger != nil {
			if known := ledger.AllPartitions()[e.Topic]; len(known) > 0 {
				parts = append(parts, known...)
			}
		}
		if len(parts) == 0 {
			parts = []int32{0}
		}
		out[e.Topic] = dedupSortInt32(append(out[e.Topic], parts...))
	}
	if len(out) == 0 && ledger != nil {
		return ledger.AllPartitions()
	}
	return out
}

// Client wraps a *kgo.Client for Kafka produce/consume operations and embeds a
// deterministic PartitionLedger tracking exact franz-go fetch cursor, commit,
// seek, pause/resume, and rebalance state in both Record (observing) and
// Replay/Offline (enforcing) modes.
type Client struct {
	kv                 *kavach.Kavach
	raw                *kgo.Client
	offline            bool
	ledger             *PartitionLedger
	commitGatewayCheck bool

	mu        sync.Mutex
	pollQueue []*kgo.Record
}

// Wrap wraps an existing *kgo.Client with Kavach capture/replay and a
// deterministic PartitionLedger. In ModeReplay, client may be nil and is never
// used for network I/O.
func Wrap(kv *kavach.Kavach, client *kgo.Client) *Client {
	return &Client{
		kv:                 kv,
		raw:                client,
		ledger:             NewPartitionLedger(),
		commitGatewayCheck: true,
	}
}

// NewOfflineClient returns a *Client that never dials Kafka in any mode
// (capturing Outputs and enforcing PartitionLedger semantics in both ModeRecord
// and ModeReplay). Useful for local `kavach dev` / test-driven capsule capture
// without running a Kafka broker.
func NewOfflineClient(kv *kavach.Kavach) *Client {
	return &Client{
		kv:                 kv,
		offline:            true,
		ledger:             NewPartitionLedger(),
		commitGatewayCheck: true,
	}
}

// NewClient constructs a wrapped *kgo.Client from opts.
// In ModeReplay it returns an offline *Client immediately WITHOUT creating a
// real *kgo.Client or dialing any Kafka seed brokers.
func NewClient(kv *kavach.Kavach, opts ...kgo.Opt) (*Client, error) {
	if kv != nil && kv.IsReplay() {
		return &Client{
			kv:                 kv,
			offline:            true,
			ledger:             NewPartitionLedger(),
			commitGatewayCheck: true,
		}, nil
	}
	raw, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &Client{
		kv:                 kv,
		raw:                raw,
		ledger:             NewPartitionLedger(),
		commitGatewayCheck: true,
	}, nil
}

func (c *Client) isOffline() bool {
	return c.offline || (c.kv != nil && c.kv.IsReplay())
}

func (c *Client) ensureLedger() *PartitionLedger {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ledger == nil {
		c.ledger = NewPartitionLedger()
	}
	return c.ledger
}

// Ledger returns the Client's deterministic PartitionLedger.
func (c *Client) Ledger() *PartitionLedger {
	if c == nil {
		return nil
	}
	return c.ensureLedger()
}

// Reset clears the Client's PartitionLedger state and staged offline poll queue
// (preserving configured rebalance callbacks).
func (c *Client) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.pollQueue = nil
	l := c.ledger
	c.mu.Unlock()
	if l != nil {
		l.Reset()
	}
}

// SetRebalanceHooks configures the onRevoke and onAssign callbacks invoked on
// "kafka:control" rebalance events in offline/replay mode.
func (c *Client) SetRebalanceHooks(
	onRevoke func(context.Context, *Client, map[string][]int32),
	onAssign func(context.Context, *Client, map[string][]int32),
) {
	if c == nil {
		return
	}
	c.ensureLedger().SetRebalanceHooks(onRevoke, onAssign)
}

// SetCommitGatewayCheck controls whether CommitRecords/CommitOffsets checks
// Kavach's replay gateway ("kafka:commit") for recorded or injected commit
// errors during ModeReplay (enabled by default).
func (c *Client) SetCommitGatewayCheck(enabled bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.commitGatewayCheck = enabled
	c.mu.Unlock()
}

func (c *Client) shouldCheckCommitGateway() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commitGatewayCheck
}

// Raw returns the underlying *kgo.Client (nil in offline ModeReplay).
func (c *Client) Raw() *kgo.Client { return c.raw }

// Ping verifies broker connectivity. In ModeReplay (or offline client) it succeeds immediately.
func (c *Client) Ping(ctx context.Context) error {
	if c.isOffline() {
		return nil
	}
	if c.raw == nil {
		return errors.New("kavachkgo: nil underlying kgo.Client")
	}
	return c.raw.Ping(ctx)
}

// Close closes the underlying *kgo.Client if non-nil.
func (c *Client) Close() {
	if c != nil && c.raw != nil {
		c.raw.Close()
	}
}

// AllowRebalance delegates to the underlying client outside ModeReplay.
func (c *Client) AllowRebalance() {
	if c.isOffline() {
		return
	}
	if c.raw != nil {
		c.raw.AllowRebalance()
	}
}

// CommitRecords commits offsets for rs.
//   - Offline/ModeReplay: checks for any recorded/injected "kafka:commit"
//     gateway fault first; on fault returns that error WITHOUT advancing
//     CommittedOffset or emitting Output. Otherwise advances PartitionLedger's
//     CommittedOffset = max(CommittedOffset, maxCommittedOffset+1), sets
//     HasCommitted = true, and emits structured Output(Sink: "kafka:commit").
//   - ModeRecord (live): calls raw.CommitRecords, records the "kafka:commit"
//     gateway call, and on success updates PartitionLedger and emits
//     Output(Sink: "kafka:commit").
func (c *Client) CommitRecords(ctx context.Context, rs ...*kgo.Record) error {
	if c == nil {
		return nil
	}
	planned := c.ensureLedger().PlanCommitRecords(rs...)
	if len(planned) == 0 {
		return nil
	}
	call := buildCommitGatewayCall(planned)

	if c.isOffline() {
		if c.kv != nil && c.kv.IsReplay() && c.shouldCheckCommitGateway() {
			if err := c.checkCommitGatewayFault(ctx, call); err != nil {
				return err
			}
		}
		if c.kv != nil && c.kv.IsRecord() {
			recCall := call
			recCall.Response = cloneBytes(call.Request)
			c.kv.RecordGateway(ctx, recCall)
		}
		emissions := c.ensureLedger().CommitRecords(rs...)
		c.emitCommitOutputs(ctx, emissions)
		return nil
	}

	if c.raw == nil {
		return errors.New("kavachkgo: nil underlying kgo.Client")
	}
	err := c.raw.CommitRecords(ctx, rs...)
	if c.kv != nil && c.kv.IsRecord() {
		recCall := call
		if err != nil {
			recCall.Error = err.Error()
		} else {
			recCall.Response = cloneBytes(call.Request)
		}
		c.kv.RecordGateway(ctx, recCall)
	}
	if err != nil {
		return err
	}
	emissions := c.ensureLedger().CommitRecords(rs...)
	c.emitCommitOutputs(ctx, emissions)
	return nil
}

// CommitOffsets commits explicit per-partition offsets matching franz-go's
// *kgo.Client.CommitOffsets signature. In offline/ModeReplay it runs
// synchronously (checking "kafka:commit" gateway faults, updating
// PartitionLedger, emitting "kafka:commit" Outputs, and invoking onDone).
func (c *Client) CommitOffsets(
	ctx context.Context,
	uncommitted map[string]map[int32]kgo.EpochOffset,
	onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
) {
	c.commitOffsets(ctx, uncommitted, false, onDone)
}

// CommitOffsetsSync commits explicit per-partition offsets synchronously,
// matching franz-go's *kgo.Client.CommitOffsetsSync signature.
func (c *Client) CommitOffsetsSync(
	ctx context.Context,
	uncommitted map[string]map[int32]kgo.EpochOffset,
	onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
) {
	c.commitOffsets(ctx, uncommitted, true, onDone)
}

// CommitOffsetsErr is a synchronous convenience wrapper around CommitOffsetsSync
// returning the commit error directly.
func (c *Client) CommitOffsetsErr(ctx context.Context, uncommitted map[string]map[int32]kgo.EpochOffset) error {
	var commitErr error
	c.CommitOffsetsSync(ctx, uncommitted, func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, _ *kmsg.OffsetCommitResponse, err error) {
		commitErr = err
	})
	return commitErr
}

func (c *Client) commitOffsets(
	ctx context.Context,
	uncommitted map[string]map[int32]kgo.EpochOffset,
	syncMode bool,
	onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
) {
	if c == nil {
		if onDone != nil {
			onDone(nil, nil, nil, nil)
		}
		return
	}
	planned := c.ensureLedger().PlanCommitOffsets(uncommitted)
	if len(planned) == 0 {
		if onDone != nil {
			onDone(c.raw, nil, nil, nil)
		}
		return
	}
	call := buildCommitGatewayCall(planned)

	if c.isOffline() {
		if c.kv != nil && c.kv.IsReplay() && c.shouldCheckCommitGateway() {
			if err := c.checkCommitGatewayFault(ctx, call); err != nil {
				if onDone != nil {
					onDone(c.raw, nil, nil, err)
				}
				return
			}
		}
		if c.kv != nil && c.kv.IsRecord() {
			recCall := call
			recCall.Response = cloneBytes(call.Request)
			c.kv.RecordGateway(ctx, recCall)
		}
		emissions := c.ensureLedger().CommitOffsets(uncommitted)
		c.emitCommitOutputs(ctx, emissions)
		if onDone != nil {
			onDone(c.raw, nil, nil, nil)
		}
		return
	}

	if c.raw == nil {
		if onDone != nil {
			onDone(nil, nil, nil, errors.New("kavachkgo: nil underlying kgo.Client"))
		}
		return
	}

	wrappedDone := func(cl *kgo.Client, req *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
		if c.kv != nil && c.kv.IsRecord() {
			recCall := call
			if err != nil {
				recCall.Error = err.Error()
			} else {
				recCall.Response = cloneBytes(call.Request)
			}
			c.kv.RecordGateway(ctx, recCall)
		}
		if err == nil {
			emissions := c.ensureLedger().CommitOffsets(uncommitted)
			c.emitCommitOutputs(ctx, emissions)
		}
		if onDone != nil {
			onDone(cl, req, resp, err)
		}
	}
	if syncMode {
		c.raw.CommitOffsetsSync(ctx, uncommitted, wrappedDone)
	} else {
		c.raw.CommitOffsets(ctx, uncommitted, wrappedDone)
	}
}

func buildCommitGatewayCall(planned []CommitEmission) kavach.GatewayCall {
	keys := make([]string, len(planned))
	for i, em := range planned {
		keys[i] = fmt.Sprintf("%s:%d", em.Topic, em.Partition)
	}
	reqBytes, _ := json.Marshal(planned)
	return kavach.GatewayCall{
		Driver:       "kafka",
		Gateway:      GatewayKafkaCommit,
		Op:           "COMMIT",
		NormalizedOp: "COMMIT",
		KeyArgs:      keys,
		Request:      reqBytes,
	}
}

func (c *Client) checkCommitGatewayFault(ctx context.Context, call kavach.GatewayCall) error {
	if c.kv == nil || !c.kv.IsReplay() {
		return nil
	}
	if _, ok := c.kv.ActiveStep(ctx); !ok {
		return nil
	}
	_, err := c.kv.ReplayGateway(ctx, call)
	if err == nil {
		return nil
	}
	if isNoCommitFaultErr(err) {
		return nil
	}
	return err
}

func isNoCommitFaultErr(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, kavach.ErrNoActiveStep) || errors.Is(err, kavach.ErrNotReplaying) {
		return true
	}
	var unmatched *kavach.UnmatchedGatewayError
	if errors.As(err, &unmatched) {
		return true
	}
	// Lenient replay driver fallback when the fixture recorded no kafka:commit gateway.
	if err.Error() == "kavach: no recorded response" {
		return true
	}
	return false
}

func (c *Client) emitCommitOutputs(ctx context.Context, emissions []CommitEmission) {
	if c.kv == nil || c.kv.IsOff() {
		return
	}
	for _, em := range emissions {
		c.kv.RecordOutput(ctx, em.Output())
	}
}

// SetOffsets seeks/rewinds the fetch cursor for each specified (topic, partition),
// matching franz-go's *kgo.Client.SetOffsets signature. Updates PartitionLedger's
// FetchCursor and emits structured Output(Sink: "kafka:seek").
func (c *Client) SetOffsets(setOffsets map[string]map[int32]kgo.EpochOffset) {
	if c == nil || len(setOffsets) == 0 {
		return
	}
	if !c.isOffline() && c.raw != nil {
		c.raw.SetOffsets(setOffsets)
	}
	emissions := c.ensureLedger().SetOffsets(setOffsets)
	if c.kv != nil && !c.kv.IsOff() {
		for _, em := range emissions {
			c.kv.RecordOutput(context.Background(), em.Output())
		}
	}
}

// PauseFetchPartitions pauses fetching on the given topic partitions, matching
// franz-go's *kgo.Client.PauseFetchPartitions signature. Updates PartitionLedger,
// emits Output(Sink: "kafka:pause") for newly passed partitions, and returns all
// currently paused partitions.
func (c *Client) PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32 {
	if c == nil {
		return map[string][]int32{}
	}
	emissions, paused := c.ensureLedger().PauseFetchPartitions(topicPartitions)
	if !c.isOffline() && c.raw != nil {
		paused = c.raw.PauseFetchPartitions(topicPartitions)
	}
	if c.kv != nil && !c.kv.IsOff() {
		for _, em := range emissions {
			c.kv.RecordOutput(context.Background(), em.Output(SinkKafkaPause))
		}
	}
	return paused
}

// ResumeFetchPartitions resumes fetching on the given topic partitions, matching
// franz-go's *kgo.Client.ResumeFetchPartitions signature. Updates PartitionLedger
// and emits Output(Sink: "kafka:resume").
func (c *Client) ResumeFetchPartitions(topicPartitions map[string][]int32) {
	if c == nil || len(topicPartitions) == 0 {
		return
	}
	if !c.isOffline() && c.raw != nil {
		c.raw.ResumeFetchPartitions(topicPartitions)
	}
	emissions := c.ensureLedger().ResumeFetchPartitions(topicPartitions)
	if c.kv != nil && !c.kv.IsOff() {
		for _, em := range emissions {
			c.kv.RecordOutput(context.Background(), em.Output(SinkKafkaResume))
		}
	}
}

// EnqueuePollRecords stages records for the next offline PollFetches or
// PollRecords call (used by WrapPollClient and deterministic consumer tests).
func (c *Client) EnqueuePollRecords(records []*kgo.Record) {
	if c == nil || len(records) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range records {
		if r != nil {
			c.pollQueue = append(c.pollQueue, cloneRecord(r))
		}
	}
}

func (c *Client) drainPollQueue() []*kgo.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pollQueue) == 0 {
		return nil
	}
	out := c.pollQueue
	c.pollQueue = nil
	return out
}

// HandleRebalance processes a rebalance event for topicPartitions through the
// Client's PartitionLedger (invoking onRevoke, resetting FetchCursor to
// CommittedOffset when HasCommitted, and invoking onAssign).
func (c *Client) HandleRebalance(ctx context.Context, topicPartitions map[string][]int32) {
	if c == nil {
		return
	}
	c.ensureLedger().Rebalance(ctx, c, topicPartitions)
}

// PollRecords returns up to maxPollRecords fetched records as kgo.Fetches.
//   - Offline/ModeReplay: filters staged records (and any ready unpaused held or
//     rewound records in PartitionLedger) through PartitionLedger.FilterForPollLimit,
//     returning nil when no records are ready.
//   - Live/ModeRecord: delegates to *kgo.Client.PollRecords and observes
//     delivered records into PartitionLedger.
func (c *Client) PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches {
	if c == nil {
		return nil
	}
	if c.isOffline() {
		staged := c.drainPollQueue()
		yielded := c.ensureLedger().FilterForPollLimit(staged, maxPollRecords)
		return recordsToFetches(yielded)
	}
	if c.raw == nil {
		return nil
	}
	fetches := c.raw.PollRecords(ctx, maxPollRecords)
	c.ensureLedger().ObserveDelivered(fetches.Records())
	return fetches
}

// PollFetches returns fetched records as kgo.Fetches.
//   - Offline/ModeReplay: filters staged records (and any ready unpaused held or
//     rewound records in PartitionLedger) through PartitionLedger.FilterForPoll,
//     returning nil when no records are ready.
//   - Live/ModeRecord: delegates to *kgo.Client.PollFetches and observes
//     delivered records into PartitionLedger.
func (c *Client) PollFetches(ctx context.Context) kgo.Fetches {
	if c == nil {
		return nil
	}
	if c.isOffline() {
		staged := c.drainPollQueue()
		yielded := c.ensureLedger().FilterForPoll(staged)
		return recordsToFetches(yielded)
	}
	if c.raw == nil {
		return nil
	}
	fetches := c.raw.PollFetches(ctx)
	c.ensureLedger().ObserveDelivered(fetches.Records())
	return fetches
}

func recordsToFetches(records []*kgo.Record) kgo.Fetches {
	if len(records) == 0 {
		return nil
	}
	byTopic := make(map[string]map[int32][]*kgo.Record)
	for _, r := range records {
		if r == nil {
			continue
		}
		pm := byTopic[r.Topic]
		if pm == nil {
			pm = make(map[int32][]*kgo.Record)
			byTopic[r.Topic] = pm
		}
		pm[r.Partition] = append(pm[r.Partition], r)
	}
	if len(byTopic) == 0 {
		return nil
	}
	topics := make([]string, 0, len(byTopic))
	for t := range byTopic {
		topics = append(topics, t)
	}
	sort.Strings(topics)

	fetchTopics := make([]kgo.FetchTopic, 0, len(topics))
	for _, topic := range topics {
		pm := byTopic[topic]
		parts := make([]int32, 0, len(pm))
		for p := range pm {
			parts = append(parts, p)
		}
		sort.Slice(parts, func(i, j int) bool { return parts[i] < parts[j] })

		fetchParts := make([]kgo.FetchPartition, 0, len(parts))
		for _, p := range parts {
			recs := pm[p]
			sort.Slice(recs, func(i, j int) bool { return recs[i].Offset < recs[j].Offset })
			hwm := recs[len(recs)-1].Offset + 1
			fetchParts = append(fetchParts, kgo.FetchPartition{
				Partition:        p,
				HighWatermark:    hwm,
				LastStableOffset: hwm,
				Records:          recs,
			})
		}
		fetchTopics = append(fetchTopics, kgo.FetchTopic{
			Topic:      topic,
			Partitions: fetchParts,
		})
	}
	return kgo.Fetches{{Topics: fetchTopics}}
}

// Produce asynchronously produces r.
// In ModeReplay (or offline client) it NEVER touches Kafka: captures the Output ("kafka:<topic>")
// and invokes promise(r, nil) synchronously.
// In ModeRecord it produces to Kafka and captures the Output upon success.
func (c *Client) Produce(ctx context.Context, r *kgo.Record, promise func(*kgo.Record, error)) {
	if c.isOffline() {
		if r != nil && c.kv != nil && !c.kv.IsOff() {
			recordProducedOutput(ctx, c.kv, r)
		}
		if promise != nil {
			promise(r, nil)
		}
		return
	}
	if c.kv == nil || c.kv.IsOff() {
		if c.raw != nil {
			c.raw.Produce(ctx, r, promise)
		} else if promise != nil {
			promise(r, errors.New("kavachkgo: nil underlying kgo.Client"))
		}
		return
	}
	if c.raw == nil {
		if promise != nil {
			promise(r, errors.New("kavachkgo: nil underlying kgo.Client"))
		}
		return
	}
	c.raw.Produce(ctx, r, func(rec *kgo.Record, err error) {
		if err == nil && rec != nil {
			recordProducedOutput(ctx, c.kv, rec)
		}
		if promise != nil {
			promise(rec, err)
		}
	})
}

// ProduceSync synchronously produces rs.
// In ModeReplay (or offline client) it NEVER touches Kafka: captures each record as an Output
// ("kafka:<topic>") and returns nil-error ProduceResults.
// In ModeRecord it produces to Kafka and captures each succeeded record as an Output.
func (c *Client) ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults {
	if c.isOffline() {
		out := make(kgo.ProduceResults, len(rs))
		for i, r := range rs {
			if r != nil && c.kv != nil && !c.kv.IsOff() {
				recordProducedOutput(ctx, c.kv, r)
			}
			out[i] = kgo.ProduceResult{Record: r, Err: nil}
		}
		return out
	}
	if c.kv == nil || c.kv.IsOff() {
		if c.raw == nil {
			out := make(kgo.ProduceResults, len(rs))
			err := errors.New("kavachkgo: nil underlying kgo.Client")
			for i, r := range rs {
				out[i] = kgo.ProduceResult{Record: r, Err: err}
			}
			return out
		}
		return c.raw.ProduceSync(ctx, rs...)
	}
	if c.raw == nil {
		out := make(kgo.ProduceResults, len(rs))
		err := errors.New("kavachkgo: nil underlying kgo.Client")
		for i, r := range rs {
			out[i] = kgo.ProduceResult{Record: r, Err: err}
		}
		return out
	}
	results := c.raw.ProduceSync(ctx, rs...)
	for _, pr := range results {
		if pr.Err == nil && pr.Record != nil {
			recordProducedOutput(ctx, c.kv, pr.Record)
		}
	}
	return results
}

// RecordToInput converts a consumed *kgo.Record into a Kavach step Input.
// Source is "kafka:<topic>", Position is "<partition>:<offset>", and Data is record.Value.
func RecordToInput(rec *kgo.Record) kavach.Input {
	if rec == nil {
		return kavach.Input{Source: "kafka:"}
	}
	var hdrs map[string]string
	if len(rec.Headers) > 0 {
		hdrs = make(map[string]string, len(rec.Headers))
		for _, h := range rec.Headers {
			hdrs[h.Key] = string(h.Value)
		}
	}
	return kavach.Input{
		Source:   "kafka:" + rec.Topic,
		Position: fmt.Sprintf("%d:%d", rec.Partition, rec.Offset),
		Key:      cloneBytes(rec.Key),
		Headers:  hdrs,
		Data:     cloneBytes(rec.Value),
	}
}

// InputToRecord reconstructs a *kgo.Record from a single-record Kavach Input during Replay.
func InputToRecord(in kavach.Input, defaultTopic string) *kgo.Record {
	topic := defaultTopic
	if t, ok := strings.CutPrefix(in.Source, "kafka:"); ok && t != "" {
		topic = t
	}
	var part int32
	var offset int64
	if in.Position != "" {
		if pStr, oStr, ok := strings.Cut(in.Position, ":"); ok {
			if p, err := strconv.ParseInt(pStr, 10, 32); err == nil {
				part = int32(p)
			}
			if o, err := strconv.ParseInt(oStr, 10, 64); err == nil {
				offset = o
			}
		}
	}
	var hdrs []kgo.RecordHeader
	if len(in.Headers) > 0 {
		keys := make([]string, 0, len(in.Headers))
		for k := range in.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		hdrs = make([]kgo.RecordHeader, 0, len(keys))
		for _, k := range keys {
			hdrs = append(hdrs, kgo.RecordHeader{Key: k, Value: []byte(in.Headers[k])})
		}
	}
	return &kgo.Record{
		Topic:     topic,
		Partition: part,
		Offset:    offset,
		Key:       cloneBytes(in.Key),
		Value:     cloneBytes(in.Data),
		Headers:   hdrs,
	}
}

// RecordsToBatchInput encodes a slice of *kgo.Record into a multi-record
// Kavach Input ("kafka-batch:<topic>", Position "<partition>:<firstOffset>-<lastOffset>",
// Data as a JSON array of BatchRecord).
func RecordsToBatchInput(records []*kgo.Record) kavach.Input {
	return recordsToBatchInput(nil, records)
}

// RecordsToScrubbedBatchInput encodes records into a multi-record
// "kafka-batch:<topic>" Kavach Input after scrubbing each record's Key and Value
// with kv's configured PII scrubber prior to base64 encoding (without mutating
// the caller's records). Headers remain plain JSON strings so kv.BeginStep's
// outer Input scrub processes them exactly once without double-tokenization.
func RecordsToScrubbedBatchInput(kv *kavach.Kavach, records []*kgo.Record) kavach.Input {
	return recordsToBatchInput(kv, records)
}

func recordsToBatchInput(kv *kavach.Kavach, records []*kgo.Record) kavach.Input {
	nonNil := make([]*kgo.Record, 0, len(records))
	for _, r := range records {
		if r != nil {
			nonNil = append(nonNil, r)
		}
	}
	if len(nonNil) == 0 {
		return kavach.Input{
			Source: BatchSourcePrefix,
			Data:   []byte("[]"),
		}
	}
	topic := nonNil[0].Topic
	part := nonNil[0].Partition
	firstOff, lastOff := nonNil[0].Offset, nonNil[0].Offset

	items := make([]BatchRecord, len(nonNil))
	for i, r := range nonNil {
		if r.Offset < firstOff {
			firstOff = r.Offset
		}
		if r.Offset > lastOff {
			lastOff = r.Offset
		}
		br := BatchRecord{
			Offset: r.Offset,
		}
		if r.Partition != part {
			p := r.Partition
			br.Partition = &p
		}
		if len(r.Key) > 0 {
			keyBytes := r.Key
			if kv != nil {
				keyBytes = kv.Scrub(cloneBytes(r.Key))
			}
			br.KeyB64 = base64.StdEncoding.EncodeToString(keyBytes)
		}
		if len(r.Value) > 0 {
			valBytes := r.Value
			if kv != nil {
				valBytes = kv.Scrub(cloneBytes(r.Value))
			}
			br.ValueB64 = base64.StdEncoding.EncodeToString(valBytes)
		}
		if len(r.Headers) > 0 {
			br.Headers = make(map[string]string, len(r.Headers))
			for _, h := range r.Headers {
				br.Headers[h.Key] = string(h.Value)
			}
		}
		if !r.Timestamp.IsZero() {
			br.TimestampMS = r.Timestamp.UTC().UnixMilli()
		}
		items[i] = br
	}
	data, _ := json.Marshal(items)
	return kavach.Input{
		Source:   BatchSourcePrefix + topic,
		Position: fmt.Sprintf("%d:%d-%d", part, firstOff, lastOff),
		Data:     data,
	}
}

// InputToRecords decodes either a multi-record "kafka-batch:<topic>" Input or a
// single-record "kafka:<topic>" Input (100% backwards-compatible, decoded into
// a 1-element []*kgo.Record slice).
func InputToRecords(in kavach.Input, defaultTopic string) ([]*kgo.Record, error) {
	if topic, ok := strings.CutPrefix(in.Source, BatchSourcePrefix); ok {
		if topic == "" {
			topic = defaultTopic
		}
		defaultPart := parseBatchPartition(in.Position)
		var items []BatchRecord
		if len(bytes.TrimSpace(in.Data)) > 0 {
			if err := json.Unmarshal(in.Data, &items); err != nil {
				return nil, fmt.Errorf("kavachkgo: decode kafka-batch payload: %w", err)
			}
		}
		recs := make([]*kgo.Record, 0, len(items))
		for i, item := range items {
			var keyBytes, valBytes []byte
			var err error
			if item.KeyB64 != "" {
				keyBytes, err = base64.StdEncoding.DecodeString(item.KeyB64)
				if err != nil {
					return nil, fmt.Errorf("kavachkgo: decode kafka-batch[%d].key_b64: %w", i, err)
				}
			}
			if item.ValueB64 != "" {
				valBytes, err = base64.StdEncoding.DecodeString(item.ValueB64)
				if err != nil {
					return nil, fmt.Errorf("kavachkgo: decode kafka-batch[%d].value_b64: %w", i, err)
				}
			}
			part := defaultPart
			if item.Partition != nil {
				part = *item.Partition
			}
			var hdrs []kgo.RecordHeader
			if len(item.Headers) > 0 {
				hkeys := make([]string, 0, len(item.Headers))
				for k := range item.Headers {
					hkeys = append(hkeys, k)
				}
				sort.Strings(hkeys)
				hdrs = make([]kgo.RecordHeader, 0, len(hkeys))
				for _, k := range hkeys {
					hdrs = append(hdrs, kgo.RecordHeader{Key: k, Value: []byte(item.Headers[k])})
				}
			}
			var ts time.Time
			if item.TimestampMS != 0 {
				ts = time.UnixMilli(item.TimestampMS).UTC()
			}
			recs = append(recs, &kgo.Record{
				Topic:     topic,
				Partition: part,
				Offset:    item.Offset,
				Key:       keyBytes,
				Value:     valBytes,
				Headers:   hdrs,
				Timestamp: ts,
			})
		}
		return recs, nil
	}
	return []*kgo.Record{InputToRecord(in, defaultTopic)}, nil
}

func parseBatchPartition(position string) int32 {
	if position == "" {
		return 0
	}
	pStr, _, ok := strings.Cut(position, ":")
	if !ok {
		pStr = position
	}
	p, err := strconv.ParseInt(pStr, 10, 32)
	if err != nil {
		return 0
	}
	return int32(p)
}

// ControlRebalanceInput builds a "kafka:control" rebalance input for topic and partitions.
func ControlRebalanceInput(topic string, partitions ...int32) kavach.Input {
	ev := ControlEvent{
		Op:    "rebalance",
		Topic: topic,
	}
	pos := topic
	if len(partitions) == 1 {
		p := partitions[0]
		ev.Partition = &p
		pos = fmt.Sprintf("%s:%d", topic, p)
	} else if len(partitions) > 1 {
		ev.Partitions = dedupSortInt32(partitions)
		pos = fmt.Sprintf("%s:%d-%d", topic, ev.Partitions[0], ev.Partitions[len(ev.Partitions)-1])
	}
	data, _ := json.Marshal(ev)
	return kavach.Input{
		Source:   ControlSource,
		Position: pos,
		Data:     data,
	}
}

// ControlRetryInput builds a "kafka:control" in-place retry trigger input for a paused partition.
func ControlRetryInput(topic string, partitions ...int32) kavach.Input {
	ev := ControlEvent{
		Op:    "retry",
		Topic: topic,
	}
	pos := topic
	if len(partitions) == 1 {
		p := partitions[0]
		ev.Partition = &p
		pos = fmt.Sprintf("%s:%d", topic, p)
	} else if len(partitions) > 1 {
		ev.Partitions = dedupSortInt32(partitions)
	}
	data, _ := json.Marshal(ev)
	return kavach.Input{
		Source:   ControlSource,
		Position: pos,
		Data:     data,
	}
}

// ControlDrainInput builds a "kafka:control" poll/drain input to yield held or rewound records.
func ControlDrainInput(topic string, partitions ...int32) kavach.Input {
	ev := ControlEvent{
		Op:    "drain",
		Topic: topic,
	}
	pos := topic
	if len(partitions) == 1 {
		p := partitions[0]
		ev.Partition = &p
		pos = fmt.Sprintf("%s:%d", topic, p)
	} else if len(partitions) > 1 {
		ev.Partitions = dedupSortInt32(partitions)
	}
	data, _ := json.Marshal(ev)
	return kavach.Input{
		Source:   ControlSource,
		Position: pos,
		Data:     data,
	}
}

// ParseControlInput parses a "kafka:control" Input into a ControlEvent.
// Returns (nil, false, nil) if in.Source != ControlSource.
func ParseControlInput(in kavach.Input) (*ControlEvent, bool, error) {
	if in.Source != ControlSource {
		return nil, false, nil
	}
	var ev ControlEvent
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return nil, true, fmt.Errorf("kavachkgo: decode kafka:control payload: %w", err)
	}
	return &ev, true, nil
}

// BatchConsumer adapts batch-style Kafka consumers with signature
// func(context.Context, []*kgo.Record) []*kgo.Record (matching Lago's ConsumerGroupConfig.ProcessRecords).
// It implements both kavach.StepRunner (for deterministic Replay via kv.ServeOrReplay)
// and kavach.Starter (for live Start(ctx) outside Replay).
type BatchConsumer struct {
	kv          *kavach.Kavach
	topic       string
	process     func(context.Context, []*kgo.Record) []*kgo.Record
	liveStart   func(context.Context)
	client      *Client
	ledger      *PartitionLedger
	mu          sync.Mutex
	lastStepSeq uint64
}

var (
	_ kavach.StepRunner = (*BatchConsumer)(nil)
	_ kavach.Starter    = (*BatchConsumer)(nil)
)

// WrapBatchHandler creates a BatchConsumer for replay and step-per-record recording.
func WrapBatchHandler(
	kv *kavach.Kavach,
	topic string,
	process func(context.Context, []*kgo.Record) []*kgo.Record,
) *BatchConsumer {
	return &BatchConsumer{
		kv:      kv,
		topic:   topic,
		process: process,
	}
}

// WrapBatchConsumer creates a BatchConsumer that also delegates Start(ctx) to liveStart
// in ModeOff / ModeRecord so kv.ServeOrReplay(consumer) works with 1 line in main.go.
func WrapBatchConsumer(
	kv *kavach.Kavach,
	topic string,
	process func(context.Context, []*kgo.Record) []*kgo.Record,
	liveStart func(context.Context),
) *BatchConsumer {
	return &BatchConsumer{
		kv:        kv,
		topic:     topic,
		process:   process,
		liveStart: liveStart,
	}
}

// WithClient attaches client (and its PartitionLedger) to BatchConsumer so
// RunStep enforces PartitionLedger.FilterForPoll and rebalance control events.
func (b *BatchConsumer) WithClient(client *Client) *BatchConsumer {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	b.client = client
	if client != nil {
		b.ledger = client.Ledger()
	}
	b.mu.Unlock()
	return b
}

// WithLedger attaches an explicit PartitionLedger to BatchConsumer.
func (b *BatchConsumer) WithLedger(ledger *PartitionLedger) *BatchConsumer {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	b.ledger = ledger
	b.mu.Unlock()
	return b
}

// Ledger returns the PartitionLedger attached to BatchConsumer (nil if none attached).
func (b *BatchConsumer) Ledger() *PartitionLedger {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ledger
}

// Reset clears the BatchConsumer's attached Client/PartitionLedger state
// (preserving rebalance callbacks and handler configuration) for a new replay session.
func (b *BatchConsumer) Reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastStepSeq = 0
	cl := b.client
	l := b.ledger
	b.mu.Unlock()
	if cl != nil {
		cl.Reset()
	} else if l != nil {
		l.Reset()
	}
}

func (b *BatchConsumer) detectSessionReset(ctx context.Context) {
	sc, ok := kavach.StepFromContext(ctx)
	if !ok || sc == nil || sc.Seq() == 0 {
		return
	}
	seq := sc.Seq()
	b.mu.Lock()
	prev := b.lastStepSeq
	shouldReset := prev > 0 && seq <= prev
	if !shouldReset {
		b.lastStepSeq = seq
	}
	b.mu.Unlock()
	if shouldReset {
		b.Reset()
		b.mu.Lock()
		b.lastStepSeq = seq
		b.mu.Unlock()
	}
}

func (b *BatchConsumer) ensureLedger() *PartitionLedger {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ledger == nil {
		if b.client != nil {
			b.ledger = b.client.Ledger()
		} else {
			b.ledger = NewPartitionLedger()
		}
	}
	return b.ledger
}

// ProcessBatch can be plugged directly into a ConsumerGroupConfig.ProcessRecords callback.
// In ModeRecord it wraps each consumed record in a Kavach BeginStep/EndStep lifecycle
// (marking uncommitted records with ErrRecordNotCommitted).
func (b *BatchConsumer) ProcessBatch(ctx context.Context, records []*kgo.Record) []*kgo.Record {
	if b.process == nil {
		return nil
	}
	if b.kv == nil || !b.kv.IsRecord() {
		return b.process(ctx, records)
	}
	committed := make([]*kgo.Record, 0, len(records))
	for _, rec := range records {
		stepCtx, sc := b.kv.BeginStep(ctx, RecordToInput(rec))
		done := b.process(stepCtx, []*kgo.Record{rec})
		if len(done) == 0 {
			_ = sc.End(ErrRecordNotCommitted)
			continue
		}
		_ = sc.End(nil)
		committed = append(committed, done...)
	}
	return committed
}

// RunStep implements kavach.StepRunner for deterministic Replay mode.
// Supports both multi-record "kafka-batch:<topic>" inputs and legacy single-record
// "kafka:<topic>" inputs, filtering through PartitionLedger.FilterForPoll when
// a ledger/client is attached or a "kafka-batch:" input is replayed.
func (b *BatchConsumer) RunStep(ctx context.Context, in kavach.Input) error {
	if b.process == nil {
		return nil
	}
	b.detectSessionReset(ctx)
	if ev, isCtrl, err := ParseControlInput(in); isCtrl {
		if err != nil {
			return err
		}
		if ev.Op == "rebalance" {
			l := b.ensureLedger()
			b.mu.Lock()
			cl := b.client
			b.mu.Unlock()
			l.Rebalance(ctx, cl, ev.EffectivePartitions(l))
		}
		return nil
	}

	records, err := InputToRecords(in, b.topic)
	if err != nil {
		return err
	}

	b.mu.Lock()
	ledger := b.ledger
	b.mu.Unlock()
	if ledger == nil && strings.HasPrefix(in.Source, BatchSourcePrefix) {
		ledger = b.ensureLedger()
	}
	if ledger != nil {
		records = ledger.FilterForPoll(records)
		if len(records) == 0 {
			return nil
		}
	}

	processed := b.process(ctx, records)
	if len(processed) < len(records) {
		return ErrRecordNotCommitted
	}
	return nil
}

// Start implements kavach.Starter for normal ModeOff / ModeRecord execution.
func (b *BatchConsumer) Start(ctx context.Context) {
	if b.liveStart != nil {
		b.liveStart(ctx)
	}
}

// Run starts the consumer with ctx in ModeOff/ModeRecord, or runs the
// deterministic kavach-host loop in ModeReplay (preserving caller's shutdown ctx).
func (b *BatchConsumer) Run(ctx context.Context) error {
	if b.kv != nil && b.kv.IsReplay() {
		return b.kv.ServeHost(b)
	}
	b.Start(ctx)
	return nil
}

// CommitLoop implements Mode A (non-bypassing commit loop wrapper), keeping the
// service's real batch-processing, prefix-commit, SetOffsets rewind (Pattern A),
// and PauseFetchPartitions + stateful in-place RecordBatch retry (Pattern B /
// Lago #894) logic inside Kavach's deterministic replay boundary.
type CommitLoop struct {
	kv        *kavach.Kavach
	client    *Client
	ledger    *PartitionLedger
	topic     string
	handle    func(context.Context, []*kgo.Record) error
	liveStart func(context.Context)

	mu            sync.Mutex
	batches       map[PartitionKey]*RecordBatch
	inPlaceHandle func(context.Context, *RecordBatch) error
	autoRetry     bool
	lastStepSeq   uint64
}

var (
	_ kavach.StepRunner = (*CommitLoop)(nil)
	_ kavach.Starter    = (*CommitLoop)(nil)
)

// WrapCommitLoop creates a Mode A CommitLoop wrapping handleBatchAndCommit with
// client's deterministic PartitionLedger.
func WrapCommitLoop(
	kv *kavach.Kavach,
	client *Client,
	topic string,
	handleBatchAndCommit func(context.Context, []*kgo.Record) error,
) *CommitLoop {
	var ledger *PartitionLedger
	if client != nil {
		ledger = client.Ledger()
	} else {
		ledger = NewPartitionLedger()
	}
	return &CommitLoop{
		kv:      kv,
		client:  client,
		ledger:  ledger,
		topic:   topic,
		handle:  handleBatchAndCommit,
		batches: make(map[PartitionKey]*RecordBatch),
	}
}

// WithLiveStart sets the live Start(ctx) entrypoint invoked outside ModeReplay.
func (c *CommitLoop) WithLiveStart(liveStart func(context.Context)) *CommitLoop {
	c.liveStart = liveStart
	return c
}

// WithInPlaceHandler registers a Pattern B (Lago #894) stateful in-place batch
// retry handler receiving a persistent *RecordBatch per (topic, partition).
// Progress bitmasks on *RecordBatch are preserved across retry rounds and
// automatically cleared when a partition is revoked/rebalanced.
func (c *CommitLoop) WithInPlaceHandler(fn func(context.Context, *RecordBatch) error) *CommitLoop {
	c.mu.Lock()
	c.inPlaceHandle = fn
	c.mu.Unlock()
	return c
}

// WithAutoRetry controls whether an incoming step for a currently paused
// partition automatically runs one in-place retry round on its retained
// RecordBatch (and drains held records if resumed). Defaults to false so
// paused batches remain visibly held until an explicit retry step or RetryPaused.
func (c *CommitLoop) WithAutoRetry(enabled bool) *CommitLoop {
	c.mu.Lock()
	c.autoRetry = enabled
	c.mu.Unlock()
	return c
}

// Ledger returns the PartitionLedger backing this CommitLoop.
func (c *CommitLoop) Ledger() *PartitionLedger { return c.ledger }

// Client returns the *Client backing this CommitLoop (may be nil).
func (c *CommitLoop) Client() *Client { return c.client }

// ActiveBatch returns the retained in-place *RecordBatch for (topic, partition),
// or nil if none is active (e.g. completed or cleared by rebalance).
func (c *CommitLoop) ActiveBatch(topic string, partition int32) *RecordBatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.batches[PartitionKey{Topic: topic, Partition: partition}]
}

// ClearBatch removes any retained in-place *RecordBatch for (topic, partition).
func (c *CommitLoop) ClearBatch(topic string, partition int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := PartitionKey{Topic: topic, Partition: partition}
	if b, ok := c.batches[key]; ok {
		b.Reset()
		delete(c.batches, key)
	}
}

// Reset clears the underlying Client/PartitionLedger state and all retained
// in-place RecordBatches (preserving rebalance callbacks and handlers).
func (c *CommitLoop) Reset() {
	c.mu.Lock()
	for _, b := range c.batches {
		b.Reset()
	}
	c.batches = make(map[PartitionKey]*RecordBatch)
	c.lastStepSeq = 0
	c.mu.Unlock()
	if c.client != nil {
		c.client.Reset()
	} else if c.ledger != nil {
		c.ledger.Reset()
	}
}

func (c *CommitLoop) detectSessionReset(ctx context.Context) {
	sc, ok := kavach.StepFromContext(ctx)
	if !ok || sc == nil || sc.Seq() == 0 {
		return
	}
	seq := sc.Seq()
	c.mu.Lock()
	prev := c.lastStepSeq
	shouldReset := prev > 0 && seq <= prev
	if !shouldReset {
		c.lastStepSeq = seq
	}
	c.mu.Unlock()
	if shouldReset {
		c.Reset()
		c.mu.Lock()
		c.lastStepSeq = seq
		c.mu.Unlock()
	}
}

// ProcessAndCommit wraps a live batch execution in ModeRecord with a
// "kafka-batch:<topic>" BeginStep/EndStep lifecycle (scrubbing record keys and
// values prior to base64 encoding) while observing delivered records in
// PartitionLedger.
func (c *CommitLoop) ProcessAndCommit(ctx context.Context, records []*kgo.Record) error {
	if len(records) == 0 {
		return nil
	}
	if c.ledger != nil {
		c.ledger.ObserveDelivered(records)
	}
	if c.kv == nil || !c.kv.IsRecord() {
		return c.dispatchYielded(ctx, records)
	}
	stepCtx, sc := c.kv.BeginStep(ctx, RecordsToScrubbedBatchInput(c.kv, records))
	err := c.dispatchYielded(stepCtx, records)
	return sc.End(err)
}

// RunStep implements kavach.StepRunner for deterministic Replay mode.
func (c *CommitLoop) RunStep(ctx context.Context, in kavach.Input) error {
	c.detectSessionReset(ctx)

	if ev, isCtrl, err := ParseControlInput(in); isCtrl {
		if err != nil {
			return err
		}
		return c.handleControl(ctx, ev)
	}

	decoded, err := InputToRecords(in, c.topic)
	if err != nil {
		return err
	}

	// Track which partitions appeared in this incoming batch before filtering.
	var incomingKeys []PartitionKey
	seenKey := make(map[PartitionKey]struct{})
	for _, r := range decoded {
		if r == nil {
			continue
		}
		k := PartitionKey{Topic: r.Topic, Partition: r.Partition}
		if _, ok := seenKey[k]; !ok {
			seenKey[k] = struct{}{}
			incomingKeys = append(incomingKeys, k)
		}
	}
	sortPartitionKeys(incomingKeys)

	yielded := c.ledger.FilterForPoll(decoded)
	if len(yielded) == 0 {
		c.mu.Lock()
		autoRetry := c.autoRetry
		c.mu.Unlock()
		if autoRetry {
			var firstErr error
			for _, k := range incomingKeys {
				if c.ledger.IsPaused(k.Topic, k.Partition) && c.ActiveBatch(k.Topic, k.Partition) != nil {
					if rErr := c.RetryPaused(ctx, k.Topic, k.Partition); rErr != nil && firstErr == nil {
						firstErr = rErr
					}
				}
			}
			return firstErr
		}
		return nil
	}
	return c.dispatchYielded(ctx, yielded)
}

func (c *CommitLoop) handleControl(ctx context.Context, ev *ControlEvent) error {
	tp := ev.EffectivePartitions(c.ledger)
	switch strings.ToLower(strings.TrimSpace(ev.Op)) {
	case "rebalance":
		// Invoke onRevoke first (so it may inspect ActiveBatch or commit completed
		// prefixes), then clear in-memory Pattern B RecordBatches for revoked
		// partitions and reset FetchCursor = CommittedOffset before onAssign.
		c.ledger.rebalanceWithAfterRevoke(ctx, c.client, tp, func() {
			for topic, parts := range tp {
				for _, p := range parts {
					c.ClearBatch(topic, p)
				}
			}
		})
		return nil

	case "retry":
		var firstErr error
		for _, topic := range sortedTopicKeys(tp) {
			for _, p := range tp[topic] {
				if err := c.RetryPaused(ctx, topic, p); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr

	case "drain", "poll":
		var firstErr error
		for _, topic := range sortedTopicKeys(tp) {
			for _, p := range tp[topic] {
				if err := c.DrainHeld(ctx, topic, p); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr

	default:
		return fmt.Errorf("kavachkgo: unknown kafka:control op %q", ev.Op)
	}
}

func (c *CommitLoop) dispatchYielded(ctx context.Context, yielded []*kgo.Record) error {
	c.mu.Lock()
	inPlace := c.inPlaceHandle
	handle := c.handle
	c.mu.Unlock()

	if inPlace != nil {
		grouped := make(map[PartitionKey][]*kgo.Record)
		for _, r := range yielded {
			if r == nil {
				continue
			}
			k := PartitionKey{Topic: r.Topic, Partition: r.Partition}
			grouped[k] = append(grouped[k], r)
		}
		keys := make([]PartitionKey, 0, len(grouped))
		for k := range grouped {
			keys = append(keys, k)
		}
		sortPartitionKeys(keys)

		var firstErr error
		for _, k := range keys {
			batch := NewRecordBatch(grouped[k])
			batch.Epoch = c.ledger.Epoch(k)
			c.mu.Lock()
			c.batches[k] = batch
			c.mu.Unlock()

			err := inPlace(ctx, batch)
			if batch.AllComplete() {
				c.mu.Lock()
				if c.batches[k] == batch {
					delete(c.batches, k)
				}
				c.mu.Unlock()
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	if handle != nil {
		return handle(ctx, yielded)
	}
	return nil
}

// RetryPaused runs one in-place retry round for the retained *RecordBatch on
// (topic, partition). If the retry completes and resumes the partition
// (Paused == false), any records held while paused are automatically drained
// and dispatched.
func (c *CommitLoop) RetryPaused(ctx context.Context, topic string, partition int32) error {
	key := PartitionKey{Topic: topic, Partition: partition}
	c.mu.Lock()
	batch := c.batches[key]
	inPlace := c.inPlaceHandle
	handle := c.handle
	c.mu.Unlock()

	if batch == nil {
		if !c.ledger.IsPaused(topic, partition) {
			return c.DrainHeld(ctx, topic, partition)
		}
		return nil
	}

	var err error
	if inPlace != nil {
		err = inPlace(ctx, batch)
	} else if handle != nil {
		err = handle(ctx, batch.Pending())
	}

	if batch.AllComplete() {
		c.mu.Lock()
		if c.batches[key] == batch {
			delete(c.batches, key)
		}
		c.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if !c.ledger.IsPaused(topic, partition) {
		return c.DrainHeld(ctx, topic, partition)
	}
	return nil
}

// DrainHeld yields any unpaused ready records (held while paused or rewound via
// SetOffsets/Rebalance) for (topic, partition) and dispatches them through the
// CommitLoop.
func (c *CommitLoop) DrainHeld(ctx context.Context, topic string, partition int32) error {
	ready := c.ledger.DrainHeld(topic, partition)
	if len(ready) == 0 {
		return nil
	}
	return c.dispatchYielded(ctx, ready)
}

// Start implements kavach.Starter for normal ModeOff / ModeRecord execution.
func (c *CommitLoop) Start(ctx context.Context) {
	if c.liveStart != nil {
		c.liveStart(ctx)
	}
}

// Run starts the consumer with ctx in ModeOff/ModeRecord, or runs the
// deterministic kavach-host loop in ModeReplay.
func (c *CommitLoop) Run(ctx context.Context) error {
	if c.kv != nil && c.kv.IsReplay() {
		return c.kv.ServeHost(c)
	}
	c.Start(ctx)
	return nil
}

// PollOption configures WrapPollClient (Mode B).
type PollOption func(*pollConfig)

type pollConfig struct {
	topic     string
	client    *Client
	raw       *kgo.Client
	kgoOpts   []kgo.Opt
	offline   bool
	onRevoke  func(context.Context, *Client, map[string][]int32)
	onAssign  func(context.Context, *Client, map[string][]int32)
	pollStep  func(context.Context, *Client) error
	liveStart func(context.Context)
	liveServe func(context.Context) error
}

// WithTopic sets the default topic used when decoding Inputs without a topic suffix.
func WithTopic(topic string) PollOption {
	return func(cfg *pollConfig) { cfg.topic = topic }
}

// WithClient reuses an existing *kavachkgo.Client inside WrapPollClient.
func WithClient(client *Client) PollOption {
	return func(cfg *pollConfig) { cfg.client = client }
}

// WithRawClient wraps an existing *kgo.Client inside WrapPollClient outside Replay.
func WithRawClient(raw *kgo.Client) PollOption {
	return func(cfg *pollConfig) { cfg.raw = raw }
}

// WithKgoOpts passes franz-go kgo.Opt options used to construct a live *kgo.Client
// outside ModeReplay/offline mode.
func WithKgoOpts(opts ...kgo.Opt) PollOption {
	return func(cfg *pollConfig) { cfg.kgoOpts = append(cfg.kgoOpts, opts...) }
}

// WithOffline forces WrapPollClient to run offline without dialing Kafka in any mode.
func WithOffline(offline bool) PollOption {
	return func(cfg *pollConfig) { cfg.offline = offline }
}

// OnPartitionsRevoked registers the rebalance revocation callback for both
// offline "kafka:control" rebalances and live franz-go consumer groups.
func OnPartitionsRevoked(fn func(context.Context, *Client, map[string][]int32)) PollOption {
	return func(cfg *pollConfig) { cfg.onRevoke = fn }
}

// OnPartitionsAssigned registers the rebalance assignment callback for both
// offline "kafka:control" rebalances and live franz-go consumer groups.
func OnPartitionsAssigned(fn func(context.Context, *Client, map[string][]int32)) PollOption {
	return func(cfg *pollConfig) { cfg.onAssign = fn }
}

// WithPollStep configures the single-iteration poll body (e.g. ConsumerGroup.pollRecords)
// invoked per Kavach step during Replay mode.
func WithPollStep(fn func(context.Context, *Client) error) PollOption {
	return func(cfg *pollConfig) { cfg.pollStep = fn }
}

// WithLiveStart sets the live Start(ctx) loop executed outside ModeReplay.
func WithLiveStart(fn func(context.Context)) PollOption {
	return func(cfg *pollConfig) { cfg.liveStart = fn }
}

// WithLiveServe sets the live Serve(ctx) loop executed outside ModeReplay.
func WithLiveServe(fn func(context.Context) error) PollOption {
	return func(cfg *pollConfig) { cfg.liveServe = fn }
}

// PollClient implements Mode B (step-driven PollFetches / PollRecords client
// wrapper) so full ConsumerGroup.poll loops with PauseFetchPartitions,
// ResumeFetchPartitions, OnPartitionsRevoked/Assigned, CommitRecords, and
// SetOffsets run deterministically offline without a broker.
type PollClient struct {
	*Client
	topic       string
	pollStep    func(context.Context, *Client) error
	liveStart   func(context.Context)
	liveServe   func(context.Context) error
	mu          sync.Mutex
	lastStepSeq uint64
}

var (
	_ kavach.StepRunner = (*PollClient)(nil)
	_ kavach.Server     = (*PollClient)(nil)
	_ kavach.Starter    = (*PollClient)(nil)
)

// WrapPollClient constructs a Mode B *PollClient with step-driven PollFetches /
// PollRecords, PartitionLedger enforcement, and rebalance hooks.
// In ModeReplay (or WithOffline(true)) it NEVER creates a real *kgo.Client or
// dials any Kafka broker.
func WrapPollClient(kv *kavach.Kavach, opts ...PollOption) (*PollClient, error) {
	var cfg pollConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	var client *Client
	switch {
	case cfg.client != nil:
		client = cfg.client
		if cfg.offline {
			client.offline = true
		}
	case cfg.offline || (kv != nil && kv.IsReplay()):
		client = NewOfflineClient(kv)
	case cfg.raw != nil:
		client = Wrap(kv, cfg.raw)
	case len(cfg.kgoOpts) > 0:
		client = &Client{
			kv:                 kv,
			ledger:             NewPartitionLedger(),
			commitGatewayCheck: true,
		}
		kgoOpts := append([]kgo.Opt(nil), cfg.kgoOpts...)
		if cfg.onRevoke != nil {
			onRevoke := cfg.onRevoke
			kgoOpts = append(kgoOpts, kgo.OnPartitionsRevoked(func(ctx context.Context, _ *kgo.Client, revoked map[string][]int32) {
				onRevoke(ctx, client, revoked)
			}))
		}
		if cfg.onAssign != nil {
			onAssign := cfg.onAssign
			kgoOpts = append(kgoOpts, kgo.OnPartitionsAssigned(func(ctx context.Context, _ *kgo.Client, assigned map[string][]int32) {
				onAssign(ctx, client, assigned)
			}))
		}
		raw, err := kgo.NewClient(kgoOpts...)
		if err != nil {
			return nil, err
		}
		client.raw = raw
	default:
		client = NewOfflineClient(kv)
	}

	if cfg.onRevoke != nil {
		client.Ledger().SetOnRevoke(cfg.onRevoke)
	}
	if cfg.onAssign != nil {
		client.Ledger().SetOnAssign(cfg.onAssign)
	}

	return &PollClient{
		Client:    client,
		topic:     cfg.topic,
		pollStep:  cfg.pollStep,
		liveStart: cfg.liveStart,
		liveServe: cfg.liveServe,
	}, nil
}

// Reset resets the embedded Client/PartitionLedger state for a new replay session.
func (p *PollClient) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.lastStepSeq = 0
	p.mu.Unlock()
	if p.Client != nil {
		p.Client.Reset()
	}
}

func (p *PollClient) detectSessionReset(ctx context.Context) {
	sc, ok := kavach.StepFromContext(ctx)
	if !ok || sc == nil || sc.Seq() == 0 {
		return
	}
	seq := sc.Seq()
	p.mu.Lock()
	prev := p.lastStepSeq
	shouldReset := prev > 0 && seq <= prev
	if !shouldReset {
		p.lastStepSeq = seq
	}
	p.mu.Unlock()
	if shouldReset {
		p.Reset()
		p.mu.Lock()
		p.lastStepSeq = seq
		p.mu.Unlock()
	}
}

// PollStep decodes a single Kavach Input (handling "kafka:control" rebalances
// or staging "kafka-batch:<topic>" / "kafka:<topic>" records) and invokes
// PollFetches(ctx) to return the resulting kgo.Fetches.
func (p *PollClient) PollStep(ctx context.Context, in kavach.Input) (kgo.Fetches, error) {
	p.detectSessionReset(ctx)

	if ev, isCtrl, err := ParseControlInput(in); isCtrl {
		if err != nil {
			return nil, err
		}
		switch strings.ToLower(strings.TrimSpace(ev.Op)) {
		case "rebalance":
			p.HandleRebalance(ctx, ev.EffectivePartitions(p.Ledger()))
			return nil, nil
		case "drain", "poll":
			return p.PollFetches(ctx), nil
		default:
			return nil, fmt.Errorf("kavachkgo: unknown kafka:control op %q", ev.Op)
		}
	}

	records, err := InputToRecords(in, p.topic)
	if err != nil {
		return nil, err
	}
	p.EnqueuePollRecords(records)
	return p.PollFetches(ctx), nil
}

// RunStep implements kavach.StepRunner for deterministic Replay mode.
// Handles "kafka:control" rebalances directly and stages record inputs before
// invoking the configured WithPollStep handler (which calls PollFetches or
// PollRecords on *Client).
func (p *PollClient) RunStep(ctx context.Context, in kavach.Input) error {
	p.detectSessionReset(ctx)

	if ev, isCtrl, err := ParseControlInput(in); isCtrl {
		if err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(ev.Op)) {
		case "rebalance":
			p.HandleRebalance(ctx, ev.EffectivePartitions(p.Ledger()))
			return nil
		case "drain", "poll", "retry":
			if p.pollStep != nil {
				return p.pollStep(ctx, p.Client)
			}
			_ = p.PollFetches(ctx)
			return nil
		default:
			return fmt.Errorf("kavachkgo: unknown kafka:control op %q", ev.Op)
		}
	}

	records, err := InputToRecords(in, p.topic)
	if err != nil {
		return err
	}
	p.EnqueuePollRecords(records)
	if p.pollStep != nil {
		return p.pollStep(ctx, p.Client)
	}
	_ = p.PollFetches(ctx)
	return nil
}

// RecordBatchStep wraps a live polled batch in ModeRecord with a PII-scrubbed
// "kafka-batch:<topic>" BeginStep/EndStep lifecycle while observing delivered
// records in PartitionLedger. Outside ModeRecord it invokes fn directly.
func (p *PollClient) RecordBatchStep(
	ctx context.Context,
	records []*kgo.Record,
	fn func(context.Context, []*kgo.Record) error,
) error {
	if fn == nil {
		return nil
	}
	if len(records) > 0 && p != nil && p.Client != nil {
		p.Client.Ledger().ObserveDelivered(records)
	}
	if p == nil || p.kv == nil || !p.kv.IsRecord() {
		return fn(ctx, records)
	}
	stepCtx, sc := p.kv.BeginStep(ctx, RecordsToScrubbedBatchInput(p.kv, records))
	err := fn(stepCtx, records)
	return sc.End(err)
}

// Start implements kavach.Starter for normal ModeOff / ModeRecord execution.
func (p *PollClient) Start(ctx context.Context) {
	if p.liveStart != nil {
		p.liveStart(ctx)
		return
	}
	if p.liveServe != nil {
		_ = p.liveServe(ctx)
	}
}

// Serve implements kavach.Server for normal ModeOff / ModeRecord execution.
func (p *PollClient) Serve(ctx context.Context) error {
	if p.liveServe != nil {
		return p.liveServe(ctx)
	}
	if p.liveStart != nil {
		p.liveStart(ctx)
	}
	return nil
}

// Run runs the poll consumer normally in ModeOff/ModeRecord, or serves the
// deterministic kavach-host loop in ModeReplay.
func (p *PollClient) Run(ctx context.Context) error {
	if p.kv != nil && p.kv.IsReplay() {
		return p.kv.ServeHost(p)
	}
	return p.Serve(ctx)
}

// RecordConsumer adapts single-record Kafka handlers func(context.Context, *kgo.Record) error.
// Implements both kavach.StepRunner and kavach.Server.
type RecordConsumer struct {
	kv        *kavach.Kavach
	topic     string
	handle    func(context.Context, *kgo.Record) error
	liveServe func(context.Context) error
}

var (
	_ kavach.StepRunner = (*RecordConsumer)(nil)
	_ kavach.Server     = (*RecordConsumer)(nil)
)

// WrapHandler creates a single-record Kafka consumer runner compatible with kv.ServeOrReplay.
func WrapHandler(
	kv *kavach.Kavach,
	topic string,
	handle func(context.Context, *kgo.Record) error,
	liveServe func(context.Context) error,
) *RecordConsumer {
	return &RecordConsumer{
		kv:        kv,
		topic:     topic,
		handle:    handle,
		liveServe: liveServe,
	}
}

// HandleRecord wraps a single live consumed record in BeginStep/EndStep in ModeRecord.
func (c *RecordConsumer) HandleRecord(ctx context.Context, rec *kgo.Record) error {
	if c.handle == nil {
		return nil
	}
	if c.kv == nil || !c.kv.IsRecord() {
		return c.handle(ctx, rec)
	}
	stepCtx, sc := c.kv.BeginStep(ctx, RecordToInput(rec))
	err := c.handle(stepCtx, rec)
	_ = sc.End(err)
	return err
}

// RunStep implements kavach.StepRunner for deterministic Replay mode.
func (c *RecordConsumer) RunStep(ctx context.Context, in kavach.Input) error {
	if c.handle == nil {
		return nil
	}
	return c.handle(ctx, InputToRecord(in, c.topic))
}

// Serve implements kavach.Server for normal ModeOff / ModeRecord execution.
func (c *RecordConsumer) Serve(ctx context.Context) error {
	if c.liveServe != nil {
		return c.liveServe(ctx)
	}
	return nil
}

// NewRecordHook returns a lightweight kgo.Hook (HookProduceRecordUnbuffered)
// for recording produced Kafka records when passing kgo.WithHooks(...) to a raw *kgo.Client.
func NewRecordHook(kv *kavach.Kavach) kgo.Hook {
	return &produceRecordHook{kv: kv}
}

type produceRecordHook struct {
	kv *kavach.Kavach
}

var _ kgo.HookProduceRecordUnbuffered = (*produceRecordHook)(nil)

func (h *produceRecordHook) OnProduceRecordUnbuffered(r *kgo.Record, err error) {
	if h.kv == nil || !h.kv.IsRecord() || err != nil || r == nil {
		return
	}
	recordProducedOutput(context.Background(), h.kv, r)
}

func recordProducedOutput(ctx context.Context, kv *kavach.Kavach, r *kgo.Record) {
	if kv == nil || r == nil {
		return
	}
	kv.RecordOutput(ctx, kavach.Output{
		Sink: "kafka:" + r.Topic,
		Key:  string(r.Key),
		Data: encodeOutputData(r),
	})
}

// encodeOutputData returns record.Value directly when it is valid JSON (so
// declarative invariants like $.transaction_id match out of the box), or wraps
// non-JSON/empty payloads in a structured JSON envelope.
func encodeOutputData(r *kgo.Record) []byte {
	trimmed := bytes.TrimSpace(r.Value)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		var compact bytes.Buffer
		if json.Compact(&compact, trimmed) == nil {
			return compact.Bytes()
		}
		return cloneBytes(trimmed)
	}
	env := struct {
		Topic   string            `json:"topic"`
		Key     string            `json:"key,omitempty"`
		Value   []byte            `json:"value,omitempty"`
		Headers map[string]string `json:"headers,omitempty"`
	}{
		Topic: r.Topic,
		Key:   string(r.Key),
		Value: r.Value,
	}
	if len(r.Headers) > 0 {
		env.Headers = make(map[string]string, len(r.Headers))
		for _, h := range r.Headers {
			env.Headers[h.Key] = string(h.Value)
		}
	}
	b, _ := json.Marshal(env)
	return b
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}
