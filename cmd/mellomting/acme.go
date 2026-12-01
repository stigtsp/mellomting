package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/config"
	"mellomting/internal/topview/term"
)

// maxACMEReply bounds an /acme reply: at most config.MaxACMEDomains
// domains, each with an error capped by the manager.
const maxACMEReply = 64 << 10

// acmeCmd runs `mellomting acme retry [domain]`.
//
// Exit codes: 0 ok, 1 the daemon could not be reached or refused, 2 usage
// error.
func acmeCmd(args []string) int {
	if groupHelp(args, "acme", "  retry  Ask the daemon to retry certificate issuance now") {
		return 0
	}
	sub, rest := subcommand(args, "")
	if sub == "" {
		fmt.Fprintln(os.Stderr, "Usage: mellomting acme retry [flags] [DOMAIN]")
		return 2
	}
	if sub != "retry" {
		fmt.Fprintf(os.Stderr, "mellomting: unknown acme subcommand %q (want retry)\n", sub)
		return 2
	}
	fs := commandFlags("acme retry", "Ask the running daemon to clear the failure backoff of DOMAIN, or of every\nconfigured domain, and try issuance again now. The order ceilings and the\nCA's Retry-After still apply. Arguments: [DOMAIN]")
	var configPath string
	addConfigFlags(fs, &configPath, configDirFlagHelp, configFlagHelp)
	if err := parseCommandFlags(fs, rest); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintf(os.Stderr, "mellomting: acme retry: unexpected arguments %q\n", fs.Args()[1:])
		return 2
	}
	resolved, _, err := ResolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: acme retry: %v\n", err)
		return 1
	}
	cfg, err := config.Load(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: acme retry: %v\n", err)
		return 1
	}
	if !config.ACMEConfigured(cfg.Server.TLS) {
		fmt.Fprintln(os.Stderr, "mellomting: acme retry: this configuration has no server.tls.acme")
		return 1
	}
	sock := cfg.AdminSocketPath()
	if sock == "" {
		fmt.Fprintln(os.Stderr, "mellomting: acme retry: server.admin_socket is disabled in this configuration; set it to a path and restart Mellomting")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return acmeRetry(ctx, unixClient(sock), fs.Arg(0), os.Stdout, os.Stderr)
}

// acmeRetry posts the retry to the admin socket and prints the daemon's
// answer.
func acmeRetry(ctx context.Context, client *http.Client, domain string, out, errw io.Writer) int {
	form := url.Values{}
	if domain != "" {
		form.Set("domain", domain)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://admin/acme/retry", strings.NewReader(form.Encode()))
	if err != nil {
		fmt.Fprintf(errw, "mellomting: acme retry: %v\n", err)
		return 1
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(errw, "mellomting: acme retry: %v\n", adminReachError(err))
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxACMEReply))
	switch resp.StatusCode {
	case http.StatusOK:
		fmt.Fprint(out, sanitizeLines(string(body)))
		// The manager applies the retry when it next wakes, which the
		// request triggers, so this usually shows the cleared schedule.
		printACME(ctx, out, client)
		return 0
	case http.StatusNotFound:
		fmt.Fprintln(errw, "mellomting: acme retry: the daemon does not manage ACME certificates (it runs without server.tls.acme, or predates it)")
	default:
		fmt.Fprintf(errw, "mellomting: acme retry: %s\n", term.Sanitize(strings.TrimSpace(string(body))))
	}
	return 1
}

// printACME adds one line per domain from GET /acme to top's plain output.
// A daemon without ACME, or one that cannot answer, adds nothing: the
// rest of the snapshot has already said whether the daemon is reachable.
func printACME(ctx context.Context, w io.Writer, client *http.Client) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://admin/acme", nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var sts []acme.DomainStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxACMEReply)).Decode(&sts); err != nil || len(sts) == 0 {
		return
	}
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.UTC().Format("2006-01-02 15:04Z")
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CERTIFICATE\tVALID UNTIL\tRENEWS\tNEXT ATTEMPT\tLAST ERROR")
	for _, s := range sts {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", term.Sanitize(s.Domain), stamp(s.NotAfter), stamp(s.RenewAt), stamp(s.NextAttempt), orDash(term.Sanitize(s.LastError)))
	}
	_ = tw.Flush()
}

// sanitizeLines makes the daemon's answer safe for a terminal line by
// line, keeping the line breaks Sanitize would drop. The last error in it
// is CA problem text.
func sanitizeLines(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(term.Sanitize(line))
		b.WriteByte('\n')
	}
	return b.String()
}
