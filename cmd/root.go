package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/migrate"
	"github.com/sundaram2021/fusionDB/internal/mongo"
	"github.com/sundaram2021/fusionDB/internal/mysql"
	"github.com/sundaram2021/fusionDB/internal/postgres"
	"github.com/sundaram2021/fusionDB/internal/report"
)

var version = "dev"

var rootCmd = &cobra.Command{
	Version: version,
	Use:     "fusion", Short: "Plan, verify and reverse database schema migrations from YAML",
	Example:      "  fusion demo\n  fusion plan -f examples/shop.yaml --db shop.db\n  fusion history --db shop.db --json",
	SilenceUsage: true,
}

func isDrift(err error) bool {
	return errors.Is(err, migrate.ErrDrift) || errors.Is(err, postgres.ErrDrift) ||
		errors.Is(err, mysql.ErrDrift) || errors.Is(err, mongo.ErrDrift)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		if isDrift(err) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// Human diagnostics remain on stderr. Only the typed, redacted result goes
// to stdout when --json is set, including on drift and execution errors.
func withReport(c *cobra.Command, execute func(*cobra.Command, io.Writer, *report.Result) error) *cobra.Command {
	var machine bool
	c.Flags().BoolVar(&machine, "json", false, "write a machine-readable result to stdout")
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		result := report.New(cmd.Name())
		if !machine {
			return execute(cmd, cmd.OutOrStdout(), result)
		}
		err := execute(cmd, result, result)
		switch {
		case isDrift(err):
			result.Status = "drift"
		case errors.Is(err, report.ErrBlocked):
			result.Status = "blocked"
		case err != nil:
			result.Status = "error"
		case len(result.Blocked) > 0:
			result.Status = "blocked"
		}
		if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); writeErr != nil {
			return writeErr
		}
		return err
	}
	return c
}
