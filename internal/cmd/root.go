package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zw-ou/xserial/internal/hexdata"
	"github.com/zw-ou/xserial/internal/rawui"
	"github.com/zw-ou/xserial/internal/serialport"
)

const fallbackVersion = "v0.0.1"

var buildVersion string

const asciiPrefix = `
 __  __              _       _
 \ \/ /___  ___ _ __(_) __ _| |
  \  // __|/ _ \ '__| |/ _` + "`" + ` | |
  /  \\__ \  __/ |  | | (_| | |
 /_/\_\___/\___|_|  |_|\__,_|_| %s
`

type rootDependencies struct {
	list func(all bool) ([]serialport.Info, error)
	conn func(context.Context, connOptions) error
}

func NewRootCommand() *cobra.Command {
	return newRootCommand(rootDependencies{list: serialport.List, conn: runConn})
}

func newRootCommand(deps rootDependencies) *cobra.Command {
	version := currentVersion()
	var flags connFlags
	var showVersion bool

	rootCmd := &cobra.Command{
		Use:                   "xserial [port] [flags] [baud,data-bits,parity,stop-bits]",
		DisableFlagsInUseLine: true,
		Short:                 "Cross-platform serial terminal",
		Example:               directConnExamples,
		SilenceErrors:         true,
		SilenceUsage:          true,
		Args:                  cobra.MaximumNArgs(2),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				// Let the shell complete device paths alongside subcommands.
				return nil, cobra.ShellCompDirectiveDefault
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if showVersion {
				info, ok := debug.ReadBuildInfo()
				return writeBuildInfo(cmd.OutOrStdout(), version, info, ok)
			}
			if len(args) == 0 {
				return cmd.Help()
			}
			opts, err := parseConnOptions(args, flags.logPath, flags.showTime, flags.useTUI)
			if err != nil {
				return err
			}
			opts.stateDir = flags.stateDir
			opts.hexdump = flags.hexdump
			opts.chopLongLines = flags.chopLongLines
			opts.workbench = flags.workbench
			opts.favoritesPath = flags.favoritesPath
			opts.recordPath = flags.recordPath
			if opts.prefixKey, err = rawui.ParsePrefixKey(flags.prefix); err != nil {
				return err
			}
			if flags.frameRule != "chunk" && !flags.workbench {
				return errors.New("--frame requires --workbench")
			}
			opts.framing, err = hexdata.ParseFrameConfig(flags.frameRule)
			if err != nil {
				return err
			}
			return deps.conn(cmd.Context(), opts)
		},
	}

	rootCmd.SetUsageTemplate(strings.Replace(rootCmd.UsageTemplate(),
		"{{if .HasAvailableSubCommands}}\n  {{.CommandPath}} [command]",
		"{{if and .HasParent .HasAvailableSubCommands}}\n  {{.CommandPath}} [command]", 1))
	rootCmd.SetHelpTemplate(fmt.Sprintf(asciiPrefix, version) + "\n" + rootCmd.HelpTemplate())
	bindConnFlags(rootCmd, &flags)
	rootCmd.Flags().BoolVarP(&showVersion, "version", "v", false, "show version and build summary")
	rootCmd.AddCommand(newListCommand(deps.list))
	rootCmd.AddCommand(newVersionCommand(version))
	rootCmd.AddCommand(newReplayCommand(), newExportCommand())
	rootCmd.AddCommand(newMCPCommand())
	return rootCmd
}

func newVersionCommand(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Show version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), version)
		},
	}
}

func ExecuteContext(ctx context.Context) error {
	return NewRootCommand().ExecuteContext(ctx)
}

func currentVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	return versionFromBuildInfo(debug.ReadBuildInfo())
}

func versionFromBuildInfo(info *debug.BuildInfo, ok bool) string {
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return fallbackVersion
	}
	return info.Main.Version
}

func writeBuildInfo(w io.Writer, version string, info *debug.BuildInfo, ok bool) error {
	if !ok {
		return errors.New("Go build information is unavailable")
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	var output strings.Builder
	fields := []struct{ label, value string }{
		{"Version", version},
		{"Go", info.GoVersion},
		{"Platform", strings.Trim(strings.Join([]string{settings["GOOS"], settings["GOARCH"]}, "/"), "/")},
		{"Commit", settings["vcs.revision"]},
		{"Commit time", settings["vcs.time"]},
		{"Modified", settings["vcs.modified"]},
	}
	for _, field := range fields {
		if field.value != "" {
			fmt.Fprintf(&output, "%-12s %s\n", field.label+":", field.value)
		}
	}
	_, err := io.WriteString(w, output.String())
	return err
}
