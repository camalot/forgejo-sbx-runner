// Package cli wires the cobra command tree and viper configuration. Keep it thin:
// commands parse flags and delegate to the internal packages.
package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/camalot/forgejo-sbx-runner/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	appName   = "sbx-runner"
	envPrefix = "SBX_RUNNER"
)

// Set at build time via -ldflags (see .goreleaser.yaml).
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Execute runs the root command.
func Execute() error {
	return newRootCommand().Execute()
}

// app carries state shared between the root command and its subcommands.
type app struct {
	// cfg is the decoded configuration. It is set by the root command's
	// PersistentPreRunE, so subcommands can read it from RunE.
	cfg config.Config
}

func newRootCommand() *cobra.Command {
	v := viper.New()
	var cfgFile string
	a := &app{}

	cmd := &cobra.Command{
		Use:           appName,
		Short:         "Run Forgejo Actions jobs inside disposable Windows Sandboxes",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := loadConfig(v, cfgFile); err != nil {
				return err
			}
			cfg, err := config.Decode(v)
			if err != nil {
				return err
			}
			a.cfg = cfg
			return nil
		},
	}

	cmd.PersistentFlags().StringVar(&cfgFile, "config", "", "path to the config file (default: ./sbx-runner.yml or <user config dir>/sbx-runner/sbx-runner.yml)")
	cmd.PersistentFlags().String("log-level", "info", "log level: debug, info, warn, error")
	cobra.CheckErr(v.BindPFlag("log-level", cmd.PersistentFlags().Lookup("log-level")))

	cmd.AddCommand(newConfigCommand())
	cmd.AddCommand(newRegisterCommand(a))
	cmd.AddCommand(newProvisionToolsCommand(a))
	cmd.AddCommand(newVersionCommand())
	return cmd
}

// loadConfig reads the config file (if any) and binds SBX_RUNNER_* environment variables.
// Precedence: flag > environment > config file > default.
func loadConfig(v *viper.Viper, cfgFile string) error {
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	if cfgFile != "" {
		v.SetConfigFile(cfgFile)
	} else {
		v.SetConfigName(appName)
		v.SetConfigType("yaml")
		v.AddConfigPath(".")
		if dir, err := os.UserConfigDir(); err == nil {
			v.AddConfigPath(filepath.Join(dir, appName))
		}
	}

	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if cfgFile == "" && errors.As(err, &notFound) {
			return nil // no config file is fine; defaults/env/flags apply
		}
		return fmt.Errorf("read config: %w", err)
	}
	return nil
}
