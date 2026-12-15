package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/adapters"
	"github.com/BlueSkyXN/AgentLedger/internal/config"
	"github.com/BlueSkyXN/AgentLedger/internal/db"
	"github.com/spf13/cobra"
)

func responseLine(uuid, parent string, second, out int) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"sessionId":"synthetic","timestamp":"2026-01-01T00:00:%02dZ","message":{"model":"claude-opus-4","id":"m","usage":{"input_tokens":100,"output_tokens":%d}}}`, uuid, parent, second, out)
}

func TestClaudeResponseStagedGrowthAndArchive(t *testing.T) {
	root := t.TempDir()
	first, last := responseLine("a", "", 0, 2), responseLine("b", "a", 1, 7)
	a := writeAccountingFixture(t, root, "projects/p/first.jsonl", first)
	b := writeAccountingFixture(t, root, "projects/p/archived/full.jsonl", first+"\n"+last)
	tail := writeAccountingFixture(t, root, "projects/p/last.jsonl", last)
	for _, p := range []string{a, b, tail} {
		d := accountingDatabase(t)
		importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), p)
		importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), b)
		assertAccountingTotals(t, d, 1, 107)
		if p != tail {
			importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), a)
		}
		result := importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), b)
		if result.added != 0 || result.updated != 0 {
			t.Fatal("second pass was not stable")
		}
		assertAccountingTotals(t, d, 1, 107)
	}
}

func TestClaudeResponseRewrittenBlocksAndSameTimeOrigin(t *testing.T) {
	root := t.TempDir()
	first, last := responseLine("a", "", 0, 2), responseLine("b", "a", 0, 7)
	old := writeAccountingFixture(t, root, "projects/p/old.jsonl", last)
	full := writeAccountingFixture(t, root, "projects/p/full.jsonl", first+"\n"+last+"\n"+responseLine("c", "b", 1, 7)+"\n"+responseLine("c", "other", 1, 7))
	d := accountingDatabase(t)
	importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), old)
	importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), full)
	assertAccountingTotals(t, d, 1, 107)
}

func TestResponseAuditPreviewDigestAndRollback(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENT_LEDGER_DATA_DIR", root)
	cfg := config.Default()
	cfg.Import.GracingMinutes = 0
	cfg.Agents.Claude.Paths = []string{root + "/projects"}
	cfg.Agents.Codex.Enabled = false
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const path = "projects/p/m.jsonl"
	first, last := responseLine("a", "", 0, 2), responseLine("b", "a", 1, 7)
	for _, line := range []string{first, last} {
		p := writeAccountingFixture(t, root, path, line)
		importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), p)
	}
	full := writeAccountingFixture(t, root, path, first+"\n"+last)
	run := func(apply bool, digest string) (db.UsageReview, error) {
		var buf bytes.Buffer
		c := &cobra.Command{}
		c.SetOut(&buf)
		c.Flags().Bool("json", true, "")
		c.Flags().String("expect", digest, "")
		var result db.UsageReview
		if !apply {
			if err := auditCmd.RunE(c, []string{"claude"}); err != nil {
				return result, err
			}
		} else if err := reviewUsage(c, cfg, d, nil, true); err != nil {
			return result, err
		}
		if strings.Contains(buf.String(), root) || strings.Contains(buf.String(), "synthetic") {
			t.Fatal("audit exposed a source locator")
		}
		err := json.Unmarshal(buf.Bytes(), &result)
		return result, err
	}
	preview, err := run(false, "")
	if err != nil || preview.Removed != 1 || preview.Updated != 1 || preview.Tokens != 102 || len(preview.Digest) != 64 {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	assertAccountingTotals(t, d, 2, 209)
	if _, err := run(true, "stale"); err == nil {
		t.Fatal("stale digest accepted")
	}
	assertAccountingTotals(t, d, 2, 209)
	// 让排在第二位的写入失败，确认第一项也被回滚。
	for _, op := range []string{"UPDATE", "DELETE"} {
		if _, err := d.Conn().Exec("CREATE TEMP TRIGGER fail_" + op + " BEFORE " + op + " ON usage_events WHEN OLD.event_id = (SELECT max(event_id) FROM usage_events) BEGIN SELECT RAISE(ABORT, 'test'); END"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := run(true, preview.Digest); err == nil {
		t.Fatal("trigger did not abort repair")
	}
	assertAccountingTotals(t, d, 2, 209)
	if _, err := d.Conn().Exec("DROP TRIGGER fail_UPDATE; DROP TRIGGER fail_DELETE"); err != nil {
		t.Fatal(err)
	}
	if applied, err := run(true, preview.Digest); err != nil || applied.Digest != preview.Digest {
		t.Fatalf("apply: %+v %v", applied, err)
	}
	assertAccountingTotals(t, d, 1, 107)
	importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), full)
	assertAccountingTotals(t, d, 1, 107)
	after, err := run(false, "")
	if err != nil || after.Removed != 0 || after.Updated != 0 || after.Tokens != 0 {
		t.Fatalf("repeat: %+v %v", after, err)
	}
}

func TestResponseRepairRejectsMissingWitnessAndAlteredSource(t *testing.T) {
	d := accountingDatabase(t)
	root := t.TempDir()
	first, last := responseLine("a", "", 0, 2), responseLine("b", "a", 1, 7)
	p := writeAccountingFixture(t, root, "projects/p/last.jsonl", last)
	importAccountingFixtures(t, d, adapters.NewClaudeAdapter(), p)
	full := writeAccountingFixture(t, root, "projects/p/all.jsonl", first+"\n"+last)
	a := adapters.NewClaudeAdapter()
	a.EnableUsageReview()
	if _, err := a.ParseFile(full); err != nil {
		t.Fatal(err)
	}
	var changes []db.UsageRevision
	for _, r := range a.TakeUsageRevisions() {
		if r.Kind != "claude_block" {
			continue
		}
		before, err := importEvent("claude", r.Before)
		if err != nil {
			t.Fatal(err)
		}
		witness, err := importEvent("claude", r.Witness)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, db.UsageRevision{Kind: r.Kind, Before: before, Witness: witness})
	}
	result, err := d.ReviewUsage(changes, false, "")
	if err != nil || result.Removed != 0 || result.Unresolved != 1 {
		t.Fatalf("last observation at risk: %+v %v", result, err)
	}
	changes[0].Before.RawSHA256 = strings.Repeat("1", 64)
	if result, err = d.ReviewUsage(changes, false, ""); err != nil || result.Removed != 0 || result.Updated != 0 {
		t.Fatal("unrelated raw record matched")
	}
	assertAccountingTotals(t, d, 1, 107)
}

func TestCodexCounterReviewRequiresExactLegacyProjection(t *testing.T) {
	root := t.TempDir()
	path := "sessions/2026/01/01/rollout-2026-01-01T00-00-00-11111111-2222-3333-4444-555555555555.jsonl"
	lines := []string{`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}`}
	for i, total := range []int{100, 200, 300, 200, 400} {
		lines = append(lines, fmt.Sprintf(`{"timestamp":"2026-01-01T00:00:0%dZ","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d},"last_token_usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100}}}}`, i, total, total))
	}
	f := writeAccountingFixture(t, root, path, strings.Join(lines, "\n"))
	a := adapters.NewCodexAdapter()
	a.EnableUsageReview()
	rs, err := a.ParseFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var changes []db.UsageRevision
	for _, r := range a.TakeUsageRevisions() {
		before, err := importEvent("codex", r.Before)
		if err != nil {
			t.Fatal(err)
		}
		after, err := importEvent("codex", r.After)
		if err != nil {
			t.Fatal(err)
		}
		witness, err := importEvent("codex", r.Witness)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, db.UsageRevision{Kind: r.Kind, Before: before, After: after, Witness: witness})
	}
	if len(changes) != 2 || len(rs) != 4 {
		t.Fatal("incomplete source projections")
	}
	d := accountingDatabase(t)
	if added, _, _, rejected, _ := importParsedRecords(d, "codex", rs[:3]); added != 3 || rejected != 0 {
		t.Fatal("seed")
	}
	for _, ch := range changes {
		row := *ch.Before
		row.RawSHA256 = strings.Repeat("f", 64)
		row.ParserVersion = "codex-v1"
		if _, err := d.UpsertEvent(&row); err != nil {
			t.Fatal(err)
		}
	}
	assertAccountingTotals(t, d, 5, 700)
	review, err := d.ReviewUsage(changes, false, "")
	if err != nil || review.Removed != 1 || review.Updated != 1 || review.Tokens != 300 {
		t.Fatalf("preview %+v %v", review, err)
	}
	old := changes[1].Before.ContentSHA256
	changes[1].Before.ContentSHA256 = strings.Repeat("0", 64)
	if _, err := d.ReviewUsage(changes, true, review.Digest); err == nil {
		t.Fatal("changed legacy projection accepted")
	}
	assertAccountingTotals(t, d, 5, 700)
	changes[1].Before.ContentSHA256 = old
	if _, err := d.ReviewUsage(changes, true, review.Digest); err != nil {
		t.Fatal(err)
	}
	assertAccountingTotals(t, d, 4, 400)
	importAccountingFixtures(t, d, adapters.NewCodexAdapter(), f)
	assertAccountingTotals(t, d, 4, 400)
}
