package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const acmeBackends = `
servers:
  qa:
    url: http://127.0.0.1:8001
models:
  m1:
    upstream_model: M
    servers:
    - qa
`

// acmeYAML builds a configuration whose server block is the given text.
func acmeYAML(server string) []byte {
	return []byte("version: 1\nserver:\n" + server + acmeBackends)
}

const acmeListen = "  listen:\n    network: tcp\n    address: \":443\"\n"

func TestACMEMinimalConfig(t *testing.T) {
	t.Parallel()

	cfg, err := Parse(acmeYAML(acmeListen + "  tls:\n    acme:\n      domains: [llm.example.net]\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	a := cfg.Server.TLS.ACME
	if a == nil || !ACMEConfigured(cfg.Server.TLS) {
		t.Fatalf("ACME not configured: %+v", cfg.Server.TLS)
	}
	if a.DirectoryURL != DefaultACMEDirectory {
		t.Fatalf("DirectoryURL = %q, want default", a.DirectoryURL)
	}
	if a.StorageDir != "" {
		t.Fatalf("StorageDir = %q, want empty (serve fills it)", a.StorageDir)
	}
	if TLSConfigured(cfg.Server.TLS) {
		t.Fatal("TLSConfigured must stay static-keypair only")
	}
}

func TestACMEValidation(t *testing.T) {
	t.Parallel()

	many := make([]string, MaxACMEDomains+1)
	for i := range many {
		many[i] = "h" + string(rune('a'+i)) + ".example.net"
	}

	tests := []struct {
		name    string
		listen  string // replaces acmeListen when set
		tls     string // body under tls:
		wantErr string
	}{
		{"empty domains", "", "    acme:\n      domains: []\n", "tls.acme.domains"},
		{"too many domains", "", "    acme:\n      domains: [" + strings.Join(many, ", ") + "]\n", "tls.acme.domains"},
		{"wildcard", "", "    acme:\n      domains: ['*.example.net']\n", "tls.acme.domains"},
		{"ip literal", "", "    acme:\n      domains: [192.0.2.1]\n", "tls.acme.domains"},
		{"upper case", "", "    acme:\n      domains: [Example.net]\n", "tls.acme.domains"},
		{"trailing dot", "", "    acme:\n      domains: [example.net.]\n", "tls.acme.domains"},
		{"duplicate", "", "    acme:\n      domains: [a.example.net, a.example.net]\n", "tls.acme.domains"},
		{"http directory", "", "    acme:\n      domains: [a.example.net]\n      directory_url: http://ca.example.net/dir\n", "tls.acme.directory_url"},
		{"directory userinfo", "", "    acme:\n      domains: [a.example.net]\n      directory_url: https://u:p@ca.example.net/dir\n", "tls.acme.directory_url"},
		{"directory query", "", "    acme:\n      domains: [a.example.net]\n      directory_url: https://ca.example.net/dir?x=1\n", "tls.acme.directory_url"},
		{"directory fragment", "", "    acme:\n      domains: [a.example.net]\n      directory_url: https://ca.example.net/dir#x\n", "tls.acme.directory_url"},
		{"key_id without file", "", "    acme:\n      domains: [a.example.net]\n      eab:\n        key_id: kid\n", "tls.acme.eab"},
		{"file without key_id", "", "    acme:\n      domains: [a.example.net]\n      eab:\n        mac_key_file: /etc/mellomting/eab.key\n", "tls.acme.eab"},
		{"relative mac_key_file", "", "    acme:\n      domains: [a.example.net]\n      eab:\n        key_id: kid\n        mac_key_file: eab.key\n", "tls.acme.eab.mac_key_file"},
		{"relative storage_dir", "", "    acme:\n      domains: [a.example.net]\n      storage_dir: acme\n", "tls.acme.storage_dir"},
		{"relative ca_root_file", "", "    acme:\n      domains: [a.example.net]\n      ca_root_file: ca.pem\n", "tls.acme.ca_root_file"},
		{"with cert_file", "", "    cert_file: /etc/c.pem\n    key_file: /etc/k.pem\n    acme:\n      domains: [a.example.net]\n", "tls.acme"},
		{"unix listener", "  listen:\n    network: unix\n    address: /run/mellomting/m.sock\n    mode: '0660'\n", "    acme:\n      domains: [a.example.net]\n", "tls"},
		{"port 80", "  listen:\n    network: tcp\n    address: \":80\"\n", "    acme:\n      domains: [a.example.net]\n", "port 80"},
		{"port 0080", "  listen:\n    network: tcp\n    address: \":0080\"\n", "    acme:\n      domains: [a.example.net]\n", "port 80"},
		{"port http", "  listen:\n    network: tcp\n    address: \":http\"\n", "    acme:\n      domains: [a.example.net]\n", "port 80"},
		{"email display name", "", "    acme:\n      domains: [a.example.net]\n      email: 'Ops <ops@example.net>'\n", "tls.acme.email"},
		{"email not an address", "", "    acme:\n      domains: [a.example.net]\n      email: ops\n", "tls.acme.email"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			listen := acmeListen
			if tt.listen != "" {
				listen = tt.listen
			}
			_, err := Parse(acmeYAML(listen + "  tls:\n" + tt.tls))
			if err == nil {
				t.Fatal("Parse accepted an invalid configuration")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not name %q", err, tt.wantErr)
			}
		})
	}
}

func TestACMEAcceptsFullConfigAndSatisfiesNonLoopbackTLS(t *testing.T) {
	t.Parallel()

	// Non-loopback tcp without allow_plaintext_non_loopback: ACME counts
	// as TLS for that check.
	cfg, err := Parse(acmeYAML(acmeListen + `  tls:
    acme:
      domains: [a.example.net, b.example.net]
      email: ops@example.net
      directory_url: https://ca.example.net/directory
      storage_dir: /var/lib/mellomting/acme
      eab:
        key_id: kid
        mac_key_file: /etc/mellomting/eab.key
      ca_root_file: /etc/mellomting/ca.pem
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Server.TLS.ACME.DirectoryURL != "https://ca.example.net/directory" {
		t.Fatalf("directory overridden: %q", cfg.Server.TLS.ACME.DirectoryURL)
	}
}

func TestRootValidation(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", MaxRootText+1)
	tests := []struct {
		name    string
		root    string
		wantErr string // empty: must parse
	}{
		{"redirect only", "    redirect: https://example.net/\n", ""},
		{"text only", "    text: hello\n", ""},
		{"both", "    redirect: https://example.net/\n    text: hello\n", "server.root"},
		{"neither", "    {}\n", "server.root"},
		{"http redirect", "    redirect: http://example.net/\n", "server.root.redirect"},
		{"relative redirect", "    redirect: /elsewhere\n", "server.root.redirect"},
		{"redirect userinfo", "    redirect: https://u:p@example.net/\n", "server.root.redirect"},
		{"text too long", "    text: " + long + "\n", "server.root.text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(acmeYAML("  listen:\n    network: tcp\n    address: 127.0.0.1:8080\n  root:\n" + tt.root))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v does not name %q", err, tt.wantErr)
			}
		})
	}
}

func TestACMEStorageOverlap(t *testing.T) {
	t.Parallel()

	const auth = "auth:\n  users_file: /srv/m/keys/users.yaml\n  pepper_file: /srv/m/secret/auth.pepper\n"
	const accounting = "accounting:\n  enabled: true\n  path: /srv/m/log/usage.jsonl\n"
	const eab = "      ca_root_file: /srv/m/ca/roots.pem\n      eab:\n        key_id: kid\n        mac_key_file: /srv/m/eab/mac.key\n"
	tests := []struct {
		name, storage, wantErr string
	}{
		{"root", "/", "would let the daemon write anywhere"},
		{"users dir", "/srv/m/keys", "auth.users_file"},
		{"above pepper dir", "/srv/m", "auth.pepper_file"},
		{"pepper dir unclean", "/srv/m/secret/./", "auth.pepper_file"},
		{"accounting dir", "/srv/m/log", "accounting.path"},
		{"eab dir", "/srv/m/eab", "eab.mac_key_file"},
		{"ca root dir", "/srv/m/ca", "ca_root_file"},
		// A grant on a subtree cannot reach files in its parent.
		{"under users dir", "/srv/m/keys/acme", ""},
		{"under accounting dir", "/srv/m/log/acme", ""},
		{"disjoint", "/srv/m/acme", ""},
		{"sibling prefix", "/srv/m/keys2", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := string(acmeYAML(acmeListen+"  tls:\n    acme:\n      domains: [a.example.net]\n      storage_dir: "+tt.storage+"\n"+eab)) + auth + accounting
			_, err := Parse([]byte(cfg))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v does not name %q", err, tt.wantErr)
			}
		})
	}
}

// A storage_dir that reaches a protected directory through a symlink, or by
// another spelling on a case-insensitive file system, passes the lexical
// check, and the sandbox would still grant it.
func TestACMEStorageOverlapsFileSystem(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	keys := filepath.Join(tmp, "keys")
	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	link := func(name, target string) string {
		p := filepath.Join(tmp, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfgFor := func(storage string) *Config {
		c := &Config{}
		c.Auth.UsersFile = filepath.Join(keys, "users.yaml")
		c.Auth.PepperFile = filepath.Join(tmp, "secret", "auth.pepper") // does not exist
		c.Server.TLS.ACME = &ACME{StorageDir: storage}
		return c
	}
	under := filepath.Join(keys, "acme")
	if err := os.Mkdir(under, 0o700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, storage, wantErr string
	}{
		{"symlink to users dir", link("to-keys", keys), "auth.users_file"},
		{"symlink to an ancestor", link("to-tmp", tmp), "auth.pepper_file"},
		{"below users dir", under, ""},
		{"missing", filepath.Join(tmp, "nope"), ""},
	}
	if fi, err := os.Stat(strings.ToUpper(keys)); err == nil {
		if ki, _ := os.Stat(keys); os.SameFile(fi, ki) {
			tests = append(tests, struct{ name, storage, wantErr string }{"other case", strings.ToUpper(keys), "auth.users_file"})
		}
	}
	for _, tt := range tests {
		c := cfgFor(tt.storage)
		if errs := ACMEStorageConflicts(c); len(errs) != 0 {
			t.Fatalf("%s: lexical check already refuses it: %v", tt.name, errs)
		}
		errs := ACMEStorageOverlaps(c)
		if tt.wantErr == "" {
			if len(errs) != 0 {
				t.Errorf("%s: %v", tt.name, errs)
			}
			continue
		}
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), tt.wantErr) {
			t.Errorf("%s: errs %v do not name %s", tt.name, errs, tt.wantErr)
		}
	}

	// A protected file that is a symlink into storage_dir: replacing the
	// target replaces what is read.
	store := filepath.Join(tmp, "store")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(store, "users.yaml")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := cfgFor(store)
	c.Auth.UsersFile = link("users-link.yaml", target)
	if errs := ACMEStorageOverlaps(c); !strings.Contains(strings.Join(errs, "; "), "auth.users_file") {
		t.Errorf("symlinked users file into storage_dir: errs = %v", errs)
	}

	// A chain whose middle link lives in storage_dir: replacing that link
	// replaces what is read, though both ends are outside.
	elsewhere := filepath.Join(tmp, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(elsewhere, "users.yaml")
	if err := os.WriteFile(realFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, filepath.Join(store, "hop")); err != nil {
		t.Fatal(err)
	}
	c = cfgFor(store)
	c.Auth.UsersFile = link("users-hop.yaml", filepath.Join(store, "hop"))
	if errs := ACMEStorageOverlaps(c); !strings.Contains(strings.Join(errs, "; "), "auth.users_file") {
		t.Errorf("two-hop chain through storage_dir: errs = %v", errs)
	}

	// A symlink loop cannot be checked, so it is refused.
	loop := link("loop", filepath.Join(tmp, "loop"))
	c = cfgFor(store)
	c.Auth.UsersFile = loop
	if errs := ACMEStorageOverlaps(c); !strings.Contains(strings.Join(errs, "; "), "symlinks") {
		t.Errorf("symlink loop: errs = %v", errs)
	}

	// A relative path is what the process opens from its working directory.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	c = cfgFor(wd)
	c.Accounting.Enabled, c.Accounting.Path = true, "usage.jsonl"
	if errs := ACMEStorageOverlaps(c); !strings.Contains(strings.Join(errs, "; "), "accounting.path") {
		t.Errorf("relative accounting path in storage_dir: errs = %v", errs)
	}

	extra := NamedPath{Name: "the mellomting executable", Path: filepath.Join(tmp, "bin", "mellomting")}
	if errs := ACMEStorageOverlaps(cfgFor(link("to-tmp2", tmp)), extra); !strings.Contains(strings.Join(errs, "; "), extra.Name) {
		t.Errorf("extra path not checked: %v", errs)
	}
}

func TestACMEUnknownKeyRefused(t *testing.T) {
	t.Parallel()

	_, err := Parse(acmeYAML(acmeListen + "  tls:\n    acme:\n      domains: [a.example.net]\n      profile: x\n"))
	if err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("unknown key not refused: %v", err)
	}
}
