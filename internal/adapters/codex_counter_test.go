package adapters

import (
	"path/filepath"
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
)

const startTurn = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}`

func TestCodexLedgerInterleavedSnapshots(t *testing.T) {
	dir := newCodexReplayDir(t, "sessions")
	for _, tc := range []struct {
		name string
		seq  [][2]int
		want []int64
	}{
		{"repeat then continue", [][2]int{{100, 100}, {200, 100}, {300, 100}, {200, 100}, {400, 100}}, []int64{100, 100, 100, 100}},
		{"parallel sequences", [][2]int{{100, 100}, {200, 100}, {150, 50}, {270, 70}, {180, 30}}, []int64{100, 100, 50, 70, 30}},
		{"new reset", [][2]int{{100, 100}, {200, 100}, {30, 30}, {70, 40}}, []int64{100, 100, 30, 40}},
		{"gap", [][2]int{{100, 100}, {500, 30}}, []int64{100, 400}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "synthetic.jsonl")
			lines := []string{startTurn}
			for i, p := range tc.seq {
				lines = append(lines, historyCount(i+1, p[0], p[1]))
			}
			writeCodexReplayFixture(t, path, lines)
			records := parseCodexReplayRecords(t, NewCodexAdapter(), path)
			if len(records) != len(tc.want) {
				t.Fatalf("%d records; want %d", len(records), len(tc.want))
			}
			for i, r := range records {
				if r.TotalTokens != tc.want[i] {
					t.Fatalf("[%d] got %d want %d", i, r.TotalTokens, tc.want[i])
				}
			}
		})
	}
}

func TestCodexSnapshotReplayDoesNotMoveBaselineWhenLastMissing(t *testing.T) {
	p := filepath.Join(newCodexReplayDir(t, "sessions"), "s.jsonl")
	writeCodexReplayFixture(t, p, []string{startTurn, historyCount(1, 100, 100), historyCount(2, 200, 100), historyCount(3, 300, 100), historyCount(4, 200, 100), historyCount(5, 200, 100), codexFormatUsage("2026-01-01T00:00:06Z", 400, 0)})
	a := NewCodexAdapter()
	a.EnableUsageReview()
	got := parseCodexReplayRecords(t, a, p)
	if len(got) != 4 || got[3].TotalTokens != 100 {
		t.Fatalf("replay changed baseline: %+v", got)
	}
	rev := a.TakeUsageRevisions()
	if len(rev) != 2 || rev[0].Kind != "codex_snapshot" || rev[1].Before.TotalTokens != 200 || rev[1].After.TotalTokens != 100 {
		t.Fatal("missing prior projections")
	}
}

func TestCodexNativeResponseRequiresCounterEvidence(t *testing.T) {
	const request = `{"type":"token_usage_record","payload":{"response_id":"r1","usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100}}}`
	const other = `{"type":"token_usage_record","payload":{"response_id":"r2","usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100}}}`
	dir := newCodexReplayDir(t, "sessions")
	a := NewCodexAdapter()
	parse := func(name, req string, total int) []*fingerprint.ParsedRecord {
		p := filepath.Join(dir, name+".jsonl")
		writeCodexReplayFixture(t, p, []string{startTurn, req, historyCount(1, total, total)})
		return parseCodexReplayRecords(t, a, p)
	}
	one, two, three, bad := parse("one", request, 100), parse("two", request, 100), parse("three", other, 100), parse("bad", request, 150)
	if one[0].ResponseID != "r1" || one[0].NativeEventID != "" || one[0].RequestID != "" || bad[0].ResponseID != "" {
		t.Fatal("unverified or persisted response")
	}
	all := append(append(append(one, two...), three...), bad...)
	if got := a.PostProcessRecords(all); len(got) != 3 {
		t.Fatalf("got %d distinct responses, want 3", len(got))
	}
}
