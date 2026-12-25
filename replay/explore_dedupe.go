package replay

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"

	"github.com/kavachlabs/kavach/journal"
)

// scheduleSet remembers what a host has been driven through, so that a budget
// is not spent on schedules it has already seen.
type scheduleSet struct {
	ran     map[scheduleKey]bool
	seeds   map[[sha256.Size]byte]bool
	skipped int
}

// scheduleKey identifies a schedule by what the host is given and by what
// decides how the run is judged: its retry domain and, for an injected fault,
// its mutation. A fault before and one after the remote commit look the same to
// the host, but only one of them may have taken effect.
type scheduleKey struct {
	content [sha256.Size]byte
	domain  string
	fault   string
}

func newScheduleSet() *scheduleSet {
	return &scheduleSet{ran: map[scheduleKey]bool{}, seeds: map[[sha256.Size]byte]bool{}}
}

// addSeed records j and every beginning of it that ends at a step boundary:
// the clean replay of j has already been through all of them.
func (s *scheduleSet) addSeed(j *journal.Journal) {
	h := sha256.New()
	for i, r := range j.Records {
		if i > 0 && r.Type == journal.TypeInput {
			s.seeds[digest(h)] = true
		}
		hashRecord(h, r)
	}
	s.seeds[digest(h)] = true
}

// add reports whether c is new, and records it.
func (s *scheduleSet) add(c exploreCandidate) bool {
	if c.journal == nil {
		return true
	}
	h := sha256.New()
	for _, r := range c.journal.Records {
		hashRecord(h, r)
	}
	domain := c.retryDomain
	if domain == "" {
		domain = inferScheduleRetryDomain(c.kind, c.mutation, c.journal)
	}
	key := scheduleKey{content: digest(h), domain: domain}
	if isFaultInjectionVariant(c.journal) {
		key.fault = c.journal.Header.Meta.Variant.Mutation
	}
	if (key.fault == "" && s.seeds[key.content]) || s.ran[key] {
		s.skipped++
		return false
	}
	s.ran[key] = true
	return true
}

func digest(h hash.Hash) (d [sha256.Size]byte) {
	h.Sum(d[:0])
	return d
}

// hashRecord writes what a host can observe of r: not its seq, and nothing of
// the outputs and markers, which are results.
func hashRecord(h hash.Hash, r journal.Record) {
	if r.Type == journal.TypeOutput || r.Type == journal.TypeMarker {
		return
	}
	r.Seq = 0
	b, err := json.Marshal(r)
	if err != nil {
		panic(fmt.Sprintf("kavach: hashing a record: %v", err)) // plain data always marshals
	}
	h.Write(append(b, '\n'))
}
