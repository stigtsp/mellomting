package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"mellomting/internal/config"
	"mellomting/internal/connector"
	"mellomting/internal/logging"
)

// connectorCmd runs `mellomting connector check`. The connector itself runs inside
// serve, from the configuration's attach section (PLAN §104).
//
// Exit codes: 0 ok, 1 failure, 2 usage error.
func connectorCmd(args []string) int {
	if groupHelp(args, "connector", "  check      Check the attach section's key with the edge and probe its backends") {
		return 0
	}
	if len(args) > 0 && args[0] == "check" {
		return connectorCheckCmd(args[1:])
	}
	fmt.Fprintln(os.Stderr, "mellomting: connector: the connector runs in serve, from the attach section of the configuration;\n"+
		"create one with: mellomting init --edge URL")
	return 2
}

// connectorCheckCmd runs `mellomting connector check`: is the key accepted, and do
// the local servers answer? Nothing is attached.
func connectorCheckCmd(args []string) int {
	fs := commandFlags("connector check", "Check the attach section's connector key with the edge (without attaching)\n"+
		"and probe its local backends. Exit status 0 when the edge accepts the key.")
	var configPath string
	addConfigFlags(fs, &configPath, configDirFlagHelp, configFlagHelp)
	if err := parseCommandFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: connector check: unexpected arguments %q\n", fs.Args())
		return 2
	}
	resolved, _, err := ResolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: connector check: %v\n", err)
		return 1
	}
	cfg, err := config.Load(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: connector check: invalid configuration: %v\n", err)
		return 1
	}
	if cfg.Attach == nil {
		fmt.Fprintln(os.Stderr, "mellomting: connector check: the configuration has no attach section")
		return 1
	}
	log, _ := logging.New(io.Discard, "error", "text")
	opts, err := attachOptions(cfg.Attach, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: connector check: %v\n", err)
		return 1
	}
	return checkAttach(opts, "connector check")
}

// checkAttach reports whether each local server answers yet (one still
// loading is fine: the connector waits for it), then checks the key with the
// edge.
func checkAttach(opts []connector.Options, cmd string) int {
	for _, o := range opts {
		if ids, err := connector.ProbeBackend(context.Background(), o); err == nil {
			fmt.Fprintf(os.Stdout, "backend %s: %s\n", o.Backend.Redacted(), strings.Join(ids, ", "))
		} else {
			fmt.Fprintf(os.Stdout, "backend %s: not answering yet (%v); the connector will wait for it\n", o.Backend.Redacted(), err)
		}
	}
	if err := connector.CheckEdge(context.Background(), opts[0]); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: %s: %v\n", cmd, err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "connector key accepted by %s\n", opts[0].Edge.Redacted())
	return 0
}
