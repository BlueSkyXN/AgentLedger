package adapters

import (
	"path/filepath"
	"testing"
)

func TestCodexForkNativeOwnershipBoundary(t *testing.T) {
	const own = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"child","thread_settings":{"model":"mine","service_tier":"ultrafast"}}}`
	const foreign = `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"other","thread_settings":{"model":"foreign","service_tier":"priority"}}}`
	const record = `{"type":"token_usage_record","payload":{"thread_id":"child"}}`
	const unscoped = `{"type":"token_usage_record","payload":{"response_id":"a"}}`
	const spawned = `{"type":"session_meta","timestamp":"2026-01-01T00:00:04Z","payload":{"id":"child","source":{"subagent":{"thread_spawn":{"parent_thread_id":"missing"}}}}}`
	childMeta := historyMeta("child", "parent", "", 0, 0)
	for _, tt := range []struct {
		name   string
		parent bool
		lines  []string
		want   int64
		model  string
	}{
		{"own first protects equal parent usage", true, []string{childMeta, own, historyCount(1, 100, 100)}, 100, "mine"},
		{"foreign prefix without parent match", true, []string{childMeta, foreign, historyCount(1, 60, 60), own, historyCount(2, 77, 17)}, 17, "mine"},
		{"missing parent explicit tail", false, []string{childMeta, foreign, historyCount(1, 60, 60), record, historyCount(2, 77, 17)}, 17, "unknown"},
		{"missing parent inherited cumulative", false, []string{childMeta, record, historyCount(1, 800, 20)}, 20, "unknown"},
		{"missing parent without initial last", false, []string{childMeta, record, codexFormatUsage("2026-01-01T00:00:02Z", 800, 0), historyCount(2, 820, 20)}, 20, "unknown"},
		{"spawn without thread ID", false, []string{spawned, unscoped, historyCount(1, 20, 20)}, 20, "unknown"},
		{"manual fork requires scoped marker", false, []string{childMeta, unscoped, historyCount(1, 20, 20)}, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := newCodexReplayDir(t, "sessions")
			child := filepath.Join(dir, "child.jsonl")
			writeCodexReplayFixture(t, child, tt.lines)
			paths := []string{child}
			if tt.parent {
				parent := filepath.Join(dir, "parent.jsonl")
				writeCodexReplayFixture(t, parent, []string{historyMeta("parent", "", "", 0, 0), codexTokenCountFixture("2026-01-01T00:00:02Z", 100, 0, 100, "")})
				paths = append(paths, parent)
			}
			a := prepareCodexReplayAdapter(t, CodexDuplicatePolicyLedger, paths...)
			rs, err := a.ParseFile(child)
			if tt.want == 0 {
				if err == nil || len(rs) != 0 {
					t.Fatal("unverified fork accepted")
				}
				return
			}
			if err != nil || len(rs) != 1 || rs[0].TotalTokens != tt.want || rs[0].Model != tt.model {
				t.Fatalf("incorrect own tail, got %+v (%v)", rs, err)
			}
			if tt.model == "mine" && rs[0].UsageSpeed != "ultrafast" {
				t.Fatal("own tier was lost")
			}
		})
	}
}

func TestCodexReplayMatchesTruncatedParentSuffix(t *testing.T) {
	dir := newCodexReplayDir(t, "sessions")
	parent, child := filepath.Join(dir, "parent.jsonl"), filepath.Join(dir, "child.jsonl")
	writeCodexReplayFixture(t, parent, []string{historyMeta("p", "", "", 0, 0),
		codexTokenCountFixture("2026-01-01T00:00:01Z", 11, 0, 11, ""),
		codexTokenCountFixture("2026-01-01T00:00:02Z", 23, 0, 23, ""),
		codexTokenCountFixture("2026-01-01T00:00:03Z", 37, 0, 37, "")})
	writeCodexReplayFixture(t, child, []string{historyMeta("c", "p", "", 0, 0), historyCount(1, 23, 23), historyCount(2, 60, 37), historyCount(3, 69, 9)})
	a := prepareCodexReplayAdapter(t, CodexDuplicatePolicyLedger, parent, child)
	rs := parseCodexReplayRecords(t, a, child)
	if len(rs) != 1 || rs[0].TotalTokens != 9 {
		t.Fatalf("wrong suffix attribution %+v", rs)
	}
	assertCodexDiagnostic(t, a, codexDiagnosticReplayExact, 2, 60)
}
