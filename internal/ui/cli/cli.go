// Package cli implements the switchyard command line: subcommands, global flags, and output
// formatting.
package cli

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/logging"
)

// Exit codes.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
	exitPartial = 3
)

// usageError marks an error caused by invalid arguments or flags.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

type globalOptions struct {
	logLevel string
}

// Main runs the command line with the process arguments and exits.
func Main() {
	name := filepath.Base(os.Args[0])
	os.Exit(Run(name, os.Args[1:], os.Stdout, os.Stderr))
}

// Run runs the command line as program name with args (excluding the program name) and
// returns the exit code.
func Run(name string, args []string, stdout, stderr io.Writer) int {
	cmd := newRootCmd(name, stderr)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	err := cmd.Execute()
	if err == nil {
		return exitOK
	}
	fmt.Fprintf(stderr, "%s: %v\n", name, err)
	if errors.As(err, new(usageError)) {
		fmt.Fprintf(stderr, "Run '%s --help' for usage.\n", name)
		return exitUsage
	}
	return exitFailure
}

func newRootCmd(name string, logOut io.Writer) *cobra.Command {
	var opts globalOptions
	cmd := &cobra.Command{
		Use:           name,
		Short:         "Multi-backend file manager",
		Long:          name + " is a multi-backend file manager.",
		Version:       version(),
		SilenceErrors: true,
		SilenceUsage:  true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageError{fmt.Errorf("unknown command %q", args[0])}
			}
			return nil
		},
		PersistentPreRunE: func(*cobra.Command, []string) error {
			level, err := logging.ParseLevel(opts.logLevel)
			if err != nil {
				return usageError{err}
			}
			slog.SetDefault(logging.New(logOut, level))
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The TUI is not built yet.
			return cmd.Help()
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	cmd.PersistentFlags().StringVar(&opts.logLevel, "log-level", "warn",
		"log level: debug, info, warn, or error")
	return cmd
}

// version reports the module version stamped by the go command, or "(devel)".
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
