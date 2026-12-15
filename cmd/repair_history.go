package cmd

import (
	"errors"
	"fmt"

	"github.com/BlueSkyXN/AgentLedger/internal/adapters"
	"github.com/BlueSkyXN/AgentLedger/internal/db"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
	"github.com/spf13/cobra"
)

var repairHistoryCmd = &cobra.Command{
	Use:   "repair-history",
	Short: "Preview source-verified Codex and Claude history corrections",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		apply, err := cmd.Flags().GetBool("apply")
		if err != nil {
			return err
		}
		responses, _ := cmd.Flags().GetBool("responses")
		if !responses && (cmd.Flags().Changed("expect") || cmd.Flags().Changed("json")) {
			return errors.New("--expect and --json require --responses")
		}
		if apply && responses && !cmd.Flags().Changed("expect") {
			return errors.New("run audit and supply --expect with the reviewed digest")
		}
		open, label := db.OpenReadOnlyV3, "Preview"
		if apply {
			open, label = db.OpenReadWriteV3, "Applied"
		}
		cfg, database, err := openConfiguredDatabase(open)
		if err != nil {
			return err
		}
		defer database.Close()
		if responses {
			return reviewUsage(cmd, cfg, database, nil, apply)
		}
		var changes []model.CodexHistoryCorrection
		var origins map[string]string
		if c := cfg.Agents.Codex; c.Enabled {
			a := adapters.NewCodexAdapterWithOptions(adapters.CodexOptions{DuplicatePolicy: c.DuplicatePolicy})
			paths, err := a.Discover(c.Paths)
			if err != nil {
				return errors.New("cannot discover Codex logs")
			}
			if err := a.PrepareFileSet(paths); err != nil {
				return errors.New("cannot prepare Codex history")
			}
			changes, err = a.HistoryCorrections()
			if err != nil {
				return err
			}
		}
		if c := cfg.Agents.Claude; c.Enabled {
			a := adapters.NewClaudeAdapter()
			paths, err := a.Discover(c.Paths)
			if err != nil {
				return errors.New("cannot discover Claude logs")
			}
			origins = make(map[string]string)
			for _, p := range paths {
				records, err := a.ParseFile(p)
				if err != nil {
					return errors.New("cannot read Claude history")
				}
				for _, r := range records {
					if r.UsageSegment == "" && r.RequestID == "" {
						origins[r.RawSHA256] = r.AccountingProfile
					}
				}
			}
		}
		result, err := database.RepairHistory(changes, origins, apply)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: Codex corrected=%d removed=%d tokens=%d; Claude legacy=%d copies=%d tokens=%d\n", label, result.CodexCorrected, result.CodexRemoved, result.CodexTokens, result.ClaudeLegacy, result.ClaudeCopies, result.ClaudeTokens)
		return nil
	},
}

func init() {
	repairHistoryCmd.Flags().Bool("apply", false, "Apply verified corrections in a transaction. Back up the database first")
}
