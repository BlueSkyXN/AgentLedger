package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

type HistoryRepair struct {
	CodexCorrected, CodexRemoved, ClaudeLegacy, ClaudeCopies int
	CodexTokens, ClaudeTokens                                int64
}

// RepairHistory 复核解析器提供的源证据。预览和执行共用同一套判定，
// 单笔身份歧义不作选择，写入失败则整批回滚。
func (d *Database) RepairHistory(proofs []model.CodexHistoryCorrection, origins map[string]string, apply bool) (result HistoryRepair, err error) {
	if err = d.requireCurrentSchema(); err != nil {
		return result, err
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var updates []*model.UsageEvent
	var removals []string
	seen := map[string]bool{}
	for _, p := range proofs {
		event, err := historyCorrection(tx, p)
		if err != nil {
			return result, err
		}
		if event == nil {
			continue
		}
		if seen[event.EventID] {
			return result, errors.New("duplicate history correction")
		}
		seen[event.EventID] = true
		result.CodexTokens += p.Before.Total - p.After.Total
		if event.TotalTokens == 0 {
			removals = append(removals, event.EventID)
			result.CodexRemoved++
		} else {
			updates = append(updates, event)
			result.CodexCorrected++
		}
	}
	if origins != nil {
		rows, err := tx.Query("SELECT " + eventColumns + ` FROM usage_events WHERE channel='claude' AND source_product='claude-code' AND identity_scope='session' AND identity_strategy='native_message' ORDER BY timestamp_ms, message_id, request_id`)
		if err != nil {
			return result, err
		}
		defer rows.Close()
		var group []*model.UsageEvent
		flush := func() error {
			if len(group) != 2 {
				return nil
			}
			keep, remove, legacy := claudeHistoryPair(group[0], group[1], origins)
			if remove == nil {
				return nil
			}
			for _, event := range group {
				if err := validateStoredEvent(event); err != nil {
					return err
				}
				if err := ValidateEvent(event); err != nil {
					return err
				}
			}
			if legacy {
				result.ClaudeLegacy++
			} else {
				result.ClaudeCopies++
			}
			removals = append(removals, remove.EventID)
			result.ClaudeTokens += remove.TotalTokens
			if origin := origins[keep.RawSHA256]; keep.AccountingProfile == claudeProfile && strings.HasPrefix(origin, claudeProfile+";origin=") {
				keep.AccountingProfile = origin
				updates = append(updates, keep)
			}
			return nil
		}
		for rows.Next() {
			e, err := scanEvent(rows)
			if err != nil {
				return result, err
			}
			if len(group) > 0 && (group[0].TimestampMs != e.TimestampMs || group[0].MessageID != e.MessageID || group[0].RequestID != e.RequestID) {
				if err := flush(); err != nil {
					return result, err
				}
				group = group[:0]
			}
			group = append(group, e)
		}
		if err := rows.Err(); err != nil {
			return result, err
		}
		if err := flush(); err != nil {
			return result, err
		}
	}
	if !apply {
		return result, nil
	}
	for _, e := range updates {
		e.ContentSHA256, err = contentSHA256ForEvent(e)
		if err != nil {
			return result, err
		}
		if err = ValidateEvent(e); err != nil {
			return result, err
		}
		e.UpdatedAtMs = time.Now().UnixMilli()
		if err = updateEvent(tx, e); err != nil {
			return result, err
		}
	}
	for _, id := range removals {
		res, err := tx.Exec("DELETE FROM usage_events WHERE event_id=?", id)
		if err != nil {
			return result, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return result, errors.New("history changed during repair")
		}
	}
	return result, tx.Commit()
}

func historyCorrection(tx *sql.Tx, p model.CodexHistoryCorrection) (*model.UsageEvent, error) {
	b, a := p.Before, p.After
	if p.ParentSessionID == p.SessionID || p.ParentSessionID == "" || p.SessionID == "" ||
		!isCanonicalSHA256(p.RawSHA256) || b.Total <= a.Total || a.Total < 0 || a.Input < a.Cached || a.Cached < 0 ||
		a.Output < a.Reasoning || a.Reasoning < 0 || a.Total != a.Input+a.Output || b.Input < a.Input ||
		b.Cached < a.Cached || b.Output < a.Output || b.Reasoning < a.Reasoning {
		return nil, nil
	}
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM usage_events WHERE channel='codex' AND source_product='codex-cli' AND timestamp_ms=? AND session_id=? AND source_total_tokens=? AND token_accounting_method=?`, p.ParentTimestampMs, p.ParentSessionID, b.Total-a.Total, model.AccCodexTotalDelta).Scan(&n)
	if err != nil || n != 1 {
		return nil, err
	}
	rows, err := tx.Query("SELECT "+eventColumns+` FROM usage_events WHERE channel='codex' AND timestamp_ms=? AND session_id=? AND source_total_tokens=?`, p.TimestampMs, p.SessionID, b.Total)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	e, err := scanEvent(rows)
	if err != nil {
		return nil, err
	}
	if rows.Next() || rows.Err() != nil {
		return nil, rows.Err()
	}
	if e.SourceProduct != "codex-cli" || e.IdentityScope != "session" || !codexCumulativeIdentity(e) ||
		e.TokenAccountingMethod != model.AccCodexTotalDelta || e.RawSHA256 != p.RawSHA256 || e.TotalTokens != b.Total ||
		e.RawInputTokens == nil || *e.RawInputTokens != b.Input || e.InputTokens != b.Input-b.Cached ||
		e.CacheReadTokens != b.Cached || e.CacheCreationTokens != 0 || e.OutputTokens != b.Output ||
		e.ReasoningTokens != b.Reasoning {
		return nil, nil
	}
	if err := validateStoredEvent(e); err != nil {
		return nil, err
	}
	if err := ValidateEvent(e); err != nil {
		return nil, err
	}
	e.InputTokens, e.CacheReadTokens, e.RawInputTokens = a.Input-a.Cached, a.Cached, &a.Input
	e.OutputTokens, e.ReasoningTokens, e.TotalTokens = a.Output, a.Reasoning, a.Total
	return e, nil
}

func claudeHistoryPair(a, b *model.UsageEvent, origins map[string]string) (keep, remove *model.UsageEvent, legacy bool) {
	if a.SessionKey == b.SessionKey || a.MessageID == "" || a.MessageID != b.MessageID ||
		a.RequestID != b.RequestID || a.TimestampMs != b.TimestampMs || a.ModelNormalized != b.ModelNormalized ||
		a.ModelRaw != b.ModelRaw || a.Provider != b.Provider || a.TokenAccountingMethod != model.AccClaudeUsageSum ||
		b.TokenAccountingMethod != a.TokenAccountingMethod || !sameTokenUsage(a, b) ||
		optionalIntConflict(a.CacheCreation1hTokens, b.CacheCreation1hTokens) {
		return nil, nil, false
	}
	if b.ParserVersion == "claude-v1" {
		a, b = b, a
	}
	if a.ParserVersion == "claude-v1" && b.ParserVersion == "claude-v2" && claudePathAlias(a, b) &&
		a.SessionKey == fingerprint.SessionKey(a.SourceProduct, a.SessionPathID) &&
		(a.CacheCreation1hTokens == nil || b.CacheCreation1hTokens != nil) {
		return b, a, true
	}
	origin := origins[a.RawSHA256]
	if a.SessionID == b.SessionID || a.ParserVersion != "claude-v2" || b.ParserVersion != "claude-v2" ||
		!strings.HasPrefix(origin, claudeProfile+";origin=") ||
		!isCanonicalSHA256(strings.TrimPrefix(origin, claudeProfile+";origin=")) || origin != origins[b.RawSHA256] ||
		a.AccountingProfile != claudeProfile && a.AccountingProfile != origin ||
		b.AccountingProfile != claudeProfile && b.AccountingProfile != origin {
		return nil, nil, false
	}
	if b.ImportedAtMs < a.ImportedAtMs || (b.ImportedAtMs == a.ImportedAtMs && b.EventID < a.EventID) {
		a, b = b, a
	}
	if a.CacheCreation1hTokens == nil && b.CacheCreation1hTokens != nil {
		a, b = b, a
	}
	return a, b, false
}
