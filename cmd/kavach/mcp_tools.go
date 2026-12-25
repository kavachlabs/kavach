package main

import (
	"errors"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/contract"
	"github.com/kavachlabs/kavach/internal/atlas"
	"github.com/kavachlabs/kavach/internal/kmap"
	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func optInt(p *int, def, minVal int, errMsg string) (int, error) {
	if p == nil {
		return def, nil
	}
	if *p < minVal {
		return 0, errors.New(errMsg)
	}
	return *p, nil
}

func resolveMCPBin(bin string, required bool) (string, error) {
	if bin == "" {
		bin = os.Getenv("KAVACH_BIN")
	}
	if required && bin == "" {
		return "", errors.New("no host command: pass bin or set KAVACH_BIN")
	}
	return bin, nil
}

func atlasRepoLabel(bundle *atlas.BundleV2) string {
	if bundle.Repo.Owner != "" {
		return bundle.Repo.Owner + "/" + bundle.Repo.Name
	}
	return bundle.Repo.Name
}

func mcpListIncidents(a struct {
	Dir string `json:"dir"`
}) (map[string]any, error) {
	if a.Dir == "" {
		a.Dir = "."
	}
	list, truncated, err := listIncidents(a.Dir)
	if err != nil {
		return nil, err
	}
	return map[string]any{"root": a.Dir, "incidents": nonNilSlice(list), "truncated": truncated}, nil
}

func mcpReplay(a struct {
	Fixture          string `json:"fixture"`
	Bin              string `json:"bin"`
	Invariants       string `json:"invariants"`
	RebaseTimestamps bool   `json:"rebase_timestamps"`
	Repeat           *int   `json:"repeat"`
	IncludeSteps     bool   `json:"include_steps"`
}) (map[string]any, error) {
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	bin, _ := resolveMCPBin(a.Bin, false)
	repeat, err := optInt(a.Repeat, 1, 1, "repeat must be >= 1")
	if err != nil {
		return nil, err
	}
	res, wall, err := replayWithOpts(bin, a.Fixture, replay.Options{
		InvariantsPath:   resolveInvariantsPath(a.Invariants, a.Fixture),
		RebaseTimestamps: a.RebaseTimestamps,
		Repeat:           repeat,
	})
	if err != nil {
		return nil, err
	}
	return replayReport(a.Fixture, res, wall, a.IncludeSteps), nil
}

func mcpTimeTravel(a struct {
	Fixture      string   `json:"fixture"`
	Bin          string   `json:"bin"`
	Until        *uint64  `json:"until"`
	Probes       []string `json:"probes"`
	IncludeSteps bool     `json:"include_steps"`
}) (map[string]any, error) {
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	bin, _ := resolveMCPBin(a.Bin, false)
	opts := replay.Options{Until: a.Until}
	for _, p := range a.Probes {
		opts.Probes = append(opts.Probes, kavach.Input{Source: "probe", Data: []byte(p)})
	}
	res, wall, err := replayWithOpts(bin, a.Fixture, opts)
	if err != nil {
		return nil, err
	}
	out := replayReport(a.Fixture, res, wall, a.IncludeSteps)
	if res.Until != nil {
		out["until"] = *res.Until
	}
	if len(res.Steps) > 0 {
		out["held_at_seq"] = res.Steps[len(res.Steps)-1].Seq
	}
	probes := make([]map[string]any, len(res.Probes))
	for i, p := range res.Probes {
		outs := make([]map[string]any, len(p.Outputs))
		for j, o := range p.Outputs {
			om := map[string]any{"sink": o.Sink, "data": o.Data}
			if utf8.Valid(o.Data) {
				om["text"] = string(o.Data)
			}
			outs[j] = om
		}
		pm := map[string]any{
			"seq":     p.Seq,
			"input":   string(p.Input),
			"outcome": p.Outcome(),
			"outputs": outs,
		}
		for k, v := range map[string]string{
			"panic": p.Panic, "error": p.Error, "invariant": p.Invariant,
			"detail": p.Detail, "crash": p.Crash, "timeout": p.Timeout,
		} {
			if v != "" {
				pm[k] = v
			}
		}
		if p.Synthesized > 0 {
			pm["synthesized_reads"] = p.Synthesized
		}
		probes[i] = pm
	}
	out["probes"] = probes
	return out, nil
}

func replayReport(fixture string, res *replay.Result, wall time.Duration, includeSteps bool) map[string]any {
	out := map[string]any{
		"fixture": fixture, "verdict": res.String(), "passed": res.Passed(), "status": res.Status,
		"detail": res.Detail, "service": res.Service, "start": res.Start, "records": res.Records,
		"steps_replayed": len(res.Steps), "synthesized_reads": synthesized(res), "wall_ms": ms(wall),
	}
	if res.Seq != nil {
		out["seq"] = *res.Seq
	}
	if res.Recorded != nil {
		out["recorded_failure"] = res.Recorded
	}
	if res.Variant != "" {
		out["variant"] = res.Variant
	}
	if len(res.Drift) > 0 {
		out["drift"] = res.Drift
	}
	if len(res.EnvChanges) > 0 {
		out["environment_changes"] = res.EnvChanges
	}
	if len(res.Warnings) > 0 {
		out["warnings"] = res.Warnings
	}
	if res.Repeat != nil {
		out["repeat"] = res.Repeat
	}
	if res.EffectOrderVolatile {
		out["effect_order_volatile"] = true
	}
	if len(res.InvariantStats) > 0 {
		out["invariant_stats"] = res.InvariantStats
	}
	if includeSteps {
		out["steps"] = res.Steps
	}
	return out
}

func mcpDiff(a struct {
	Fixture           string   `json:"fixture"`
	Old               string   `json:"old"`
	New               string   `json:"new"`
	Invariants        string   `json:"invariants"`
	Variants          *int     `json:"variants"`
	Regressions       *int     `json:"regressions"`
	Without           []string `json:"without"`
	StrictEffectOrder bool     `json:"strict_effect_order"`
	RebaseTimestamps  bool     `json:"rebase_timestamps"`
	Repeat            *int     `json:"repeat"`
	Keep              string   `json:"keep"`
}) (map[string]any, error) {
	if a.Fixture == "" || a.Old == "" || a.New == "" {
		return nil, errors.New("fixture, old and new are required")
	}
	minVars, err := optInt(a.Variants, replay.DefaultMinVariants, 0, "variants must not be negative")
	if err != nil {
		return nil, err
	}
	regs, err := optInt(a.Regressions, replay.DefaultRegressions, 0, "regressions must not be negative")
	if err != nil {
		return nil, err
	}
	repeat, err := optInt(a.Repeat, 1, 1, "repeat must be >= 1")
	if err != nil {
		return nil, err
	}
	o, err := verifyFixWithFullOptions(a.Fixture, a.Old, a.New, resolveInvariantsPath(a.Invariants, a.Fixture), minVars, regs, splitCommaFlags(a.Without), diffRunOptions{
		StrictEffectOrder: a.StrictEffectOrder,
		RebaseTimestamps:  a.RebaseTimestamps,
		Repeat:            repeat,
	}, a.Keep)
	if err != nil {
		return nil, err
	}
	out := o.report()
	out["passed"] = o.v.Passed()
	return out, nil
}

func mcpContractShow(a struct {
	Dir string `json:"dir"`
}) (map[string]any, error) {
	if a.Dir == "" {
		a.Dir = contract.DefaultDir
	}
	d, err := contract.Load(a.Dir)
	if err != nil {
		return nil, err
	}
	return showReport(d), nil
}

func mcpContractCheck(a struct {
	Dir               string `json:"dir"`
	Old               string `json:"old"`
	New               string `json:"new"`
	NoVariants        bool   `json:"no_variants"`
	StrictEffectOrder bool   `json:"strict_effect_order"`
	RebaseTimestamps  bool   `json:"rebase_timestamps"`
	Invariants        string `json:"invariants"`
}) (map[string]any, error) {
	if a.New == "" {
		return nil, errors.New("new is required")
	}
	if a.Dir == "" {
		a.Dir = contract.DefaultDir
	}
	r, wall, err := checkContractWithOptions(a.Dir, a.Old, a.New, a.NoVariants, "", contractCheckExtra{
		StrictEffectOrder: a.StrictEffectOrder,
		RebaseTimestamps:  a.RebaseTimestamps,
		InvariantsPath:    a.Invariants,
	})
	if err != nil {
		return nil, err
	}
	out := contractReport(a.Dir, r)
	out["wall_ms"] = ms(wall)
	return out, nil
}

func mcpMap(a struct {
	Spec         string   `json:"spec"`
	Fixtures     []string `json:"fixtures"`
	Bin          string   `json:"bin"`
	New          string   `json:"new"`
	Diffs        []string `json:"diffs"`
	Overlays     []string `json:"overlays"`
	Out          string   `json:"out"`
	MaxData      *int     `json:"max_data"`
	Title        string   `json:"title"`
	IncludeModel bool     `json:"include_model"`
}) (map[string]any, error) {
	if a.Spec == "" && len(a.Fixtures) == 0 && len(a.Overlays) == 0 {
		return nil, errors.New("at least one of spec, fixtures, or overlays is required")
	}
	if a.New != "" && a.Bin == "" {
		return nil, errors.New("new requires bin")
	}
	maxData, err := optInt(a.MaxData, 512, 0, "max_data must not be negative")
	if err != nil {
		return nil, err
	}

	baseDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if a.Out != "" {
		absOut, err := filepath.Abs(a.Out)
		if err != nil {
			return nil, err
		}
		baseDir = filepath.Dir(absOut)
	}

	var spec *kmap.Spec
	if a.Spec != "" {
		if spec, err = kmap.LoadSpec(a.Spec); err != nil {
			return nil, err
		}
	}

	m, err := kmap.Build(kmap.Input{
		Spec: spec, Fixtures: a.Fixtures, Bin: a.Bin, New: a.New,
		Diffs: a.Diffs, Overlays: a.Overlays, MaxData: maxData,
		BaseDir: baseDir, Version: version, Title: a.Title,
	})
	if err != nil {
		return nil, err
	}

	var htmlBytes int
	if a.Out != "" {
		if htmlBytes, err = renderAndWriteMapHTML(a.Out, m); err != nil {
			return nil, err
		}
	}

	out := mapSummary(m, a.Spec, a.Out, htmlBytes)
	if a.IncludeModel {
		out["model"] = m
	}
	return out, nil
}

func mapSummary(m *kmap.Model, specPath, outPath string, htmlBytes int) map[string]any {
	fixtures := make([]map[string]any, len(m.Fixtures))
	for i, fx := range m.Fixtures {
		runs := make([]map[string]any, len(fx.Runs))
		for j, rn := range fx.Runs {
			rm := map[string]any{
				"id": rn.ID, "mode": rn.Mode, "verdict": rn.Verdict,
				"status": rn.Status, "steps": len(rn.Steps),
			}
			var firstFailure map[string]any
			for _, st := range rn.Steps {
				if st.Outcome != "ok" && st.Outcome != "not_reached" {
					firstFailure = map[string]any{"seq": st.Seq, "outcome": st.Outcome}
					if st.Message != "" {
						firstFailure["message"] = st.Message
					}
					break
				}
			}
			if firstFailure == nil && rn.Seq != nil && rn.Status != "ok" && rn.Status != "fixed" {
				firstFailure = map[string]any{"seq": *rn.Seq, "outcome": rn.Status}
				if rn.Detail != "" {
					firstFailure["message"] = rn.Detail
				}
			}
			if firstFailure != nil {
				rm["first_failure"] = firstFailure
			}
			if rn.Error != "" {
				rm["error"] = rn.Error
			}
			runs[j] = rm
		}
		fm := map[string]any{"id": fx.ID, "label": fx.Label, "path": fx.Path, "runs": runs}
		if fx.Service != "" {
			fm["service"] = fx.Service
		}
		if fx.Recorded != nil {
			fm["recorded"] = fx.Recorded
		}
		fixtures[i] = fm
	}

	overlays := make([]map[string]any, len(m.Overlays))
	for i, ov := range m.Overlays {
		stages := 0
		for _, l := range ov.Lanes {
			stages += len(l.Stages)
		}
		overlays[i] = map[string]any{"mode": ov.Mode, "title": ov.Title, "lanes": len(ov.Lanes), "stages": stages}
	}

	stats := make(map[string]map[string]any, len(m.Stats))
	for id, st := range m.Stats {
		if st == nil {
			continue
		}
		sm := map[string]any{"hits": len(st.Hits), "violations": len(st.Violations)}
		if st.VariantsOld > 0 {
			sm["variants_old"] = st.VariantsOld
		}
		if st.VariantsNew > 0 {
			sm["variants_new"] = st.VariantsNew
		}
		stats[id] = sm
	}

	out := map[string]any{
		"title": m.Title, "nodes": len(m.Nodes), "edges": len(m.Edges), "flows": len(m.Flows),
		"fixtures": fixtures, "overlays": overlays, "warnings": nonNilSlice(m.Warnings), "stats": stats,
	}
	if specPath != "" {
		out["spec_path"] = specPath
	}
	if outPath != "" {
		out["out_path"] = outPath
		out["html_bytes"] = htmlBytes
	}
	return out
}

func mcpExplore(a struct {
	Fixtures         []string `json:"fixtures"`
	Bin              string   `json:"bin"`
	Invariants       string   `json:"invariants"`
	Budget           *int     `json:"budget"`
	Seed             *int64   `json:"seed"`
	Without          []string `json:"without"`
	RebaseTimestamps bool     `json:"rebase_timestamps"`
	KnownFindings    string   `json:"known_findings"`
	Out              string   `json:"out"`
	NoShrink         bool     `json:"no_shrink"`
	ShrinkFields     bool     `json:"shrink_fields"`
	Climb            bool     `json:"climb"`
	ClimbBudget      *int     `json:"climb_budget"`
	Target           string   `json:"target"`
	Pool             string   `json:"pool"`
	MaxAmplification float64  `json:"max_amplification"`
	Cover            string   `json:"cover"`
	Causality        bool     `json:"causality"`
}) (map[string]any, error) {
	if len(a.Fixtures) == 0 {
		return nil, errors.New("fixtures is required")
	}
	bin, err := resolveMCPBin(a.Bin, true)
	if err != nil {
		return nil, err
	}
	budget, err := optInt(a.Budget, replay.DefaultExploreBudget, 1, "budget must be >= 1")
	if err != nil {
		return nil, err
	}
	climbBudget, err := optInt(a.ClimbBudget, 0, 1, "climb_budget must be >= 1")
	if err != nil {
		return nil, err
	}
	if a.MaxAmplification < 0 {
		return nil, errors.New("max_amplification must not be negative")
	}
	target, poolKind, cover, err := normalizeExploreModes(a.Target, a.Pool, a.Cover)
	if err != nil {
		return nil, err
	}
	var seed int64 = 1
	if a.Seed != nil {
		seed = *a.Seed
	}
	capsules, err := expandCapsulePaths(a.Fixtures)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	rep, err := runExploreCommand(exploreCommandParams{
		Capsules:          capsules,
		Bin:               bin,
		InvariantsPath:    resolveInvariantsPath(a.Invariants, capsules[0]),
		KnownFindingsPath: resolveKnownFindingsPath(a.KnownFindings, capsules[0]),
		Budget:            budget,
		Seed:              seed,
		ExcludeKinds:      splitCommaFlags(a.Without),
		RebaseTimestamps:  a.RebaseTimestamps,
		OutDir:            a.Out,
		NoShrink:          a.NoShrink,
		ShrinkFields:      a.ShrinkFields,
		Climb:             a.Climb,
		ClimbBudget:       climbBudget,
		Target:            target,
		Pool:              poolKind,
		MaxAmplification:  a.MaxAmplification,
		Cover:             cover,
		Causality:         a.Causality,
	})
	if err != nil {
		return nil, err
	}
	return exploreJSONPayload(rep, bin, capsules, time.Since(start)), nil
}

func mcpShrink(a struct {
	Fixture           string `json:"fixture"`
	Bin               string `json:"bin"`
	Invariants        string `json:"invariants"`
	Out               string `json:"out"`
	ShrinkFields      bool   `json:"shrink_fields"`
	Causality         bool   `json:"causality"`
	CausalityPoints   int    `json:"causality_points"`
	CausalityBranches int    `json:"causality_branches"`
}) (map[string]any, error) {
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	bin, err := resolveMCPBin(a.Bin, true)
	if err != nil {
		return nil, err
	}
	if a.CausalityPoints < 0 {
		return nil, errors.New("causality_points must not be negative")
	}
	if a.CausalityBranches < 0 {
		return nil, errors.New("causality_branches must not be negative")
	}
	start := time.Now()
	sr, err := runShrinkCommandWithOptions(shrinkCommandOptions{
		Fixture:           a.Fixture,
		Bin:               bin,
		InvariantsPath:    resolveInvariantsPath(a.Invariants, a.Fixture),
		OutPath:           a.Out,
		ShrinkFields:      a.ShrinkFields,
		Causality:         a.Causality,
		CausalityPoints:   a.CausalityPoints,
		CausalityBranches: a.CausalityBranches,
	})
	if err != nil {
		return nil, err
	}
	return shrinkJSONPayload(a.Fixture, a.Out, "", sr, time.Since(start)), nil
}

func mcpRulesCheck(a struct {
	Fixtures      []string `json:"fixtures"`
	Bin           string   `json:"bin"`
	Invariants    string   `json:"invariants"`
	Mutate        bool     `json:"mutate"`
	StrictVacuous bool     `json:"strict_vacuous"`
}) (map[string]any, error) {
	if len(a.Fixtures) == 0 {
		return nil, errors.New("fixtures is required")
	}
	bin, err := resolveMCPBin(a.Bin, true)
	if err != nil {
		return nil, err
	}
	capsules, err := expandCapsulePaths(a.Fixtures)
	if err != nil {
		return nil, err
	}
	invPath := resolveInvariantsPath(a.Invariants, capsules[0])
	if invPath == "" {
		return nil, errors.New("no invariants file found (pass invariants or create .kavach/invariants.yaml)")
	}
	start := time.Now()
	rep, err := runRulesCheck(capsules, bin, invPath, a.Mutate, a.StrictVacuous)
	if err != nil {
		return nil, err
	}
	wall := time.Since(start)
	return rulesCheckJSONPayload(invPath, capsules, rep, nil, &wall), nil
}

func analyzeLocalAtlas(repo, service string) (*atlas.BundleV2, *kmapcore.Model, error) {
	if repo == "" {
		repo = "."
	}
	bundle, err := atlas.AnalyzeDir(repo, atlas.AnalyzeOptions{Subpath: service, Version: version})
	if err != nil {
		return nil, nil, err
	}
	model, _ := bundle.MapModel.(*kmapcore.Model)
	if model == nil {
		return nil, nil, errors.New("atlas map_model is empty")
	}
	return bundle, model, nil
}

func mcpAtlasListInvariants(a struct {
	Repo    string `json:"repo"`
	Service string `json:"service"`
}) (map[string]any, error) {
	bundle, model, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"repo":               atlasRepoLabel(bundle),
		"selected_subpath":   bundle.SelectedSubpath,
		"services":           bundle.Services,
		"stateful_supported": bundle.StatefulSupported,
		"proof_tier":         bundle.ProofTier,
		"drivers":            bundle.Summary.Drivers,
		"invariants":         atlas.ListInvariants(model),
	}, nil
}

func mcpAtlasTraceInvariant(a struct {
	Repo        string `json:"repo"`
	InvariantID string `json:"invariant_id"`
	Service     string `json:"service"`
}) (map[string]any, error) {
	if a.InvariantID == "" {
		return nil, errors.New("invariant_id is required")
	}
	bundle, model, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	trace, err := atlas.TraceInvariantSubgraph(model, a.InvariantID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"repo":             atlasRepoLabel(bundle),
		"selected_subpath": bundle.SelectedSubpath,
		"invariant":        trace.Invariant,
		"nodes":            trace.Nodes,
		"edges":            trace.Edges,
		"flows":            trace.Flows,
		"evidence":         trace.Evidence,
	}, nil
}

func mcpAtlasExportContract(a struct {
	Repo         string   `json:"repo"`
	InvariantIDs []string `json:"invariant_ids"`
	Service      string   `json:"service"`
}) (map[string]any, error) {
	bundle, _, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	yamlText, count, err := atlas.ExportContract(bundle, a.InvariantIDs)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"repo":               atlasRepoLabel(bundle),
		"selected_subpath":   bundle.SelectedSubpath,
		"invariants_count":   count,
		"invariants_yaml":    yamlText,
		"suggested_snippet":  bundle.SuggestedSnippet,
		"agent_setup_prompt": bundle.AgentSetupPrompt,
	}, nil
}
