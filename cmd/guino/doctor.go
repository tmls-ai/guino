package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tmls-ai/guino/internal/config"
	"github.com/tmls-ai/guino/internal/runtime"
	"github.com/tmls-ai/guino/internal/runtime/docker"
	"github.com/tmls-ai/guino/internal/store"
)

const (
	checkOK      = "ok"
	checkWarning = "warning"
	checkProblem = "problem"
)

// diskStatus is realDiskStatus, replaced in tests to fill the disk.
type diskStatus func(context.Context, *docker.DockerRuntime) (root string, logsCapped bool, err error)

func realDiskStatus(ctx context.Context, rt *docker.DockerRuntime) (string, bool, error) {
	return rt.DiskStatus(ctx)
}

func doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check whether this machine is ready for Guino",
		Long:  "Check whether this machine is ready for Guino. Reads only: it repairs and creates nothing. Exits 1 when it finds a problem.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			if n := runDoctor(ctx, cfgFile, cmd.OutOrStdout(), useColor(), realDiskStatus); n > 0 {
				return fmt.Errorf("problems found: %d", n)
			}
			return nil
		},
	}
}

// runDoctor prints one line for each check and returns the number of problems.
func runDoctor(ctx context.Context, cfgPath string, w io.Writer, color bool, disk diskStatus) (problems int) {
	report := func(level, name, text, next string) {
		if level == checkProblem {
			problems++
		}
		if next != "" {
			text = strings.TrimRight(text, ".?") + ". Next: " + next
		}
		mark := fmt.Sprintf("%-7s", level)
		if color {
			code := map[string]string{checkOK: "32", checkWarning: "33", checkProblem: "31"}[level]
			mark = "\033[" + code + "m" + mark + "\033[0m"
		}
		_, _ = fmt.Fprintf(w, "%s  %-7s  %s\n", mark, name, strings.ReplaceAll(text, "\n", " "))
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		report(checkProblem, "config", err.Error(), "fix the configuration, then run guino doctor again")
		return problems
	}

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	// No WithDNS: it writes a file.
	rt, err := docker.New(
		docker.WithNetworkID(cfg.Runtime.NetworkID),
		docker.WithNetworkMode(runtime.NetworkMode(cfg.Runtime.DefaultNetworkMode)),
		docker.WithLogger(quiet),
	)
	if err == nil {
		err = rt.Ping(ctx)
	}
	up := err == nil
	var version, logDriver string
	var runtimes []string
	if up {
		info, ierr := rt.SystemInfo(ctx)
		if ierr != nil {
			up, err = false, ierr
		} else {
			version, logDriver = info.ServerVersion, info.LoggingDriver
			for name := range info.Runtimes {
				runtimes = append(runtimes, name)
			}
		}
	}
	switch {
	case up:
		report(checkOK, "docker", "version "+version, "")
	case errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "permission denied"):
		report(checkProblem, "docker", "your user may not use the Docker socket",
			"add it to the docker group (sudo usermod -aG docker $USER) and log in again")
	default:
		report(checkProblem, "docker", err.Error(), "start Docker, or point DOCKER_HOST at it")
	}
	needsDocker := func(name string) {
		report(checkWarning, name, "not checked, Docker does not answer", "fix the docker line first")
	}

	if image := cfg.Sandbox.DefaultImage; !up {
		needsDocker("image")
	} else if found, err := rt.HasImage(ctx, image); err != nil {
		report(checkProblem, "image", err.Error(), "check the name in sandbox.default_image")
	} else if found {
		report(checkOK, "image", image+" is present", "")
	} else {
		next := "docker pull " + image
		if image == "guino/default" || strings.HasPrefix(image, "guino/default:") {
			next = "in a Guino checkout, docker build -t " + image + " images/default/"
		}
		report(checkWarning, "image", image+" is missing, so a create without an image fails", next)
	}

	if !up {
		needsDocker("disk")
		needsDocker("logs")
	} else {
		root, capped, err := disk(ctx, rt)
		switch {
		case err != nil:
			report(checkProblem, "disk", err.Error(), "free space on "+root+" (docker system df shows what Docker uses)")
		case root == "":
			report(checkWarning, "disk", "Docker's data folder is not visible here, free space is unknown", "check it where Docker runs")
		default:
			report(checkOK, "disk", "enough free space on "+root, "")
		}
		switch {
		case capped:
			report(checkOK, "logs", "Guino caps the size of container logs", "")
		case logDriver == "local" || logDriver == "journald" || logDriver == "none":
			report(checkOK, "logs", "the "+logDriver+" log driver limits them itself", "")
		default:
			report(checkWarning, "logs", fmt.Sprintf("no size cap from Guino with log driver %q", logDriver),
				"use the json-file or local log driver in Docker")
		}
	}

	checkNetwork(ctx, rt, cfg, quiet, up, report)

	if name := cfg.Runtime.OCIRuntime; name != "" {
		switch {
		case !up:
			needsDocker("runtime")
		case slices.Contains(runtimes, name):
			report(checkOK, "runtime", "Docker knows "+name, "")
		default:
			report(checkProblem, "runtime", "Docker has no runtime "+name,
				"register it in Docker's daemon.json and restart Docker, or unset runtime.oci_runtime")
		}
	}

	switch err := store.Check(cfg.Store.Path); {
	case errors.Is(err, store.ErrLocked):
		report(checkWarning, "store", cfg.Store.Path+" is open in another guino",
			"stop that guino serve or guino mcp before you start one on this store")
	case err != nil:
		report(checkProblem, "store", err.Error(), "fix the file or its permissions, or set store.path")
	default:
		report(checkOK, "store", cfg.Store.Path+" can be opened", "")
	}
	return problems
}

// checkNetwork runs the guards of `guino serve`. The bind guard asks Docker
// where it runs, so without Docker only the others are run.
func checkNetwork(ctx context.Context, rt *docker.DockerRuntime, cfg *config.Config, quiet *slog.Logger, up bool, report func(level, name, text, next string)) {
	refusals = io.Discard
	defer func() { refusals = nil }()

	mode := cfg.Runtime.DefaultNetworkMode
	if mode == "" {
		mode = string(runtime.NetworkModeInternal)
	}
	where := fmt.Sprintf("mode %s, listen %s:%d", mode, cfg.Server.Host, cfg.Server.Port)
	var err error
	if rt != nil {
		err = applyNetworkGuards(ctx, rt, cfg, quiet, up)
	}
	switch {
	case err != nil:
		report(checkProblem, "network", where+": "+err.Error(),
			"change runtime.default_network_mode, auth or server.host (guino serve prints every way out)")
	case !up:
		report(checkWarning, "network", where+": the listen address is not checked, Docker does not answer", "fix the docker line first")
	default:
		report(checkOK, "network", where+" is accepted", "")
	}
}
