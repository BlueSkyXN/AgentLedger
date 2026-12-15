package report

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/AgentLedger/internal/analytics"
	"github.com/BlueSkyXN/AgentLedger/internal/db"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

func TestUnpricedLastImportUsesInsertionWindowAndPricedBuckets(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	f := Filters{Timezone: "UTC", LastImport: true, Unpriced: true}
	if err := Generate(database.Conn(), "models", f, true); err == nil {
		t.Fatal("empty import history should not select the entire ledger")
	}
	if _, err := database.Conn().Exec(`INSERT INTO import_runs(id,started_at_ms,finished_at_ms,status) VALUES
		('old',1,5,'completed'),('current',10,20,'completed_with_warnings'),('running',30,NULL,'running')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, name               string
		inserted, input, total int64
	}{
		{"old", "unlisted", 5, 40, 40},
		{"missing", "unlisted", 10, 8, 8},
		{"zero", "unknown", 11, 10, 10},
		{"paid", "gpt-6.3-astra", 12, 100, 100},
		{"partial", "gpt-5.4", 14, 50, 54},
		{"no-buckets", "gpt-5.5", 20, 0, 20},
		{"running", "unlisted", 31, 70, 70},
	} {
		ev := &model.UsageEvent{
			EventID: tc.id, IdentityStrategy: "native_event", IdentityScope: "session", IdentityVersion: model.IdentityVersion,
			ContentSHA256: "hash", Channel: "codex", SourceProduct: "codex-cli", Provider: "openai", EventGranularity: "request",
			SessionKey: "s", ModelRaw: tc.name, ModelNormalized: tc.name, TimestampMs: 1_700_000_000_000,
			ImportedAtMs: tc.inserted, UpdatedAtMs: 31, InputTokens: tc.input, TotalTokens: tc.total,
			TokenAccountingMethod: model.AccCodexTotalDelta, ObservabilityLevel: "partial",
		}
		if _, err := database.UpsertEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	output, err := captureReportOutput(func() error { return Generate(database.Conn(), "models", f, true) })
	if err != nil {
		t.Fatal(err)
	}
	var rows []analytics.MetricRow
	if err := json.Unmarshal([]byte(output), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("unexpected output %s, err=%v", output, err)
	}
	if rows[0].Label != "gpt-5.5" || rows[0].Pricing.UnpricedTokens != 20 ||
		rows[1].Label != "unlisted" || rows[1].Events != 1 || rows[1].Pricing.UnpricedTokens != 8 ||
		rows[2].Label != "gpt-5.4" || rows[2].Pricing.UnpricedTokens != 4 || rows[2].Pricing.UnpricedEvents != 0 {
		t.Fatalf("unexpected gaps %s", output)
	}
	f.CostMode = "none"
	if err := Generate(database.Conn(), "models", f, true); err == nil {
		t.Fatal("disabled estimation cannot report pricing gaps")
	}
}

func TestGenerateSupportsV3ReportsAndEstimatedDefault(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "report.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	event := &model.UsageEvent{
		EventID: "e1", IdentityVersion: model.IdentityVersion, IdentityStrategy: "native_event", IdentityScope: "session",
		ContentSHA256: "hash", ParserVersion: "test-v1", EventGranularity: "request",
		Channel: "codex", SourceProduct: "codex-cli", Provider: "openai",
		ModelRaw: "unknown", ModelNormalized: "unknown", ModelResolution: model.ModelResolutionUnknown, ModelIsFallback: true,
		TimestampMs: 1_700_000_000_000, SessionKey: "session", SessionID: "session",
		InputTokens: 2, TotalTokens: 2, ImportedAtMs: 1, UpdatedAtMs: 1,
	}
	if _, err := database.UpsertEvent(event); err != nil {
		t.Fatal(err)
	}

	for _, reportType := range []string{"daily", "weekly", "monthly", "models", "channels", "sources", "providers", "projects", "sessions"} {
		t.Run(reportType, func(t *testing.T) {
			output, err := captureReportOutput(func() error {
				return Generate(database.Conn(), reportType, Filters{Timezone: "UTC", CostMode: "estimated"}, true)
			})
			if err != nil {
				t.Fatalf("Generate(%s): %v", reportType, err)
			}
			if !strings.Contains(output, "total_tokens") {
				t.Fatalf("Generate(%s) missing token output: %s", reportType, output)
			}
			if strings.Contains(output, "recorded_cost") || strings.Contains(output, "ttft") || strings.Contains(output, "output_tps") {
				t.Fatalf("Generate(%s) leaked removed metric: %s", reportType, output)
			}
		})
	}
}

func TestGenerateRejectsRemovedCostModesAndInvalidExplicitPricing(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "report.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := Generate(database.Conn(), "models", Filters{Timezone: "UTC", CostMode: "recorded"}, true); err == nil {
		t.Fatal("recorded cost mode should be rejected")
	}
	missing := filepath.Join(t.TempDir(), "missing.json")
	if err := Generate(database.Conn(), "models", Filters{Timezone: "UTC", CostMode: "estimated", PricingPath: missing, PricingExplicit: true}, true); err == nil {
		t.Fatal("invalid explicit pricing profile should fail")
	}
}

func captureReportOutput(run func() error) (string, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	previous := os.Stdout
	os.Stdout = writer
	runErr := run()
	_ = writer.Close()
	os.Stdout = previous
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if runErr != nil {
		return string(data), runErr
	}
	return string(data), readErr
}
