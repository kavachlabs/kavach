//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"syscall/js"

	"github.com/kavachlabs/kavach/internal/simarena"
)

var world *simarena.SimWorld

func ensureWorld() *simarena.SimWorld {
	if world == nil {
		world = simarena.NewSimWorld(simarena.ScenarioPrimeTime, "88412", false)
	}
	return world
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(b)
}

func jsInit(_ js.Value, args []js.Value) any {
	scenario := 1
	seedStr := "88412"
	armor := false
	if len(args) >= 1 && args[0].Type() == js.TypeNumber {
		scenario = args[0].Int()
	}
	if len(args) >= 2 && !args[1].IsUndefined() && !args[1].IsNull() {
		switch args[1].Type() {
		case js.TypeString:
			seedStr = args[1].String()
		case js.TypeNumber:
			seedStr = fmt.Sprintf("%.0f", args[1].Float())
		}
	}
	if len(args) >= 3 && args[2].Type() == js.TypeBoolean {
		armor = args[2].Bool()
	}
	world = simarena.NewSimWorld(scenario, seedStr, armor)
	return marshalJSON(world.Snapshot())
}

func jsTick(_ js.Value, args []js.Value) any {
	count := 1
	if len(args) >= 1 && args[0].Type() == js.TypeNumber {
		count = args[0].Int()
	}
	return marshalJSON(ensureWorld().Tick(count))
}

func jsFault(_ js.Value, args []js.Value) any {
	kind := ""
	targetKey := ""
	if len(args) >= 1 && args[0].Type() == js.TypeString {
		kind = args[0].String()
	}
	if len(args) >= 2 && args[1].Type() == js.TypeString {
		targetKey = args[1].String()
	}
	return marshalJSON(ensureWorld().InjectFault(kind, targetKey))
}

func jsSetArmor(_ js.Value, args []js.Value) any {
	enabled := false
	if len(args) >= 1 && args[0].Type() == js.TypeBoolean {
		enabled = args[0].Bool()
	}
	return marshalJSON(ensureWorld().SetArmor(enabled))
}

func jsDrainQuarantine(_ js.Value, args []js.Value) any {
	patchID := ""
	if len(args) >= 1 && args[0].Type() == js.TypeString {
		patchID = args[0].String()
	}
	return marshalJSON(ensureWorld().DrainQuarantine(patchID))
}

func jsProvePatch(_ js.Value, args []js.Value) any {
	patchID := simarena.PatchA
	if len(args) >= 1 && args[0].Type() == js.TypeString {
		patchID = args[0].String()
	}
	snap, err := ensureWorld().ProvePatch(patchID)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return marshalJSON(snap)
}

func jsRewind(_ js.Value, args []js.Value) any {
	var targetSeq uint64
	if len(args) >= 1 && args[0].Type() == js.TypeNumber {
		v := args[0].Float()
		if v > 0 {
			targetSeq = uint64(v)
		}
	}
	return marshalJSON(ensureWorld().Rewind(targetSeq))
}

func jsScenarios(_ js.Value, _ []js.Value) any {
	return marshalJSON(simarena.Scenarios())
}

func jsExportCapsule(_ js.Value, _ []js.Value) any {
	return ensureWorld().ExportCapsuleBase64()
}

func main() {
	bridge := js.Global().Get("Object").New()
	bridge.Set("init", js.FuncOf(jsInit))
	bridge.Set("tick", js.FuncOf(jsTick))
	bridge.Set("fault", js.FuncOf(jsFault))
	bridge.Set("setArmor", js.FuncOf(jsSetArmor))
	bridge.Set("drainQuarantine", js.FuncOf(jsDrainQuarantine))
	bridge.Set("provePatch", js.FuncOf(jsProvePatch))
	bridge.Set("rewind", js.FuncOf(jsRewind))
	bridge.Set("scenarios", js.FuncOf(jsScenarios))
	bridge.Set("exportCapsule", js.FuncOf(jsExportCapsule))

	js.Global().Set("kavachSim", bridge)
	select {}
}
