package replay

import (
	"container/heap"
	"math"
	"strings"
)

// DefaultSeedEnergy is the initial mutation energy assigned to a newly invested seed.
const DefaultSeedEnergy = 8

// Feedback scores an evaluated schedule for SeedPool investment and revision.
type Feedback struct {
	Valid bool    `json:"valid"`
	Score float64 `json:"score"`
}

// Seed is one candidate input retained in a SeedPool with its Feedback and remaining Energy.
type Seed[T any] struct {
	Input    T
	Feedback Feedback
	Energy   int
}

// SeedPool manages prioritized or queued seeds for Phase 2 hill climbing.
type SeedPool[T any] interface {
	Invest(input T, fb Feedback)
	Revise()
	Sample() (T, bool)
	Best() (*Seed[T], bool)
	Useful(fb Feedback) bool
}

// NewSeedPool constructs a SeedPool ("heap" default or "fifo") with the given initial energy.
func NewSeedPool[T any](kind string, defaultEnergy int) SeedPool[T] {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "fifo":
		return NewFifoSeedPool[T](defaultEnergy)
	default:
		return NewHeapSeedPool[T](defaultEnergy)
	}
}

type heapSeedEntry[T any] struct {
	seed Seed[T]
	seq  uint64
	idx  int
}

type maxSeedHeap[T any] []*heapSeedEntry[T]

func (h maxSeedHeap[T]) Len() int { return len(h) }

func (h maxSeedHeap[T]) Less(i, j int) bool {
	if h[i].seed.Feedback.Score != h[j].seed.Feedback.Score {
		return h[i].seed.Feedback.Score > h[j].seed.Feedback.Score
	}
	return h[i].seq < h[j].seq
}

func (h maxSeedHeap[T]) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idx = i
	h[j].idx = j
}

func (h *maxSeedHeap[T]) Push(x any) {
	e := x.(*heapSeedEntry[T])
	e.idx = len(*h)
	*h = append(*h, e)
}

func (h *maxSeedHeap[T]) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.idx = -1
	*h = old[:n-1]
	return e
}

// HeapSeedPool prioritizes the highest-scoring seed and decays energy on useless mutations.
type HeapSeedPool[T any] struct {
	items             maxSeedHeap[T]
	bySeq             map[uint64]*heapSeedEntry[T]
	defaultEnergy     int
	nextSeq           uint64
	lastSampledSeq    uint64
	anyPositiveUseful bool
}

// NewHeapSeedPool returns a max-heap SeedPool with the given initial energy (default 8).
func NewHeapSeedPool[T any](defaultEnergy int) *HeapSeedPool[T] {
	if defaultEnergy <= 0 {
		defaultEnergy = DefaultSeedEnergy
	}
	return &HeapSeedPool[T]{
		bySeq:         make(map[uint64]*heapSeedEntry[T]),
		defaultEnergy: defaultEnergy,
	}
}

// SetAnyPositiveUseful configures Useful to accept any valid positive score (appropriate
// when Feedback.Score already measures incremental novelty over a global seen set).
func (p *HeapSeedPool[T]) SetAnyPositiveUseful(v bool) {
	p.anyPositiveUseful = v
}

// Len returns the number of seeds currently retained in the pool.
func (p *HeapSeedPool[T]) Len() int {
	return len(p.items)
}

// Invest inserts input with fb into the heap when fb is valid.
func (p *HeapSeedPool[T]) Invest(input T, fb Feedback) {
	if !fb.Valid || math.IsNaN(fb.Score) || math.IsInf(fb.Score, 0) {
		return
	}
	p.nextSeq++
	entry := &heapSeedEntry[T]{
		seed: Seed[T]{
			Input:    input,
			Feedback: fb,
			Energy:   p.defaultEnergy,
		},
		seq: p.nextSeq,
	}
	p.bySeq[entry.seq] = entry
	heap.Push(&p.items, entry)
}

// Sample returns the highest-scoring seed's input without removing it.
func (p *HeapSeedPool[T]) Sample() (T, bool) {
	if len(p.items) == 0 {
		var zero T
		p.lastSampledSeq = 0
		return zero, false
	}
	top := p.items[0]
	p.lastSampledSeq = top.seq
	return top.seed.Input, true
}

// Revise decays the energy of the last sampled seed (or the current best seed) and drops it at 0.
func (p *HeapSeedPool[T]) Revise() {
	if len(p.items) == 0 {
		return
	}
	target := p.items[0]
	if p.lastSampledSeq != 0 {
		if sampled, ok := p.bySeq[p.lastSampledSeq]; ok && sampled.idx >= 0 {
			target = sampled
		}
	}
	target.seed.Energy--
	if target.seed.Energy <= 0 {
		delete(p.bySeq, target.seq)
		if p.lastSampledSeq == target.seq {
			p.lastSampledSeq = 0
		}
		heap.Remove(&p.items, target.idx)
	}
}

// Best returns a copy of the highest-scoring seed in the heap.
func (p *HeapSeedPool[T]) Best() (*Seed[T], bool) {
	if len(p.items) == 0 {
		return nil, false
	}
	cp := p.items[0].seed
	return &cp, true
}

// Useful reports whether fb improves the pool (strictly beats Best unless configured for novelty deltas).
func (p *HeapSeedPool[T]) Useful(fb Feedback) bool {
	if !fb.Valid || math.IsNaN(fb.Score) || math.IsInf(fb.Score, 0) || fb.Score <= 0 {
		return false
	}
	if p.anyPositiveUseful || len(p.items) == 0 {
		return true
	}
	return fb.Score > p.items[0].seed.Feedback.Score
}

type fifoSeedEntry[T any] struct {
	seed Seed[T]
	seq  uint64
}

// FifoSeedPool processes seeds in FIFO queue order, decaying energy on useless mutations.
type FifoSeedPool[T any] struct {
	queue          []*fifoSeedEntry[T]
	bySeq          map[uint64]*fifoSeedEntry[T]
	defaultEnergy  int
	nextSeq        uint64
	lastSampledSeq uint64
}

// NewFifoSeedPool returns a FIFO SeedPool with the given initial energy (default 8).
func NewFifoSeedPool[T any](defaultEnergy int) *FifoSeedPool[T] {
	if defaultEnergy <= 0 {
		defaultEnergy = DefaultSeedEnergy
	}
	return &FifoSeedPool[T]{
		bySeq:         make(map[uint64]*fifoSeedEntry[T]),
		defaultEnergy: defaultEnergy,
	}
}

// Len returns the number of seeds currently retained in the queue.
func (p *FifoSeedPool[T]) Len() int {
	return len(p.queue)
}

// Invest appends input with fb to the tail of the FIFO queue when fb is valid.
func (p *FifoSeedPool[T]) Invest(input T, fb Feedback) {
	if !fb.Valid || math.IsNaN(fb.Score) || math.IsInf(fb.Score, 0) {
		return
	}
	p.nextSeq++
	entry := &fifoSeedEntry[T]{
		seed: Seed[T]{
			Input:    input,
			Feedback: fb,
			Energy:   p.defaultEnergy,
		},
		seq: p.nextSeq,
	}
	p.bySeq[entry.seq] = entry
	p.queue = append(p.queue, entry)
}

// Sample returns the oldest active seed's input without removing it.
func (p *FifoSeedPool[T]) Sample() (T, bool) {
	if len(p.queue) == 0 {
		var zero T
		p.lastSampledSeq = 0
		return zero, false
	}
	head := p.queue[0]
	p.lastSampledSeq = head.seq
	return head.seed.Input, true
}

// Revise decays the energy of the last sampled seed (or front seed) and drops it at 0.
func (p *FifoSeedPool[T]) Revise() {
	if len(p.queue) == 0 {
		return
	}
	targetIdx := 0
	if p.lastSampledSeq != 0 {
		for i, e := range p.queue {
			if e.seq == p.lastSampledSeq {
				targetIdx = i
				break
			}
		}
	}
	target := p.queue[targetIdx]
	target.seed.Energy--
	if target.seed.Energy <= 0 {
		delete(p.bySeq, target.seq)
		if p.lastSampledSeq == target.seq {
			p.lastSampledSeq = 0
		}
		p.queue = append(p.queue[:targetIdx], p.queue[targetIdx+1:]...)
	}
}

// Best returns a copy of the highest-scoring seed currently in the FIFO pool.
func (p *FifoSeedPool[T]) Best() (*Seed[T], bool) {
	if len(p.queue) == 0 {
		return nil, false
	}
	best := p.queue[0]
	for _, e := range p.queue[1:] {
		if e.seed.Feedback.Score > best.seed.Feedback.Score {
			best = e
		}
	}
	cp := best.seed
	return &cp, true
}

// Useful reports whether fb is valid with a strictly positive score.
func (p *FifoSeedPool[T]) Useful(fb Feedback) bool {
	if !fb.Valid || math.IsNaN(fb.Score) || math.IsInf(fb.Score, 0) {
		return false
	}
	return fb.Score > 0
}
