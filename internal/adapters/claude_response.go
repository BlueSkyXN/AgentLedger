package adapters

import (
	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
)

// 参照 ccusage 的响应链语义（见 docs/ccusage-LICENSE.txt）。同一文件中
// 只沿显式父引用寻找回复。工具结果必须全部属于这条回复。
type claudeLink struct{ session, id string }
type claudeResponses struct {
	nodes  map[claudeLink]*claudeResponse
	tools  map[claudeLink]*claudeResponse
	groups []*claudeResponse
}
type claudeResponse struct {
	first *fingerprint.ParsedRecord
	parts []*fingerprint.ParsedRecord
}

func newClaudeResponses() *claudeResponses {
	return &claudeResponses{nodes: map[claudeLink]*claudeResponse{}, tools: map[claudeLink]*claudeResponse{}}
}
func (c *claudeResponses) link(o map[string]interface{}, r *fingerprint.ParsedRecord) {
	session, id, parent := getString(o, "sessionId"), getString(o, "uuid"), getString(o, "parentUuid")
	if session == "" || id == "" {
		return
	}
	key := claudeLink{session, id}
	if _, exists := c.nodes[key]; exists {
		c.nodes[key] = nil
		return
	}
	group := c.nodes[claudeLink{session, parent}]
	message := getMap(o, "message")
	blocks, _ := message["content"].([]interface{})
	if r == nil {
		if group == nil || getMap(message, "usage") != nil || getMap(o, "usage") != nil {
			return
		}
		switch getString(o, "type") {
		case "user":
			if len(blocks) == 0 {
				return
			}
			for _, item := range blocks {
				block, _ := item.(map[string]interface{})
				if getString(block, "type") != "tool_result" || c.tools[claudeLink{session, getString(block, "tool_use_id")}] != group {
					return
				}
			}
		case "progress", "system", "attachment", "queue-operation":
		default:
			return
		}
		c.nodes[key] = group
		return
	}
	if getString(o, "type") != "assistant" || r.RequestID != "" || getString(message, "id") == "" || r.TimestampMs <= 0 || r.IsSidechain || claudeRecordTotal(r) <= 0 || r.Model == "" {
		return
	}
	if group == nil || !group.accepts(r) {
		group = &claudeResponse{first: r}
		c.groups = append(c.groups, group)
	} else {
		group.parts = append(group.parts, r)
	}
	c.nodes[key] = group
	for _, item := range blocks {
		block, _ := item.(map[string]interface{})
		if tid := getString(block, "id"); getString(block, "type") == "tool_use" && tid != "" {
			k := claudeLink{session, tid}
			if owner, exists := c.tools[k]; exists && owner != group {
				c.tools[k] = nil
			} else {
				c.tools[k] = group
			}
		}
	}
}

func (g *claudeResponse) accepts(r *fingerprint.ParsedRecord) bool {
	prev := g.first
	if n := len(g.parts); n > 0 {
		prev = g.parts[n-1]
	}
	return r.MessageID == prev.MessageID && r.SessionID == prev.SessionID && r.Model == prev.Model &&
		r.TimestampMs >= prev.TimestampMs && r.OutputTokens >= prev.OutputTokens &&
		r.InputTokens == prev.InputTokens && r.CacheReadTokens == prev.CacheReadTokens && r.CacheCreationTokens == prev.CacheCreationTokens &&
		(r.CacheCreation1hTokens == nil || prev.CacheCreation1hTokens == nil || *r.CacheCreation1hTokens == *prev.CacheCreation1hTokens)
}

func (c *claudeResponses) collapse(records []*fingerprint.ParsedRecord, a *ClaudeAdapter) []*fingerprint.ParsedRecord {
	drop := map[*fingerprint.ParsedRecord]bool{}
	// 旧文件可能把末块用另一个 parentUuid 再写一次，或仅保留零用量。
	// 只折叠同一原生 UUID、会话、消息、时间和一致的计量事实。
	type blockKey struct {
		session, message, origin string
		timestamp                int64
	}
	key := func(r *fingerprint.ParsedRecord) blockKey {
		return blockKey{r.SessionID, r.MessageID, r.AccountingProfile, r.TimestampMs}
	}
	covered := make(map[blockKey]*fingerprint.ParsedRecord)
	for _, group := range c.groups {
		if len(group.parts) == 0 {
			continue
		}
		anchor := group.first
		old := *anchor
		ttl := anchor.CacheCreation1hTokens
		conflict := false
		for _, part := range group.parts {
			if part.CacheCreation1hTokens != nil {
				if ttl != nil && *ttl != *part.CacheCreation1hTokens {
					conflict = true
					break
				}
				ttl = part.CacheCreation1hTokens
			}
		}
		if conflict {
			continue
		}
		// 保留首块的身份、时间及原始哈希。后续追加的输出只能增加一次。
		anchor.ParserVersion = "claude-v3"
		anchor.OutputTokens = group.parts[len(group.parts)-1].OutputTokens
		anchor.CacheCreation1hTokens = ttl
		if old.OutputTokens != anchor.OutputTokens || old.CacheCreation1hTokens == nil && ttl != nil {
			a.add("claude_progress", &old, anchor, nil)
		}
		for _, part := range group.parts {
			drop[part] = true
			covered[key(part)] = part
			if part.OutputTokens == anchor.OutputTokens {
				anchor.ResponseBlocks = append(anchor.ResponseBlocks, reviewRecord(part))
			}
			if part.TimestampMs != anchor.TimestampMs {
				a.add("claude_block", part, nil, &old)
			}
			a.collapsed++
			a.saved += claudeRecordTotal(part)
		}
		a.saved -= anchor.OutputTokens - old.OutputTokens
	}
	out := records[:0]
	for _, r := range records {
		if drop[r] {
			continue
		}
		if part := covered[key(r)]; part != nil && r.RequestID == "" && !r.IsSidechain && r.UsageSegment == "" && r.Model == part.Model &&
			(claudeRecordTotal(r) == 0 || r.InputTokens == part.InputTokens && r.OutputTokens == part.OutputTokens &&
				r.CacheCreationTokens == part.CacheCreationTokens && r.CacheReadTokens == part.CacheReadTokens &&
				(r.CacheCreation1hTokens == nil || part.CacheCreation1hTokens != nil && *r.CacheCreation1hTokens == *part.CacheCreation1hTokens)) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func (a *ClaudeAdapter) ImportDiagnostics() []ImportDiagnostic {
	return []ImportDiagnostic{{Code: "claude_response_blocks", Unit: ImportDiagnosticUnitUsage, Events: a.collapsed, Tokens: a.saved}}
}
