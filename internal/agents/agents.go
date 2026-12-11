package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gschlager/silo/internal/color"
	"github.com/gschlager/silo/internal/config"
	"github.com/gschlager/silo/internal/incus"
	incuscli "github.com/lxc/incus/v7/client"
)

// modeDir returns the host-side shared directory for an already-validated agent mode.
// e.g. ~/.config/silo/agents/claude/oauth/
func modeDir(agent, mode string) string {
	return filepath.Join(config.GlobalConfigDir(), "agents", agent, mode)
}

// EnsureModeDir creates the mode directory if it doesn't exist, plus the
// source of each link rule that's missing there, so the symlinks in the
// container never point to nothing. It deliberately does NOT copy anything
// from the host: silo's isolation guarantee is that host agent config and
// credentials never enter a container. The agent logs in on first launch and
// that login state persists in the mode dir, shared across all containers
// using the mode. Existing files are left alone.
func EnsureModeDir(agent, mode string, links []config.LinkRule) error {
	if err := config.ValidateAgentModePath(agent, mode); err != nil {
		return err
	}
	modeDir := modeDir(agent, mode)

	if err := os.MkdirAll(modeDir, 0700); err != nil {
		return fmt.Errorf("creating mode dir for %s/%s: %w", agent, mode, err)
	}

	// Write a README so the directory doesn't look empty (hidden files).
	if entries, err := os.ReadDir(modeDir); err == nil && len(entries) == 0 {
		writeREADME(modeDir, agent, mode)
	}

	for _, link := range links {
		if err := ensureLinkSource(modeDir, link.Source); err != nil {
			return fmt.Errorf("preparing %s for %s/%s: %w", link.Source, agent, mode, err)
		}
	}
	return nil
}

// SetupAgentDirs mounts agent mode directories into the container and creates
// symlinks from where agents expect their config files.
func SetupAgentDirs(ctx context.Context, server incuscli.InstanceServer, container, containerName string, agents map[string]config.MergedAgentConfig) error {
	userHome := "/home/dev"

	for name, agent := range agents {
		if !agent.Enabled || len(agent.Links) == 0 {
			continue
		}
		if err := EnsureModeDir(name, agent.Mode, agent.Links); err != nil {
			return err
		}
		modeDir := modeDir(name, agent.Mode)

		// Mount the entire mode dir at /var/lib/silo/<agent>/. Persistent
		// rootfs path — /run is a tmpfs that systemd remounts during boot,
		// which shadows any bind mounts attached underneath it.
		mountPath := fmt.Sprintf("/var/lib/silo/%s", name)
		deviceName := fmt.Sprintf("agent-%s", name)
		if err := incus.AddDiskDevice(ctx, server, container, deviceName, modeDir, mountPath, false); err != nil {
			return fmt.Errorf("mounting mode dir for %q: %w", name, err)
		}

		// Create symlinks inside the container for each link rule.
		for _, link := range agent.Links {
			target := link.ResolveTarget(userHome)
			symlinkSrc := fmt.Sprintf("%s/%s", mountPath, link.Source)

			// Remove trailing slash for symlink creation.
			target = strings.TrimRight(target, "/")
			symlinkSrc = strings.TrimRight(symlinkSrc, "/")

			// Ensure parent dir exists, remove any existing file/dir, create symlink.
			parentDir := filepath.Dir(target)
			incus.Exec(ctx, server, container, incus.ExecOpts{}, []string{
				"sh", "-c", fmt.Sprintf("mkdir -p %s && rm -rf %s && ln -sf %s %s",
					parentDir, target, symlinkSrc, target),
			})
			// Fix symlink ownership.
			incus.Exec(ctx, server, container, incus.ExecOpts{}, []string{
				"chown", "-h", "1000:1000", target,
			})
		}
	}
	return nil
}

// ensureLinkSource creates a link's source in the mode dir when it's missing,
// so the symlink in the container doesn't point to nothing. A fresh mode dir
// is empty (nothing is copied from the host), and an agent can't create its
// config dir through a dangling symlink. A source ending in "/" is a
// directory, anything else a file; a .json file starts as "{}" so the agent
// can parse it.
func ensureLinkSource(modeDir, source string) error {
	rel := strings.TrimRight(source, "/")
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("link source %q must be a relative path inside the mode dir", source)
	}
	path := filepath.Join(modeDir, rel)
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if strings.HasSuffix(source, "/") {
		return os.MkdirAll(path, 0700)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	content := ""
	if filepath.Ext(path) == ".json" {
		content = "{}\n"
	}
	return os.WriteFile(path, []byte(content), 0600)
}

// InstallAgents runs deps and install commands for each enabled agent.
func InstallAgents(ctx context.Context, server incuscli.InstanceServer, container, username, shell string, agents map[string]config.MergedAgentConfig) error {
	rootOpts := incus.ExecOpts{}
	userOpts := incus.UserOpts("/home/"+username, "/home/"+username)
	for name, agent := range agents {
		if !agent.Enabled || agent.Install == "" {
			continue
		}
		if len(agent.Deps) > 0 {
			color.Status("Installing %s dependencies...", name)
			for _, dep := range agent.Deps {
				if err := execCmd(ctx, server, container, rootOpts, []string{"sh", "-c", dep}); err != nil {
					color.Warn("could not install deps for %s: %v", name, err)
				}
			}
		}
		color.Status("Installing %s...", name)
		if err := execCmd(ctx, server, container, userOpts, []string{"/bin/" + shell, "-lc", agent.Install}); err != nil {
			color.Warn("could not install %s: %v", name, err)
		}
	}
	return nil
}

// CleanupContainerDirs removes the host-side per-container data directory.
//
// Unless purge is set, it preserves the mode selection (mode.yml). The mode is a
// deliberate auth choice (e.g. bedrock vs the default) that must survive a
// recreate — otherwise `silo rm` followed by `silo up` would silently drop the
// agent back to the config default, changing where it authenticates and bills.
// Everything else under the dir (e.g. the effective-shell marker) describes the
// now-deleted container and is always discarded. purge wipes the whole dir,
// mode.yml included, for a full reset.
func CleanupContainerDirs(containerName string, purge bool) error {
	containerBase := filepath.Join(config.GlobalConfigDir(), "containers", containerName)
	if purge {
		return os.RemoveAll(containerBase)
	}
	entries, err := os.ReadDir(containerBase)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	keep := filepath.Base(config.ModeStatePath(containerName))
	for _, e := range entries {
		if e.Name() == keep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(containerBase, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func execCmd(ctx context.Context, server incuscli.InstanceServer, container string, opts incus.ExecOpts, command []string) error {
	color.Command(command[len(command)-1])
	return incus.ExecStreaming(ctx, server, container, opts, command, color.DetailOut(), color.DetailErr())
}

func writeREADME(modeDir, agent, mode string) {
	content := fmt.Sprintf(`This directory contains %s configuration for the %q authentication mode.
It is shared across all silo containers using this mode.

Files here are mounted into containers at /var/lib/silo/%s/ and symlinked
into the home directory. Changes made by the agent inside any container
are immediately visible to all containers sharing this mode.
`, agent, mode, agent)
	os.WriteFile(filepath.Join(modeDir, "README"), []byte(content), 0644)
}
