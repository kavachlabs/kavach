package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/replay"
)

// resolveASTVocab loads domain vocabulary and optional fault targets from either:
//   - an explicit --vocab JSON file (.kavach/vocab.json),
//   - an explicit --source-dir scanned deterministically via astfe.BuildFS at $0 tokens, or
//   - an auto-detected .kavach/vocab.json beside the fixture/cwd (unless "none").
func resolveASTVocab(vocabFlag, sourceDir, fixturePath string) (map[string][]json.RawMessage, map[string]json.RawMessage, map[string][]string, []replay.ExploreFaultTarget, error) {
	if strings.EqualFold(strings.TrimSpace(vocabFlag), "none") {
		return nil, nil, nil, nil, nil
	}
	if strings.TrimSpace(sourceDir) != "" {
		g, err := astfe.BuildFS(os.DirFS(sourceDir), astfe.BuildOptions{})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		var fts []replay.ExploreFaultTarget
		for _, t := range g.FaultTargets {
			fts = append(fts, replay.ExploreFaultTarget{
				Entrypoint:     t.Entrypoint,
				Gateway:        t.Gateway,
				GatewayOpIndex: t.GatewayOpIndex,
				SeamKind:       t.SeamKind,
			})
		}
		if g.Vocab != nil {
			return g.Vocab.Fields, g.Vocab.OptionalFields, g.Vocab.FieldSiblings, fts, nil
		}
		return nil, nil, nil, fts, nil
	}
	if strings.TrimSpace(vocabFlag) != "" {
		v, err := astfe.LoadVocabFile(vocabFlag)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return v.Fields, v.OptionalFields, v.FieldSiblings, nil, nil
	}
	// Auto-detect .kavach/vocab.json if present near fixture or cwd.
	candidates := []string{filepath.Join(".kavach", "vocab.json")}
	if fixturePath != "" {
		dir := filepath.Dir(fixturePath)
		candidates = append(candidates,
			filepath.Join(dir, ".kavach", "vocab.json"),
			filepath.Join(filepath.Dir(dir), ".kavach", "vocab.json"),
		)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if v, err := astfe.LoadVocabFile(p); err == nil {
				return v.Fields, v.OptionalFields, v.FieldSiblings, nil, nil
			}
		}
	}
	return nil, nil, nil, nil, nil
}
