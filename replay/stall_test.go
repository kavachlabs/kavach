package replay_test

import (
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestStallSources(t *testing.T) {
	if os.Getenv("KAVACH_LATENCY") == "" {
		t.Skip()
	}
	in := kavach.Input{Source: "bench", Position: "0", Data: []byte(`{"account":"alice","amount":10}`)}
	for _, c := range []struct {
		name string
		mod  func(*kavach.Options)
	}{
		{"default", func(*kavach.Options) {}},
		{"no rotation", func(o *kavach.Options) { o.SegmentBytes = 1 << 40 }},
		{"no compression", func(o *kavach.Options) { o.Compression = "none" }},
		{"neither", func(o *kavach.Options) { o.SegmentBytes = 1 << 40; o.Compression = "none" }},
	} {
		opts := kavach.Options{Service: "bench", Dir: t.TempDir(), Rand: rand.New(rand.NewSource(1))}
		c.mod(&opts)
		r := kavach.NewRecorder(benchHandler{}, opts)
		lat := make([]time.Duration, 2_000_000)
		var worst []int
		for i := range lat {
			t0 := time.Now()
			r.Step(in)
			lat[i] = time.Since(t0)
			if lat[i] > 10*time.Millisecond {
				worst = append(worst, i)
			}
		}
		r.Close()
		ents, _ := os.ReadDir(opts.Dir)
		for _, e := range ents {
			fi, _ := e.Info()
			t.Logf("  %s %d", e.Name(), fi.Size())
		}
		at := worst
		slices.Sort(lat)
		t.Logf("%-15s p99.99=%-9v max=%-12v >10ms at steps %v", c.name, lat[len(lat)*9999/10000], lat[len(lat)-1], at)
	}
}
