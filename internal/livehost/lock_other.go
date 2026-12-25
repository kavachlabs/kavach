//go:build !unix

package livehost

// lockStack does nothing where flock is unavailable.
func lockStack(string) (func(), error) { return func() {}, nil }
