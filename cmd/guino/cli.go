package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/pkg/client"
)

func getClient(cmd *cobra.Command) (*client.Client, error) {
	serverURL, _ := cmd.Flags().GetString("server")
	if serverURL == "" {
		serverURL = config.Env("URL")
	}
	if serverURL == "" {
		serverURL = "http://localhost:8080"
	}
	if !strings.HasPrefix(serverURL, "http://") && !strings.HasPrefix(serverURL, "https://") {
		return nil, fmt.Errorf("the server address %q must start with http:// or https://, for example http://localhost:8080", serverURL)
	}

	apiKey := config.Env("API_KEY")

	opts := []client.Option{}
	if apiKey != "" {
		opts = append(opts, client.WithAPIKey(apiKey))
	}

	return client.New(serverURL, opts...), nil
}

// seconds is a flag value that takes a number of seconds or a duration.
type seconds int

func (s *seconds) String() string { return strconv.Itoa(int(*s)) }
func (s *seconds) Type() string   { return "seconds" }

func (s *seconds) Set(text string) error {
	n, err := strconv.Atoi(text)
	if err != nil {
		d, derr := time.ParseDuration(text)
		if derr != nil || d%time.Second != 0 {
			return errors.New("use whole seconds such as 3600, or a duration such as 90s, 30m or 1h")
		}
		n = int(d / time.Second)
	}
	*s = seconds(n)
	return nil
}

func createCmd() *cobra.Command {
	var timeout seconds
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new sandbox",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}

			image, _ := cmd.Flags().GetString("image")
			cpu, _ := cmd.Flags().GetInt64("cpu")
			memory, _ := cmd.Flags().GetInt64("memory")

			cfg := client.SandboxConfig{
				Image:   image,
				Timeout: int(timeout),
				CPU:     cpu,
				Memory:  memory,
			}

			sb, err := c.CreateSandbox(context.Background(), cfg)
			if err != nil {
				return err
			}

			fmt.Println(sb.ID)
			return nil
		},
	}

	cmd.Flags().String("image", "", "container image (default: "+config.DefaultImage+" unless the server sets another)")
	cmd.Flags().Var(&timeout, "timeout", "idle timeout in seconds, or a duration such as 30m or 1h")
	cmd.Flags().Int64("cpu", 0, "CPU limit in NanoCPUs")
	cmd.Flags().Int64("memory", 0, "memory limit in bytes")

	return cmd
}

func lsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List sandboxes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}

			pairs, _ := cmd.Flags().GetStringArray("label")
			labels := map[string]string{}
			for _, pair := range pairs {
				key, value, ok := strings.Cut(pair, "=")
				if !ok || key == "" {
					return fmt.Errorf("--label %q: want key=value", pair)
				}
				if old, twice := labels[key]; twice && old != value {
					return fmt.Errorf("--label %q: a sandbox has one value per key", pair)
				}
				labels[key] = value
			}

			sandboxes, err := c.ListSandboxesByLabel(context.Background(), labels)
			if err != nil {
				return err
			}

			status := func(s string) string { return s }
			if useColor() {
				status = colorStatus
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tIMAGE\tSTATUS\tAGE")
			for _, sb := range sandboxes {
				age := time.Since(sb.CreatedAt).Truncate(time.Second)
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", sb.ID, sb.Image, status(sb.Status), age)
			}
			_ = w.Flush()
			return nil
		},
	}
	cmd.Flags().StringArray("label", nil, "list only sandboxes with this label, key=value (repeatable, all must match)")
	return cmd
}

func execCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "exec <sandbox-id> -- <command>",
		Short: "Execute a command in a sandbox",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}
			id := args[0]

			cmdArgs := args[1:]
			// A first -- that comes later than the sandbox ID is the command's own.
			if at := cmd.ArgsLenAtDash(); at > 1 {
				cmdArgs = slices.Insert(slices.Clone(cmdArgs), at-1, "--")
			}

			if len(cmdArgs) == 0 {
				return fmt.Errorf("command required after --")
			}

			result, err := c.Exec(context.Background(), id, client.ExecOpts{Cmd: cmdArgs})
			if err != nil {
				return err
			}

			if result.Stdout != "" {
				fmt.Print(result.Stdout)
			}
			if result.Stderr != "" {
				fmt.Fprint(os.Stderr, result.Stderr)
			}

			if result.ExitCode != 0 {
				os.Exit(result.ExitCode)
			}
			return nil
		},
	}
}

func rmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <sandbox-id>",
		Short: "Destroy a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}
			if err := c.DestroySandbox(context.Background(), args[0]); err != nil {
				return err
			}
			fmt.Println("Sandbox destroyed:", args[0])
			return nil
		},
	}
}

func snapshotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Manage snapshots",
	}

	createSnap := &cobra.Command{
		Use:   "create <sandbox-id>",
		Short: "Create a snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}
			name, _ := cmd.Flags().GetString("name")

			snap, err := c.CreateSnapshot(context.Background(), args[0], name)
			if err != nil {
				return err
			}
			fmt.Println(snap.ID)
			return nil
		},
	}
	createSnap.Flags().String("name", "", "snapshot name")

	restoreSnap := &cobra.Command{
		Use:   "restore <snapshot-id>",
		Short: "Restore a sandbox from snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}

			sb, err := c.RestoreSnapshot(context.Background(), args[0])
			if err != nil {
				return err
			}
			fmt.Println(sb.ID)
			return nil
		},
	}

	cmd.AddCommand(createSnap, restoreSnap)
	return cmd
}

func statsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stats",
		Short: "Show system stats",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := getClient(cmd)
			if err != nil {
				return err
			}

			sandboxes, err := c.ListSandboxes(context.Background())
			if err != nil {
				return err
			}

			running := 0
			for _, sb := range sandboxes {
				if sb.Status == "running" {
					running++
				}
			}

			fmt.Printf("Total sandboxes: %d\n", len(sandboxes))
			fmt.Printf("Running: %d\n", running)
			fmt.Printf("Stopped: %d\n", len(sandboxes)-running)
			return nil
		},
	}
}

// useColor reports whether stdout is a terminal that wants colours.
func useColor() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == ""
}

func colorStatus(status string) string {
	switch status {
	case "running":
		return "\033[32m" + status + "\033[0m" // green
	case "stopped":
		return "\033[31m" + status + "\033[0m" // red
	case "creating":
		return "\033[33m" + status + "\033[0m" // yellow
	case "error":
		return "\033[31m" + status + "\033[0m" // red
	default:
		return status
	}
}
