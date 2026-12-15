package adapters

import (
	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
)

// 同一轮内有时会交替写入多个累计序列。只接受可用五个分项复原的
// 前驱。快照重发不会移动计量基线，真正的重置仍从当前计数开始。
type codexCounterWindow struct {
	turn     string
	baseline codexUsageSnapshot
	history  map[codexUsageSnapshot]codexCounterPoint
}
type codexCounterPoint struct {
	last     codexUsageSnapshot
	rec      *fingerprint.ParsedRecord
	response string
}

func (u codexUsageSnapshot) complete() bool {
	return u.HasTotal && u.HasInput && u.HasOutput && u.Total > 0 &&
		u.Input >= 0 && u.Input <= u.Total && u.Total-u.Input == u.Output &&
		u.CachedInput >= 0 && u.CachedInput <= u.Input && u.Reasoning >= 0 && u.Reasoning <= u.Output
}

func codexProjectUsage(rec *fingerprint.ParsedRecord, raw codexUsageSnapshot) {
	norm, partial := raw.reconcileToSourceTotal()
	stored := norm.storageUsage()
	rec.RawInputTokens = norm.inputPtr()
	rec.InputTokens, rec.CacheReadTokens = stored.Input, stored.CachedInput
	rec.OutputTokens, rec.ReasoningTokens = stored.Output, stored.Reasoning
	rec.TotalTokens = stored.totalTokens()
	rec.ObservabilityLevel = "full"
	if partial {
		rec.ObservabilityLevel = "partial"
	}
}

// observe 返回是否保留该条。调用前的 rec 保留自上一版解析器得到的
// 原始差值，修复预览据此核实账本旧值。
func (w *codexCounterWindow) observe(a *CodexAdapter, r *fingerprint.ParsedRecord, turn, response string, c, last, prev codexUsageSnapshot) bool {
	if w.history == nil || turn != w.turn {
		w.turn = turn
		w.history = make(map[codexUsageSnapshot]codexCounterPoint)
		w.baseline = prev
	}
	original := *r
	if c.complete() && last.complete() && c.Total > last.Total && turn != "" {
		if entry, ok := w.history[c]; ok && entry.last == last && entry.response == response && entry.rec.TimestampMs <= r.TimestampMs {
			a.add("codex_snapshot", r, nil, entry.rec)
			a.replayStats.duplicateSnapshots++
			return false
		}
		// 没有独立的单次用量证据时，不能用时间或邻近行推测增量。
		ancestor := c.delta(last)
		if ref, ok := w.history[ancestor]; ok && codexUsageSnapshotEqual(c.delta(ancestor), last) && ref.rec.TimestampMs <= r.TimestampMs {
			codexProjectUsage(r, last)
		} else if !codexUsageSnapshotEqual(w.baseline, prev) && c.Total >= w.baseline.Total {
			// 回退前的基线仍然有效，但只能在来源分项一致时改写账本。
			if delta := c.delta(w.baseline); codexUsageSnapshotEqual(delta, last) {
				codexProjectUsage(r, delta)
			}
		} else if c.Total < prev.Total {
			a.replayStats.counterUnresolved++
		}
	}
	// 重发快照仍是旧解析器的前一行，但不应成为下一条累计差值的基线。
	// 没有 last 时仅接受同轮、完整、所有分项都向前推进的累计值。
	if turn != "" && !last.HasTotal && last.isZero() && c.complete() && w.baseline.complete() &&
		!codexUsageSnapshotEqual(prev, w.baseline) && c.Total > w.baseline.Total &&
		c.Input >= w.baseline.Input && c.CachedInput >= w.baseline.CachedInput &&
		c.Output >= w.baseline.Output && c.Reasoning >= w.baseline.Reasoning {
		if delta := c.delta(w.baseline); delta.complete() {
			codexProjectUsage(r, delta)
		}
	}
	if c.Total < prev.Total && (last.Total == c.Total || !last.complete()) {
		clear(w.history)
	}
	if original.TotalTokens != r.TotalTokens || original.InputTokens != r.InputTokens || original.OutputTokens != r.OutputTokens ||
		original.CacheReadTokens != r.CacheReadTokens || original.ReasoningTokens != r.ReasoningTokens {
		a.add("codex_counter", &original, r, nil)
		a.replayStats.counterCorrections++
	}
	if c.complete() {
		w.history[c] = codexCounterPoint{last: last, rec: &original, response: response}
	}
	w.baseline = c
	return true
}
