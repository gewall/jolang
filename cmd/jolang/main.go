// Command jolang is an S3-compatible object storage server.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// version is set at build time:
// go build -ldflags "-X main.version=v0.1.0" ./cmd/jolang
var version = "dev"

func main() {
	if err := newRootCmd().ExecuteContext(context.Background()); err != nil {
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var configPath, adminURL string
	root := &cobra.Command{
		Use:          "jolang",
		Short:        "jolang is an S3-compatible object storage server",
		SilenceUsage: true,
	}
	root.PersistentFlags().StringVarP(&configPath, "config", "c", defaultConfigPath(),
		"path to jolang.toml (default from $JOLANG_CONFIG)")
	root.PersistentFlags().StringVar(&adminURL, "admin-url", "",
		"Admin API URL (default http://<admin_api.listen> from the config)")
	root.AddCommand(
		newServerCmd(&configPath),
		newInitCmd(&configPath),
		newAdminTokenCmd(),
		newKeyCmd(&configPath, &adminURL),
		newBucketCmd(&configPath, &adminURL),
		newRestoreCmd(&configPath),
		newVersionCmd(),
	)
	root.AddCommand(newMaintenanceCmds(&configPath, &adminURL)...)
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the jolang version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "jolang", version)
			return err
		},
	}
}

func defaultConfigPath() string {
	if p := os.Getenv("JOLANG_CONFIG"); p != "" {
		return p
	}
	return "jolang.toml"
}
