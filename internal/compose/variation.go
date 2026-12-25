package compose

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Workload variations: how the workload's events are framed and ordered. They
// are part of a schedule like faults are, but act on the workload as a whole
// and so have no step.
const (
	KindBatch FaultKind = "batch" // batch=N: send N events at a time
	KindOrder FaultKind = "order" // order=late: send the events in another order
)

// Event orders for KindOrder. Without one, events keep their recorded order.
const (
	OrderReverse = "reverse" // last event first
	OrderShuffle = "shuffle" // a permutation chosen by the schedule's seed
	OrderLate    = "late"    // one event, chosen by the seed, arrives after all others
)

var (
	allOrders         = []string{OrderLate, OrderReverse, OrderShuffle}
	defaultBatchSizes = []int{1, 2, 10, 100}
)

// isVariation reports whether a varies the workload rather than injecting a fault.
func (a FaultAction) isVariation() bool { return a.Kind == KindBatch || a.Kind == KindOrder }

// parseVariation parses the value of a batch= or order= token.
func parseVariation(kind FaultKind, spec, tok string) (FaultAction, error) {
	if kind == KindBatch {
		n, err := strconv.Atoi(spec)
		if err != nil || n <= 0 {
			return FaultAction{}, fmt.Errorf("compose: invalid batch size in %q", tok)
		}
		return FaultAction{Kind: KindBatch, BatchSize: n}, nil
	}
	if !slices.Contains(allOrders, spec) {
		return FaultAction{}, fmt.Errorf("compose: unknown order in %q (want %s)", tok, strings.Join(allOrders, ", "))
	}
	return FaultAction{Kind: KindOrder, Order: spec}, nil
}

// variation returns the schedule's batch size (0 if it sets none) and order.
func (s Schedule) variation() (batch int, order string) {
	for _, a := range s.Actions {
		switch a.Kind {
		case KindBatch:
			batch = a.BatchSize
		case KindOrder:
			order = a.Order
		}
	}
	return batch, order
}

// generateVariation picks a batch size, an order or both from what the
// workload supports, leaving out the baseline's own batch size.
func generateVariation(wl WorkloadConfig, excluded map[FaultKind]bool, rng *rand.Rand) []FaultAction {
	var sizes []int
	if len(wl.BatchSizes) > 1 && !excluded[KindBatch] {
		sizes = wl.BatchSizes[1:]
	}
	var orders []string
	if !excluded[KindOrder] {
		orders = wl.Orders
	}
	if len(sizes) == 0 && len(orders) == 0 {
		return nil
	}
	withBatch, withOrder := len(sizes) > 0, len(orders) > 0
	if withBatch && withOrder {
		pick := rng.IntN(3)
		withBatch, withOrder = pick != 0, pick != 1
	}
	var out []FaultAction
	if withBatch {
		out = append(out, FaultAction{Kind: KindBatch, BatchSize: sizes[rng.IntN(len(sizes))]})
	}
	if withOrder {
		out = append(out, FaultAction{Kind: KindOrder, Order: orders[rng.IntN(len(orders))]})
	}
	return out
}

// reorder returns items in the given order; seed decides shuffle and late.
func reorder[T any](items []T, order string, seed int64) []T {
	out := slices.Clone(items)
	if len(out) < 2 {
		return out
	}
	rng := rand.New(rand.NewPCG(uint64(seed), 0x6f72646572))
	switch order {
	case OrderReverse:
		slices.Reverse(out)
	case OrderShuffle:
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	case OrderLate:
		i := rng.IntN(len(out) - 1) // never the last one, which is there already
		late := out[i]
		out = append(slices.Delete(out, i, i+1), late)
	}
	return out
}

// readEvents reads the workload's events, one per line.
func readEvents(cfg *ComposeConfig) ([][]byte, error) {
	raw, err := os.ReadFile(resolveComposePath(cfg.BaseDir, cfg.Workload.Events))
	if err != nil {
		return nil, fmt.Errorf("compose: read workload events: %w", err)
	}
	var events [][]byte
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) > 0 {
			events = append(events, line)
		}
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("compose: workload events file %s is empty", cfg.Workload.Events)
	}
	return events, nil
}

// writeBatches writes the workload's events to dir, one file per batch, in the
// order and batch size of sched. The names sort in sending order.
func writeBatches(dir string, cfg *ComposeConfig, sched Schedule) error {
	events, err := readEvents(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	stale, err := filepath.Glob(filepath.Join(dir, "batch-*.jsonl"))
	if err != nil {
		return err
	}
	for _, f := range stale { // from an earlier export with smaller batches
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	size, order := effectiveVariation(cfg, sched)
	n := 0
	for batch := range slices.Chunk(reorder(events, order, sched.Seed), size) {
		n++
		data := append(bytes.Join(batch, []byte("\n")), '\n')
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("batch-%06d.jsonl", n)), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// effectiveVariation is sched's variation with the baseline's batch size, the
// first configured one, filled in.
func effectiveVariation(cfg *ComposeConfig, sched Schedule) (batch int, order string) {
	batch, order = sched.variation()
	if batch == 0 {
		batch = 1
		if len(cfg.Workload.BatchSizes) > 0 {
			batch = cfg.Workload.BatchSizes[0]
		}
	}
	return batch, order
}

func validateVariations(wl WorkloadConfig) error {
	for _, n := range wl.BatchSizes {
		if n <= 0 {
			return fmt.Errorf("compose: workload batch_sizes must be positive, got %d", n)
		}
	}
	for _, o := range wl.Orders {
		if !slices.Contains(allOrders, o) {
			return fmt.Errorf("compose: unknown workload order %q (want %s)", o, strings.Join(allOrders, ", "))
		}
	}
	return nil
}

// distinctBatchSizes drops sizes that frame n events the way an earlier size
// does: every size of n or more sends them all at once.
func distinctBatchSizes(sizes []int, n int) []int {
	var out []int
	for _, s := range sizes {
		if s = min(s, n); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// orderedRequests returns the built-in HTTP workload in the order of sched.
func orderedRequests(cfg *ComposeConfig, sched Schedule) []HTTPWorkloadStep {
	_, order := sched.variation()
	return reorder(cfg.Workload.HTTPRequests, order, sched.Seed)
}
