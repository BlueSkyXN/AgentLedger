package db

import (
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

const archiveTestStem = "rollout-2026-01-02T10-11-12-11111111-2222-3333-4444-555555555555"

func archivePair(t *testing.T, stem string) (*model.UsageEvent, *model.UsageEvent) {
	t.Helper()
	active, archived := semanticCodexEvent(t, "active"), semanticCodexEvent(t, "archived")
	active.SessionPathID, archived.SessionPathID = "2026/01/02/"+stem, "archived_sessions/"+stem
	for _, e := range []*model.UsageEvent{active, archived} {
		e.SessionID = stem
		e.SessionKey = fingerprint.SessionKey(e.SourceProduct, e.SessionPathID)
		e.RawSHA256 = hashTestValue(e.SessionPathID)
	}
	active.LineNumber, archived.LineNumber = 7, 12
	return active, archived
}

func TestCodexArchiveEquivalentOnImportAndMerge(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		first, second := archivePair(t, archiveTestStem+"_66666666-7777-8888-9999-aaaaaaaaaaaa")
		if reverse {
			first, second = second, first
		}
		d := openTestDatabase(t)
		defer d.Close()
		if status, err := d.UpsertEvent(first); err != nil || status != ReconcileInserted {
			t.Fatalf("first insert: %s, %v", status, err)
		}
		if status, err := d.UpsertEvent(second); err != nil || status != ReconcileSkipped {
			t.Fatalf("move: %s, %v", status, err)
		}
		if got, err := d.MergeFrom(semanticSource(t, second)); err != nil || got.Skipped != 1 || got.Added != 0 {
			t.Fatalf("merge: %+v, %v", got, err)
		}
		if stored, err := selectEvent(d.Conn(), first.EventID); err != nil || stored.SessionKey != first.SessionKey {
			t.Fatalf("original identity was lost: %v", err)
		}
	}
}

func TestCodexArchiveRepairRequiresOneToOneProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.UsageEvent, *model.UsageEvent)
		want   int
	}{
		{"same facts", nil, 1},
		{"legacy turn", func(a, b *model.UsageEvent) { a.IdentityStrategy = "session_turn"; a.TurnID = "t"; b.TurnID = "t" }, 1},
		{"wrong date", func(a, b *model.UsageEvent) {
			a.SessionPathID = "2026/02/01/" + a.SessionID
			a.SessionKey = fingerprint.SessionKey(a.SourceProduct, a.SessionPathID)
		}, 0},
		{"different counter", func(a, b *model.UsageEvent) { b.SourceTotalTokens = int64Value(1201) }, 0},
		{"different model", func(a, b *model.UsageEvent) { b.ModelNormalized = "other" }, 0},
		{"different turn", func(a, b *model.UsageEvent) { b.TurnID = "other" }, 0},
		{"different native session", func(a, b *model.UsageEvent) { b.SessionKey = hashTestValue("another") }, 0},
		{"native request", func(a, b *model.UsageEvent) { a.RequestID = "r"; b.RequestID = "r" }, 0},
		{"ambiguous", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := archivePair(t, archiveTestStem)
			if tc.change != nil {
				tc.change(a, b)
			}
			d := openTestDatabase(t)
			defer d.Close()
			events := []*model.UsageEvent{a, b}
			if tc.name == "ambiguous" {
				extra := *a
				extra.EventID = hashTestValue("third")
				events = append(events, &extra)
			}
			for _, ev := range events {
				ev.ContentSHA256 = mustContentSHA256(t, ev)
				if err := insertEvent(d.Conn(), ev); err != nil {
					t.Fatal(err)
				}
			}
			for _, apply := range []bool{false, true} {
				got, err := d.RepairCodexArchives(apply)
				if err != nil || got.Events != tc.want || got.Tokens != int64(tc.want)*a.TotalTokens {
					t.Fatalf("apply=%t: %+v, %v", apply, got, err)
				}
				var count int
				expected := len(events)
				if apply {
					expected -= tc.want
				}
				if err := d.Conn().QueryRow("SELECT count(*) FROM usage_events").Scan(&count); err != nil || count != expected {
					t.Fatalf("count=%d want=%d, %v", count, expected, err)
				}
			}
			if _, err := selectEvent(d.Conn(), a.EventID); err != nil {
				t.Fatal(err)
			}
			if got, err := d.RepairCodexArchives(true); err != nil || got.Events != 0 {
				t.Fatalf("repeat: %+v %v", got, err)
			}
			if tc.want > 0 {
				if status, err := d.UpsertEvent(b); err != nil || status != ReconcileSkipped {
					t.Fatalf("reimport: %s %v", status, err)
				}
			}
		})
	}
}

func TestCodexArchiveNativeIdentityKeepsConflictChecks(t *testing.T) {
	a, b := archivePair(t, archiveTestStem)
	for _, e := range []*model.UsageEvent{a, b} {
		e.EventID = hashTestValue("same request")
		e.SessionKey = hashTestValue("same session")
		e.SessionID = "native"
		e.IdentityScope = "global"
		e.IdentityStrategy = "native_request"
		e.RequestID = "request"
	}
	if _, status, err := reconcile(a, b); err != nil || status != ReconcileSkipped {
		t.Fatalf("native move: %s %v", status, err)
	}
	b.SessionPathID = "archived_sessions/" + archiveTestStem + "-other"
	if _, status, err := reconcile(a, b); !IsRejectError(err) || status != ReconcileRejected {
		t.Fatalf("different file: %s %v", status, err)
	}
	b.SessionPathID = "archived_sessions/" + archiveTestStem
	b.TimestampMs++
	if _, status, err := reconcile(a, b); !IsRejectError(err) || status != ReconcileRejected {
		t.Fatalf("time conflict: %s %v", status, err)
	}
}

func TestCodexArchiveRepairRollsBackOnDeleteFailure(t *testing.T) {
	d := openTestDatabase(t)
	defer d.Close()
	for i, suffix := range []string{"", "_66666666-7777-8888-9999-aaaaaaaaaaaa"} {
		a, b := archivePair(t, archiveTestStem+suffix)
		for _, event := range []*model.UsageEvent{a, b} {
			event.TimestampMs += int64(i)
			event.ContentSHA256 = mustContentSHA256(t, event)
			event.EventID = hashTestValue(event.SessionPathID)
			if err := insertEvent(d.Conn(), event); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := d.Conn().Exec(`CREATE TEMP TRIGGER fail_second BEFORE DELETE ON usage_events
		WHEN (SELECT count(*) FROM usage_events)=3 BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	if result, err := d.RepairCodexArchives(true); err == nil || result.Events != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var count int
	if err := d.Conn().QueryRow("SELECT count(*) FROM usage_events").Scan(&count); err != nil || count != 4 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}
