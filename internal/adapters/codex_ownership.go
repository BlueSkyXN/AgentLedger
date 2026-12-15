package adapters

import (
	"bytes"
	"encoding/json"
	"strings"
)

// 归属只取自原生 thread_id。旧版子代理不复制父线程的用量记录，
// 但手动 fork 可能复制，缺 thread_id 的记录不能通用地用作分界。
type codexOwnership struct {
	own, foreign int
	missing      bool
}

func (o codexOwnership) excludes(line int) bool {
	if o.own == 0 {
		return o.foreign > 0 && line >= o.foreign
	}
	return line < o.own && (o.missing || o.foreign > 0 && line >= o.foreign)
}

// 只保留用于匹配父序列所需的开头部分。分叉后首次明确归属孩子的
// 记录是硬边界，之后的用量即使与父线程相同也需要独立计量。
func inspectCodexOpening(child codexSessionMetadata, plan *codexChildReplayPlan) error {
	f, err := openCodexRolloutFile(child.path)
	if err != nil {
		return err
	}
	defer f.Close()
	var state codexReplayUsageState
	var leading []codexReplayUsage
	scanner := newJSONLLineReader(f)
	line := 0
	for scanner.Scan() {
		line++
		raw := scanner.Bytes()
		if !bytes.Contains(raw, []byte(`"token_count"`)) && !bytes.Contains(raw, []byte(`"token_usage_record"`)) && !bytes.Contains(raw, []byte(`"thread_settings_applied"`)) {
			continue
		}
		var obj map[string]interface{}
		if json.Unmarshal(raw, &obj) != nil {
			continue
		}
		record := getString(obj, "type") == "token_usage_record"
		settings := getString(obj, "type") == "event_msg" && getNestedString(obj, "payload", "type") == "thread_settings_applied"
		if (record || settings) && child.sessionID != "" {
			id := strings.TrimSpace(getNestedString(obj, "payload", "thread_id"))
			if id == child.sessionID || record && child.spawned && id == "" {
				plan.ownership.own = line
				break
			}
			if id != "" && plan.ownership.foreign == 0 {
				plan.ownership.foreign = line
			}
		}
		if len(leading) < max(2, len(plan.parentPrefix)) {
			if usage, status := extractCodexReplayUsage(obj, &state); status == codexReplayUsageComparable {
				leading = append(leading, usage)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if plan.ownership.own == 0 && len(leading) >= 2 {
		delta := leading[1].TimestampMs - leading[0].TimestampMs
		if leading[0].TimestampMs > 0 && delta >= 0 && delta <= codexReplayBurstPauseMs {
			plan.burstStartMs = leading[0].TimestampMs
		}
	}
	prefix := 0
	for prefix < min(len(plan.parentPrefix), len(leading)) && codexReplayUsageEqual(plan.parentPrefix[prefix], leading[prefix]) {
		prefix++
	}
	// 单个相同用量也可能来自独立请求，后缀至少需要两个连续匹配。
	if n := codexSuffixMatch(plan.parentPrefix, leading); n >= 2 && n > prefix {
		plan.parentPrefix = plan.parentPrefix[len(plan.parentPrefix)-n:]
	}
	return nil
}

// KMP 前缀函数。父会话压缩可能只向子会话复制分叉前的最后一段。
func codexSuffixMatch(parent, child []codexReplayUsage) int {
	n := min(len(parent), len(child))
	if n == 0 {
		return 0
	}
	failure := make([]int, n)
	advance := func(k int, u codexReplayUsage) int {
		for k > 0 && !codexReplayUsageEqual(child[k], u) {
			k = failure[k-1]
		}
		if codexReplayUsageEqual(child[k], u) {
			k++
		}
		return k
	}
	for i := 1; i < n; i++ {
		failure[i] = advance(failure[i-1], child[i])
	}
	k := 0
	for _, u := range parent[len(parent)-n:] {
		k = advance(k, u)
	}
	return k
}
