package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/sundaram2021/fusionDB/examples"
	"github.com/sundaram2021/fusionDB/internal/migrate"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "demo", Short: "Run a migration and recovery exercise in a disposable SQLite database",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return demo(cmd.Context(), cmd.OutOrStdout()) },
	})
}

// No target parameter or environment lookup. Demo must never touch a user's database.
func demo(ctx context.Context, out io.Writer) error {
	dir, err := os.MkdirTemp("", "fusion-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "shop.db")
	run := func(op string, data []byte) error { return migrate.Run(ctx, op, data, file, true, out) }
	fmt.Fprintln(out, "1. Create orders and add a searchable reference")
	if err := run("apply", examples.Shop); err != nil {
		return err
	}
	if err := run("apply", examples.ShopV2); err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", file)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "INSERT INTO orders(total_cents,reference) VALUES(1250,'SHIP-42')"); err != nil {
		return err
	}
	fmt.Fprintln(out, "2. Rename the populated field while keeping its index")
	if err := run("apply", examples.ShopV3); err != nil {
		return err
	}
	verify := func(query string) error {
		var code string
		if err := db.QueryRowContext(ctx, query).Scan(&code); err != nil {
			return err
		}
		if code != "SHIP-42" {
			return errors.New("unexpected order reference")
		}
		fmt.Fprintln(out, "Verified order", code)
		return nil
	}
	if err := verify("SELECT tracking_code FROM orders INDEXED BY orders_reference"); err != nil {
		return err
	}
	if err := run("drift", examples.ShopV3); err != nil {
		return err
	}
	if err := run("history", nil); err != nil {
		return err
	}
	fmt.Fprintln(out, "3. Revert the rename and verify the original field")
	if err := run("rollback", nil); err != nil {
		return err
	}
	if err := run("drift", examples.ShopV2); err != nil {
		return err
	}
	if err := verify("SELECT reference FROM orders INDEXED BY orders_reference"); err != nil {
		return err
	}
	if err := run("rollback", nil); !errors.Is(err, migrate.ErrDataLoss) {
		return fmt.Errorf("expected the populated column to block rollback, got %v", err)
	}
	if err := run("drift", examples.ShopV2); err != nil {
		return err
	}
	fmt.Fprintln(out, "Passed. Fusion prevented a rollback that would discard the order reference.")
	return nil
}
