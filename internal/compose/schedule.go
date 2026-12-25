package compose

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FaultKind identifies the category of a scheduled fault action.
type FaultKind string

const (
	KindKill      FaultKind = "kill"
	KindTerm      FaultKind = "term"
	KindPause     FaultKind = "pause"
	KindPartition FaultKind = "partition"
	KindProxy     FaultKind = "proxy"
	KindCorrupt   FaultKind = "corrupt"
)

// CorruptMode identifies how volume/file corruption mutates bytes.
type CorruptMode string

const (
	CorruptFlip  CorruptMode = "flip"
	CorruptZero  CorruptMode = "zero"
	CorruptTrunc CorruptMode = "trunc"
)

// FaultAction is a single deterministic fault injection (and optional recovery)
// scheduled at a specific step.
type FaultAction struct {
	Kind         FaultKind     `json:"kind"`
	Service      string        `json:"service"`
	Peer         string        `json:"peer,omitempty"`          // for partition: second service
	Step         int           `json:"step"`                    // 1-based step index
	RecoverAfter int           `json:"recover_after,omitempty"` // for kill/term (+N steps) or proxy count
	EndStep      int           `json:"end_step,omitempty"`      // for partition (@start-end)
	Duration     time.Duration `json:"duration,omitempty"`      // for pause (~2000ms)
	ProxyFault   string        `json:"proxy_fault,omitempty"`   // timeout, reset, status=503|409, duplicate, reorder, delay=Nms
	CorruptMode  CorruptMode   `json:"corrupt_mode,omitempty"`  // flip, zero, trunc
	Target       string        `json:"target,omitempty"`        // optional volume/file path for corrupt
	BatchSize    int           `json:"batch_size,omitempty"`    // for batch
	Order        string        `json:"order,omitempty"`         // for order: reverse, shuffle, late
}

// Schedule is a compact deterministic fault schedule.
type Schedule struct {
	Seed    int64         `json:"seed"`
	Actions []FaultAction `json:"actions,omitempty"`
}

// String formats the schedule in the canonical 1-line grammar:
//
//	seed=42 | kill=redis@3+2 term=api@5+1 pause=worker@4~2000ms partition=db/api@2-5 proxy=api:timeout@4 corrupt=db@6:flip
//
// batch=N and order=reverse|shuffle|late vary the workload instead, and have no step.
func (s Schedule) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed=%d |", s.Seed)
	for _, a := range s.Actions {
		b.WriteByte(' ')
		b.WriteString(a.String())
	}
	return b.String()
}

// String formats a single FaultAction in canonical grammar.
func (a FaultAction) String() string {
	switch a.Kind {
	case KindKill, KindTerm:
		if a.RecoverAfter > 0 {
			return fmt.Sprintf("%s=%s@%d+%d", a.Kind, a.Service, a.Step, a.RecoverAfter)
		}
		return fmt.Sprintf("%s=%s@%d", a.Kind, a.Service, a.Step)
	case KindPause:
		return fmt.Sprintf("pause=%s@%d~%dms", a.Service, a.Step, a.Duration.Milliseconds())
	case KindPartition:
		if a.EndStep > 0 {
			return fmt.Sprintf("partition=%s/%s@%d-%d", a.Service, a.Peer, a.Step, a.EndStep)
		}
		return fmt.Sprintf("partition=%s/%s@%d", a.Service, a.Peer, a.Step)
	case KindProxy:
		if a.RecoverAfter > 1 {
			return fmt.Sprintf("proxy=%s:%s@%d+%d", a.Service, a.ProxyFault, a.Step, a.RecoverAfter)
		}
		return fmt.Sprintf("proxy=%s:%s@%d", a.Service, a.ProxyFault, a.Step)
	case KindCorrupt:
		if a.Target != "" {
			return fmt.Sprintf("corrupt=%s@%d:%s:%s", a.Service, a.Step, a.CorruptMode, a.Target)
		}
		return fmt.Sprintf("corrupt=%s@%d:%s", a.Service, a.Step, a.CorruptMode)
	case KindBatch:
		return fmt.Sprintf("batch=%d", a.BatchSize)
	case KindOrder:
		return "order=" + a.Order
	default:
		return fmt.Sprintf("%s=%s@%d", a.Kind, a.Service, a.Step)
	}
}

// ParseSchedule parses a 1-line deterministic schedule string.
func ParseSchedule(line string) (Schedule, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return Schedule{}, fmt.Errorf("compose: empty schedule")
	}

	var head, body string
	if before, after, ok := strings.Cut(trimmed, "|"); ok {
		head = strings.TrimSpace(before)
		body = strings.TrimSpace(after)
	} else {
		fields := strings.Fields(trimmed)
		head = fields[0]
		if len(fields) > 1 {
			body = strings.Join(fields[1:], " ")
		}
	}

	k, v, ok := strings.Cut(head, "=")
	if !ok || strings.TrimSpace(k) != "seed" {
		return Schedule{}, fmt.Errorf("compose: schedule must start with seed=<N>, got %q", head)
	}
	seed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return Schedule{}, fmt.Errorf("compose: invalid seed %q: %w", v, err)
	}

	sched := Schedule{Seed: seed}
	if body == "" {
		return sched, nil
	}

	for _, tok := range strings.Fields(body) {
		act, err := ParseFaultAction(tok)
		if err != nil {
			return Schedule{}, err
		}
		sched.Actions = append(sched.Actions, act)
	}
	return sched, nil
}

// ParseFaultAction parses a single fault token from a schedule line.
func ParseFaultAction(tok string) (FaultAction, error) {
	kindStr, spec, ok := strings.Cut(tok, "=")
	if !ok || kindStr == "" || spec == "" {
		return FaultAction{}, fmt.Errorf("compose: invalid fault token %q", tok)
	}
	kind := FaultKind(strings.ToLower(kindStr))
	switch kind {
	case KindBatch, KindOrder:
		return parseVariation(kind, spec, tok)
	case KindKill, KindTerm:
		svc, rest, ok := strings.Cut(spec, "@")
		if !ok || svc == "" || rest == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid %s token %q (expected svc@step[+recover])", kind, tok)
		}
		step, rec, err := parseStepWithPlus(rest, tok, 0)
		if err != nil {
			return FaultAction{}, err
		}
		return FaultAction{Kind: kind, Service: svc, Step: step, RecoverAfter: rec}, nil

	case KindPause:
		svc, rest, ok := strings.Cut(spec, "@")
		if !ok || svc == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid pause token %q (expected svc@step~dur)", tok)
		}
		stepStr, durStr, hasTilde := strings.Cut(rest, "~")
		if !hasTilde || durStr == "" {
			return FaultAction{}, fmt.Errorf("compose: pause token %q missing ~duration", tok)
		}
		step, err := parsePositiveStep(stepStr, tok)
		if err != nil {
			return FaultAction{}, err
		}
		dur, err := time.ParseDuration(durStr)
		if err != nil || dur <= 0 {
			return FaultAction{}, fmt.Errorf("compose: invalid pause duration in %q", tok)
		}
		return FaultAction{Kind: KindPause, Service: svc, Step: step, Duration: dur}, nil

	case KindPartition:
		pair, rest, ok := strings.Cut(spec, "@")
		if !ok {
			return FaultAction{}, fmt.Errorf("compose: invalid partition token %q (expected svcA/svcB@start[-end])", tok)
		}
		svcA, svcB, hasSlash := strings.Cut(pair, "/")
		if !hasSlash || svcA == "" || svcB == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid partition pair in %q", tok)
		}
		startStr, endStr, hasDash := strings.Cut(rest, "-")
		startStep, err := parsePositiveStep(startStr, tok)
		if err != nil {
			return FaultAction{}, err
		}
		endStep := 0
		if hasDash {
			endStep, err = parsePositiveStep(endStr, tok)
			if err != nil {
				return FaultAction{}, err
			}
			if endStep < startStep {
				return FaultAction{}, fmt.Errorf("compose: partition end step %d < start step %d in %q", endStep, startStep, tok)
			}
		}
		return FaultAction{Kind: KindPartition, Service: svcA, Peer: svcB, Step: startStep, EndStep: endStep}, nil

	case KindProxy:
		svc, rest, ok := strings.Cut(spec, ":")
		if !ok || svc == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid proxy token %q (expected svc:fault@step[+count])", tok)
		}
		atIdx := strings.LastIndex(rest, "@")
		if atIdx <= 0 || atIdx == len(rest)-1 {
			return FaultAction{}, fmt.Errorf("compose: invalid proxy token %q (expected svc:fault@step)", tok)
		}
		faultSpec := rest[:atIdx]
		step, count, err := parseStepWithPlus(rest[atIdx+1:], tok, 1)
		if err != nil {
			return FaultAction{}, err
		}
		if err := validateProxyFaultSpec(faultSpec); err != nil {
			return FaultAction{}, fmt.Errorf("compose: %w in %q", err, tok)
		}
		return FaultAction{Kind: KindProxy, Service: svc, Step: step, RecoverAfter: count, ProxyFault: faultSpec}, nil

	case KindCorrupt:
		svc, rest, ok := strings.Cut(spec, "@")
		if !ok || svc == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid corrupt token %q (expected svc@step:mode)", tok)
		}
		stepStr, modePart, hasColon := strings.Cut(rest, ":")
		if !hasColon || modePart == "" {
			return FaultAction{}, fmt.Errorf("compose: invalid corrupt token %q (missing :mode)", tok)
		}
		step, err := parsePositiveStep(stepStr, tok)
		if err != nil {
			return FaultAction{}, err
		}
		modeStr, target, _ := strings.Cut(modePart, ":")
		mode := CorruptMode(strings.ToLower(modeStr))
		switch mode {
		case CorruptFlip, CorruptZero, CorruptTrunc:
		default:
			return FaultAction{}, fmt.Errorf("compose: unsupported corrupt mode %q in %q", modeStr, tok)
		}
		return FaultAction{Kind: KindCorrupt, Service: svc, Step: step, CorruptMode: mode, Target: target}, nil

	default:
		return FaultAction{}, fmt.Errorf("compose: unknown fault kind %q in %q", kindStr, tok)
	}
}

func parseStepWithPlus(s, tok string, defaultPlus int) (int, int, error) {
	stepStr, plusStr, hasPlus := strings.Cut(s, "+")
	step, err := parsePositiveStep(stepStr, tok)
	if err != nil {
		return 0, 0, err
	}
	plus := defaultPlus
	if hasPlus {
		plus, err = parsePositiveStep(plusStr, tok)
		if err != nil {
			return 0, 0, err
		}
	}
	return step, plus, nil
}

func parsePositiveStep(s, tok string) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("compose: invalid step/count %q in %q", s, tok)
	}
	return v, nil
}

func validateProxyFaultSpec(spec string) error {
	switch {
	case spec == "timeout", spec == "reset", spec == "duplicate", spec == "reorder":
		return nil
	case strings.HasPrefix(spec, "status="):
		codes := strings.Split(strings.TrimPrefix(spec, "status="), "|")
		if len(codes) == 0 {
			return fmt.Errorf("empty status fault %q", spec)
		}
		for _, c := range codes {
			code, err := strconv.Atoi(c)
			if err != nil || code < 100 || code > 599 {
				return fmt.Errorf("invalid HTTP status code %q", c)
			}
		}
		return nil
	case strings.HasPrefix(spec, "delay="):
		d, err := time.ParseDuration(strings.TrimPrefix(spec, "delay="))
		if err != nil || d < 0 {
			return fmt.Errorf("invalid delay duration %q", spec)
		}
		return nil
	default:
		return fmt.Errorf("unsupported proxy fault %q", spec)
	}
}

// GenerateSchedule deterministically generates a randomized schedule of faults
// and workload variations from cfg and seed, omitting any fault kinds listed in excludeKinds.
func GenerateSchedule(cfg *ComposeConfig, seed int64, excludeKinds []string) Schedule {
	sched := Schedule{Seed: seed}
	if cfg == nil {
		return sched
	}

	excluded := make(map[FaultKind]bool, len(excludeKinds))
	for _, k := range excludeKinds {
		excluded[FaultKind(strings.ToLower(strings.TrimSpace(k)))] = true
	}

	var faultable []ServiceTarget
	var corruptTargets []ServiceTarget
	for _, s := range cfg.Services {
		if !s.Faultable {
			continue
		}
		faultable = append(faultable, s)
		if len(s.Volumes) > 0 || s.CorruptDir != "" {
			corruptTargets = append(corruptTargets, s)
		}
	}
	sort.Slice(faultable, func(i, j int) bool { return faultable[i].Name < faultable[j].Name })
	sort.Slice(corruptTargets, func(i, j int) bool { return corruptTargets[i].Name < corruptTargets[j].Name })

	proxies := append([]ProxyConfig(nil), cfg.Proxies...)
	sort.Slice(proxies, func(i, j int) bool { return proxies[i].Service < proxies[j].Service })

	var available []FaultKind
	if len(faultable) > 0 {
		for _, k := range []FaultKind{KindKill, KindTerm, KindPause} {
			if !excluded[k] {
				available = append(available, k)
			}
		}
	}
	if len(faultable) >= 2 && !excluded[KindPartition] {
		available = append(available, KindPartition)
	}
	if len(proxies) > 0 && !excluded[KindProxy] {
		available = append(available, KindProxy)
	}
	if len(corruptTargets) > 0 && !excluded[KindCorrupt] {
		available = append(available, KindCorrupt)
	}

	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))
	sched.Actions = generateVariation(cfg.Workload, excluded, rng)
	if len(available) == 0 {
		return sched
	}
	if len(sched.Actions) > 0 {
		// A third of the schedules only vary the workload, a third only inject
		// faults, and the rest do both.
		switch rng.IntN(3) {
		case 0:
			return sched
		case 1:
			sched.Actions = nil
		}
	}

	steps := cfg.Workload.Steps
	if steps <= 0 {
		steps = 8
	}
	maxFaults := cfg.Explore.MaxFaults
	if maxFaults <= 0 {
		maxFaults = 3
	}

	numFaults := 1 + rng.IntN(maxFaults)

	proxyFaultChoices := []string{
		"timeout",
		"reset",
		"status=503",
		"status=409",
		"status=503|409",
		"duplicate",
		"reorder",
		"delay=250ms",
	}
	corruptModes := []CorruptMode{CorruptFlip, CorruptZero, CorruptTrunc}
	pauseDurations := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1000 * time.Millisecond, 2000 * time.Millisecond}

	for i := 0; i < numFaults; i++ {
		kind := available[rng.IntN(len(available))]
		step := 1 + rng.IntN(steps)

		switch kind {
		case KindKill, KindTerm:
			svc := faultable[rng.IntN(len(faultable))].Name
			rec := 1 + rng.IntN(3)
			sched.Actions = append(sched.Actions, FaultAction{
				Kind:         kind,
				Service:      svc,
				Step:         step,
				RecoverAfter: rec,
			})
		case KindPause:
			svc := faultable[rng.IntN(len(faultable))].Name
			dur := pauseDurations[rng.IntN(len(pauseDurations))]
			sched.Actions = append(sched.Actions, FaultAction{
				Kind:     KindPause,
				Service:  svc,
				Step:     step,
				Duration: dur,
			})
		case KindPartition:
			idxA := rng.IntN(len(faultable))
			idxB := rng.IntN(len(faultable) - 1)
			if idxB >= idxA {
				idxB++
			}
			svcA, svcB := faultable[idxA].Name, faultable[idxB].Name
			endStep := step + 1 + rng.IntN(3)
			sched.Actions = append(sched.Actions, FaultAction{
				Kind:    KindPartition,
				Service: svcA,
				Peer:    svcB,
				Step:    step,
				EndStep: endStep,
			})
		case KindProxy:
			p := proxies[rng.IntN(len(proxies))]
			pf := proxyFaultChoices[rng.IntN(len(proxyFaultChoices))]
			if p.Mode == "tcp" {
				tcpChoices := []string{"timeout", "reset", "duplicate", "reorder", "delay=250ms"}
				pf = tcpChoices[rng.IntN(len(tcpChoices))]
			}
			sched.Actions = append(sched.Actions, FaultAction{
				Kind:       KindProxy,
				Service:    p.Service,
				Step:       step,
				ProxyFault: pf,
			})
		case KindCorrupt:
			svc := corruptTargets[rng.IntN(len(corruptTargets))].Name
			mode := corruptModes[rng.IntN(len(corruptModes))]
			sched.Actions = append(sched.Actions, FaultAction{
				Kind:        KindCorrupt,
				Service:     svc,
				Step:        step,
				CorruptMode: mode,
			})
		}
	}

	sort.SliceStable(sched.Actions, func(i, j int) bool {
		if sched.Actions[i].Step != sched.Actions[j].Step {
			return sched.Actions[i].Step < sched.Actions[j].Step
		}
		if sched.Actions[i].Kind != sched.Actions[j].Kind {
			return sched.Actions[i].Kind < sched.Actions[j].Kind
		}
		return sched.Actions[i].Service < sched.Actions[j].Service
	})
	return sched
}

// Clone returns a deep copy of the schedule.
func (s Schedule) Clone() Schedule {
	out := Schedule{
		Seed:    s.Seed,
		Actions: make([]FaultAction, len(s.Actions)),
	}
	copy(out.Actions, s.Actions)
	return out
}
