package kavach

import (
	"context"
	"encoding/json"

	"github.com/kavachlabs/kavach-go/ring"
)

// MarkerAssert is the RecordMarker.Kind emitted by Sometimes, Reachable, and Unreachable.
const MarkerAssert = "assert"

type assertPayload struct {
	Assert string `json:"assert"`
	ID     string `json:"id"`
	Cond   bool   `json:"cond"`
}

// Sometimes records a lightweight TypeMarker (kind: "assert") on the active
// step noting whether cond held at assertion point id.
func (kv *Kavach) Sometimes(ctx context.Context, id string, cond bool) {
	if sc, ok := kv.ActiveStep(ctx); ok {
		sc.Sometimes(id, cond)
	}
}

// Reachable records a lightweight TypeMarker (kind: "assert") on the active
// step noting that code point id was reached.
func (kv *Kavach) Reachable(ctx context.Context, id string) {
	if sc, ok := kv.ActiveStep(ctx); ok {
		sc.Reachable(id)
	}
}

// Unreachable records a lightweight TypeMarker (kind: "assert") on the active
// step noting that an intended-unreachable code point id was reached.
func (kv *Kavach) Unreachable(ctx context.Context, id string) {
	if sc, ok := kv.ActiveStep(ctx); ok {
		sc.Unreachable(id)
	}
}

// Sometimes records a lightweight TypeMarker (kind: "assert") for assertion id.
func (s *StepContext) Sometimes(id string, cond bool) {
	s.recordAssert("sometimes", id, cond)
}

// Reachable records a lightweight TypeMarker (kind: "assert") for reachable point id.
func (s *StepContext) Reachable(id string) {
	s.recordAssert("reachable", id, true)
}

// Unreachable records a lightweight TypeMarker (kind: "assert") for unreachable point id.
func (s *StepContext) Unreachable(id string) {
	s.recordAssert("unreachable", id, false)
}

// Markers returns a snapshot copy of all RecordMarker records buffered on this step.
func (s *StepContext) Markers() []ring.Record {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ring.Record
	for _, r := range s.records {
		if r.Type == ring.RecordMarker {
			cp := r
			cp.Data = cloneSlice(r.Data)
			out = append(out, cp)
		}
	}
	return out
}

func (s *StepContext) recordAssert(assertKind, id string, cond bool) {
	if s == nil || s.mode == ModeOff || id == "" || s.ended.Load() {
		return
	}
	payload, err := json.Marshal(assertPayload{
		Assert: assertKind,
		ID:     id,
		Cond:   cond,
	})
	if err != nil {
		return
	}
	s.mu.Lock()
	if !s.ended.Load() {
		s.records = append(s.records, ring.Record{
			Type:    ring.RecordMarker,
			Flags:   0,
			Kind:    MarkerAssert,
			Message: id,
			Data:    payload,
		})
	}
	s.mu.Unlock()
}

// Sometimes records a lightweight TypeMarker (kind: "assert") on the StepContext carried by ctx.
func Sometimes(ctx context.Context, id string, cond bool) {
	if sc, ok := StepFromContext(ctx); ok {
		sc.Sometimes(id, cond)
	}
}

// Reachable records a lightweight TypeMarker (kind: "assert") on the StepContext carried by ctx.
func Reachable(ctx context.Context, id string) {
	if sc, ok := StepFromContext(ctx); ok {
		sc.Reachable(id)
	}
}

// Unreachable records a lightweight TypeMarker (kind: "assert") on the StepContext carried by ctx.
func Unreachable(ctx context.Context, id string) {
	if sc, ok := StepFromContext(ctx); ok {
		sc.Unreachable(id)
	}
}
