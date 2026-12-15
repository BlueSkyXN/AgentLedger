package db

import (
	"strings"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

const claudeProfile = "claude_usage_v1"

// 同一 message ID 在不同网关请求中可能被复用。无请求 ID 时，需要
// 原生消息 UUID 的摘要。advisor 的摘要还包含 iteration 位置。
func claudeOrigin(e *model.UsageEvent) string {
	if e == nil || e.Channel != "claude" || e.SourceProduct != "claude-code" ||
		e.IdentityStrategy != "native_message" || e.IdentityScope != "session" || e.MessageID == "" ||
		e.TokenAccountingMethod != model.AccClaudeUsageSum {
		return ""
	}
	if hash, ok := strings.CutPrefix(e.AccountingProfile, claudeProfile+";origin="); ok && isCanonicalSHA256(hash) {
		return hash
	}
	if e.AccountingProfile == claudeProfile && e.RequestID != "" && e.EventID == fingerprint.ClaudeRequestEventID(e.SessionKey, e.MessageID, e.RequestID) {
		return e.RequestID
	}
	return ""
}

func claudeSemanticKey(e *model.UsageEvent) (semanticEventKey, bool) {
	origin := claudeOrigin(e)
	if origin == "" {
		return semanticEventKey{}, false
	}
	hash, err := contentSHA256ForEvent(e)
	if err != nil {
		return semanticEventKey{}, false
	}
	return semanticEventKey{claudeMessage: e.MessageID, claudeRequest: e.RequestID, claudeOrigin: origin, contentSHA256: hash}, true
}

// 旧版缺少 UUID 证据；只有原始记录完全相同才允许补齐。
// 旧导出再次合并时也不能抹掉已经确认的来源。
func claudeProfileUpgrade(a, b *model.UsageEvent) bool {
	if a.Channel != "claude" || b.Channel != "claude" || a.RawSHA256 == "" || a.RawSHA256 != b.RawSHA256 ||
		a.MessageID != b.MessageID || a.RequestID != b.RequestID {
		return false
	}
	if a.AccountingProfile != claudeProfile {
		a, b = b, a
	}
	return a.AccountingProfile == claudeProfile && b.AccountingProfile != claudeProfile && claudeOrigin(b) != ""
}

// 旧库可能以路径为会话键。合并旧导出时，即使 v1 的消息身份已在
// preflight 中升级，也要核对原始记录，避免再次引入路径版。
func claudePathAlias(a, b *model.UsageEvent) bool {
	if a == nil || b == nil || a.Channel != "claude" || b.Channel != "claude" ||
		a.SourceProduct != "claude-code" || b.SourceProduct != "claude-code" ||
		a.IdentityStrategy != "native_message" || b.IdentityStrategy != "native_message" ||
		a.SessionID == "" || a.SessionID != b.SessionID || a.SessionPathID == "" || a.SessionPathID != b.SessionPathID ||
		a.SessionKey == b.SessionKey || a.RawSHA256 != b.RawSHA256 || !isCanonicalSHA256(a.RawSHA256) ||
		a.MessageID == "" || a.MessageID != b.MessageID || a.RequestID != b.RequestID || a.TimestampMs != b.TimestampMs ||
		a.ModelRaw != b.ModelRaw || a.ModelNormalized != b.ModelNormalized || a.Provider != b.Provider ||
		a.TokenAccountingMethod != model.AccClaudeUsageSum || b.TokenAccountingMethod != a.TokenAccountingMethod ||
		optionalIntConflict(a.CacheCreation1hTokens, b.CacheCreation1hTokens) || !sameTokenUsage(a, b) {
		return false
	}
	if a.SessionKey != fingerprint.SessionKey(a.SourceProduct, a.SessionPathID) {
		a, b = b, a
	}
	return a.SessionKey == fingerprint.SessionKey(a.SourceProduct, a.SessionPathID) &&
		b.SessionKey == fingerprint.SessionKey(b.SourceProduct, b.SessionID) && a.AccountingProfile == claudeProfile &&
		(b.AccountingProfile == claudeProfile || claudeOrigin(b) != "")
}

// 已核对的同一回复追加内容块时允许输出增长。旧片段再次出现不能回退
// 完整回复，其他 Token 冲突仍由常规 reconcile 拒绝。
func claudeResponseGrowth(small, large *model.UsageEvent) bool {
	return large.ParserVersion == "claude-v3" && large.Channel == "claude" && small.RequestID == "" && large.RequestID == "" &&
		large.MessageID == small.MessageID && large.RawSHA256 == small.RawSHA256 && isCanonicalSHA256(large.RawSHA256) &&
		large.AccountingProfile == small.AccountingProfile && claudeOrigin(large) != "" &&
		large.ModelNormalized == small.ModelNormalized && large.ModelRaw == small.ModelRaw && large.Provider == small.Provider &&
		large.InputTokens == small.InputTokens && large.CacheReadTokens == small.CacheReadTokens &&
		large.CacheCreationTokens == small.CacheCreationTokens && large.ReasoningTokens == small.ReasoningTokens &&
		large.OutputTokens > small.OutputTokens && large.TotalTokens-small.TotalTokens == large.OutputTokens-small.OutputTokens &&
		!optionalIntConflict(small.CacheCreation1hTokens, large.CacheCreation1hTokens)
}

func claudeResponseAlias(first, block, stored *model.UsageEvent) bool {
	return first.ParserVersion == "claude-v3" && first.RequestID == "" && block.RequestID == "" &&
		claudeOrigin(first) != "" && claudeOrigin(block) != "" && first.SessionKey == block.SessionKey &&
		first.SessionID == block.SessionID && first.MessageID == block.MessageID && first.TimestampMs <= block.TimestampMs &&
		first.ModelNormalized == block.ModelNormalized && first.ModelRaw == block.ModelRaw && first.Provider == block.Provider &&
		sameTokenUsage(first, block) && !optionalIntConflict(first.CacheCreation1hTokens, block.CacheCreation1hTokens) &&
		block.ContentSHA256 == stored.ContentSHA256 && block.RawSHA256 == stored.RawSHA256
}
