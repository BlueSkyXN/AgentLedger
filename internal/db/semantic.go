package db

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

const rolloutUUID = `[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`

var rolloutName = regexp.MustCompile(`^rollout-([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2})-` + rolloutUUID + `(_` + rolloutUUID + `)?$`)

// 只承认同一个完整 rollout 文件名的标准日期路径和扁平归档路径。
// 不从文件名推导事件时间，也不重写已入库的事件或会话 ID。
func codexActivePath(pathID string) string {
	name := path.Base(pathID)
	matches := rolloutName.FindStringSubmatch(name)
	if matches == nil {
		return ""
	}
	date, err := time.Parse("2006-01-02T15-04-05", matches[1])
	if err != nil {
		return ""
	}
	active := date.Format("2006/01/02/") + name
	if pathID != active && pathID != "archived_sessions/"+name {
		return ""
	}
	return active
}

func sameCodexRollout(a, b *model.UsageEvent) bool {
	if a.Channel != "codex" || b.Channel != "codex" || a.SourceProduct != "codex-cli" || b.SourceProduct != "codex-cli" ||
		a.SessionID == "" || a.SessionID != b.SessionID {
		return false
	}
	active := codexActivePath(a.SessionPathID)
	return active != "" && active == codexActivePath(b.SessionPathID)
}

// 对使用原生会话和事件 ID 的客户端，搬移同一份日志只改变定位信息。
// 没有原生 ID 的路径回退记录仍然需要原路径。Codex 使用上面的专用规则。
func sameNativeLog(a, b *model.UsageEvent) bool {
	if a.Channel == "codex" || a.Channel != b.Channel || a.SourceProduct != b.SourceProduct ||
		a.SessionID == "" || a.SessionID != b.SessionID || a.SessionKey != b.SessionKey ||
		a.SessionKey != fingerprint.SessionKey(a.SourceProduct, a.SessionID) ||
		a.EventID != b.EventID || a.IdentityStrategy != b.IdentityStrategy || a.RawSHA256 != b.RawSHA256 || !isCanonicalSHA256(a.RawSHA256) {
		return false
	}
	switch a.IdentityStrategy {
	case "native_message", "native_event", "native_request":
		return true
	}
	return false
}

type semanticEventKey struct {
	claudeRaw                                  string
	claudeMessage, claudeRequest, claudeOrigin string
	sessionKey                                 string
	sessionID                                  string
	sessionPathID                              string
	turnID                                     string
	contentSHA256                              string
}

func semanticKeyForEvent(event *model.UsageEvent) (semanticEventKey, bool) {
	// Equal per-request counters are not identity. Only Codex cumulative
	// observations without native request/message IDs qualify for this fallback.
	if event == nil || event.Channel != "codex" || event.SourceProduct != "codex-cli" ||
		event.IdentityVersion != model.IdentityVersion || !codexCumulativeIdentity(event) ||
		event.IdentityScope != "session" || event.EventGranularity != "request" ||
		event.RequestID != "" || event.MessageID != "" || event.TotalTokens <= 0 ||
		event.TokenAccountingMethod != model.AccCodexTotalDelta ||
		event.SourceTotalTokens == nil || *event.SourceTotalTokens <= 0 || event.RawInputTokens == nil {
		return semanticEventKey{}, false
	}
	// Recompute from persisted facts rather than trusting a caller's hash. The
	// envelope includes optional counters, TTL, accounting and model evidence.
	hash, err := contentSHA256ForEvent(event)
	if err != nil {
		return semanticEventKey{}, false
	}
	key := semanticEventKey{
		sessionKey:    event.SessionKey,
		sessionID:     event.SessionID,
		sessionPathID: event.SessionPathID,
		turnID:        event.TurnID,
		contentSHA256: hash,
	}
	if strings.HasPrefix(event.SessionPathID, "archived_sessions/") && event.SessionID == path.Base(event.SessionPathID) {
		if active := codexActivePath(event.SessionPathID); active != "" &&
			event.SessionKey == fingerprint.SessionKey(event.SourceProduct, event.SessionPathID) {
			key.sessionPathID = active
			key.sessionKey = fingerprint.SessionKey(event.SourceProduct, active)
		}
	}
	return key, true
}

// codexCumulativeIdentity accepts current session records and the legacy
// session-turn identity that earlier Codex parsers derived from task_complete.
// Both describe one cumulative token_count observation; only the event ID
// recipe changed, so a turn-keyed row without its turn ID is not eligible.
func codexCumulativeIdentity(event *model.UsageEvent) bool {
	switch event.IdentityStrategy {
	case "session_record":
		return true
	case "session_turn":
		return event.TurnID != ""
	default:
		return false
	}
}

// 档位未知的 v1 记录可能在源文件重排后以新 ID 再次出现。仅在寻找候选时
// 去掉规范的服务档位，实际决策仍区分两种已知档位。归档清理仍校验完整 hash。
func semanticLookupKey(event *model.UsageEvent) (semanticEventKey, bool) {
	if event != nil && event.Channel == "claude" {
		return claudeSemanticKey(event)
	}
	if event != nil && event.Channel == "codex" {
		tier := model.ServiceTierFromAccountingProfile(event.Channel, event.AccountingProfile)
		if tier != "" && event.AccountingProfile == model.AccountingProfileWithTier("ledger", tier) {
			base := *event
			base.AccountingProfile = "ledger"
			return semanticKeyForEvent(&base)
		}
	}
	return semanticKeyForEvent(event)
}

// candidates 的会话、turn 和除服务档位外的完整内容已由 semanticLookupKey 核对。
// 精确匹配优先。只有一侧是缺档位的旧版且另一侧有明确档位时才允许补齐。
func matchSemantic(incoming *model.UsageEvent, candidates []*model.UsageEvent) (*model.UsageEvent, bool, error) {
	var legacyMatch *model.UsageEvent
	for _, candidate := range candidates {
		if candidate.AccountingProfile == incoming.AccountingProfile {
			return nil, true, nil
		}
		older, newer := candidate, incoming
		if incoming.AccountingProfile == "ledger" {
			older, newer = incoming, candidate
		}
		if older.ParserVersion == "codex-v1" && older.AccountingProfile == "ledger" &&
			(newer.ParserVersion == "codex-v2" || newer.ParserVersion == "codex-v1") && compatibleCodexTierProfiles(older, newer) {
			legacyMatch = candidate
		}
	}
	if legacyMatch == nil {
		return nil, false, nil
	}
	if len(candidates) != 1 {
		return nil, false, reject("codex_tier_ambiguous")
	}
	if incoming.AccountingProfile == "ledger" {
		return nil, true, nil
	}
	return legacyMatch, false, nil
}

func withCodexTier(existing, incoming *model.UsageEvent) *model.UsageEvent {
	projected := *existing
	projected.AccountingProfile = incoming.AccountingProfile
	projected.UpdatedAtMs = incoming.UpdatedAtMs
	return &projected
}

type semanticEventIndex map[semanticEventKey][]*model.UsageEvent

func (index semanticEventIndex) add(event *model.UsageEvent) {
	if event != nil && event.Channel == "claude" && isCanonicalSHA256(event.RawSHA256) {
		k := semanticEventKey{claudeRaw: event.RawSHA256}
		index[k] = append(index[k], event)
	}
	if key, ok := semanticLookupKey(event); ok {
		index[key] = append(index[key], event)
	}
}

func (index semanticEventIndex) remove(event *model.UsageEvent) {
	if event != nil && event.Channel == "claude" && isCanonicalSHA256(event.RawSHA256) {
		k := semanticEventKey{claudeRaw: event.RawSHA256}
		index[k] = slices.DeleteFunc(index[k], func(e *model.UsageEvent) bool { return e.EventID == event.EventID })
		if len(index[k]) == 0 {
			delete(index, k)
		}
	}
	if key, ok := semanticLookupKey(event); ok {
		index[key] = slices.DeleteFunc(index[key], func(e *model.UsageEvent) bool { return e.EventID == event.EventID })
		if len(index[key]) == 0 {
			delete(index, key)
		}
	}
}

func (index semanticEventIndex) match(event *model.UsageEvent) (*model.UsageEvent, bool, error) {
	if event != nil && event.Channel == "claude" && event.RawSHA256 != "" {
		for _, c := range index[semanticEventKey{claudeRaw: event.RawSHA256}] {
			if claudePathAlias(c, event) {
				return nil, true, nil
			}
		}
	}
	key, ok := semanticLookupKey(event)
	if !ok {
		return nil, false, nil
	}
	return matchSemantic(event, index[key])
}
