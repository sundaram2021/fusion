package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/migrate"
	"github.com/sundaram2021/fusionDB/internal/mongo"
	"github.com/sundaram2021/fusionDB/internal/mysql"
	"github.com/sundaram2021/fusionDB/internal/postgres"
)

func init() {
	rootCmd.AddCommand(
		migrationCmd("plan", "Preview changes without writing to the database"),
		migrationCmd("diff", "Compare a manifest with the database or another manifest"),
		migrationCmd("apply", "Apply and record additive changes to a database"),
		migrationCmd("drift", "Check whether the database matches a manifest (exit 2 on differences)"),
		migrationCmd("rollback", "Undo the last migration if no data would be lost"),
	)
}

func migrationCmd(op, description string) *cobra.Command {
	var target, desired, from string
	var yes bool
	c := &cobra.Command{
		Use: op, Short: description, Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var data []byte
			var err error
			if op != "rollback" {
				if desired == "" {
					return errors.New("supply a manifest with --file or -f")
				}
				data, err = os.ReadFile(desired)
				if err != nil {
					return fmt.Errorf("read manifest: %w", err)
				}
				if err := manifest.Validate(data); err != nil {
					return err
				}
			}
			if from != "" {
				if cmd.Flags().Changed("db") {
					return errors.New("choose --from or --db")
				}
				previous, err := os.ReadFile(from)
				if err != nil {
					return fmt.Errorf("read previous manifest: %w", err)
				}
				return manifest.Diff(previous, data, cmd.OutOrStdout())
			}
			if !cmd.Flags().Changed("db") {
				target = os.Getenv("FUSION_DB")
			}
			if strings.TrimSpace(target) == "" {
				return errors.New("supply --db or set FUSION_DB")
			}
			if (op == "apply" || op == "rollback") && !yes {
				return errors.New("write requires --yes. Review the plan first")
			}
			// Select by URL scheme even for rollback, which has no manifest.
			// Do not echo a target that may contain credentials.
			run := migrate.Run
			if scheme, _, ok := strings.Cut(target, "://"); ok {
				switch scheme {
				case "postgres", "postgresql":
					run = postgres.Run
				case "mysql":
					run = mysql.Run
				case "mongodb", "mongodb+srv":
					run = mongo.Run
				default:
					return errors.New("expected a SQLite path, PostgreSQL, MySQL or MongoDB URL")
				}
			}
			return run(cmd.Context(), op, data, target, yes, cmd.OutOrStdout())
		},
	}
	c.Flags().StringVar(&target, "db", "", "SQLite path, PostgreSQL, MySQL or MongoDB URL (defaults to FUSION_DB)")
	if op != "rollback" {
		c.Flags().StringVarP(&desired, "file", "f", "", "desired YAML manifest")
	}
	if op == "diff" {
		c.Flags().StringVar(&from, "from", "", "compare with a previous YAML manifest offline")
	}
	if op == "apply" || op == "rollback" {
		c.Flags().BoolVar(&yes, "yes", false, "confirm database changes")
	}
	return c
}
