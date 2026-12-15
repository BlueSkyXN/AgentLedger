package db

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

type UsageRevision struct {
	Kind                   string
	Before, After, Witness *model.UsageEvent
}

type UsageChangeCount struct {
	Events int   `json:"events"`
	Tokens int64 `json:"tokens_removed"`
}
type UsageReview struct {
	Changes    map[string]UsageChangeCount `json:"changes"`
	Removed    int                         `json:"removed"`
	Updated    int                         `json:"updated"`
	Tokens     int64                       `json:"tokens_removed"`
	Unresolved int                         `json:"unresolved"`
	Digest     string                      `json:"digest"`
}

// 先匹配原始观测和完整旧用量，再保留已有事件的身份、会话、来源和计价信息。
// 不依赖导入时的绝对路径，归档或压缩不会影响证据核验。
func reviewedObservation(tx *sql.Tx, source *model.UsageEvent) (*model.UsageEvent, error) {
	if source == nil || !isCanonicalSHA256(source.RawSHA256) || source.SessionID == "" {
		return nil, nil
	}
	rows, err := tx.Query("SELECT "+eventColumns+` FROM usage_events
  WHERE channel=? AND timestamp_ms=? AND session_id=?`,
		source.Channel, source.TimestampMs, source.SessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var match *model.UsageEvent
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if e.SourceProduct != source.SourceProduct || e.TokenAccountingMethod != source.TokenAccountingMethod ||
			e.MessageID != source.MessageID || e.RequestID != source.RequestID || e.IdentityScope != "session" ||
			e.ModelNormalized != source.ModelNormalized || e.ModelRaw != source.ModelRaw ||
			optionalIntConflict(e.SourceTotalTokens, source.SourceTotalTokens) {
			continue
		}
		// 旧 Codex 日志可能重排非计量字段。此时要求完整旧投影的内容哈希、
		// 标准 rollout 身份、时间和累计值全部一致，后面仍检查唯一性。
		if e.RawSHA256 != source.RawSHA256 && !(e.Channel == "codex" && e.ParserVersion == "codex-v1" &&
			sameCodexRollout(e, source) && e.ContentSHA256 == source.ContentSHA256 && e.RequestID == "" && e.MessageID == "") {
			continue
		}
		if e.Channel == "claude" && (e.EventID != source.EventID || e.AccountingProfile != source.AccountingProfile) {
			continue
		}
		if e.Channel == "codex" && (!codexCumulativeIdentity(e) || e.SourceTotalTokens == nil || source.SourceTotalTokens == nil) {
			continue
		}
		if match != nil {
			return nil, nil
		}
		if err := validateStoredEvent(e); err != nil {
			return nil, err
		}
		if err := ValidateEvent(e); err != nil {
			return nil, err
		}
		match = e
	}
	return match, rows.Err()
}

func (d *Database) ReviewUsage(changes []UsageRevision, apply bool, expected string) (UsageReview, error) {
	result := UsageReview{Changes: map[string]UsageChangeCount{}}
	if err := d.requireCurrentSchema(); err != nil {
		return result, err
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	type action struct {
		kind, kept string
		old, next  *model.UsageEvent
	}
	actions := map[string]action{}
	retained := map[string]bool{}
	var ids []string
	// 先计算保留项的最终用量，再核对要去掉的副本。不能删除没有保留项的最后一条。
	for _, deleting := range []bool{false, true} {
		for _, r := range changes {
			if (r.After == nil) != deleting {
				continue
			}
			old, err := reviewedObservation(tx, r.Before)
			if err != nil {
				return result, err
			}
			if old == nil {
				continue
			}
			if !sameTokenUsage(old, r.Before) || optionalIntConflict(old.RawInputTokens, r.Before.RawInputTokens) || optionalIntConflict(old.CacheCreation1hTokens, r.Before.CacheCreation1hTokens) {
				if r.After == nil || !sameTokenUsage(old, r.After) {
					result.Unresolved++
				}
				continue
			}
			var next *model.UsageEvent
			var kept string
			if deleting {
				witness, err := reviewedObservation(tx, r.Witness)
				if err != nil {
					return result, err
				}
				if witness != nil {
					if a, ok := actions[witness.EventID]; ok {
						witness = a.next
					}
				}
				if !verifiedDuplicate(r.Kind, old, witness) {
					result.Unresolved++
					continue
				}
				if retained[old.EventID] {
					return result, errors.New("a retained observation cannot also be removed")
				}
				retained[witness.EventID] = true
				kept = witness.EventID + "/" + witness.ContentSHA256
			} else {
				if r.After.Channel != old.Channel || r.Before.EventID != r.After.EventID || r.Before.RawSHA256 != r.After.RawSHA256 || r.After.TimestampMs != old.TimestampMs {
					return result, errors.New("invalid change of observation identity")
				}
				updated := *old
				switch r.Kind {
				case "claude_progress":
					if old.Channel != "claude" || r.After.OutputTokens < old.OutputTokens || r.After.InputTokens != old.InputTokens ||
						r.After.CacheReadTokens != old.CacheReadTokens || r.After.CacheCreationTokens != old.CacheCreationTokens {
						return result, errors.New("invalid response growth")
					}
					updated.OutputTokens, updated.TotalTokens = r.After.OutputTokens, r.After.TotalTokens
					updated.ParserVersion = r.After.ParserVersion
					fillOptionalInt(&updated.CacheCreation1hTokens, r.After.CacheCreation1hTokens)
				case "codex_counter":
					if old.Channel != "codex" || r.After.TotalTokens <= 0 || r.After.SourceTotalTokens == nil ||
						*r.After.SourceTotalTokens != *old.SourceTotalTokens || r.After.RawInputTokens == nil || r.After.TotalTokens > *old.SourceTotalTokens {
						return result, errors.New("invalid counter evidence")
					}
					updated.InputTokens, updated.RawInputTokens, updated.CacheReadTokens = r.After.InputTokens, r.After.RawInputTokens, r.After.CacheReadTokens
					updated.OutputTokens, updated.ReasoningTokens, updated.TotalTokens = r.After.OutputTokens, r.After.ReasoningTokens, r.After.TotalTokens
					updated.ObservabilityLevel = r.After.ObservabilityLevel
				default:
					return result, errors.New("unknown usage correction")
				}
				if err := ValidateEvent(&updated); err != nil {
					return result, err
				}
				updated.ContentSHA256, err = contentSHA256ForEvent(&updated)
				if err != nil {
					return result, err
				}
				if updated.ContentSHA256 == old.ContentSHA256 {
					continue
				}
				next = &updated
			}
			if previous, ok := actions[old.EventID]; ok {
				if previous.kind != r.Kind || previous.kept != kept || (next == nil) != (previous.next == nil) || (next != nil && previous.next.ContentSHA256 != next.ContentSHA256) {
					return result, errors.New("ambiguous usage correction")
				}
				continue
			}
			ids = append(ids, old.EventID)
			actions[old.EventID] = action{r.Kind, kept, old, next}
		}
	}
	sort.Strings(ids)
	h := sha256.New()
	for _, id := range ids {
		a := actions[id]
		delta := a.old.TotalTokens
		after := "removed"
		if a.next == nil {
			result.Removed++
		} else {
			delta -= a.next.TotalTokens
			after = a.next.ContentSHA256
			result.Updated++
		}
		fmt.Fprintln(h, a.kind, id, a.old.ContentSHA256, after, a.kept)
		stat := result.Changes[a.kind]
		stat.Events++
		stat.Tokens += delta
		result.Tokens += delta
		result.Changes[a.kind] = stat
	}
	result.Digest = fmt.Sprintf("%x", h.Sum(nil))
	if !apply {
		return result, nil
	}
	if expected == "" || expected != result.Digest {
		return result, errors.New("review changed: run audit again and supply the reviewed digest")
	}
	for _, id := range ids {
		action := actions[id]
		if action.next == nil {
			res, err := tx.Exec("DELETE FROM usage_events WHERE event_id=? AND content_sha256=?", id, action.old.ContentSHA256)
			if err != nil {
				return result, err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return result, errors.New("usage changed during repair")
			}
		} else {
			action.next.UpdatedAtMs = time.Now().UnixMilli()
			if err := updateEvent(tx, action.next); err != nil {
				return result, err
			}
		}
	}
	return result, tx.Commit()
}

func verifiedDuplicate(kind string, e, w *model.UsageEvent) bool {
	if w == nil || w.EventID == e.EventID || w.SessionID != e.SessionID || w.Channel != e.Channel || w.TimestampMs > e.TimestampMs || w.SourceProduct != e.SourceProduct || w.TokenAccountingMethod != e.TokenAccountingMethod {
		return false
	}
	switch kind {
	case "claude_block":
		return e.Channel == "claude" && claudeOrigin(e) != "" && claudeOrigin(w) != "" && e.RequestID == "" && w.RequestID == "" && e.MessageID != "" && e.MessageID == w.MessageID &&
			e.ModelNormalized == w.ModelNormalized && e.InputTokens == w.InputTokens && e.CacheReadTokens == w.CacheReadTokens &&
			e.CacheCreationTokens == w.CacheCreationTokens && e.OutputTokens <= w.OutputTokens && !optionalIntConflict(e.CacheCreation1hTokens, w.CacheCreation1hTokens)
	case "codex_snapshot":
		return e.Channel == "codex" && e.RequestID == "" && w.RequestID == "" && e.MessageID == "" && w.MessageID == "" && e.SourceTotalTokens != nil && w.SourceTotalTokens != nil && *e.SourceTotalTokens == *w.SourceTotalTokens
	}
	return false
}
