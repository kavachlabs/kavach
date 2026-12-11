//go:build unix

package main

import "github.com/kavachlabs/kavach/internal/proxy"

const (
	devOffCapacity = proxy.OffsetCapacity
	devOffWrite    = proxy.OffsetWrite
	devRingHeader  = proxy.RingHeaderBytes
)

// devRingConsumer maps a single KVRING02 shared-memory ring file matching
// kavach::daemon::ShmRingConsumer and sdk/kavach-go/ring byte-for-byte.
type devRingConsumer = proxy.ShmRing

func createDevRing(path string, capacity uint64) (*devRingConsumer, error) {
	return proxy.CreateRing(path, capacity)
}
