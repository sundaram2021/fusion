package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:     "fusion",
	Short:   "Check database manifests offline",
	Long:    "Validate a PostgreSQL, MySQL, SQLite or MongoDB YAML manifest before committing it. Database execution is still in development.",
	Example: "  fusion validate -f cmdControllers/postgresql/postgres.yaml",
	// Never let a placeholder look like a successful database operation in CI.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		switch cmd.Name() {
		case "apply", "run", "push", "get", "create":
			return fmt.Errorf("%s is a prototype. No database operation was performed. Use fusion validate -f <file> for offline checks", cmd.Name())
		}
		return nil
	},
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
