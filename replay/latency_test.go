package replay_test

import (
	"fmt"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// TestStepLatency prints the distribution of single Recorder.Step times, back
// to back and paced, over the ring and the pipe. It is a measurement, not a
// check: set KAVACH_LATENCY=1 to run it.
func TestStepLatency(t *testing.T) {
	if os.Getenv("KAVACH_LATENCY") == "" {
		t.Skip("set KAVACH_LATENCY=1")
	}
	in := kavach.Input{Source: "bench", Position: "0", Data: []byte(`{"account":"alice","amount":10}`)}
	for _, transport := range []string{"ring", "pipe"} {
		for _, rate := range []int{0, 1_000_000, 100_000, 10_000} {
			steps := 2_000_000
			if rate > 0 && rate < 1_000_000 {
				steps = rate * 5
			}
			opts := kavach.Options{Service: "bench", Dir: t.TempDir(), Rand: rand.New(rand.NewSource(1)), NoRing: transport == "pipe"}
			r := kavach.NewRecorder(benchHandler{}, opts)
			for i := 0; i < 10_000; i++ {
				r.Step(in)
			}
			lat := make([]time.Duration, steps)
			var gap time.Duration
			if rate > 0 {
				gap = time.Second / time.Duration(rate)
			}
			next := time.Now()
			for i := range lat {
				if gap > 0 {
					next = next.Add(gap)
					for time.Now().Before(next) {
					}
				}
				t0 := time.Now()
				r.Step(in)
				lat[i] = time.Since(t0)
			}
			r.Close()
			slices.Sort(lat)
			q := func(p float64) time.Duration { return lat[int(p*float64(len(lat)-1))] }
			name := "back to back"
			if rate > 0 {
				name = fmt.Sprintf("%d steps/s", rate)
			}
			t.Logf("%-4s %-14s n=%-8d p50=%-6v p90=%-6v p99=%-7v p99.9=%-8v p99.99=%-8v max=%v",
				transport, name, steps, q(.5), q(.9), q(.99), q(.999), q(.9999), lat[len(lat)-1])
		}
	}
}
