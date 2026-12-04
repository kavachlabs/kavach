package replay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// KAR1Magic is the 4-byte trailer magic for Kavach Archive (.kar) bundles
// defined in kavach-enterprise/include/kavach/daemon/bundle.hpp.
var KAR1Magic = [4]byte{'K', 'A', 'R', '1'}

// KAREntry represents one capsule entry inside a .kar bundle.
type KAREntry struct {
	Cell      string `json:"cell"`
	CellEpoch uint64 `json:"cell_epoch"`
	TxID      uint64 `json:"txid"`
	Bytes     []byte `json:"-"`
}

// PromoteOptions configures PromoteJournal and PromoteFile.
type PromoteOptions struct {
	// PromotedFrom records the source capsule ID, file, or bundle name in
	// Meta.PromotedFrom. When empty, PromoteJournal keeps any existing
	// PromotedFrom or falls back to Meta.Run / Meta.Service.
	PromotedFrom string
	// InvariantsPath optionally loads .kavach/invariants.yaml to validate and
	// annotate boundary invariants on the promoted antibody.
	InvariantsPath string
	// Invariants supplies inline declarative invariant rules alongside
	// InvariantsPath.
	Invariants []kconfig.InvariantRule
}

// PromoteResult summarizes the promotion of one raw capsule into a Tier-2
// Boundary-Only Semantic Antibody.
type PromoteResult struct {
	Antibody            *journal.Journal `json:"-"`
	Source              string           `json:"source,omitempty"`
	Cell                string           `json:"cell,omitempty"`
	OutFile             string           `json:"out_file,omitempty"`
	Service             string           `json:"service"`
	Tier                string           `json:"tier"`
	PromotedFrom        string           `json:"promoted_from,omitempty"`
	OriginalRecords     int              `json:"original_records"`
	RetainedRecords     int              `json:"retained_records"`
	StrippedGateways    int              `json:"stripped_gateways"`
	StrippedOutputs     int              `json:"stripped_outputs"`
	RetainedSeedRecords int              `json:"retained_seed_records"`
	RetainedGateways    int              `json:"retained_gateways"`
	RetainedOutputs     int              `json:"retained_outputs"`
	Steps               int              `json:"steps"`
	Invariants          []string         `json:"invariants,omitempty"`
	InvariantStats      []InvariantStat  `json:"invariant_stats,omitempty"`
}

// IsAntibodyJournal reports whether j is a Tier-2 semantic antibody capsule.
func IsAntibodyJournal(j *journal.Journal) bool {
	return j != nil && strings.EqualFold(strings.TrimSpace(j.Header.Meta.Tier), journal.TierAntibody)
}

func isSQLSeedName(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	switch s {
	case "pg:seed", "pgx:seed", "postgres:seed", "postgresql:seed", "sql:seed":
		return true
	}
	return false
}

func isInternalSQLOrCacheDriver(drv string) bool {
	switch drv {
	case "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite", "redis", "memcached":
		return true
	}
	return false
}

// IsInternalBoundaryGateway reports whether a TypeGateway name belongs to an
// internal SQL or cache dependency that is stripped when promoting to a
// boundary-only antibody. Logical seed records (pg:seed) are never stripped.
func IsInternalBoundaryGateway(gateway string) bool {
	if isSQLSeedName(gateway) {
		return false
	}
	return isInternalSQLOrCacheDriver(driverOf(gateway))
}

// IsInternalBoundaryOutput reports whether a TypeOutput sink belongs to an
// internal SQL or cache write (such as pg:exec or redis:*) that is stripped
// when promoting to a boundary-only antibody. Logical seed records (pg:seed)
// are never stripped.
func IsInternalBoundaryOutput(sink string) bool {
	if isSQLSeedName(sink) {
		return false
	}
	return isInternalSQLOrCacheDriver(driverOf(sink))
}

// AntibodyGatewayStubResponse returns a benign JSON payload returned to a
// replayed binary that invokes an internal SQL or cache gateway against a
// Tier-2 semantic antibody.
func AntibodyGatewayStubResponse(_ string) []byte {
	return []byte("{}")
}

func filterAntibodyOutputs(outs []kavach.Output) []kavach.Output {
	if len(outs) == 0 {
		return outs
	}
	kept := make([]kavach.Output, 0, len(outs))
	for _, o := range outs {
		if IsInternalBoundaryOutput(o.Sink) {
			continue
		}
		kept = append(kept, o)
	}
	return kept
}

func filterAntibodyEffects(effs []EffectEvent) []EffectEvent {
	if len(effs) == 0 {
		return effs
	}
	kept := make([]EffectEvent, 0, len(effs))
	for _, ef := range effs {
		if ef.Kind == EffectKindGateway && IsInternalBoundaryGateway(ef.Target) {
			continue
		}
		if ef.Kind == EffectKindOutput && IsInternalBoundaryOutput(ef.Target) {
			continue
		}
		ef.Order = len(kept)
		kept = append(kept, ef)
	}
	return kept
}

// IsKARData reports whether data has a valid KAR1 trailer magic.
func IsKARData(data []byte) bool {
	return len(data) >= 8 && bytes.Equal(data[len(data)-4:], KAR1Magic[:])
}

// EncodeKAR encodes capsule entries into the KAR1 binary bundle format.
func EncodeKAR(entries []KAREntry) ([]byte, error) {
	var data []byte
	var footer []byte
	for _, e := range entries {
		if len(e.Cell) > math.MaxUint16 {
			return nil, fmt.Errorf("kar: cell name %q too long", e.Cell)
		}
		if !utf8.ValidString(e.Cell) {
			return nil, fmt.Errorf("kar: cell name %q is not valid UTF-8", e.Cell)
		}
		footer = binary.LittleEndian.AppendUint16(footer, uint16(len(e.Cell)))
		footer = append(footer, e.Cell...)
		footer = binary.LittleEndian.AppendUint64(footer, e.CellEpoch)
		footer = binary.LittleEndian.AppendUint64(footer, e.TxID)
		footer = binary.LittleEndian.AppendUint64(footer, uint64(len(data)))
		footer = binary.LittleEndian.AppendUint64(footer, uint64(len(e.Bytes)))
		data = append(data, e.Bytes...)
	}
	if len(footer) > math.MaxUint32 {
		return nil, errors.New("kar: footer exceeds 4GiB limit")
	}
	out := make([]byte, 0, len(data)+len(footer)+8)
	out = append(out, data...)
	out = append(out, footer...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(footer)))
	out = append(out, KAR1Magic[:]...)
	return out, nil
}

// DecodeKAR decodes a KAR1 binary bundle into its capsule entries.
func DecodeKAR(bundle []byte) ([]KAREntry, error) {
	if len(bundle) < 8 {
		return nil, errors.New("kar: bundle shorter than 8-byte trailer")
	}
	if !bytes.Equal(bundle[len(bundle)-4:], KAR1Magic[:]) {
		return nil, errors.New("kar: bad KAR1 magic")
	}
	rest := bundle[:len(bundle)-8]
	flen := binary.LittleEndian.Uint32(bundle[len(bundle)-8 : len(bundle)-4])
	if uint64(flen) > uint64(len(rest)) {
		return nil, errors.New("kar: footer overruns bundle")
	}
	split := len(rest) - int(flen)
	dataSection := rest[:split]
	footer := rest[split:]

	var entries []KAREntry
	for len(footer) > 0 {
		if len(footer) < 2 {
			return nil, errors.New("kar: truncated footer row")
		}
		clen := int(binary.LittleEndian.Uint16(footer[:2]))
		footer = footer[2:]
		if len(footer) < 32 || len(footer)-32 < clen {
			return nil, errors.New("kar: truncated footer row")
		}
		cellBytes := footer[:clen]
		if !utf8.Valid(cellBytes) {
			return nil, errors.New("kar: cell name is not valid UTF-8")
		}
		footer = footer[clen:]
		cellEpoch := binary.LittleEndian.Uint64(footer[0:8])
		txid := binary.LittleEndian.Uint64(footer[8:16])
		offset := binary.LittleEndian.Uint64(footer[16:24])
		length := binary.LittleEndian.Uint64(footer[24:32])
		footer = footer[32:]

		dlen := uint64(len(dataSection))
		if offset > dlen || length > dlen-offset {
			return nil, errors.New("kar: entry slice overruns data section")
		}
		entries = append(entries, KAREntry{
			Cell:      string(cellBytes),
			CellEpoch: cellEpoch,
			TxID:      txid,
			Bytes:     clone(dataSection[offset : offset+length]),
		})
	}
	return entries, nil
}

// ReadKARFile reads and decodes a .kar bundle from disk.
func ReadKARFile(path string) ([]KAREntry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecodeKAR(b)
}

// PromoteJournal converts a raw journal into a Tier-2 Boundary-Only Semantic
// Antibody (Meta.Tier = "antibody", Meta.PromotedFrom set), retaining
// environment, config, snapshot/pg:seed, inputs, clock, rand, external HTTP/RPC
// gateway stubs, external output sinks, and markers while stripping internal
// SQL and cache gateways and internal pg:exec/redis:* outputs.
func PromoteJournal(j *journal.Journal, opts PromoteOptions) (*PromoteResult, error) {
	if j == nil {
		return nil, errors.New("promote: nil journal")
	}
	declRules, err := resolveInvariantRules(opts.InvariantsPath, opts.Invariants)
	if err != nil {
		return nil, err
	}

	res := &PromoteResult{
		Service:         j.Header.Meta.Service,
		Tier:            journal.TierAntibody,
		OriginalRecords: len(j.Records),
	}

	retained := make([]journal.Record, 0, len(j.Records))
	seqMap := make(map[uint64]uint64, len(j.Records))
	for _, r := range j.Records {
		keep := false
		switch r.Type {
		case journal.TypeEnvironment, journal.TypeConfig, journal.TypeInput, journal.TypeClock, journal.TypeRand, journal.TypeMarker:
			keep = true
		case journal.TypeSnapshot:
			keep = true
			res.RetainedSeedRecords++
		case journal.TypeGateway:
			if IsInternalBoundaryGateway(r.Gateway) {
				res.StrippedGateways++
			} else {
				keep = true
				if isSQLSeedName(r.Gateway) {
					res.RetainedSeedRecords++
				} else {
					res.RetainedGateways++
				}
			}
		case journal.TypeOutput:
			if IsInternalBoundaryOutput(r.Sink) {
				res.StrippedOutputs++
			} else {
				keep = true
				if isSQLSeedName(r.Sink) {
					res.RetainedSeedRecords++
				} else {
					res.RetainedOutputs++
				}
			}
		default:
			keep = true
		}
		if !keep {
			continue
		}
		nr := cloneRecord(r)
		nr.Seq = uint64(len(retained))
		seqMap[r.Seq] = nr.Seq
		retained = append(retained, nr)
	}

	meta := cloneMeta(j.Header.Meta)
	if meta.Compression == "" {
		meta.Compression = journal.CompressionZstd
	}
	meta.Tier = journal.TierAntibody
	switch {
	case strings.TrimSpace(opts.PromotedFrom) != "":
		meta.PromotedFrom = strings.TrimSpace(opts.PromotedFrom)
	case strings.TrimSpace(meta.PromotedFrom) != "":
	case strings.TrimSpace(meta.Run) != "":
		meta.PromotedFrom = meta.Run
	default:
		meta.PromotedFrom = meta.Service
	}
	if meta.Variant != nil {
		if mapped, ok := seqMap[meta.Variant.Incident]; ok {
			meta.Variant.Incident = mapped
		}
	}

	ab := &journal.Journal{
		Header: journal.Header{
			Major: journal.Major,
			Minor: journal.Minor,
			Meta:  meta,
		},
		Records: retained,
	}

	stepRecs := ab.Records
	if meta.Start == journal.StartSnapshot && len(stepRecs) > 0 && stepRecs[0].Type == journal.TypeSnapshot {
		stepRecs = stepRecs[1:]
	}
	steps, err := splitSteps(stepRecs)
	if err != nil {
		return nil, fmt.Errorf("promote: invalid promoted journal structure: %w", err)
	}

	res.Antibody = ab
	res.RetainedRecords = len(retained)
	res.PromotedFrom = meta.PromotedFrom
	res.Steps = len(steps)

	if len(declRules) > 0 {
		evalRes := &Result{Steps: make([]StepResult, 0, len(steps))}
		evalRes.Invariants = appendUniqueInvariantNames(nil, declRules)
		declEval := newDeclarativeEvaluator(declRules, recordBaselineOutputs(steps))
		var lastClock int64
		for _, st := range steps {
			for _, r := range st.reads {
				if r.Type == journal.TypeClock {
					lastClock = r.UnixNanos
				}
			}
			declEval.observeStep(st, lastClock)
			sr := StepResult{
				Seq:     st.input.Seq,
				Outputs: append([]kavach.Output(nil), st.outputs...),
				Effects: cloneEffects(st.effects),
			}
			if st.marker != nil {
				switch st.marker.Kind {
				case journal.MarkerPanic:
					sr.Panic = st.marker.Message
				case journal.MarkerError:
					sr.Error = st.marker.Message
				case journal.MarkerCrash:
					sr.Crash = st.marker.Message
				}
			}
			_ = declEval.checkStep(sr)
			evalRes.Steps = append(evalRes.Steps, sr)
		}
		_ = declEval.checkEnd()
		declEval.attachStats(evalRes)
		res.Invariants = evalRes.Invariants
		res.InvariantStats = evalRes.InvariantStats
	}

	return res, nil
}

// PromoteFile reads a .kavach capsule or .kar bundle at path and promotes each
// contained capsule into a Tier-2 semantic antibody.
func PromoteFile(path string, opts PromoteOptions) ([]*PromoteResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(path)
	if strings.EqualFold(filepath.Ext(path), ".kar") || IsKARData(data) {
		entries, err := DecodeKAR(data)
		if err != nil {
			return nil, fmt.Errorf("promote %s: %w", path, err)
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("promote %s: KAR bundle contains no capsules", path)
		}
		out := make([]*PromoteResult, 0, len(entries))
		for i, e := range entries {
			j, err := journal.Decode(bytes.NewReader(e.Bytes))
			if err != nil {
				return nil, fmt.Errorf("promote %s entry %d (%s): %w", path, i, e.Cell, err)
			}
			entryOpts := opts
			if strings.TrimSpace(entryOpts.PromotedFrom) == "" {
				if e.Cell != "" {
					entryOpts.PromotedFrom = fmt.Sprintf("%s#%s", base, e.Cell)
				} else {
					entryOpts.PromotedFrom = fmt.Sprintf("%s#%d", base, i)
				}
			}
			pr, err := PromoteJournal(j, entryOpts)
			if err != nil {
				return nil, fmt.Errorf("promote %s entry %d (%s): %w", path, i, e.Cell, err)
			}
			pr.Source = path
			pr.Cell = e.Cell
			out = append(out, pr)
		}
		return out, nil
	}

	j, err := journal.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("promote %s: %w", path, err)
	}
	entryOpts := opts
	if strings.TrimSpace(entryOpts.PromotedFrom) == "" {
		entryOpts.PromotedFrom = base
	}
	pr, err := PromoteJournal(j, entryOpts)
	if err != nil {
		return nil, fmt.Errorf("promote %s: %w", path, err)
	}
	pr.Source = path
	return []*PromoteResult{pr}, nil
}

func cloneRecord(r journal.Record) journal.Record {
	nr := r
	nr.Data = clone(r.Data)
	nr.Request = clone(r.Request)
	nr.Response = clone(r.Response)
	nr.Value = clone(r.Value)
	if len(r.Facts) > 0 {
		nr.Facts = make([]journal.Fact, len(r.Facts))
		for i, f := range r.Facts {
			nr.Facts[i] = journal.Fact{
				Key:   f.Key,
				Form:  f.Form,
				Value: clone(f.Value),
			}
		}
	}
	return nr
}

func cloneMeta(m journal.Meta) journal.Meta {
	out := m
	if m.Segment != nil {
		seg := *m.Segment
		out.Segment = &seg
	}
	if m.CutFrom != nil {
		cf := *m.CutFrom
		out.CutFrom = &cf
	}
	if m.Variant != nil {
		v := *m.Variant
		out.Variant = &v
	}
	return out
}
