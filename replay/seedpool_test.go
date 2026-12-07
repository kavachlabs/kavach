package replay_test

import (
	"math"
	"testing"

	"github.com/kavachlabs/kavach/replay"
)

func TestHeapSeedPoolOrderingDecayAndDrop(t *testing.T) {
	pool := replay.NewHeapSeedPool[string](0) // default energy = 8

	if _, ok := pool.Sample(); ok {
		t.Fatal("expected empty pool Sample() to return false")
	}
	if _, ok := pool.Best(); ok {
		t.Fatal("expected empty pool Best() to return false")
	}
	// Empty pool accepts positive valid feedback.
	if !pool.Useful(replay.Feedback{Valid: true, Score: 1.0}) {
		t.Fatal("expected empty pool to consider valid score > 0 useful")
	}
	if pool.Useful(replay.Feedback{Valid: false, Score: 10.0}) {
		t.Fatal("expected invalid feedback to be rejected")
	}
	if pool.Useful(replay.Feedback{Valid: true, Score: math.NaN()}) {
		t.Fatal("expected NaN feedback to be rejected")
	}

	pool.Invest("low", replay.Feedback{Valid: true, Score: 2.0})
	pool.Invest("high", replay.Feedback{Valid: true, Score: 5.0})
	pool.Invest("mid", replay.Feedback{Valid: true, Score: 3.0})
	pool.Invest("invalid", replay.Feedback{Valid: false, Score: 99.0})

	if pool.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", pool.Len())
	}
	best, ok := pool.Best()
	if !ok || best.Input != "high" || best.Energy != replay.DefaultSeedEnergy || best.Feedback.Score != 5.0 {
		t.Fatalf("unexpected Best(): %+v ok=%v", best, ok)
	}

	// Heap Useful requires strictly improving over Best unless SetAnyPositiveUseful is set.
	if pool.Useful(replay.Feedback{Valid: true, Score: 5.0}) {
		t.Fatal("expected tie score 5.0 not to be useful over best 5.0")
	}
	if pool.Useful(replay.Feedback{Valid: true, Score: 4.0}) {
		t.Fatal("expected lower score 4.0 not to be useful over best 5.0")
	}
	if !pool.Useful(replay.Feedback{Valid: true, Score: 5.5}) {
		t.Fatal("expected higher score 5.5 to be useful over best 5.0")
	}

	// Decay "high" energy 8 times -> dropped at 0, exposing "mid".
	for i := 0; i < replay.DefaultSeedEnergy-1; i++ {
		got, ok := pool.Sample()
		if !ok || got != "high" {
			t.Fatalf("iter %d: Sample() = %q, ok=%v; want high", i, got, ok)
		}
		pool.Revise()
		b, ok := pool.Best()
		if !ok || b.Input != "high" || b.Energy != replay.DefaultSeedEnergy-(i+1) {
			t.Fatalf("iter %d: Best() = %+v, want high energy %d", i, b, replay.DefaultSeedEnergy-(i+1))
		}
	}
	// Final Revise drops "high".
	got, _ := pool.Sample()
	if got != "high" {
		t.Fatalf("before final revise Sample() = %q, want high", got)
	}
	pool.Revise()

	if pool.Len() != 2 {
		t.Fatalf("after drop Len() = %d, want 2", pool.Len())
	}
	if got, ok := pool.Sample(); !ok || got != "mid" {
		t.Fatalf("after drop Sample() = %q, ok=%v; want mid", got, ok)
	}

	// Tie-breaking determinism: equal scores come out in FIFO insertion order.
	tiePool := replay.NewHeapSeedPool[string](2)
	tiePool.Invest("first", replay.Feedback{Valid: true, Score: 4.0})
	tiePool.Invest("second", replay.Feedback{Valid: true, Score: 4.0})
	if s, ok := tiePool.Sample(); !ok || s != "first" {
		t.Fatalf("tie Sample() = %q, want first", s)
	}
}

func TestHeapSeedPoolAnyPositiveUseful(t *testing.T) {
	pool := replay.NewHeapSeedPool[string](4)
	pool.SetAnyPositiveUseful(true)
	pool.Invest("best", replay.Feedback{Valid: true, Score: 10.0})

	if !pool.Useful(replay.Feedback{Valid: true, Score: 1.0}) {
		t.Fatal("expected score 1.0 to be useful in novelty mode")
	}
	if pool.Useful(replay.Feedback{Valid: true, Score: 0.0}) {
		t.Fatal("expected score 0.0 not to be useful")
	}
}

func TestFifoSeedPoolOrderingDecayAndDrop(t *testing.T) {
	var pool replay.SeedPool[int] = replay.NewFifoSeedPool[int](3)
	if _, ok := pool.Sample(); ok {
		t.Fatal("expected empty fifo Sample() to return false")
	}

	pool.Invest(10, replay.Feedback{Valid: true, Score: 1.0})
	pool.Invest(20, replay.Feedback{Valid: true, Score: 9.0})
	pool.Invest(30, replay.Feedback{Valid: true, Score: 2.0})

	// Best still reports highest-scoring seed, while Sample serves oldest (10).
	if b, ok := pool.Best(); !ok || b.Input != 20 || b.Feedback.Score != 9.0 {
		t.Fatalf("Best() = %+v, want input 20 score 9.0", b)
	}
	if !pool.Useful(replay.Feedback{Valid: true, Score: 0.5}) {
		t.Fatal("expected positive valid feedback to be useful for FIFO")
	}
	if pool.Useful(replay.Feedback{Valid: true, Score: 0.0}) {
		t.Fatal("expected zero score not to be useful for FIFO")
	}

	// Sample 10 and decay its energy 3 times -> moves to 20.
	for i := 0; i < 3; i++ {
		v, ok := pool.Sample()
		if !ok || v != 10 {
			t.Fatalf("round %d Sample() = %d, want 10", i, v)
		}
		pool.Revise()
	}
	if v, ok := pool.Sample(); !ok || v != 20 {
		t.Fatalf("after 10 dropped Sample() = %d, want 20", v)
	}

	// Drain 20 and 30 -> pool becomes empty.
	for i := 0; i < 6; i++ {
		pool.Revise()
	}
	if _, ok := pool.Sample(); ok {
		t.Fatal("expected empty pool after all seeds drained")
	}
}
