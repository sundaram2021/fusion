package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/migrate"
	"github.com/sundaram2021/fusionDB/internal/report"
)

func init() {
	rootCmd.AddCommand(snapshotCmd("backup"), snapshotCmd("restore"))
}

func snapshotCmd(op string) *cobra.Command {
	var db, archive string
	var yes bool
	c := &cobra.Command{Use: op, Args: cobra.NoArgs, SilenceUsage: true, Short: "Create a verified SQLite backup at a new archive path"}
	if op == "restore" {
		c.Short = "Restore a SQLite archive to a new database path"
	}
	c.Flags().StringVar(&db, "db", "", "SQLite file (defaults to FUSION_DB)")
	c.Flags().StringVar(&archive, "archive", "", "SQLite archive file")
	c.Flags().BoolVar(&yes, "yes", false, "confirm writing the new file")
	return withReport(c, func(cmd *cobra.Command, out io.Writer, r *report.Result) error {
		r.Engine = "sqlite"
		if !cmd.Flags().Changed("db") {
			db = os.Getenv("FUSION_DB")
		}
		if db == "" || archive == "" || !yes {
			return errors.New("supply --db, --archive and --yes")
		}
		from, to := db, archive
		if op == "restore" {
			from, to = archive, db
		}
		if err := migrate.Snapshot(cmd.Context(), from, to); err != nil {
			return err
		}
		fmt.Fprintln(out, "SQLite", op, "verified")
		return nil
	})
}
