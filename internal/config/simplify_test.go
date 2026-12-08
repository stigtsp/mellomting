package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const simpleModels = "backends:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {backends: [a]}\n"

func parseServer(t *testing.T, server string) (*Config, error) {
	t.Helper()
	return Parse([]byte("version: 1\nserver:\n" + server + simpleModels))
}

func TestListenOneLine(t *testing.T) {
	for in, want := range map[string]Listen{
		`"127.0.0.1:8080"`:                       {Network: "tcp", Address: "127.0.0.1:8080"},
		`"[::1]:8080"`:                           {Network: "tcp", Address: "[::1]:8080"},
		`/run/mellomting/api.sock`:               {Network: "unix", Address: "/run/mellomting/api.sock", Mode: DefaultUnixSocketMode},
		`{network: tcp, address: "127.0.0.1:9"}`: {Network: "tcp", Address: "127.0.0.1:9"},
	} {
		cfg, err := parseServer(t, "  listen: "+in+"\n")
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if cfg.Server.Listen != want {
			t.Errorf("%s: listen = %+v, want %+v", in, cfg.Server.Listen, want)
		}
	}
	for in, want := range map[string]string{
		`run/api.sock`:                          "host:port or an absolute socket path",
		`8080`:                                  "host:port or an absolute socket path",
		`{network: tcp, adress: "127.0.0.1:9"}`: "adress",
		`[a, b]`:                                "server.listen",
		`{network: unix, address: /run/x.sock, mode: "0600", extra: 1}`: "extra",
	} {
		if _, err := parseServer(t, "  listen: "+in+"\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one naming %q", in, err, want)
		}
	}
}

func TestACMETrueOrStrictMapping(t *testing.T) {
	const l = "  listen: \":443\"\n  hosts: [llm.example.net]\n"
	cfg, err := parseServer(t, l+"  tls:\n    acme: true\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.TLS.ACME == nil || cfg.Server.TLS.ACME.DirectoryURL != DefaultACMEDirectory {
		t.Fatalf("acme: true = %+v, want every default", cfg.Server.TLS.ACME)
	}
	cfg, err = parseServer(t, l+"  tls:\n    acme:\n      email: ops@example.net\n")
	if err != nil || cfg.Server.TLS.ACME.Email != "ops@example.net" {
		t.Fatalf("mapping: %+v, %v", cfg.Server.TLS.ACME, err)
	}
	for name, tc := range map[string]struct{ tls, want string }{
		"false":            {"    acme: false\n", "omit it to disable"},
		"string true":      {"    acme: \"true\"\n", "must be true or a mapping"},
		"typo":             {"    acme:\n      emial: ops@example.net\n", "emial"},
		"typo in eab":      {"    acme:\n      eab:\n        key_id: k\n        mac_key_file: /k\n        extra: 1\n", "extra"},
		"typo beside acme": {"    acme: true\n    cert_fiel: /c\n", "cert_fiel"},
	} {
		if _, err := parseServer(t, l+"  tls:\n"+tc.tls); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, tc.want)
		}
	}
	// A null acme is no ACME, and then hosts has nothing to serve.
	if _, err := parseServer(t, l+"  tls:\n    acme:\n"); err == nil || !strings.Contains(err.Error(), "server.hosts: only used with server.tls") {
		t.Fatalf("null acme: err = %v", err)
	}
}

func TestHostsNeedTLS(t *testing.T) {
	for name, server := range map[string]string{
		"plaintext tcp": "  listen: \"127.0.0.1:8080\"\n  hosts: [a.example.net]\n",
		"unix":          "  listen: /run/mellomting/api.sock\n  hosts: [a.example.net]\n",
	} {
		if _, err := parseServer(t, server); err == nil || !strings.Contains(err.Error(), "server.hosts") {
			t.Errorf("%s: err = %v, want hosts refused", name, err)
		}
	}
	if _, err := parseServer(t, "  listen: \":443\"\n  tls:\n    acme: true\n"); err == nil || !strings.Contains(err.Error(), "server.hosts: required") {
		t.Fatalf("acme without hosts: err = %v", err)
	}
	cfg, err := parseServer(t, "  listen: \":443\"\n  hosts: [a.example.net]\n  tls:\n    cert_file: /etc/c.pem\n    key_file: /etc/k.pem\n")
	if err != nil || len(cfg.Server.Hosts) != 1 {
		t.Fatalf("hosts with a static certificate: %v", err)
	}
}

// The users file and pepper default to the configuration's directory:
// /etc/mellomting for the system one, the XDG directory for a user's.
func TestAuthDefaultsToConfigDir(t *testing.T) {
	cfg, err := parseServer(t, "  listen: /run/mellomting/api.sock\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.UsersFile != DefaultUsersFile || cfg.Auth.PepperFile != DefaultPepperFile {
		t.Fatalf("Parse auth = %+v, want the system paths", cfg.Auth)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("version: 1\nserver:\n  listen: /run/mellomting/api.sock\n"+simpleModels), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.UsersFile != filepath.Join(dir, "users.yaml") || cfg.Auth.PepperFile != filepath.Join(dir, "auth.pepper") {
		t.Fatalf("Load auth = %+v, want beside %s", cfg.Auth, path)
	}
	_, out, err := LoadEffective(path)
	if err != nil || !strings.Contains(string(out), filepath.Join(dir, "users.yaml")) {
		t.Fatalf("show-effective does not print the resolved users file: %v\n%s", err, out)
	}
	// Named paths win.
	named := "version: 1\nserver:\n  listen: /run/mellomting/api.sock\nauth:\n  users_file: /srv/u.yaml\n  pepper_file: /srv/p\n" + simpleModels
	if cfg, err := ParseAt([]byte(named), path); err != nil || cfg.Auth.UsersFile != "/srv/u.yaml" {
		t.Fatalf("named auth: %+v, %v", cfg, err)
	}
}

func TestWeightedStrategiesRefused(t *testing.T) {
	for _, s := range []string{"weighted-round-robin", "weighted-least-inflight"} {
		doc := "version: 1\nserver:\n  listen: /run/m.sock\nbackends:\n  a: {url: \"http://127.0.0.1:8000\"}\n  b: {url: \"http://127.0.0.1:8001\"}\nmodels:\n  m: {backends: [a, b], strategy: " + s + "}\n"
		_, err := Parse([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), "backends carry no weight") || !strings.Contains(err.Error(), strings.TrimPrefix(s, "weighted-")) {
			t.Errorf("%s: err = %v, want a refusal naming the unweighted strategy", s, err)
		}
	}
}

// The sandbox grants the users file's directory: at the root that is
// everything, so it is refused; in a shared directory it warns.
func TestUsersFileDirectory(t *testing.T) {
	doc := func(users string) []byte {
		return []byte("version: 1\nserver:\n  listen: /run/m.sock\nauth:\n  users_file: " + users + "\n" + simpleModels)
	}
	if _, err := Parse(doc("/users.yaml")); err == nil || !strings.Contains(err.Error(), "root directory") {
		t.Fatalf("users file at /: err = %v", err)
	}
	cfg, err := Parse(doc("/etc/users.yaml"))
	if err != nil || len(cfg.Warnings()) != 1 || !strings.Contains(cfg.Warnings()[0], "all of /etc") {
		t.Fatalf("users file in /etc: warnings %q, %v", cfg.Warnings(), err)
	}
	cfg, err = Parse(doc("/etc/mellomting/users.yaml"))
	if err != nil || len(cfg.Warnings()) != 0 {
		t.Fatalf("default directory: warnings %q, %v", cfg.Warnings(), err)
	}
}

func TestRetryBackoffWithoutRetriesWarns(t *testing.T) {
	cfg, err := parseServer(t, "  listen: /run/m.sock\n")
	if err != nil || len(cfg.Warnings()) != 0 {
		t.Fatalf("defaults: warnings %q, %v", cfg.Warnings(), err)
	}
	cfg, err = Parse([]byte("version: 1\nserver:\n  listen: /run/m.sock\nretry:\n  initial_backoff: 500ms\n" + simpleModels))
	if err != nil || len(cfg.Warnings()) != 1 || !strings.Contains(cfg.Warnings()[0], "max_attempts") {
		t.Fatalf("backoff with one attempt: warnings %q, %v", cfg.Warnings(), err)
	}
	cfg, err = Parse([]byte("version: 1\nserver:\n  listen: /run/m.sock\nretry:\n  max_attempts: 3\n  initial_backoff: 2s\n  max_backoff: 4s\n" + simpleModels))
	if err != nil || len(cfg.Warnings()) != 0 {
		t.Fatalf("backoff with retries: warnings %q, %v", cfg.Warnings(), err)
	}
}

// Configurations the defaults wrote before the short forms existed must
// keep loading, to the same Config as what is written now: the old init
// output (explicit auth, listen mapping, type: generation) and the old
// install scaffold, filled in.
func TestDefaultConfigsStillLoad(t *testing.T) {
	const models = "backends:\n  local:\n    url: http://127.0.0.1:8000\nmodels:\n  alpha:\n    backends: [local]\n"
	pairs := map[string][2]string{
		"init": {
			"version: 1\nauth:\n  pepper_file: /srv/mt/auth.pepper\n  users_file: /srv/mt/users.yaml\n" +
				"models:\n  alpha:\n    backends:\n      - local\n    type: generation\n" +
				"security:\n  backend_network:\n    mode: loopback-only\n" +
				"server:\n  listen:\n    address: 127.0.0.1:8080\n    network: tcp\n" +
				"backends:\n  local:\n    url: http://127.0.0.1:8000\n",
			"version: 1\nsecurity:\n  backend_network:\n    mode: loopback-only\nserver:\n  listen: 127.0.0.1:8080\n" + models,
		},
		"scaffold": {
			"version: 1\n" + models + "server:\n  listen:\n    network: unix\n    address: /run/mellomting/mellomting.sock\n    mode: \"0660\"\n" +
				"auth:\n  users_file: /srv/mt/users.yaml # created by the installer\n  pepper_file: /srv/mt/auth.pepper # generated by the installer\n" +
				"security:\n  backend_network:\n    mode: loopback-only\n  landlock:\n    mode: best-effort\n",
			"version: 1\n" + models + "server:\n  listen: /run/mellomting/mellomting.sock\n" +
				"security:\n  backend_network:\n    mode: loopback-only\n  landlock:\n    mode: best-effort\n",
		},
	}
	for name, p := range pairs {
		old, err := ParseAt([]byte(p[0]), "/srv/mt/config.yaml")
		if err != nil {
			t.Fatalf("%s: old form refused: %v", name, err)
		}
		short, err := ParseAt([]byte(p[1]), "/srv/mt/config.yaml")
		if err != nil {
			t.Fatalf("%s: short form refused: %v", name, err)
		}
		if !reflect.DeepEqual(old, short) {
			t.Errorf("%s: old and short forms differ:\nold   %+v\nshort %+v", name, old, short)
		}
	}
}

func TestEffectiveRoundTripWithACME(t *testing.T) {
	src := "version: 1\nserver:\n  listen: \":443\"\n  hosts: [llm.example.net]\n  tls:\n    acme: true\n" + simpleModels
	cfg, out, err := ParseEffective([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse(out)
	if err != nil {
		t.Fatalf("show-effective output refused: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(cfg, again) {
		t.Fatalf("round trip differs:\n%s", out)
	}
}
