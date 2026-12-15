package cmd

import (
	"fmt"

	"github.com/BlueSkyXN/AgentLedger/internal/db"
	"github.com/spf13/cobra"
)

var repairCodexCmd = &cobra.Command{
	Use:   "repair-codex",
	Short: "Preview duplicate Codex archive events, keeping active-session records",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		apply, err := cmd.Flags().GetBool("apply")
		if err != nil {
			return err
		}
		open := db.OpenReadOnlyV3
		label := "Preview"
		if apply {
			open = db.OpenReadWriteV3
			label = "Removed"
		}
		_, database, err := openConfiguredDatabase(open)
		if err != nil {
			return err
		}
		defer database.Close()
		result, err := database.RepairCodexArchives(apply)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %d duplicate Codex archive events, %d tokens\n", label, result.Events, result.Tokens)
		return nil
	},
}

func init() {
	repairCodexCmd.Flags().Bool("apply", false, "Delete matching archive events in a transaction. Back up the database first")
}
