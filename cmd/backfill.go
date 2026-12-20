package cmd

import (
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/mongo"
	"github.com/sundaram2021/fusionDB/internal/report"
)

func init() { rootCmd.AddCommand(backfillCmd()) }

func backfillCmd() *cobra.Command {
	var target, expected string
	var yes bool
	var b mongo.Backfill
	c := &cobra.Command{Use: "backfill", Short: "Preview or copy a MongoDB field into missing optional destinations", Args: cobra.NoArgs, SilenceUsage: true}
	c.Flags().StringVar(&target, "db", "", "MongoDB URL (defaults to FUSION_DB)")
	c.Flags().StringVar(&b.Collection, "collection", "", "validated MongoDB collection")
	c.Flags().StringVar(&b.From, "from", "", "existing field to copy")
	c.Flags().StringVar(&b.To, "to", "", "optional field to populate if absent")
	c.Flags().StringVar(&expected, "expect-plan", "", "require the reviewed backfill plan ID")
	c.Flags().BoolVar(&yes, "yes", false, "perform the reviewed backfill")
	return withReport(c, func(cmd *cobra.Command, out io.Writer, r *report.Result) error {
		if !cmd.Flags().Changed("db") {
			target = os.Getenv("FUSION_DB")
		}
		r.Engine = "mongodb"
		ctx, err := report.WithReview(cmd.Context(), expected, false)
		if err != nil {
			return err
		}
		return b.Run(ctx, target, yes, out)
	})
}
