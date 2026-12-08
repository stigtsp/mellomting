package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// plural renders a count with its noun, so output reads "1 model" and
// "2 models" rather than "1 model(s)".
func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

const (
	configDirFlagHelp = "configuration `DIR`, holding config.yaml and the key files (default: /etc/mellomting as root;\notherwise that or ~/.config/mellomting, whichever has a config.yaml)"
	configFlagHelp    = "configuration file `PATH`, for one outside a configuration directory"
)

// addConfigFlags registers --config-dir and --config, which both set
// *path to the configuration file: config.yaml in the directory, or the
// file named. One command may be given only one of them.
func addConfigFlags(fs *flag.FlagSet, path *string, dirHelp, fileHelp string) {
	var given string
	once := func(name string) error {
		if given != "" && given != name {
			return fmt.Errorf("--config-dir and --config exclude each other")
		}
		given = name
		return nil
	}
	fs.Func("config-dir", dirHelp, func(v string) error {
		if err := once("config-dir"); err != nil {
			return err
		}
		if v == "" {
			return fmt.Errorf("empty directory")
		}
		*path = filepath.Join(v, "config.yaml")
		return nil
	})
	fs.Func("config", fileHelp, func(v string) error {
		if err := once("config"); err != nil {
			return err
		}
		*path = v
		return nil
	})
}

// commandFlags keeps command help consistent with the documented long flags.
func commandFlags(name, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet("mellomting "+name, flag.ContinueOnError)
	fs.Usage = func() {
		w := fs.Output()
		fmt.Fprintf(w, "Usage: %s [flags]\n\n%s\n\nFlags:\n", fs.Name(), summary)
		fs.VisitAll(func(f *flag.Flag) {
			if f.Usage == "" { // Deprecated aliases stay out of command help.
				return
			}
			value, description := flag.UnquoteUsage(f)
			label := "--" + f.Name
			if value != "" {
				label += " " + value
			}
			fmt.Fprintf(w, "  %-28s %s", label, description)
			if f.DefValue != "" && f.DefValue != "0" && f.DefValue != "false" {
				fmt.Fprintf(w, " (default %s)", f.DefValue)
			}
			fmt.Fprintln(w)
		})
	}
	return fs
}

// Help is successful stdout output; malformed arguments remain stderr errors.
func parseCommandFlags(fs *flag.FlagSet, args []string) error {
	var out bytes.Buffer
	fs.SetOutput(&out)
	err := fs.Parse(args)
	var w io.Writer = os.Stderr
	if err == flag.ErrHelp {
		w = os.Stdout
	}
	fmt.Fprint(w, out.String())
	return err
}

func flagExitCode(err error) int {
	if err == flag.ErrHelp {
		return 0
	}
	return 2
}

func groupHelp(args []string, name, commands string) bool {
	if len(args) != 1 || (args[0] != "--help" && args[0] != "-h") {
		return false
	}
	fmt.Fprintf(os.Stdout, "Usage: mellomting %s <command> [flags]\n\n%s\n\nRun 'mellomting %s <command> --help' for details.\n",
		name, commands, name)
	return true
}
