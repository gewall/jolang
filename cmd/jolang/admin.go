package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/gewall/jolang/internal/adminapi"
	"github.com/gewall/jolang/internal/config"
	"github.com/gewall/jolang/internal/datadir"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/secret"
)

// adminTokenEnv carries the admin token to CLI commands, so it never
// appears in shell history or process listings.
const adminTokenEnv = "JOLANG_ADMIN_TOKEN" // #nosec G101 -- the variable's name, not a credential.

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

func newAdminTokenCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "admin-token",
		Short: "Generate an Admin API token and the hash to configure",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			token := base64.RawURLEncoding.EncodeToString(b)
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Admin token (shown only now): %s\n\n", token)
			fmt.Fprintln(out, "1. Put this line in the [admin_api] section of jolang.toml and restart:")
			fmt.Fprintf(out, "   token_sha256 = %q\n", adminapi.HashToken(token))
			fmt.Fprintf(out, "2. Give the token to the CLI through the environment:\n   export %s=%s\n", adminTokenEnv, token)
			return nil
		},
	}
}

// adminClient calls the Admin API of a running server.
type adminClient struct {
	base  string
	token string
	http  *http.Client
}

func newAdminClient(configPath, adminURL string) (*adminClient, error) {
	token := os.Getenv(adminTokenEnv)
	if token == "" {
		return nil, fmt.Errorf("set %s to the admin token (see `jolang admin-token`)", adminTokenEnv)
	}
	if adminURL == "" {
		cfg, err := config.Load(configPath)
		if err != nil {
			return nil, err
		}
		if cfg.AdminAPI.Listen == "" {
			return nil, errors.New("the Admin API is disabled (admin_api.listen is empty)")
		}
		adminURL = "http://" + cfg.AdminAPI.Listen
	}
	return &adminClient{base: strings.TrimSuffix(adminURL, "/"), token: token, http: &http.Client{Timeout: 24 * time.Hour}}, nil
}

func (c *adminClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("admin API: %w (is the server running?)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Code, Error string }
		if json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error == "" {
			return fmt.Errorf("admin API: %s", resp.Status)
		}
		return fmt.Errorf("%s: %s", e.Code, e.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// adminCmd builds a command that talks to the Admin API.
func adminCmd(configPath, adminURL *string, use, short string, args cobra.PositionalArgs,
	run func(cmd *cobra.Command, c *adminClient, args []string) error) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short, Args: args,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newAdminClient(*configPath, *adminURL)
			if err != nil {
				return err
			}
			return run(cmd, c, args)
		},
	}
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newKeyCmd(configPath, adminURL *string) *cobra.Command {
	cmd := &cobra.Command{Use: "key", Short: "Manage access keys"}

	var canCreate bool
	create := adminCmd(configPath, adminURL, "create NAME", "Create an access key and print its secret once", cobra.ExactArgs(1),
		func(cmd *cobra.Command, c *adminClient, args []string) error {
			var creds struct {
				ID     string `json:"access_key_id"`
				Secret string `json:"secret_access_key"`
			}
			body := map[string]any{"name": args[0], "can_create_bucket": canCreate}
			if err := c.do(cmd.Context(), "POST", "/v1/keys", body, &creds); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Access key ID:     %s\n", creds.ID)
			fmt.Fprintf(out, "Secret access key: %s\n", creds.Secret)
			fmt.Fprintln(out, "The secret is shown only now; it cannot be recovered.")
			return nil
		})
	create.Flags().BoolVar(&canCreate, "create-bucket", false, "allow this key to create buckets")

	list := adminCmd(configPath, adminURL, "list", "List access keys", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var all []struct {
				ID        string    `json:"access_key_id"`
				Name      string    `json:"name"`
				CanCreate bool      `json:"can_create_bucket"`
				Created   time.Time `json:"created_at"`
			}
			if err := c.do(cmd.Context(), "GET", "/v1/keys", nil, &all); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tCREATE BUCKET\tCREATED")
			for _, k := range all {
				fmt.Fprintf(tw, "%s\t%s\t%t\t%s\n", k.ID, k.Name, k.CanCreate, k.Created.Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		})

	del := adminCmd(configPath, adminURL, "delete ID", "Delete an access key and every grant it holds", cobra.ExactArgs(1),
		func(cmd *cobra.Command, c *adminClient, args []string) error {
			if err := c.do(cmd.Context(), "DELETE", "/v1/keys/"+url.PathEscape(args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "key %s deleted\n", args[0])
			return nil
		})

	cmd.AddCommand(create, list, del)
	return cmd
}

type grant struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
	Owner bool `json:"owner"`
}

func (g grant) String() string {
	var parts []string
	for _, p := range []struct {
		on   bool
		name string
	}{{g.Read, "read"}, {g.Write, "write"}, {g.Owner, "owner"}} {
		if p.on {
			parts = append(parts, p.name)
		}
	}
	return strings.Join(parts, "+")
}

func newBucketCmd(configPath, adminURL *string) *cobra.Command {
	cmd := &cobra.Command{Use: "bucket", Short: "Manage buckets and access"}

	var owner string
	create := adminCmd(configPath, adminURL, "create NAME --owner KEY_ID", "Create a bucket owned by an access key", cobra.ExactArgs(1),
		func(cmd *cobra.Command, c *adminClient, args []string) error {
			if err := c.do(cmd.Context(), "POST", "/v1/buckets", map[string]string{"name": args[0], "owner": owner}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "bucket %s created, owned by %s\n", args[0], owner)
			return nil
		})
	create.Flags().StringVar(&owner, "owner", "", "access key ID that owns the bucket (required)")
	_ = create.MarkFlagRequired("owner")

	list := adminCmd(configPath, adminURL, "list", "List buckets and who may access them", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var all []struct {
				Name    string           `json:"name"`
				Created time.Time        `json:"created_at"`
				Grants  map[string]grant `json:"grants"`
			}
			if err := c.do(cmd.Context(), "GET", "/v1/buckets", nil, &all); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tCREATED\tGRANTS")
			for _, b := range all {
				var grants []string
				for k, g := range b.Grants {
					grants = append(grants, k+"="+g.String())
				}
				slices.Sort(grants)
				fmt.Fprintf(tw, "%s\t%s\t%s\n", b.Name, b.Created.Format("2006-01-02 15:04"), strings.Join(grants, " "))
			}
			return tw.Flush()
		})

	var key string
	var g grant
	allow := adminCmd(configPath, adminURL, "allow NAME --key KEY_ID [--read] [--write] [--owner]", "Set what an access key may do on a bucket", cobra.ExactArgs(1),
		func(cmd *cobra.Command, c *adminClient, args []string) error {
			if g == (grant{}) {
				return errors.New("choose at least one of --read, --write, --owner (use `bucket deny` to revoke)")
			}
			path := "/v1/buckets/" + url.PathEscape(args[0]) + "/grants/" + url.PathEscape(key)
			if err := c.do(cmd.Context(), "PUT", path, g, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s on %s: %s\n", key, args[0], g)
			return nil
		})
	allow.Flags().StringVar(&key, "key", "", "access key ID (required)")
	allow.Flags().BoolVar(&g.Read, "read", false, "allow reading and listing objects")
	allow.Flags().BoolVar(&g.Write, "write", false, "allow writing and deleting objects")
	allow.Flags().BoolVar(&g.Owner, "owner", false, "allow deleting the bucket")
	_ = allow.MarkFlagRequired("key")

	var denyKey string
	deny := adminCmd(configPath, adminURL, "deny NAME --key KEY_ID", "Revoke all access of a key to a bucket", cobra.ExactArgs(1),
		func(cmd *cobra.Command, c *adminClient, args []string) error {
			path := "/v1/buckets/" + url.PathEscape(args[0]) + "/grants/" + url.PathEscape(denyKey)
			if err := c.do(cmd.Context(), "DELETE", path, nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s on %s: no access\n", denyKey, args[0])
			return nil
		})
	deny.Flags().StringVar(&denyKey, "key", "", "access key ID (required)")
	_ = deny.MarkFlagRequired("key")

	cmd.AddCommand(create, list, allow, deny)
	return cmd
}

func newMaintenanceCmds(configPath, adminURL *string) []*cobra.Command {
	var sweep bool
	gc := adminCmd(configPath, adminURL, "gc", "Run garbage collection now", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var report map[string]any
			path := "/v1/maintenance/gc"
			if sweep {
				path += "?sweep=true"
			}
			if err := c.do(cmd.Context(), "POST", path, nil, &report); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), report)
		})
	gc.Flags().BoolVar(&sweep, "sweep", false, "also walk every block file to find orphans")

	scrub := adminCmd(configPath, adminURL, "scrub", "Verify every block now (can take long)", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var report struct {
				Checked int      `json:"checked"`
				Bytes   int64    `json:"bytes"`
				Corrupt []string `json:"corrupt"`
				Missing []string `json:"missing"`
			}
			if err := c.do(cmd.Context(), "POST", "/v1/maintenance/scrub", nil, &report); err != nil {
				return err
			}
			if err := printJSON(cmd.OutOrStdout(), report); err != nil {
				return err
			}
			if len(report.Corrupt)+len(report.Missing) > 0 {
				return fmt.Errorf("scrub found %d corrupt and %d missing blocks: restore them from a backup",
					len(report.Corrupt), len(report.Missing))
			}
			return nil
		})

	snapshot := adminCmd(configPath, adminURL, "snapshot", "Take a metadata snapshot now", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var report map[string]any
			if err := c.do(cmd.Context(), "POST", "/v1/maintenance/snapshot", nil, &report); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), report)
		})

	status := adminCmd(configPath, adminURL, "status", "Show server status, counts and maintenance results", cobra.NoArgs,
		func(cmd *cobra.Command, c *adminClient, _ []string) error {
			var st map[string]any
			if err := c.do(cmd.Context(), "GET", "/v1/status", nil, &st); err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), st)
		})

	return []*cobra.Command{gc, scrub, snapshot, status}
}

func newRestoreCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "restore-snapshot PATH",
		Short: "Replace meta.db with a snapshot (server must be stopped)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRestore(cmd.OutOrStdout(), *configPath, args[0], time.Now())
		},
	}
}

// runRestore verifies the snapshot, keeps the current meta.db aside and
// installs the snapshot atomically.
func runRestore(out io.Writer, configPath, snapshot string, now time.Time) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := bboltstore.Verify(snapshot); err != nil {
		return fmt.Errorf("snapshot unusable: %w", err)
	}
	current := filepath.Join(cfg.DataDir, "meta.db")
	if _, err := os.Stat(current); err == nil {
		// Opening takes the lock: it fails while a server holds the file.
		db, err := bboltstore.Open(current)
		if err != nil {
			return fmt.Errorf("%w; stop the server before restoring", err)
		}
		if err := db.Close(); err != nil {
			return err
		}
		aside := current + ".before-restore-" + now.UTC().Format("20060102T150405Z")
		if err := os.Rename(current, aside); err != nil {
			return fmt.Errorf("keep the current metadata: %w", err)
		}
		fmt.Fprintf(out, "current metadata kept as %s\n", aside)
	}
	if err := copyFileSynced(snapshot, current); err != nil {
		return err
	}
	fmt.Fprintf(out, "restored %s to %s\n", snapshot, current)
	fmt.Fprintln(out, "Start the server, then run `jolang scrub`: blocks collected after the snapshot was taken show up as missing.")
	return nil
}

func copyFileSynced(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- operator-chosen snapshot path.
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".restoring"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304 -- inside data_dir.
	if err != nil {
		return err
	}
	_, err = io.Copy(f, in)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("copy snapshot: %w", err)
	}
	return os.Rename(tmp, dst)
}
