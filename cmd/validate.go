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
	"gopkg.in/yaml.v2"
)

func init() {
	rootCmd.AddCommand(newValidateCmd())
}

func newValidateCmd() *cobra.Command {
	var path string
	var live bool
	cmd := &cobra.Command{
		Use:          "validate -f <manifest.yaml>",
		Short:        "Check one database manifest offline",
		Example:      "  fusion validate -f cmdControllers/postgresql/postgres.yaml",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
	}
	execute := func(cmd *cobra.Command, out io.Writer, result *report.Result) error {
		if path == "" {
			return errors.New("provide a manifest with --file or -f")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		if err := manifest.Validate(data); err != nil {
			return err
		}
		if live {
			var doc struct{ Database string }
			if yaml.Unmarshal(data, &doc) != nil {
				return errors.New("invalid manifest")
			}
			result.Engine = strings.ToLower(strings.TrimSpace(doc.Database))
			switch result.Engine {
			case "postgresql", "postgres":
				err = postgres.ValidateLive(data)
			case "mysql":
				err = mysql.ValidateLive(data)
			case "sqlite":
				err = migrate.ValidateLive(data)
			case "mongodb":
				err = mongo.ValidateLive(data)
			default:
				return errors.New("unsupported engine")
			}
			if err != nil {
				return err
			}
		}
		_, err = fmt.Fprintln(out, "Manifest valid")
		return err
	}
	cmd.Flags().BoolVar(&live, "live", false, "also check adapter support offline, without opening a database")
	cmd.Flags().StringVarP(&path, "file", "f", "", "path to a YAML manifest")
	return withReport(cmd, execute)
}
