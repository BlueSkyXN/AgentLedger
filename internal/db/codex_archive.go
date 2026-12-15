package db

import (
	"errors"
	"strings"

	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

type CodexArchiveRepair struct {
	Events int
	Tokens int64
}

// RepairCodexArchives 按时间分组，内存只保留同一毫秒的候选及待删除的归档 ID。
// 预览和执行共用核对逻辑，执行时在同一事务内完成核对和删除。
func (d *Database) RepairCodexArchives(apply bool) (CodexArchiveRepair, error) {
	if err := d.requireCurrentSchema(); err != nil {
		return CodexArchiveRepair{}, err
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return CodexArchiveRepair{}, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT " + eventColumns + ` FROM usage_events
		WHERE channel='codex' AND source_product='codex-cli' AND identity_scope='session'
		ORDER BY timestamp_ms`)
	if err != nil {
		return CodexArchiveRepair{}, err
	}
	defer rows.Close()

	type pair struct {
		active, archived *model.UsageEvent
		ambiguous        bool
	}
	groups := make(map[semanticEventKey]*pair)
	var ids []string
	var result CodexArchiveRepair
	flush := func() {
		for _, p := range groups {
			if p.ambiguous || p.active == nil || p.archived == nil || !sameCodexRollout(p.active, p.archived) {
				continue
			}
			ids = append(ids, p.archived.EventID)
			result.Events++
			result.Tokens += p.archived.TotalTokens
		}
		clear(groups)
	}
	var timestamp int64
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return CodexArchiveRepair{}, err
		}
		if event.TimestampMs != timestamp {
			flush()
			timestamp = event.TimestampMs
		}
		key, ok := semanticKeyForEvent(event)
		if !ok {
			continue
		}
		if key.contentSHA256 != event.ContentSHA256 || !isCanonicalSHA256(event.EventID) || ValidateEvent(event) != nil {
			return CodexArchiveRepair{}, errors.New("invalid Codex event, repair cancelled")
		}
		if groups[key] == nil {
			groups[key] = &pair{}
		}
		p := groups[key]
		slot := &p.active
		if strings.HasPrefix(event.SessionPathID, "archived_sessions/") {
			slot = &p.archived
		}
		if *slot != nil {
			p.ambiguous = true
		}
		*slot = event
	}
	if err := rows.Err(); err != nil {
		return CodexArchiveRepair{}, err
	}
	flush()
	if !apply || len(ids) == 0 {
		return result, nil
	}
	remove, err := tx.Prepare("DELETE FROM usage_events WHERE event_id=? AND channel='codex' AND session_path_id GLOB 'archived_sessions/*'")
	if err != nil {
		return CodexArchiveRepair{}, err
	}
	defer remove.Close()
	for _, id := range ids {
		deleted, err := remove.Exec(id)
		if err != nil {
			return CodexArchiveRepair{}, err
		}
		if n, err := deleted.RowsAffected(); err != nil || n != 1 {
			return CodexArchiveRepair{}, errors.New("Codex archive changed, repair cancelled")
		}
	}
	if err := tx.Commit(); err != nil {
		return CodexArchiveRepair{}, err
	}
	return result, nil
}
