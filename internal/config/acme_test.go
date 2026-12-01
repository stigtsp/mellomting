package config

import (
	"errors"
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

	cfg, err := Parse(acmeYAML(acmeListen + "  tls:\n    acme: true\n  hosts: [llm.example.net]\n"))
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

	many := make([]string, MaxHosts+1)
	for i := range many {
		many[i] = "h" + string(rune('a'+i)) + ".example.net"
	}

	tests := []struct {
		name    string
		listen  string // replaces acmeListen when set
		tls     string // body under tls:
		wantErr string
	}{
		{"empty domains", "", "    acme: true\n  hosts: []\n", "server.hosts"},
		{"too many domains", "", "    acme: true\n  hosts: [" + strings.Join(many, ", ") + "]\n", "server.hosts"},
		{"wildcard", "", "    acme: true\n  hosts: ['*.example.net']\n", "server.hosts"},
		{"ip literal", "", "    acme: true\n  hosts: [192.0.2.1]\n", "server.hosts"},
		{"upper case", "", "    acme: true\n  hosts: [Example.net]\n", "server.hosts"},
		{"trailing dot", "", "    acme: true\n  hosts: [example.net.]\n", "server.hosts"},
		{"duplicate", "", "    acme: true\n  hosts: [a.example.net, a.example.net]\n", "server.hosts"},
		{"http directory", "", "    acme:\n      directory_url: http://ca.example.net/dir\n  hosts: [a.example.net]\n", "tls.acme.directory_url"},
		{"directory userinfo", "", "    acme:\n      directory_url: https://u:p@ca.example.net/dir\n  hosts: [a.example.net]\n", "tls.acme.directory_url"},
		{"directory query", "", "    acme:\n      directory_url: https://ca.example.net/dir?x=1\n  hosts: [a.example.net]\n", "tls.acme.directory_url"},
		{"directory fragment", "", "    acme:\n      directory_url: https://ca.example.net/dir#x\n  hosts: [a.example.net]\n", "tls.acme.directory_url"},
		{"key_id without file", "", "    acme:\n      eab:\n        key_id: kid\n  hosts: [a.example.net]\n", "tls.acme.eab"},
		{"file without key_id", "", "    acme:\n      eab:\n        mac_key_file: /etc/mellomting/eab.key\n  hosts: [a.example.net]\n", "tls.acme.eab"},
		{"relative mac_key_file", "", "    acme:\n      eab:\n        key_id: kid\n        mac_key_file: eab.key\n  hosts: [a.example.net]\n", "tls.acme.eab.mac_key_file"},
		{"relative storage_dir", "", "    acme:\n      storage_dir: acme\n  hosts: [a.example.net]\n", "tls.acme.storage_dir"},
		{"relative ca_root_file", "", "    acme:\n      ca_root_file: ca.pem\n  hosts: [a.example.net]\n", "tls.acme.ca_root_file"},
		{"with cert_file", "", "    cert_file: /etc/c.pem\n    key_file: /etc/k.pem\n    acme: true\n  hosts: [a.example.net]\n", "tls.acme"},
		{"unix listener", "  listen:\n    network: unix\n    address: /run/mellomting/m.sock\n    mode: '0660'\n", "    acme: true\n  hosts: [a.example.net]\n", "tls"},
		{"port 80", "  listen:\n    network: tcp\n    address: \":80\"\n", "    acme: true\n  hosts: [a.example.net]\n", "port 80"},
		{"port 0080", "  listen:\n    network: tcp\n    address: \":0080\"\n", "    acme: true\n  hosts: [a.example.net]\n", "port 80"},
		{"port http", "  listen:\n    network: tcp\n    address: \":http\"\n", "    acme: true\n  hosts: [a.example.net]\n", "port 80"},
		{"email display name", "", "    acme:\n      email: 'Ops <ops@example.net>'\n  hosts: [a.example.net]\n", "tls.acme.email"},
		{"email not an address", "", "    acme:\n      email: ops\n  hosts: [a.example.net]\n", "tls.acme.email"},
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
	cfg, err := Parse(acmeYAML(acmeListen + `  hosts: [a.example.net, b.example.net]
  tls:
    acme:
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
			cfg := string(acmeYAML(acmeListen+"  hosts: [a.example.net]\n  tls:\n    acme:\n      storage_dir: "+tt.storage+"\n"+eab)) + auth + accounting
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
	mkdir := func(p string) string {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	symlink := func(target, p string) string {
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	check := func(c *Config, want string, extra ...NamedPath) {
		t.Helper()
		if errs := ACMEStorageConflicts(c); len(errs) != 0 {
			t.Fatalf("lexical check already refuses it: %v", errs)
		}
		errs := errors.Join(ACMEStorageOverlaps(c, extra...)...)
		msg := ""
		if errs != nil {
			msg = errs.Error()
		}
		if want == "" && msg != "" || !strings.Contains(msg, want) {
			t.Errorf("storage_dir %s: errs %q, want %q", c.Server.TLS.ACME.StorageDir, msg, want)
		}
	}
	// Each case has its own tree, so rule 2 sees only its own links.
	setup := func() (tmp, keys string, c *Config) {
		tmp = t.TempDir()
		keys = mkdir(filepath.Join(tmp, "keys"))
		c = &Config{}
		c.Auth.UsersFile = filepath.Join(keys, "users.yaml")
		c.Server.TLS.ACME = &ACME{}
		return tmp, keys, c
	}

	// Rule 1: storage_dir is a symlink to the users file's directory, or to
	// an ancestor of it.
	_, keys, c := setup()
	c.Server.TLS.ACME.StorageDir = symlink(keys, filepath.Join(t.TempDir(), "to-keys"))
	check(c, "auth.users_file")
	tmp, _, c := setup()
	c.Server.TLS.ACME.StorageDir = symlink(tmp, filepath.Join(t.TempDir(), "to-tmp"))
	check(c, "auth.users_file")

	// Below the users file's directory is allowed, and so is a storage_dir
	// that does not exist yet.
	_, keys, c = setup()
	c.Server.TLS.ACME.StorageDir = mkdir(filepath.Join(keys, "acme"))
	check(c, "")
	tmp, _, c = setup()
	c.Server.TLS.ACME.StorageDir = filepath.Join(tmp, "nope")
	check(c, "")

	// Rule 1: another spelling, where the file system ignores case.
	_, keys, c = setup()
	if fi, err := os.Stat(strings.ToUpper(keys)); err == nil {
		if ki, _ := os.Stat(keys); os.SameFile(fi, ki) {
			c.Server.TLS.ACME.StorageDir = strings.ToUpper(keys)
			check(c, "auth.users_file")
		}
	}

	// Rule 1: a protected file that is a symlink into storage_dir.
	tmp, _, c = setup()
	store := mkdir(filepath.Join(tmp, "store"))
	if err := os.WriteFile(filepath.Join(store, "users.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.Server.TLS.ACME.StorageDir = store
	c.Auth.UsersFile = symlink(filepath.Join(store, "users.yaml"), filepath.Join(tmp, "users-link.yaml"))
	check(c, "auth.users_file")

	// Rule 2: a chain whose middle link lives in storage_dir; replacing
	// that link would replace what is read, though both ends are outside.
	tmp, keys, c = setup()
	store = mkdir(filepath.Join(tmp, "store"))
	realFile := filepath.Join(keys, "real.yaml")
	if err := os.WriteFile(realFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.Server.TLS.ACME.StorageDir = store
	c.Auth.UsersFile = symlink(symlink(realFile, filepath.Join(store, "hop")), filepath.Join(tmp, "users-hop.yaml"))
	check(c, "is a symlink")

	// Rule 2 on its own: any symlink below storage_dir, however deep.
	tmp, _, c = setup()
	store = mkdir(filepath.Join(tmp, "store", "issuer", "a.example"))
	symlink("/", filepath.Join(store, "certificate.pem"))
	c.Server.TLS.ACME.StorageDir = filepath.Join(tmp, "store")
	check(c, "is a symlink")

	// A resolution error other than "does not exist" refuses.
	tmp, _, c = setup()
	c.Server.TLS.ACME.StorageDir = mkdir(filepath.Join(tmp, "store"))
	c.Auth.UsersFile = symlink(filepath.Join(tmp, "loop"), filepath.Join(tmp, "loop"))
	check(c, "cannot be checked")

	// A relative path is what the process opens from its working directory.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	_, _, c = setup()
	c.Server.TLS.ACME.StorageDir = wd
	c.Accounting.Enabled, c.Accounting.Path = true, "usage.jsonl"
	if errs := errors.Join(ACMEStorageOverlaps(c)...); errs == nil || !strings.Contains(errs.Error(), "accounting.path") {
		t.Errorf("relative accounting path in storage_dir: errs = %v", errs)
	}

	// extra is checked like the configuration's paths.
	tmp, _, c = setup()
	bin := mkdir(filepath.Join(tmp, "bin"))
	c.Server.TLS.ACME.StorageDir = symlink(tmp, filepath.Join(t.TempDir(), "to-tmp"))
	check(c, "the mellomting executable", NamedPath{Name: "the mellomting executable", Path: filepath.Join(bin, "mellomting")})
}

func TestACMEUnknownKeyRefused(t *testing.T) {
	t.Parallel()

	_, err := Parse(acmeYAML(acmeListen + "  tls:\n    acme:\n      profile: x\n  hosts: [a.example.net]\n"))
	if err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("unknown key not refused: %v", err)
	}
}

func TestACMEStorageProtectsBackendKey(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "backend.key")
	if err := os.WriteFile(key, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c := &Config{Backends: map[string]Backend{"local": {APIKeyFile: key}}}
	c.Server.TLS.ACME = &ACME{StorageDir: dir}
	if len(ACMEStorageConflicts(c)) == 0 {
		t.Fatal("accepted credential in writable storage")
	}
	c.Server.TLS.ACME.StorageDir = t.TempDir()
	if err := os.Link(key, filepath.Join(c.Server.TLS.ACME.StorageDir, "backup")); err != nil {
		t.Fatal(err)
	}
	if len(ACMEStorageOverlaps(c)) == 0 {
		t.Fatal("accepted hard link to credential")
	}
}
