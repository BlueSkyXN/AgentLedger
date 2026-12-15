package cmd

import (
	"fmt"
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/adapters"
)

func TestClaudeCopiedHistoryAcrossImports(t *testing.T) {
	for _, req := range []string{"", "req"} {
		for _, staged := range []bool{false, true} {
			t.Run(fmt.Sprintf("request=%t/staged=%t", req != "", staged), func(t *testing.T) {
				root := t.TempDir()
				write := func(s, id string) string {
					return writeAccountingFixture(t, root, "projects/a/"+s+".jsonl", fmt.Sprintf(`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","sessionId":%q,"requestId":%q,"uuid":%q,"message":{"id":"m","model":"claude-opus-4","usage":{"input_tokens":100,"output_tokens":10}}}`, s, req, id))
				}
				a, b := write("original", "uuid-1"), write("copy", "uuid-1")
				database := accountingDatabase(t)
				if staged {
					importAccountingFixtures(t, database, adapters.NewClaudeAdapter(), a)
				}
				importAccountingFixtures(t, database, adapters.NewClaudeAdapter(), b, a)
				importAccountingFixtures(t, database, adapters.NewClaudeAdapter(), a)
				importAccountingFixtures(t, database, adapters.NewClaudeAdapter(), b)
				assertAccountingTotals(t, database, 1, 110)
				if req == "" {
					c := write("independent", "uuid-2")
					importAccountingFixtures(t, database, adapters.NewClaudeAdapter(), c)
					assertAccountingTotals(t, database, 2, 220)
				}
			})
		}
	}
}
