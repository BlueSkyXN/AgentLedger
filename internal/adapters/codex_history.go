package adapters

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

// history_base 引用的是历史段，分段后可能是文件名末尾的段 ID。
// 只在已发现的文件中查找，不能把日志中的 ID 当成文件系统路径。
type codexHistoryBase struct {
	id          string
	end, offset int64
}

type codexHistoryIndex map[string][]codexSessionMetadata

func (m codexSessionMetadata) segmentID() string {
	stem := extractCodexSession(m.path)
	if _, suffix, ok := strings.Cut(stem, "-"+m.sessionID+"_"); ok && suffix != "" {
		return suffix
	}
	return m.sessionID
}

func (index codexHistoryIndex) resolve(child codexSessionMetadata, plan *codexChildReplayPlan) error {
	visited := map[string]bool{child.path: true}
	for child.base != nil {
		base := child.base
		candidates := index[base.id]
		if len(candidates) != 1 || base.id == "" || base.end <= 0 || base.offset <= 0 || base.end != child.ordinal {
			return errors.New("missing or ambiguous history boundary")
		}
		parent := candidates[0]
		if visited[parent.path] || parent.sessionID == "" || (parent.sessionID != child.sessionID && parent.sessionID != child.parentID) {
			return errors.New("invalid history lineage")
		}
		visited[parent.path] = true
		plan.dependencies = append(plan.dependencies, parent)
		snapshot, ts, err := codexHistorySnapshot(parent.path, base)
		if err != nil {
			return err
		}
		if snapshot.HasTotal {
			plan.baseline = snapshot
			plan.baselineTime = ts
			return nil
		}
		child = parent
	}
	return nil
}

// 校验解压后的字节边界和序号，分叉后父线程可能继续写入。
func codexHistorySnapshot(path string, base *codexHistoryBase) (codexUsageSnapshot, int64, error) {
	var ts int64
	var snapshot codexUsageSnapshot
	f, err := openCodexRolloutFile(path)
	if err != nil {
		return snapshot, 0, errors.New("history source unavailable")
	}
	defer f.Close()
	scanner := newJSONLLineReader(f)
	for scanner.Scan() {
		if scanner.offset > base.offset || scanner.Oversized() {
			break
		}
		line := scanner.Bytes()
		if bytes.Contains(line, []byte(`"token_count"`)) || scanner.offset == base.offset {
			var obj map[string]interface{}
			if json.Unmarshal(line, &obj) != nil {
				break
			}
			ordinal, ok := int64Field(obj, "ordinal")
			if !ok || ordinal < 0 || ordinal >= base.end {
				break
			}
			if getString(obj, "type") == "event_msg" && getNestedString(obj, "payload", "type") == "token_count" {
				info := getMap(getMap(obj, "payload"), "info")
				if total := getMap(info, "total_token_usage"); total != nil {
					current := codexUsageFromMap(total)
					if !snapshot.HasTotal || !codexUsageSnapshotEqual(snapshot, current) {
						ts = extractCodexTimestamp(obj)
					}
					snapshot = current
					if !snapshot.HasTotal || snapshot.Total < 0 || snapshot.Input < 0 || snapshot.CachedInput < 0 || snapshot.Output < 0 || snapshot.Reasoning < 0 {
						break
					}
				}
			}
			if scanner.offset == base.offset {
				if ordinal+1 != base.end {
					break
				}
				return snapshot, ts, nil
			}
		}
	}
	return codexUsageSnapshot{}, 0, errors.New("invalid history boundary")
}

var codexSegmentName = regexp.MustCompile(`^rollout-\d{4}-\d\d-\d\dT\d\d-\d\d-\d\d-([0-9a-fA-F-]{36})(?:_([0-9a-fA-F-]{36}))?$`)

// 同一 Codex home 的一个主文件和独立命名的段属于同一线程。
// 只有子会话首笔明确从零开始、且未重现任何父段用量时才解除歧义。
func codexSplitParentOwnStart(child codexSessionMetadata, parents []codexSessionMetadata, cache map[string][]codexReplayUsage) bool {
	seen := map[string]bool{}
	for _, p := range parents {
		match := codexSegmentName.FindStringSubmatch(extractCodexSession(p.path))
		if match == nil || match[1] != child.parentID || seen[match[2]] || filepath.Dir(p.path) != filepath.Dir(parents[0].path) {
			return false
		}
		seen[match[2]] = true
	}
	if !seen[""] {
		return false
	}
	f, err := openCodexRolloutFile(child.path)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := newJSONLLineReader(f)
	for scanner.Scan() {
		var obj map[string]interface{}
		if json.Unmarshal(scanner.Bytes(), &obj) != nil {
			return false
		}
		var state codexReplayUsageState
		usage, status := extractCodexReplayUsage(obj, &state)
		if status != codexReplayUsageComparable {
			continue
		}
		info := getMap(getMap(obj, "payload"), "info")
		if usage.TimestampMs < child.forkedAtMs || !state.previous.HasTotal ||
			!codexUsageSnapshotEqual(state.previous, codexUsageFromMap(getMap(info, "last_token_usage"))) {
			return false
		}
		for _, parent := range parents {
			stream, err := loadCodexReplayUsage(cache, parent.path)
			if err != nil {
				return false
			}
			for _, u := range stream {
				if codexReplayUsageEqual(u, usage) {
					return false
				}
			}
		}
		return true
	}
	return false
}

// HistoryCorrections 只接受可验证的首笔继承值，无法验证的旧数据留给人工核查。
func (a *CodexAdapter) HistoryCorrections() ([]model.CodexHistoryCorrection, error) {
	if a.replayPlan == nil || a.duplicatePolicy != CodexDuplicatePolicyLedger {
		return nil, nil
	}
	var corrections []model.CodexHistoryCorrection
	for path, plan := range a.replayPlan.byChild {
		if plan.quarantine != "" || plan.baseline.Total <= 0 || plan.baselineTime <= 0 {
			continue
		}
		if _, err := a.replayMatcherFor(path); err != nil {
			return nil, err
		}
		correction, ok := firstCodexHistoryCorrection(path, plan)
		if ok {
			corrections = append(corrections, correction)
		}
	}
	return corrections, nil
}

func firstCodexHistoryCorrection(path string, plan codexChildReplayPlan) (model.CodexHistoryCorrection, bool) {
	var proof model.CodexHistoryCorrection
	f, err := openCodexRolloutFile(path)
	if err != nil {
		return proof, false
	}
	defer f.Close()
	scanner := newJSONLLineReader(f)
	for scanner.Scan() {
		var obj map[string]interface{}
		if json.Unmarshal(scanner.Bytes(), &obj) != nil {
			return proof, false
		}
		if getString(obj, "type") != "event_msg" || getNestedString(obj, "payload", "type") != "token_count" {
			continue
		}
		info := getMap(getMap(obj, "payload"), "info")
		if info == nil {
			continue
		}
		c := codexUsageFromMap(getMap(info, "total_token_usage"))
		last := codexUsageFromMap(getMap(info, "last_token_usage"))
		b := plan.baseline
		if !c.HasTotal || c.Total < b.Total || c.Input < b.Input || c.CachedInput < b.CachedInput || c.Output < b.Output || c.Reasoning < b.Reasoning {
			return proof, false
		}
		delta := c.delta(b)
		if !delta.isZero() && (!last.HasTotal || !codexUsageSnapshotEqual(last, delta)) {
			return proof, false
		}
		if _, partial := delta.reconcileToSourceTotal(); partial {
			return proof, false
		}
		if _, partial := c.reconcileToSourceTotal(); partial {
			return proof, false
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			return proof, false
		}
		toUsage := func(u codexUsageSnapshot) model.CodexHistoryUsage {
			return model.CodexHistoryUsage{Input: u.Input, Cached: u.CachedInput, Output: u.Output, Reasoning: u.Reasoning, Total: u.Total}
		}
		proof = model.CodexHistoryCorrection{
			SessionID:       extractCodexSessionID(obj, extractCodexSession(path)),
			ParentSessionID: extractCodexSession(plan.dependencies[len(plan.dependencies)-1].path),
			RawSHA256:       sha256Hex(raw), TimestampMs: extractCodexTimestamp(obj),
			ParentTimestampMs: plan.baselineTime, Before: toUsage(c), After: toUsage(delta),
		}
		return proof, true
	}
	return proof, false
}
