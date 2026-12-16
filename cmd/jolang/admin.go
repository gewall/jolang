package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/config"
	"github.com/gewall/jolang/internal/datadir"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/secret"
)

// The administration commands open meta.db directly, so they run while the
// server is stopped. The Admin API (phase 3) lifts that restriction.

func newInitCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Create the data directory and the master key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInit(cmd.OutOrStdout(), *configPath)
		},
	}
}

func runInit(out io.Writer, configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := datadir.Prepare(cfg.DataDir); err != nil {
		return err
	}
	fmt.Fprintf(out, "data directory ready: %s\n", cfg.DataDir)

	if _, err := os.Stat(cfg.MasterKeyFile); err == nil {
		fmt.Fprintf(out, "master key already exists: %s (left untouched)\n", cfg.MasterKeyFile)
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("master key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.MasterKeyFile), 0o700); err != nil {
		return fmt.Errorf("create master key directory: %w", err)
	}
	if err := secret.WriteKeyFile(cfg.MasterKeyFile); err != nil {
		return err
	}
	fmt.Fprintf(out, "master key created: %s\n", cfg.MasterKeyFile)
	fmt.Fprintln(out, "Back it up apart from the data directory: without it no access key works.")
	return nil
}

func newKeyCmd(configPath *string) *cobra.Command {
	cmd := &cobra.Command{Use: "key", Short: "Manage access keys (server must be stopped)"}

	var canCreate bool
	create := &cobra.Command{
		Use:   "create NAME",
		Short: "Create an access key and print its secret once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withStack(*configPath, func(_ config.Config, st *stack) error {
				c, err := st.keys.Create(cmd.Context(), args[0], canCreate)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Access key ID:     %s\n", c.AccessKeyID)
				fmt.Fprintf(out, "Secret access key: %s\n", c.SecretAccessKey)
				fmt.Fprintln(out, "The secret is shown only now; it cannot be recovered.")
				return nil
			})
		},
	}
	create.Flags().BoolVar(&canCreate, "create-bucket", false, "allow this key to create buckets")

	list := &cobra.Command{
		Use:   "list",
		Short: "List access keys",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStack(*configPath, func(_ config.Config, st *stack) error {
				all, err := st.keys.List(cmd.Context())
				if err != nil {
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "ID\tNAME\tCREATE BUCKET\tCREATED")
				for _, k := range all {
					fmt.Fprintf(tw, "%s\t%s\t%t\t%s\n", k.ID, k.Name, k.CanCreateBucket, k.CreatedAt.Format("2006-01-02 15:04"))
				}
				return tw.Flush()
			})
		},
	}
	cmd.AddCommand(create, list)
	return cmd
}

func newBucketCmd(configPath *string) *cobra.Command {
	cmd := &cobra.Command{Use: "bucket", Short: "Manage buckets and access (server must be stopped)"}

	var owner string
	create := &cobra.Command{
		Use:   "create NAME --owner KEY_ID",
		Short: "Create a bucket owned by an access key",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withStack(*configPath, func(_ config.Config, st *stack) error {
				if _, err := st.meta.GetKey(cmd.Context(), owner); err != nil {
					return fmt.Errorf("owner %q: %w", owner, err)
				}
				caller := bucket.Caller{AccessKeyID: owner, CanCreateBucket: true}
				if err := st.buckets.Create(cmd.Context(), caller, args[0]); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "bucket %s created, owned by %s\n", args[0], owner)
				return nil
			})
		},
	}
	create.Flags().StringVar(&owner, "owner", "", "access key ID that owns the bucket (required)")
	_ = create.MarkFlagRequired("owner")

	list := &cobra.Command{
		Use:   "list",
		Short: "List buckets and who may access them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStack(*configPath, func(_ config.Config, st *stack) error {
				all, err := st.meta.ListBuckets(cmd.Context())
				if err != nil {
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tCREATED\tGRANTS")
				for _, b := range all {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", b.Name, b.CreatedAt.Format("2006-01-02 15:04"), formatGrants(b.Grants))
				}
				return tw.Flush()
			})
		},
	}

	var key string
	var read, write, own bool
	allow := &cobra.Command{
		Use:   "allow NAME --key KEY_ID [--read] [--write] [--owner]",
		Short: "Set what an access key may do on a bucket",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p meta.Permission
			if read {
				p |= meta.PermRead
			}
			if write {
				p |= meta.PermWrite
			}
			if own {
				p |= meta.PermOwner
			}
			if p == 0 {
				return errors.New("choose at least one of --read, --write, --owner (use `bucket deny` to revoke)")
			}
			return grant(cmd, *configPath, args[0], key, p)
		},
	}
	allow.Flags().StringVar(&key, "key", "", "access key ID (required)")
	allow.Flags().BoolVar(&read, "read", false, "allow reading and listing objects")
	allow.Flags().BoolVar(&write, "write", false, "allow writing and deleting objects")
	allow.Flags().BoolVar(&own, "owner", false, "allow deleting the bucket")
	_ = allow.MarkFlagRequired("key")

	var denyKey string
	deny := &cobra.Command{
		Use:   "deny NAME --key KEY_ID",
		Short: "Revoke all access of a key to a bucket",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return grant(cmd, *configPath, args[0], denyKey, 0)
		},
	}
	deny.Flags().StringVar(&denyKey, "key", "", "access key ID (required)")
	_ = deny.MarkFlagRequired("key")

	cmd.AddCommand(create, list, allow, deny)
	return cmd
}

func grant(cmd *cobra.Command, configPath, name, key string, p meta.Permission) error {
	return withStack(configPath, func(_ config.Config, st *stack) error {
		if p != 0 {
			if _, err := st.meta.GetKey(cmd.Context(), key); err != nil {
				return fmt.Errorf("key %q: %w", key, err)
			}
		}
		if err := st.buckets.Grant(cmd.Context(), name, key, p); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s on %s: %s\n", key, name, formatPermission(p))
		return nil
	})
}

func formatPermission(p meta.Permission) string {
	if p == 0 {
		return "no access"
	}
	var parts []string
	for _, f := range []struct {
		p    meta.Permission
		name string
	}{{meta.PermRead, "read"}, {meta.PermWrite, "write"}, {meta.PermOwner, "owner"}} {
		if p.Has(f.p) {
			parts = append(parts, f.name)
		}
	}
	return strings.Join(parts, "+")
}

func formatGrants(g map[string]meta.Permission) string {
	parts := make([]string, 0, len(g))
	for k, p := range g {
		parts = append(parts, k+"="+formatPermission(p))
	}
	slices.Sort(parts)
	return strings.Join(parts, " ")
}
