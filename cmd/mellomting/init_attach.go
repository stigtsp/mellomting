package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/logging"
	"mellomting/internal/securefile"
	"mellomting/internal/systemd"
	"mellomting/internal/topview/term"
)

// File names `init --edge` writes beside the configuration.
const (
	attachKeyName        = "connector.key"
	attachBackendKeyName = "backend.key"
	attachCAName         = "edge-ca.pem"
)

// initAttach are the inputs of `mellomting init --edge`.
type initAttach struct {
	configPath     string
	user           bool // init --user: configPath is per-user, its directory created by init
	keyStdin       bool
	edge           string
	servers        []string
	caFile         string
	backendKeyFile string
	insecureEdge   bool
	sandbox        initSandbox
	sandboxMode    string
	dryRun         bool
	unitInstalled  bool
}

// initAttachCmd checks the flags that make no sense with --edge and the
// sandbox, then runs runInitAttach.
func initAttachCmd(a initAttach, listenSet, sandboxSet bool) int {
	if listenSet {
		fmt.Fprintln(os.Stderr, "mellomting: init: --listen and --edge exclude each other: a daemon that attaches serves no clients")
		return 2
	}
	if len(a.servers) == 0 {
		a.servers = []string{defaultAttachServer}
	}
	for _, s := range a.servers {
		if name, _, ok := strings.Cut(s, "="); ok && initServerNameLike.MatchString(name) {
			fmt.Fprintln(os.Stderr, "mellomting: init: with --edge, --backend takes a URL without a name")
			return 2
		}
	}
	if u, err := config.ParseEdgeURL(a.edge); err == nil && u.Scheme == "http" &&
		config.IsNonLoopbackHost(u.Hostname()) && !a.insecureEdge {
		fmt.Fprintln(os.Stderr, "mellomting: init: --edge must be https unless it is a loopback address (the connector key would travel unencrypted); use --insecure-edge to override")
		return 2
	}
	if err := a.sandbox.preflight(a.sandboxMode, sandboxSet, initSandboxCheck); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	if !a.dryRun && !initCommitSupported {
		fmt.Fprintln(os.Stderr, "mellomting: init: creating files requires Linux or macOS; use --dry-run to preview the configuration")
		return 1
	}
	return runInitAttach(a, os.Stdin)
}

// defaultAttachServer is the vLLM default address.
const defaultAttachServer = "http://127.0.0.1:8000"

// runInitAttach writes a configuration that only attaches (PLAN §104):
// the connector key, copies of the CA and backend key,
// and the attach section naming them. The key is checked with the edge
// first, and nothing is written if it is refused. The copies sit beside
// the configuration so the service account can read them wherever the
// originals were.
func runInitAttach(a initAttach, stdin *os.File) int {
	abs, err := filepath.Abs(a.configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: --config: %v\n", err)
		return 2
	}
	dir := filepath.Dir(abs)
	att := &config.Attach{
		Edge:         a.edge,
		KeyFile:      filepath.Join(dir, attachKeyName),
		Servers:      a.servers,
		InsecureEdge: a.insecureEdge,
	}
	var ca, backendKey []byte
	if a.caFile != "" {
		if ca, err = securefile.ReadPublic(a.caFile, 1<<20); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: --ca-file: %v\n", err)
			return 1
		}
		att.CAFile = filepath.Join(dir, attachCAName)
	}
	if a.backendKeyFile != "" {
		k, err := readSecret(a.backendKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: --backend-key-file: %v\n", err)
			return 1
		}
		backendKey = []byte(k + "\n")
		att.BackendKeyFile = filepath.Join(dir, attachBackendKeyName)
	}

	doc := map[string]any{"version": 1, "attach": att}
	if sb := a.sandbox.doc(a.sandboxMode); sb != nil {
		doc["security"] = map[string]any{a.sandbox.section: sb}
	}
	rendered, err := yaml.Marshal(doc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: render configuration: %v\n", err)
		return 1
	}
	if _, err := config.Parse(rendered); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 2
	}
	if a.dryRun {
		_, _ = os.Stdout.Write(rendered)
		return 0
	}

	// Before the key is read and shown to the edge, so a rerun over an
	// existing connector fails without contacting it. commitFiles checks
	// again; an unedited scaffold is replaced.
	var existing []string
	for _, p := range []string{abs, att.KeyFile, att.CAFile, att.BackendKeyFile} {
		if p == "" || !present(p) {
			continue
		}
		if data, err := os.ReadFile(p); p == abs && err == nil && systemd.IsScaffold(data) {
			continue
		}
		existing = append(existing, p)
	}
	if len(existing) > 0 {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", overwriteError(existing))
		return 1
	}

	key, err := enrollmentKey(stdin, os.Stderr, a.keyStdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: connector key: %v\n", err)
		return 2
	}
	// Check against what serve will use, with the files not yet written:
	// the originals stand in for the copies.
	probe := *att
	probe.CAFile, probe.BackendKeyFile = a.caFile, a.backendKeyFile
	log, _ := logging.New(io.Discard, "error", "text")
	opts, err := attachOptionsWithKey(&probe, key, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	if code := checkAttach(opts, "init"); code != 0 {
		fmt.Fprintln(os.Stderr, "mellomting: init: nothing written")
		return code
	}

	files := []commitFile{{path: att.KeyFile, data: []byte(key + "\n")}}
	if backendKey != nil {
		files = append(files, commitFile{path: att.BackendKeyFile, data: backendKey})
	}
	if ca != nil {
		files = append(files, commitFile{path: att.CAFile, data: ca})
	}
	files = append(files, commitFile{path: abs, data: rendered})
	// Only now that the edge has accepted the key, so a refusal leaves
	// nothing behind.
	if a.user {
		if err := ensurePrivateDir(dir); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
			return 1
		}
	}
	restore, err := setScaffoldAside(abs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	if err := commitFiles(files, nil); err != nil {
		restore(false)
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	restore(true)
	fmt.Fprint(os.Stdout, attachNextSteps(abs, a.unitInstalled, a.user, os.Geteuid() == 0, runtime.GOOS))
	return 0
}

// attachNextSteps is what init --edge prints once the files are written:
// the systemd unit where root installed one, otherwise the serve command,
// and on macOS the LaunchAgent that runs it at login, which install
// --launchd only sets up for a user, never for root. The unit serves the
// default path only, so another path is told to run serve. --config is
// left out where commands find the file without it: the system path, or
// the per-user one init chose (user).
func attachNextSteps(configPath string, unitInstalled, user, root bool, goos string) string {
	if unitInstalled && configPath == config.DefaultConfigPath {
		return fmt.Sprintf("initialized %s\nnext:\n  sudo systemctl enable --now %s\n", configPath, systemd.UnitName)
	}
	configFlag := configFlagFor(configPath)
	if user || configPath == config.DefaultConfigPath {
		configFlag = ""
	}
	s := fmt.Sprintf("initialized %s\nnext:\n  mellomting serve%s\n", configPath, configFlag)
	if !root && goos == "darwin" {
		s += fmt.Sprintf("or, to run it at login:\n  mellomting install --launchd%s\n", configFlag)
	}
	return s
}

// setScaffoldAside moves the placeholder `install --systemd` writes out
// of init's way, so init can take its place; a configuration anyone has
// edited stays for commitFiles to refuse. restore(false) puts the
// placeholder back after a failed commit, restore(true) discards it.
func setScaffoldAside(path string) (restore func(committed bool), err error) {
	restore = func(bool) {}
	data, err := os.ReadFile(path)
	if err != nil || !systemd.IsScaffold(data) {
		return restore, nil
	}
	aside := path + ".install-scaffold"
	if err := os.Rename(path, aside); err != nil {
		return restore, err
	}
	return func(committed bool) {
		if committed {
			_ = os.Remove(aside)
		} else {
			_ = os.Rename(aside, path)
		}
	}, nil
}

const maxEnrollmentInput = 4096

func enrollmentKey(in, out *os.File, keyStdin bool) (string, error) {
	var data []byte
	var err error
	if term.IsTerminal(in) {
		err = term.WithRawInput(in, out, func() error {
			if _, err := fmt.Fprint(out, "Connector key: "); err != nil {
				return err
			}
			defer fmt.Fprint(out, "\r\n")
			data, err = readMaskedLine(in, out)
			return err
		})
	} else if keyStdin {
		data, err = io.ReadAll(io.LimitReader(in, maxEnrollmentInput+1))
	} else {
		return "", errors.New("use --key-stdin to read from a pipe or file")
	}
	if err != nil {
		return "", err
	}
	if len(data) > maxEnrollmentInput {
		return "", errors.New("input too long")
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", errors.New("empty key")
	}
	if _, err := auth.Parse(key); err != nil {
		return "", errors.New("not a Mellomting key")
	}
	return key, nil
}

func readMaskedLine(in io.Reader, out io.Writer) ([]byte, error) {
	var data []byte
	var ch [1]byte
	for {
		if _, err := io.ReadFull(in, ch[:]); err != nil {
			return nil, err
		}
		switch ch[0] {
		case '\r', '\n':
			return data, nil
		case 3, 4:
			return nil, errors.New("entry cancelled")
		case 8, 127:
			if len(data) > 0 && len(data) <= maxEnrollmentInput {
				data = data[:len(data)-1]
				if _, err := io.WriteString(out, "\b \b"); err != nil {
					return nil, err
				}
			}
		default:
			// Drain an oversized paste through Enter before returning to the shell.
			if len(data) <= maxEnrollmentInput {
				data = append(data, ch[0])
				if _, err := io.WriteString(out, "*"); err != nil {
					return nil, err
				}
			}
		}
	}
}
