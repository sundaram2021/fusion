package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"github.com/sundaram2021/fusionDB/internal/report"
)

func init() {
	rootCmd.AddCommand(newValidateCmd())
}

func newValidateCmd() *cobra.Command {
	var path string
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
		_, err = fmt.Fprintln(out, "Manifest valid")
		return err
	}
	cmd.Flags().StringVarP(&path, "file", "f", "", "path to a YAML manifest")
	return withReport(cmd, execute)
}
