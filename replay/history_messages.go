package replay

import (
	"fmt"
	"sort"
	"strings"
)

// AckedOutcomeOptions configures CheckAckedOutcome.
type AckedOutcomeOptions struct {
	Name           string
	PresentIDs     []string
	PresentSet     map[string]bool
	ObservedEvents []HistoryEvent
	IDExtractor    func(ev HistoryEvent) string
}

// CheckAckedOutcome checks the generic outcome rule against observed durable
// state:
//   - acknowledged ("ok") operations MUST be present in observed state,
//   - told-failed ("fail") operations MUST be absent from observed state,
//   - unknown-outcome ("info") operations are excused either way.
func CheckAckedOutcome(events []HistoryEvent, opts AckedOutcomeOptions) HistoryCheckResult {
	name := opts.Name
	if name == "" {
		name = "default"
	}
	res := HistoryCheckResult{
		Name:   name,
		Type:   "acked_outcome",
		Passed: true,
	}

	present := map[string]bool{}
	for id, ok := range opts.PresentSet {
		if ok && id != "" {
			present[id] = true
		}
	}
	for _, id := range opts.PresentIDs {
		if id != "" {
			present[id] = true
		}
	}
	for _, ev := range opts.ObservedEvents {
		if id := extractEventOpID(ev, opts.IDExtractor); id != "" {
			present[id] = true
		}
	}

	histOrder, histGroups := splitHistories(events)
	if len(histOrder) == 0 {
		res.Summary = "acked_outcome: 0 operations checked"
		return res
	}

	totalOps := 0
	keySet := map[string]bool{}

	for _, hName := range histOrder {
		paired, err := pairHistoryEvents(histGroups[hName])
		if err != nil {
			res.Passed = false
			res.Summary = err.Error()
			res.Anomalies = append(res.Anomalies, HistoryAnomaly{
				Kind:    "malformed-history",
				Message: err.Error(),
			})
			return res
		}

		for _, p := range paired {
			totalOps++
			opID := extractPairedOpID(p, opts.IDExtractor)
			key := extractPairedKey(p, nil)
			if key != "" {
				keySet[key] = true
			}

			switch p.kind {
			case HistoryKindInfo:
				// Generic rule: unknown outcome is excused whether present or absent.
				continue
			case HistoryKindOK:
				if !present[opID] {
					res.Passed = false
					res.Anomalies = append(res.Anomalies, HistoryAnomaly{
						Kind:      "acked-missing",
						Key:       key,
						Ops:       []int{p.startPos},
						Processes: []string{p.process},
						Witness:   p.events,
						Message:   fmt.Sprintf("acknowledged operation %q (id=%s, process=%s, pos=%d) is missing from durable state", p.op, opID, p.process, p.startPos),
					})
				}
			case HistoryKindFail:
				if present[opID] {
					res.Passed = false
					res.Anomalies = append(res.Anomalies, HistoryAnomaly{
						Kind:      "failed-present",
						Key:       key,
						Ops:       []int{p.startPos},
						Processes: []string{p.process},
						Witness:   p.events,
						Message:   fmt.Sprintf("told-failed operation %q (id=%s, process=%s, pos=%d) took effect in durable state", p.op, opID, p.process, p.startPos),
					})
				}
			}
		}
	}

	res.Ops = totalOps
	res.Keys = len(keySet)

	if len(res.Anomalies) > 0 {
		res.Passed = false
		res.Witness = res.Anomalies[0].Witness
		res.Summary = res.Anomalies[0].Message
		return res
	}

	res.Summary = fmt.Sprintf("acked_outcome: %d operation(s) satisfied generic ack/fail/info rule", totalOps)
	return res
}

// Standard message delivery claims checked by CheckMessages.
const (
	ClaimNoLoss               = "no_loss"
	ClaimAtMostOnce           = "at_most_once"
	ClaimNoRedeliveryAfterAck = "no_redelivery_after_ack"
	ClaimFIFOPerKey           = "fifo_per_key"
)

// MessagesOptions configures CheckMessages.
type MessagesOptions struct {
	Name         string
	Claims       []string // empty checks all 4 claims
	IDExtractor  func(ev HistoryEvent) string
	KeyExtractor func(ev HistoryEvent) string
}

type msgRole int

const (
	msgRoleOther msgRole = iota
	msgRoleSend
	msgRoleDeliver
	msgRoleAck
)

type msgOp struct {
	paired pairedOp
	role   msgRole
	msgID  string
	key    string
}

// CheckMessages verifies messaging claims (no_loss, at_most_once,
// no_redelivery_after_ack, fifo_per_key) and extracts minimal witnesses.
func CheckMessages(events []HistoryEvent, opts MessagesOptions) HistoryCheckResult {
	name := opts.Name
	if name == "" {
		name = "default"
	}
	res := HistoryCheckResult{
		Name:   name,
		Type:   "messages",
		Passed: true,
	}

	claims, err := resolveMessageClaims(opts.Claims)
	if err != nil {
		res.Passed = false
		res.Summary = err.Error()
		res.Anomalies = []HistoryAnomaly{{
			Kind:    "invalid-claim",
			Message: err.Error(),
		}}
		return res
	}

	histOrder, histGroups := splitHistories(events)
	if len(histOrder) == 0 {
		res.Summary = "messages: 0 operations checked"
		return res
	}

	totalOps := 0
	allKeys := map[string]bool{}

	for _, hName := range histOrder {
		paired, err := pairHistoryEvents(histGroups[hName])
		if err != nil {
			res.Passed = false
			res.Summary = err.Error()
			res.Anomalies = append(res.Anomalies, HistoryAnomaly{
				Kind:    "malformed-history",
				Message: err.Error(),
			})
			return res
		}

		var mops []msgOp
		msgKeys := map[string]string{}
		for _, p := range paired {
			role := classifyMsgRole(p.op)
			if role == msgRoleOther {
				continue
			}
			totalOps++
			id := extractPairedOpID(p, opts.IDExtractor)
			key := extractPairedKey(p, opts.KeyExtractor)
			if key != "" {
				allKeys[key] = true
				if msgKeys[id] == "" {
					msgKeys[id] = key
				}
			}
			mops = append(mops, msgOp{
				paired: p,
				role:   role,
				msgID:  id,
				key:    key,
			})
		}

		// Propagate key known from send/ack to deliver events with the same msgID.
		for i := range mops {
			if mops[i].key == "" && msgKeys[mops[i].msgID] != "" {
				mops[i].key = msgKeys[mops[i].msgID]
			}
		}

		anomalies := checkMessageClaims(mops, claims)
		res.Anomalies = append(res.Anomalies, anomalies...)
	}

	res.Ops = totalOps
	res.Keys = len(allKeys)

	if len(res.Anomalies) > 0 {
		res.Passed = false
		best := res.Anomalies[0].Witness
		for _, a := range res.Anomalies[1:] {
			if len(a.Witness) > 0 && (len(best) == 0 || len(a.Witness) < len(best)) {
				best = a.Witness
			}
		}
		res.Witness = best
		res.Summary = res.Anomalies[0].Message
		return res
	}

	res.Summary = fmt.Sprintf("messages: %d operation(s) passed %d claim(s)", totalOps, len(claims))
	return res
}

func resolveMessageClaims(requested []string) (map[string]bool, error) {
	if len(requested) == 0 {
		return map[string]bool{
			ClaimNoLoss:               true,
			ClaimAtMostOnce:           true,
			ClaimNoRedeliveryAfterAck: true,
			ClaimFIFOPerKey:           true,
		}, nil
	}
	out := make(map[string]bool, len(requested))
	for _, raw := range requested {
		c := strings.ToLower(strings.TrimSpace(raw))
		switch c {
		case ClaimNoLoss, ClaimAtMostOnce, ClaimNoRedeliveryAfterAck, ClaimFIFOPerKey:
			out[c] = true
		default:
			return nil, fmt.Errorf("unknown message claim %q", raw)
		}
	}
	return out, nil
}

func classifyMsgRole(op string) msgRole {
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "send", "produce", "publish", "enqueue", "emit":
		return msgRoleSend
	case "deliver", "consume", "recv", "receive", "handle":
		return msgRoleDeliver
	case "ack", "commit", "complete":
		return msgRoleAck
	default:
		return msgRoleOther
	}
}

func checkMessageClaims(mops []msgOp, claims map[string]bool) []HistoryAnomaly {
	type msgTrace struct {
		id       string
		key      string
		sends    []msgOp
		delivers []msgOp
		acks     []msgOp
	}

	byID := map[string]*msgTrace{}
	var idOrder []string
	for _, mo := range mops {
		tr := byID[mo.msgID]
		if tr == nil {
			tr = &msgTrace{id: mo.msgID, key: mo.key}
			byID[mo.msgID] = tr
			idOrder = append(idOrder, mo.msgID)
		}
		if tr.key == "" && mo.key != "" {
			tr.key = mo.key
		}
		switch mo.role {
		case msgRoleSend:
			tr.sends = append(tr.sends, mo)
		case msgRoleDeliver:
			tr.delivers = append(tr.delivers, mo)
		case msgRoleAck:
			tr.acks = append(tr.acks, mo)
		}
	}

	var anomalies []HistoryAnomaly

	// 1. no_loss: every ok send must have >= 1 ok delivery (fail/info sends excused).
	if claims[ClaimNoLoss] {
		for _, id := range idOrder {
			tr := byID[id]
			var okSend *msgOp
			for i := range tr.sends {
				if tr.sends[i].paired.kind == HistoryKindOK {
					okSend = &tr.sends[i]
					break
				}
			}
			if okSend == nil {
				continue
			}
			delivered := false
			for _, d := range tr.delivers {
				if d.paired.kind == HistoryKindOK {
					delivered = true
					break
				}
			}
			if !delivered {
				anomalies = append(anomalies, HistoryAnomaly{
					Kind:      ClaimNoLoss,
					Key:       tr.key,
					Ops:       []int{okSend.paired.startPos},
					Processes: []string{okSend.paired.process},
					Witness:   okSend.paired.events,
					Message:   fmt.Sprintf("no_loss violated: acknowledged send for message %q (key=%q, pos=%d) was never delivered", tr.id, tr.key, okSend.paired.startPos),
				})
			}
		}
	}

	// 2. at_most_once: every message has at most 1 completed ("ok") delivery.
	if claims[ClaimAtMostOnce] {
		for _, id := range idOrder {
			tr := byID[id]
			var okDelivers []msgOp
			for _, d := range tr.delivers {
				if d.paired.kind == HistoryKindOK {
					okDelivers = append(okDelivers, d)
				}
			}
			if len(okDelivers) > 1 {
				d1, d2 := okDelivers[0], okDelivers[1]
				var witnessOps []pairedOp
				if len(tr.sends) > 0 {
					witnessOps = append(witnessOps, tr.sends[0].paired)
				}
				witnessOps = append(witnessOps, d1.paired, d2.paired)
				events, opsIdx, procs := mergePairedWitness(witnessOps...)
				anomalies = append(anomalies, HistoryAnomaly{
					Kind:      ClaimAtMostOnce,
					Key:       tr.key,
					Ops:       opsIdx,
					Processes: procs,
					Witness:   events,
					Message:   fmt.Sprintf("at_most_once violated: message %q (key=%q) delivered %d times (pos %d and %d)", tr.id, tr.key, len(okDelivers), d1.paired.startPos, d2.paired.startPos),
				})
			}
		}
	}

	// 3. no_redelivery_after_ack: no delivery starts after an ok ack completed.
	if claims[ClaimNoRedeliveryAfterAck] {
		for _, id := range idOrder {
			tr := byID[id]
			var firstAck *msgOp
			for i := range tr.acks {
				if tr.acks[i].paired.kind == HistoryKindOK {
					if firstAck == nil || tr.acks[i].paired.endPos < firstAck.paired.endPos {
						cp := tr.acks[i]
						firstAck = &cp
					}
				}
			}
			if firstAck == nil {
				continue
			}
			for _, d := range tr.delivers {
				if d.paired.startPos > firstAck.paired.endPos {
					events, opsIdx, procs := mergePairedWitness(firstAck.paired, d.paired)
					anomalies = append(anomalies, HistoryAnomaly{
						Kind:      ClaimNoRedeliveryAfterAck,
						Key:       tr.key,
						Ops:       opsIdx,
						Processes: procs,
						Witness:   events,
						Message:   fmt.Sprintf("no_redelivery_after_ack violated: message %q (key=%q) acked at pos %d, then redelivered at pos %d", tr.id, tr.key, firstAck.paired.endPos, d.paired.startPos),
					})
					break
				}
			}
		}
	}

	// 4. fifo_per_key: for messages sharing a non-empty key, realtime send order
	// must be respected by first completed delivery order.
	if claims[ClaimFIFOPerKey] {
		type sentDelivered struct {
			id      string
			send    msgOp
			deliver msgOp
		}
		byKey := map[string][]sentDelivered{}
		var keyOrder []string

		for _, id := range idOrder {
			tr := byID[id]
			if tr.key == "" {
				continue
			}
			var okSend *msgOp
			for i := range tr.sends {
				if tr.sends[i].paired.kind == HistoryKindOK {
					okSend = &tr.sends[i]
					break
				}
			}
			if okSend == nil {
				continue
			}
			var firstDel *msgOp
			for i := range tr.delivers {
				if tr.delivers[i].paired.kind == HistoryKindOK {
					if firstDel == nil || tr.delivers[i].paired.startPos < firstDel.paired.startPos {
						cp := tr.delivers[i]
						firstDel = &cp
					}
				}
			}
			if firstDel == nil {
				continue
			}
			if _, exists := byKey[tr.key]; !exists {
				keyOrder = append(keyOrder, tr.key)
			}
			byKey[tr.key] = append(byKey[tr.key], sentDelivered{
				id:      tr.id,
				send:    *okSend,
				deliver: *firstDel,
			})
		}

		for _, key := range keyOrder {
			items := byKey[key]
			sort.Slice(items, func(i, j int) bool {
				return items[i].send.paired.startPos < items[j].send.paired.startPos
			})
			for i := 0; i < len(items); i++ {
				m1 := items[i]
				for j := i + 1; j < len(items); j++ {
					m2 := items[j]
					if m1.send.paired.endPos >= m2.send.paired.startPos {
						continue
					}
					d1 := m1.deliver.paired
					d2 := m2.deliver.paired
					outOfOrder := d2.endPos < d1.startPos || (d2.startPos < d1.startPos && d2.endPos < d1.endPos)
					if outOfOrder {
						events, opsIdx, procs := mergePairedWitness(m1.send.paired, m2.send.paired, d2, d1)
						anomalies = append(anomalies, HistoryAnomaly{
							Kind:      ClaimFIFOPerKey,
							Key:       key,
							Ops:       opsIdx,
							Processes: procs,
							Witness:   events,
							Message:   fmt.Sprintf("fifo_per_key violated on key %q: %q sent (pos %d..%d) before %q (pos %d..%d), but %q delivered (pos %d..%d) before %q (pos %d..%d)", key, m1.id, m1.send.paired.startPos, m1.send.paired.endPos, m2.id, m2.send.paired.startPos, m2.send.paired.endPos, m2.id, d2.startPos, d2.endPos, m1.id, d1.startPos, d1.endPos),
						})
						goto nextFIFOKey
					}
				}
			}
		nextFIFOKey:
		}
	}

	return anomalies
}

func extractEventOpID(ev HistoryEvent, custom func(HistoryEvent) string) string {
	if custom != nil {
		if id := custom(ev); id != "" {
			return id
		}
	}
	if m, ok := extractMap(ev.Args); ok {
		if id := extractStringField(m, "msg_id", "id", "op_id", "message_id", "tx_id", "request_id"); id != "" {
			return id
		}
		if seq, ok := m["seq"]; ok {
			return canonicalValue(seq)
		}
	}
	if s, ok := ev.Args.(string); ok && s != "" {
		return s
	}
	if s, ok := ev.Args.([]any); ok && len(s) > 0 {
		return fmt.Sprint(s[0])
	}
	return ""
}

func extractPairedOpID(p pairedOp, custom func(HistoryEvent) string) string {
	if p.end != nil {
		if id := extractEventOpID(*p.end, custom); id != "" {
			return id
		}
	}
	if p.invoke != nil {
		if id := extractEventOpID(*p.invoke, custom); id != "" {
			return id
		}
	}
	return fmt.Sprintf("%s#%d", p.op, p.startPos)
}

func extractPairedKey(p pairedOp, custom func(HistoryEvent) string) string {
	if custom != nil {
		if p.end != nil {
			if k := custom(*p.end); k != "" {
				return k
			}
		}
		if p.invoke != nil {
			if k := custom(*p.invoke); k != "" {
				return k
			}
		}
	}
	for _, src := range []any{p.endArgs, p.args} {
		if m, ok := extractMap(src); ok {
			if k := extractStringField(m, "partition_key", "key", "k"); k != "" {
				return k
			}
		}
	}
	return ""
}

func mergePairedWitness(ops ...pairedOp) ([]HistoryEvent, []int, []string) {
	var events []HistoryEvent
	seenPos := map[int]bool{}
	var opsIdx []int
	var procs []string
	for _, op := range ops {
		opsIdx = append(opsIdx, op.startPos)
		procs = append(procs, op.process)
		for _, ev := range op.events {
			if !seenPos[ev.Position] {
				seenPos[ev.Position] = true
				events = append(events, ev)
			}
		}
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].Position < events[j].Position
	})
	return events, opsIdx, dedupStrings(procs)
}
