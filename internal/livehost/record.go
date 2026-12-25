package livehost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// Record delivers events, one per line, to the stack as inputs of source and
// returns the journal of what it did. A service that rejects an event makes no
// seed, so that is an error.
func Record(ctx context.Context, cfg *Config, source string, events []byte) (journal.Meta, []journal.Record, error) {
	meta := journal.Meta{Service: cfg.Service, Start: journal.StartGenesis, Producer: "kavach-live/" + kavach.Version, RecordedAt: time.Now().UTC().Format(time.RFC3339)}
	facts, err := cfg.envFacts()
	if err != nil {
		return meta, nil, err
	}
	unlock, err := lockStack(cfg.path)
	if err != nil {
		return meta, nil, err
	}
	defer unlock()

	stack := NewStack(cfg)
	if err := stack.Reset(ctx); err != nil {
		return meta, nil, err
	}
	recs := []journal.Record{{Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: facts}}
	add := func(r journal.Record) {
		r.Seq = uint64(len(recs))
		recs = append(recs, r)
	}
	n := 0
	for _, ev := range bytes.Split(events, []byte("\n")) {
		if ev = bytes.TrimSpace(ev); len(ev) == 0 {
			continue
		}
		pos := strconv.Itoa(n)
		if strings.HasPrefix(source, kafkaPrefix) {
			pos = "0:" + pos
		}
		n++
		outs, rejected, err := stack.Step(ctx, Input{Seq: strconv.Itoa(len(recs)), Source: source, Position: pos, Data: ev})
		if err != nil {
			return meta, nil, fmt.Errorf("event %d: %w", n, err)
		}
		if rejected != "" {
			return meta, nil, fmt.Errorf("event %d: the service rejected it: %s", n, rejected)
		}
		add(journal.Record{Type: journal.TypeInput, Source: source, Position: pos, Data: ev})
		for _, o := range outs {
			add(journal.Record{Type: journal.TypeOutput, Sink: o.Sink, Data: o.Data})
		}
	}
	if n == 0 {
		return meta, nil, errors.New("no events")
	}
	return meta, recs, nil
}
