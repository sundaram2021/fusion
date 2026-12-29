package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/migrate"
	"github.com/sundaram2021/fusionDB/internal/mongo"
	"github.com/sundaram2021/fusionDB/internal/mysql"
	"github.com/sundaram2021/fusionDB/internal/postgres"
	"github.com/sundaram2021/fusionDB/internal/report"
)

func init() {
	rootCmd.AddCommand(
		migrationCmd("plan", "Preview changes without writing to the database"),
		migrationCmd("diff", "Compare a manifest with the database or another manifest"),
		migrationCmd("apply", "Apply and record reviewed schema changes"),
		migrationCmd("drift", "Check whether the database matches a manifest (exit 2 on differences)"),
		migrationCmd("history", "List up to 50 active migration revisions, newest first"),
		migrationCmd("rollback", "Undo the last migration if no data would be lost"),
	)
}

func migrationCmd(op, description string) *cobra.Command {
	var target, desired, from, expected, retireFrom, archive string
	var yes, check, online bool
	var expectedRevision int64
	c := &cobra.Command{
		Use: op, Short: description, Args: cobra.NoArgs, SilenceUsage: true,
	}
	execute := func(cmd *cobra.Command, out io.Writer, result *report.Result) error {
		var data []byte
		var err error
		if op != "rollback" && op != "history" {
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
			return manifest.Diff(previous, data, out)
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
		result.Engine = "sqlite"
		run := migrate.Run
		if scheme, _, ok := strings.Cut(target, "://"); ok {
			switch scheme {
			case "postgres", "postgresql":
				result.Engine = "postgresql"
				run = postgres.Run
			case "mysql":
				result.Engine = "mysql"
				run = mysql.Run
			case "mongodb", "mongodb+srv":
				result.Engine = "mongodb"
				run = mongo.Run
			default:
				return errors.New("expected a SQLite path, PostgreSQL, MySQL or MongoDB URL")
			}
		}
		if cmd.Flags().Changed("expect-plan") && expected == "" {
			return errors.New("--expect-plan cannot be empty")
		}
		ctx, err := report.WithReview(cmd.Context(), expected, check)
		if err != nil {
			return err
		}
		if online {
			if result.Engine != "postgresql" && result.Engine != "mysql" {
				return errors.New("--online requires PostgreSQL or MySQL")
			}
			if op == "apply" && expected == "" {
				return errors.New("--online requires a reviewed --expect-plan")
			}
			ctx = report.WithOnline(ctx)
		}
		if cmd.Flags().Changed("expect-revision") {
			ctx, err = report.WithRevision(ctx, expectedRevision)
			if err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("retire-from") || cmd.Flags().Changed("archive") {
			if result.Engine != "sqlite" || retireFrom == "" {
				return errors.New("retirement requires a SQLite database and --retire-from")
			}
			if op == "apply" && (expected == "" || archive == "") {
				return errors.New("retirement requires --expect-plan and --archive")
			}
			prior, err := os.ReadFile(retireFrom)
			if err != nil {
				return fmt.Errorf("read prior manifest: %w", err)
			}
			return migrate.Retire(ctx, op, data, target, yes, out, prior, archive)
		}
		return run(ctx, op, data, target, yes, out)
	}
	c.Flags().StringVar(&target, "db", "", "SQLite path, PostgreSQL, MySQL or MongoDB URL (defaults to FUSION_DB)")
	if op != "rollback" && op != "history" {
		c.Flags().StringVarP(&desired, "file", "f", "", "desired YAML manifest")
	}
	if op == "diff" {
		c.Flags().StringVar(&from, "from", "", "compare with a previous YAML manifest offline")
	}
	if op == "apply" || op == "rollback" {
		c.Flags().BoolVar(&yes, "yes", false, "confirm database changes")
	}
	if op == "plan" || op == "apply" {
		c.Flags().BoolVar(&online, "online", false, "require concurrent PostgreSQL index creation or nonblocking MySQL ALTER")
		c.Flags().StringVar(&retireFrom, "retire-from", "", "SQLite only: prior manifest for retiring one nullable column")
	}
	if op == "plan" {
		c.Flags().BoolVar(&check, "check", false, "exit with status 1 when the plan is blocked")
	}
	if op == "apply" {
		c.Flags().StringVar(&expected, "expect-plan", "", "require the reviewed plan ID before writing")
		c.Flags().StringVar(&archive, "archive", "", "new SQLite backup path required for retirement")
	}
	if op == "rollback" {
		c.Flags().Int64Var(&expectedRevision, "expect-revision", 0, "require this revision to be the latest")
	}
	return withReport(c, execute)
}
