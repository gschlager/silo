package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/gschlager/silo/internal/incus"
	"github.com/spf13/cobra"
)

var (
	statusLabel   = lipgloss.NewStyle().Bold(true).Width(12)
	statusSection = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3")) // yellow
	statusGreen   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	statusRed     = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	statusDim     = lipgloss.NewStyle().Faint(true)
)

func newStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show container state, config, and running daemons",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			cfg, err := loadConfig()
			if err != nil {
				return err
			}

			server, err := incus.Connect()
			if err != nil {
				return err
			}

			name := cfg.ContainerName
			exists := incus.Exists(server, name)
			running := exists && incus.IsRunning(server, name)

			var states map[string]string
			if running {
				states = daemonStates(ctx, server, cfg, sortedDaemonNames(cfg))
			}

			if asJSON {
				return writeStatusJSON(os.Stdout, cfg, exists, running, states, proxyInfo())
			}

			// Container info — always shown.
			containerStatus := statusDim.Render("not created")
			if exists {
				containerStatus = statusRed.Render("Stopped")
				if running {
					containerStatus = statusGreen.Render("Running")
				}
			}
			fmt.Printf("%s %s\n", statusLabel.Render("Container:"), name)
			fmt.Printf("%s %s\n", statusLabel.Render("Status:"), containerStatus)
			fmt.Printf("%s %s\n", statusLabel.Render("Image:"), cfg.Image)
			fmt.Printf("%s %s\n", statusLabel.Render("User:"), cfg.User)
			fmt.Printf("%s %s\n", statusLabel.Render("Shell:"), cfg.Shell)
			fmt.Printf("%s %s\n", statusLabel.Render("Project:"), cfg.ProjectDir)

			// Runtime info (only when running).
			if running {
				if inst, err := incus.GetInstance(server, name); err == nil {
					if state, err := incus.GetInstanceState(server, name); err == nil {
						if state.Memory.Usage > 0 {
							fmt.Printf("%s %s\n", statusLabel.Render("Memory:"), formatBytes(state.Memory.Usage))
						}

						if eth0, ok := state.Network["eth0"]; ok {
							for _, addr := range eth0.Addresses {
								if addr.Family == "inet" && addr.Scope == "global" {
									fmt.Printf("%s %s\n", statusLabel.Render("IP:"), addr.Address)
									break
								}
							}
						}

						if state.Pid > 0 && !inst.LastUsedAt.IsZero() {
							uptime := time.Since(inst.LastUsedAt).Truncate(time.Second)
							fmt.Printf("%s %s\n", statusLabel.Render("Uptime:"), formatDuration(uptime))
						}
					}
				}
			}

			// Snapshots.
			if exists {
				if count := incus.SnapshotCount(server, name); count > 0 {
					fmt.Printf("%s %d\n", statusLabel.Render("Snapshots:"), count)
				}
			}

			// Port mappings — from config.
			if len(cfg.Ports) > 0 {
				fmt.Printf("\n%s\n", statusSection.Render("Ports"))
				proxy := proxyInfo()
				for _, p := range cfg.Ports {
					label := p.Name
					if p.Daemon != "" && p.Daemon != p.Name {
						if label != "" {
							label += ", "
						}
						label += "daemon " + p.Daemon
					}
					suffix := ""
					if label != "" {
						suffix = "  (" + label + ")"
					}
					if cp, ok := p.ContainerPort(); ok && p.HTTP && proxy != nil {
						if host, ok := routeHost(cfg, cp, proxy); ok {
							if u := proxy.URL(host, true); u != "" {
								suffix += "  " + u
							} else if u := proxy.URL(host, false); u != "" {
								suffix += "  " + u
							}
						}
					}
					parts := strings.SplitN(p.Spec, ":", 2)
					if len(parts) == 2 {
						fmt.Printf("  container:%s → localhost:%s%s\n", parts[0], parts[1], suffix)
					} else if p.HTTP {
						fmt.Printf("  container:%s%s\n", p.Spec, suffix)
					} else {
						fmt.Printf("  %s%s\n", p.Spec, suffix)
					}
				}
			}

			// Agents — from config.
			if len(cfg.Agents) > 0 {
				fmt.Printf("\n%s\n", statusSection.Render("Agents"))
				for _, agentName := range cfg.AgentOrder {
					agent, ok := cfg.Agents[agentName]
					if !ok {
						continue
					}
					mode := statusDim.Render(agent.Mode)
					state := statusGreen.Render("enabled")
					if !agent.Enabled {
						state = statusRed.Render("disabled")
					}
					fmt.Printf("  %-16s %s  %s\n", agentName, state, mode)
					if keys := agent.ModeEnvKeys(); len(keys) > 0 {
						fmt.Printf("  %-16s %s\n", "", statusDim.Render("env: "+strings.Join(keys, ", ")))
					}
				}
			}

			// Daemons — from config, with live status when running.
			if len(cfg.Daemons) > 0 {
				fmt.Printf("\n%s\n", statusSection.Render("Daemons"))
				for _, daemon := range sortedDaemonNames(cfg) {
					dcfg := cfg.Daemons[daemon]
					state := statusDim.Render("stopped")
					if running {
						switch states[daemon] {
						case "running":
							state = statusGreen.Render("running")
						case "failed":
							state = statusRed.Render("failed")
						}
					} else if exists {
						state = statusDim.Render("container stopped")
					}
					extra := ""
					if !dcfg.Autostart {
						extra = statusDim.Render("  (manual)")
					}
					fmt.Printf("  %-16s %s%s\n", daemon, state, extra)
				}
			}

			// Mounts — from config.
			if len(cfg.Mounts) > 0 {
				fmt.Printf("\n%s\n", statusSection.Render("Mounts"))
				for _, m := range cfg.Mounts {
					fmt.Printf("  %s\n", m)
				}
			}

			// Environment variables — from config (names only, values may be secrets).
			if len(cfg.Env) > 0 {
				fmt.Printf("\n%s\n", statusSection.Render("Environment"))
				for _, k := range sortedKeys(cfg.Env) {
					fmt.Printf("  %s\n", k)
				}
			}

			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print container, daemon and port state as JSON")
	return cmd
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Use simple sort since maps package may not have sorted keys helper.
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[i] > keys[j] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	return keys
}

func formatBytes(b int64) string {
	const (
		mib = 1024 * 1024
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.0f MiB", float64(b)/float64(mib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}
