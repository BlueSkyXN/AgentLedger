package adapters

import (
	"fmt"
	"testing"
)

func claudeBlock(id, parent, ts string, output int) string {
	return fmt.Sprintf(`{"type":"assistant","sessionId":"s","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T%vZ","message":{"id":"m","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"use-%s"}],"usage":{"input_tokens":100,"output_tokens":%d,"cache_read_input_tokens":10}}}`, id, parent, ts, id, output)
}

func TestClaudeResponseChainUsesOwnedToolLinks(t *testing.T) {
	for _, tc := range []struct {
		name, link string
		want       int
	}{
		{"same response", `{"type":"user","uuid":"b","sessionId":"s","parentUuid":"a","message":{"content":[{"type":"tool_result","tool_use_id":"use-a"}]}}`, 1},
		{"foreign tool", `{"type":"user","uuid":"b","sessionId":"s","parentUuid":"a","message":{"content":[{"type":"tool_result","tool_use_id":"different"}]}}`, 2},
		{"new prompt", `{"type":"user","uuid":"b","sessionId":"s","parentUuid":"a","message":{"content":"new question"}}`, 2},
		{"cross session", `{"type":"progress","uuid":"b","sessionId":"other","parentUuid":"a"}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeClaudeUsageFile(t, claudeBlock("a", "", "00:00:00", 3), tc.link, claudeBlock("c", "b", "00:02:40", 13))
			r, err := NewClaudeAdapter().ParseFile(p)
			if err != nil || len(r) != tc.want {
				t.Fatalf("rows=%d err=%v", len(r), err)
			}
			if tc.want == 1 && (r[0].LineNumber != 1 || r[0].OutputTokens != 13 || r[0].InputTokens != 100) {
				t.Fatal("lost stable origin or final counters")
			}
		})
	}
}
func TestClaudeChainKeepsIndependentAndConflictingCalls(t *testing.T) {
	p := writeClaudeUsageFile(t, claudeBlock("a", "", "00:00:00", 5), claudeBlock("b", "a", "00:00:02", 4), claudeBlock("c", "none", "00:00:03", 4))
	r, err := NewClaudeAdapter().ParseFile(p)
	if err != nil || len(r) != 3 {
		t.Fatalf("rows=%d err=%v", len(r), err)
	}
}
func TestClaudeTTLUsesCompleteMessageIterationsOnly(t *testing.T) {
	p := writeClaudeUsageFile(t, `{"type":"assistant","sessionId":"s","timestamp":"2026-01-01T00:00:00Z","message":{"id":"m","model":"claude-opus-4","usage":{"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_1h_input_tokens":10},"iterations":[{"type":"message","cache_creation":{"ephemeral_1h_input_tokens":10}},{"type":"advisor_message","model":"other","cache_creation_input_tokens":4,"cache_creation":{"ephemeral_1h_input_tokens":4}},{"type":"message","cache_creation":{"ephemeral_1h_input_tokens":12,"ephemeral_5m_input_tokens":8}}]}}}`)
	r, err := NewClaudeAdapter().ParseFile(p)
	if err != nil || len(r) != 2 || *r[0].CacheCreation1hTokens != 22 || *r[1].CacheCreation1hTokens != 4 {
		t.Fatal("incorrect TTL split")
	}
}
