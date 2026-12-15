package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/BlueSkyXN/AgentLedger/internal/adapters"
	"github.com/BlueSkyXN/AgentLedger/internal/config"
	"github.com/BlueSkyXN/AgentLedger/internal/db"
	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
	"github.com/spf13/cobra"
)

var auditCmd = &cobra.Command{
	Use: "audit [claude|codex]", Short: "Review response chains and cumulative counter evidence without writing",
	Args: cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs), ValidArgs: []string{"claude", "codex"},
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, d, err := openReadOnlyV3ConfiguredDatabase()
		if err != nil {
			return err
		}
		defer d.Close()
		return reviewUsage(cmd, cfg, d, args, false)
	},
}

func init() {
	auditCmd.Flags().Bool("json", false, "Output machine-readable totals")
	repairHistoryCmd.Flags().Bool("responses", false, "Review response blocks and cumulative counter corrections separately")
	repairHistoryCmd.Flags().String("expect", "", "Require this audit digest when applying response corrections")
	repairHistoryCmd.Flags().Bool("json", false, "Output machine-readable response review totals")
}

type usageAuditor interface {
	adapters.Adapter
	adapters.ParseWarningAdapter
	EnableUsageReview()
	TakeUsageRevisions() []adapters.UsageRevision
}

func reviewUsage(cmd *cobra.Command, cfg *config.Config, d *db.Database, args []string, apply bool) error {
	var changes []db.UsageRevision
	diagnostics := map[string]adapters.ImportDiagnostic{}
	skipped, scanned, warnings := 0, 0, 0
	for _, source := range []struct {
		a   usageAuditor
		cfg config.AgentConfig
	}{
		{adapters.NewClaudeAdapter(), cfg.Agents.Claude},
		{adapters.NewCodexAdapterWithOptions(adapters.CodexOptions{DuplicatePolicy: cfg.Agents.Codex.DuplicatePolicy}), cfg.Agents.Codex},
	} {
		a := source.a
		if !source.cfg.Enabled || len(args) > 0 && args[0] != a.Name() {
			continue
		}
		files, err := a.Discover(source.cfg.Paths)
		if err != nil {
			return errors.New("usage source discovery failed")
		}
		discovered := len(files)
		files, ws := stableImportFiles(files, time.Now().Add(-time.Duration(cfg.Import.GracingMinutes)*time.Minute))
		skipped += discovered - len(files)
		warnings += len(ws)
		if p, ok := a.(adapters.FileSetPreparer); ok {
			if err := p.PrepareFileSet(files); err != nil {
				return errors.New("cannot prepare replay evidence")
			}
		}
		a.EnableUsageReview()
		for _, file := range files {
			_, ws, err := a.ParseFileWithWarnings(file)
			rs := a.TakeUsageRevisions()
			warnings += len(ws)
			if err != nil {
				skipped++
				continue
			}
			scanned++
			for _, r := range rs {
				var events [3]*model.UsageEvent
				valid := true
				for i, rec := range []*fingerprint.ParsedRecord{r.Before, r.After, r.Witness} {
					events[i], err = importEvent(a.Name(), rec)
					if err != nil {
						valid = false
						break
					}
				}
				if valid {
					changes = append(changes, db.UsageRevision{Kind: r.Kind, Before: events[0], After: events[1], Witness: events[2]})
				} else {
					warnings++
				}
			}
		}
		collectImportDiagnostics(diagnostics, a)
	}
	expect, _ := cmd.Flags().GetString("expect")
	review, err := d.ReviewUsage(changes, apply, expect)
	if err != nil {
		return err
	}
	asJSON, _ := cmd.Flags().GetBool("json")
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			db.UsageReview
			Scanned     int                                  `json:"files_scanned"`
			Skipped     int                                  `json:"files_skipped"`
			Warnings    int                                  `json:"warnings"`
			Diagnostics map[string]adapters.ImportDiagnostic `json:"diagnostics"`
		}{review, scanned, skipped, warnings, diagnostics})
	}
	label := "Preview"
	if apply {
		label = "Applied"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s: %d files, %d skipped, %d warnings; %d removals, %d updates, %d tokens removed, %d unresolved\n", label, scanned, skipped, warnings, review.Removed, review.Updated, review.Tokens, review.Unresolved)
	var keys []string
	for k := range review.Changes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		item := review.Changes[k]
		fmt.Fprintf(cmd.OutOrStdout(), "  %s: events=%d tokens_removed=%d\n", k, item.Events, item.Tokens)
	}
	printImportDiagnostics(diagnostics)
	fmt.Fprintf(cmd.OutOrStdout(), "Digest: %s\n", review.Digest)
	return nil
}
