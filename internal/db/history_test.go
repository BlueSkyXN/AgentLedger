package db

import (
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

func TestRepairHistoryPreviewApplyAndRollback(t *testing.T) {
	for _, drop := range []bool{false, true} {
		d := openTestDatabase(t)
		defer d.Close()
		before := semanticCodexEvent(t, "segment")
		before.SessionID = "segment"
		before.SourceTotalTokens = int64Value(120)
		before.RawSHA256 = hashTestValue("segment counter")
		before.ContentSHA256 = mustContentSHA256(t, before)
		base := semanticCodexEvent(t, "parent")
		base.SessionID = "parent"
		base.SourceTotalTokens = int64Value(100)
		after := model.CodexHistoryUsage{Input: 15, Cached: 3, Output: 5, Total: 20}
		if drop {
			after = model.CodexHistoryUsage{}
			base.SourceTotalTokens = int64Value(120)
		}
		base.ContentSHA256 = mustContentSHA256(t, base)
		for _, e := range []*model.UsageEvent{base, before} {
			if err := insertEvent(d.Conn(), e); err != nil {
				t.Fatal(err)
			}
		}
		p := model.CodexHistoryCorrection{
			SessionID: before.SessionID, ParentSessionID: base.SessionID, RawSHA256: before.RawSHA256,
			TimestampMs: before.TimestampMs, ParentTimestampMs: base.TimestampMs,
			Before: model.CodexHistoryUsage{Input: 100, Cached: 20, Output: 20, Total: 120}, After: after,
		}
		proofs := []model.CodexHistoryCorrection{p}
		invalid := p
		invalid.RawSHA256 = hashTestValue("different observation")
		if r, err := d.RepairHistory([]model.CodexHistoryCorrection{invalid}, nil, true); err != nil || r.CodexTokens != 0 {
			t.Fatalf("unrelated evidence %+v: %v", r, err)
		}
		preview, err := d.RepairHistory(proofs, nil, false)
		if err != nil || preview.CodexTokens != 120-after.Total {
			t.Fatalf("preview %+v: %v", preview, err)
		}
		if _, err := d.RepairHistory(append(proofs, p), nil, true); err == nil {
			t.Fatal("non-unique list was accepted")
		}
		if row, err := selectEvent(d.Conn(), before.EventID); err != nil || row.TotalTokens != 120 {
			t.Fatal("preview or failed transaction mutated source")
		}
		applied, err := d.RepairHistory(proofs, nil, true)
		if err != nil || applied != preview {
			t.Fatalf("apply %+v: %v", applied, err)
		}
		if !drop {
			row, err := selectEvent(d.Conn(), before.EventID)
			if err != nil || row.InputTokens != 12 || row.TotalTokens != 20 || *row.SourceTotalTokens != 120 || row.ContentSHA256 != mustContentSHA256(t, row) {
				t.Fatal("bad repaired buckets")
			}
		} else if applied.CodexRemoved != 1 {
			t.Fatal("no-op observation retained")
		}
		if r, err := d.RepairHistory(proofs, nil, true); err != nil || r != (HistoryRepair{}) {
			t.Fatalf("repeat %+v: %v", r, err)
		}
	}
}

func historyClaudeEvent(t *testing.T, id, session string) *model.UsageEvent {
	e := testEvent(id, "", 10)
	e.Channel, e.SourceProduct = "claude", "claude-code"
	e.SessionID, e.SessionPathID = session, "projects/p/"+session+".jsonl"
	e.SessionKey = fingerprint.SessionKey(e.SourceProduct, session)
	e.ParserVersion, e.IdentityStrategy, e.MessageID = "claude-v2", "native_message", "message"
	e.RawSHA256 = hashTestValue(id)
	e.TokenAccountingMethod, e.AccountingProfile = model.AccClaudeUsageSum, claudeProfile
	e.ContentSHA256 = mustContentSHA256(t, e)
	return e
}

func TestClaudeHistoryAssociationsAndMerge(t *testing.T) {
	a, b := historyClaudeEvent(t, "a", "s1"), historyClaudeEvent(t, "b", "s2")
	other := historyClaudeEvent(t, "c", "s3")
	other.MessageID = "unrelated"
	d := openTestDatabase(t)
	defer d.Close()
	for _, e := range []*model.UsageEvent{a, b, other} {
		if err := insertEvent(d.Conn(), e); err != nil {
			t.Fatal(err)
		}
	}
	origin := claudeProfile + ";origin=" + hashTestValue("uuid")
	origins := map[string]string{a.RawSHA256: origin}
	if result, err := d.RepairHistory(nil, origins, true); err != nil || result.ClaudeCopies != 0 {
		t.Fatalf("missing corroboration %+v %v", result, err)
	}
	origins[b.RawSHA256] = origin
	if result, err := d.RepairHistory(nil, origins, true); err != nil || result.ClaudeCopies != 1 || result.ClaudeTokens != 10 {
		t.Fatalf("shared message %+v %v", result, err)
	}
	for _, e := range []*model.UsageEvent{a, b} {
		e.AccountingProfile = origin
		e.ContentSHA256 = mustContentSHA256(t, e)
	}
	if result, err := d.MergeFrom(semanticSource(t, a, b)); err != nil || result.Skipped != 2 {
		t.Fatalf("remerge %+v %v", result, err)
	}
}

func TestClaudeHistoryRejectsAmbiguousLegacy(t *testing.T) {
	a := historyClaudeEvent(t, "a", "one")
	b := *a
	b.ParserVersion = "claude-v1"
	b.SessionKey = fingerprint.SessionKey(a.SourceProduct, a.SessionPathID)
	if keep, _, legacy := claudeHistoryPair(&b, a, nil); keep != a || !legacy {
		t.Fatal("missing path to native upgrade")
	}
	b.RawSHA256 = hashTestValue("different")
	if _, remove, _ := claudeHistoryPair(&b, a, nil); remove != nil {
		t.Fatal("unverified legacy was matched")
	}
}

func TestSameNativeLogRelocation(t *testing.T) {
	for _, source := range []string{"claude-code", "gemini-cli", "workbuddy", "copilot-session-state", "copilot-otel", "zcode-cli-db"} {
		a := historyClaudeEvent(t, "origin", "s")
		a.Channel = source
		a.SourceProduct = source
		a.SessionKey = fingerprint.SessionKey(source, a.SessionID)
		b := *a
		b.SessionPathID = "archive/copy.jsonl"
		if _, status, err := reconcile(a, &b); err != nil || status != ReconcileSkipped {
			t.Fatalf("%s move: %s %v", source, status, err)
		}
		b.RawSHA256 = hashTestValue("other record")
		if _, _, err := reconcile(a, &b); !IsRejectError(err) {
			t.Fatalf("%s missing proof", source)
		}
		b.RawSHA256 = a.RawSHA256
		a.IdentityStrategy = "session_record"
		b.IdentityStrategy = a.IdentityStrategy
		if sameNativeLog(a, &b) {
			t.Fatal("path-only event cannot establish relocation")
		}
	}
}

func TestClaudeLegacyArchiveDoesNotComeBack(t *testing.T) {
	d := openTestDatabase(t)
	defer d.Close()
	a := historyClaudeEvent(t, "primary", "one")
	old := *a
	old.SessionKey = fingerprint.SessionKey(a.SourceProduct, a.SessionPathID)
	old.ParserVersion = "claude-v1"
	old.EventID = fingerprint.ClaudeLegacyMessageEventID(old.SessionKey, old.MessageID)
	if err := insertEvent(d.Conn(), a); err != nil {
		t.Fatal(err)
	}
	if status, err := d.UpsertEvent(&old); err != nil || status != ReconcileSkipped {
		t.Fatalf("old import %s %v", status, err)
	}
	if result, err := d.MergeFrom(semanticSource(t, &old)); err != nil || result.Skipped != 1 {
		t.Fatalf("legacy merge %+v %v", result, err)
	}
}
