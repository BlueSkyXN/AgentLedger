package adapters

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func historyMeta(id, parent, base string, ordinal, offset int) string {
	history := ""
	if base != "" {
		history = fmt.Sprintf(`,"history_base":{"thread_id":%q,"end_ordinal_exclusive":%d,"end_byte_offset":%d}`, base, ordinal, offset)
	}
	return fmt.Sprintf(`{"type":"session_meta","ordinal":%d,"timestamp":"2026-01-01T00:00:04Z","payload":{"id":%q,"forked_from_id":%q%s}}`, ordinal, id, parent, history)
}

func historyCount(ordinal, total, last int) string {
	return fmt.Sprintf(`{"type":"event_msg","ordinal":%d,"timestamp":"2026-01-01T00:00:05Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d},"last_token_usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}}`, ordinal, total, total, last, last)
}

func TestCodexHistoryBoundedSegmentChain(t *testing.T) {
	for _, policy := range []string{CodexDuplicatePolicyLedger, CodexDuplicatePolicyCCUsageCompatible} {
		dir := newCodexReplayDir(t, "sessions")
		root := filepath.Join(dir, "rollout-2026-01-01T00-00-00-p.jsonl")
		mid := filepath.Join(dir, "rollout-2026-01-01T00-00-00-p_part.jsonl")
		child := filepath.Join(dir, "rollout-2026-01-01T00-00-05-c.jsonl")
		start := historyMeta("p", "", "", 0, 0) + "\n" + historyCount(1, 100, 100) + "\n"
		if err := os.WriteFile(root, []byte(start+historyCount(2, 222, 122)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		middle := historyMeta("p", "", "p", 2, len(start)) + "\n"
		if err := os.WriteFile(mid, []byte(middle), 0600); err != nil {
			t.Fatal(err)
		}
		writeCodexReplayFixture(t, child, []string{historyMeta("c", "p", "part", 3, len(middle)), historyCount(3, 100, 100), historyCount(4, 120, 20), historyCount(5, 133, 13)})
		adapter := prepareCodexReplayAdapter(t, policy, child, mid, root)
		got := parseCodexReplayRecords(t, adapter, child)
		if len(got) != 2 || got[0].TotalTokens != 20 || got[1].TotalTokens != 13 {
			t.Fatalf("wrong inherited usage %+v", got)
		}
		if err := os.WriteFile(root, []byte(start), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.ParseFile(child); err == nil {
			t.Fatal("changed ancestor not isolated")
		}
	}
}

func TestCodexHistoryInvalidReferenceFailsClosed(t *testing.T) {
	dir := newCodexReplayDir(t, "sessions")
	root := filepath.Join(dir, "p.jsonl")
	child := filepath.Join(dir, "c.jsonl")
	writeCodexReplayFixture(t, root, []string{historyMeta("p", "", "", 0, 0), historyCount(1, 100, 100)})
	for _, base := range []string{"absent", "p", "c"} {
		writeCodexReplayFixture(t, child, []string{historyMeta("c", "", base, 2, 1), historyCount(2, 120, 20)})
		a := prepareCodexReplayAdapter(t, CodexDuplicatePolicyLedger, root, child)
		if r, err := a.ParseFile(child); err == nil || len(r) != 0 {
			t.Fatalf("invalid %s inherited a full counter", base)
		}
	}
}

func TestCodexHistorySplitParentNewChild(t *testing.T) {
	dir := newCodexReplayDir(t, "sessions")
	stem := "rollout-2026-01-01T00-00-00-11111111-2222-3333-4444-555555555555"
	parent := strings.TrimPrefix(stem, "rollout-2026-01-01T00-00-00-")
	root := filepath.Join(dir, stem+".jsonl")
	part := filepath.Join(dir, stem+"_aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl")
	child := filepath.Join(dir, "child.jsonl")
	writeCodexReplayFixture(t, root, []string{historyMeta(parent, "", "", 0, 0), codexTokenCountFixture("2026-01-01T00:00:01Z", 12, 0, 12, "")})
	writeCodexReplayFixture(t, part, []string{historyMeta(parent, "", "", 2, 0), codexTokenCountFixture("2026-01-01T00:00:03Z", 24, 0, 24, "")})
	writeCodexReplayFixture(t, child, []string{historyMeta("c", parent, "", 0, 0), historyCount(1, 7, 7)})
	a := prepareCodexReplayAdapter(t, CodexDuplicatePolicyLedger, root, part, child)
	got := parseCodexReplayRecords(t, a, child)
	if len(got) != 1 || got[0].TotalTokens != 7 {
		t.Fatalf("own usage missing %+v", got)
	}
}
