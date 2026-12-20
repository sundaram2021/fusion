package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/internal/migrate"
	"github.com/sundaram2021/fusionDB/internal/mongo"
	"github.com/sundaram2021/fusionDB/internal/mysql"
	"github.com/sundaram2021/fusionDB/internal/postgres"
)

var rootCmd = &cobra.Command{
	Use:     "fusion",
	Short:   "Validate and compare database manifests, then apply safe schema additions",
	Example: "  fusion validate -f cmdControllers/postgresql/postgres.yaml\n  fusion plan -f shop.yaml --db shop.db",
	// Never let a placeholder look like a successful database operation in CI.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		switch cmd.Name() {
		case "run", "push", "get", "create":
			return fmt.Errorf("%s is a prototype. Use fusion plan to preview a migration", cmd.Name())
		}
		return nil
	},
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		if errors.Is(err, migrate.ErrDrift) || errors.Is(err, postgres.ErrDrift) ||
			errors.Is(err, mysql.ErrDrift) || errors.Is(err, mongo.ErrDrift) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}
