package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Load reads the configuration file at path, applies defaults, and
// validates it. Any failure is an error; there is no partial state.
func Load(path string) (*Config, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, withPath(path, err)
	}
	cfg, _, err := parse(data, dirOf(path))
	if err != nil {
		return nil, withPath(path, err)
	}
	return cfg, nil
}

// ParseAt is Parse for a configuration that will live at path, so paths
// that default to the configuration directory resolve as Load would.
func ParseAt(data []byte, path string) (*Config, error) {
	cfg, _, err := parse(data, dirOf(path))
	return cfg, err
}

// dirOf is the configuration directory of the file at path: where the
// users file and pepper are looked for when the configuration does not
// name them. A path that cannot be made absolute keeps the system
// directory, which is what Parse uses.
func dirOf(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Dir(DefaultConfigPath)
	}
	return filepath.Dir(abs)
}

// withPath names the file an error is about, unless the error already
// does. os returns "open /etc/x.yaml: no such file or directory", and
// prefixing that again reads as two different files.
func withPath(path string, err error) error {
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		return err
	}
	return fmt.Errorf("%s: %w", path, err)
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("exceeds maximum size of %d bytes", MaxFileBytes)
	}
	return data, nil
}

// Parse accepts raw configuration bytes, applies defaults, and validates
// the result.
//
// Decoding is strict per PLAN §28: YAML aliases/anchors, custom tags,
// unknown fields, and duplicate keys are all rejected, and multi-document
// YAML (T-M7) is rejected so configuration is never silently discarded.
// The document is decoded through the operator-facing source schema (D11)
// and deterministically normalized (D12) into the runtime Config before
// defaults and strict internal validation are applied.
func Parse(data []byte) (*Config, error) {
	cfg, _, err := parse(data, filepath.Dir(DefaultConfigPath))
	return cfg, err
}

// ParseEffective accepts raw configuration bytes and returns both the
// normalized runtime Config and the fully defaulted server-oriented source
// projection (D11). The projection is the canonical output of
// `config show-effective`; it never exposes synthetic internal backend
// names.
func ParseEffective(data []byte) (*Config, []byte, error) {
	return parseEffective(data, filepath.Dir(DefaultConfigPath))
}

func parseEffective(data []byte, dir string) (*Config, []byte, error) {
	cfg, doc, err := parse(data, dir)
	if err != nil {
		return nil, nil, err
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, nil, fmt.Errorf("render effective configuration: %w", err)
	}
	return cfg, out, nil
}

// LoadEffective reads the configuration file at path and returns both the
// normalized runtime Config and the fully defaulted source projection.
func LoadEffective(path string) (*Config, []byte, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, nil, withPath(path, err)
	}
	cfg, out, err := parseEffective(data, dirOf(path))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, out, nil
}

func parse(data []byte, dir string) (*Config, effectiveDoc, error) {
	if err := checkShape(data); err != nil {
		return nil, effectiveDoc{}, wrapYAML(err)
	}
	root, err := checkedYAMLTree(data)
	if err != nil {
		return nil, effectiveDoc{}, wrapYAML(err)
	}

	deprecated, err := RewriteDeprecatedKeys(root)
	if err != nil {
		return nil, effectiveDoc{}, wrapYAML(err)
	}
	if len(deprecated) != 0 {
		// Node.Decode bypasses KnownFields. Decode the migrated tree
		// through the same strict source decoder as new configurations.
		data, err = yaml.Marshal(root)
		if err != nil {
			return nil, effectiveDoc{}, wrapYAML(err)
		}
	}

	var doc sourceDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return nil, effectiveDoc{}, wrapYAML(err)
	}

	cfg, err := normalizeSource(doc)
	if err != nil {
		return nil, effectiveDoc{}, err
	}

	applyDefaults(cfg, dir)
	if err := validate(cfg); err != nil {
		return nil, effectiveDoc{}, err
	}
	for _, path := range deprecated {
		replacement := "backends"
		if path == "agents" {
			replacement = "connectors"
		}
		cfg.warnings = append(cfg.warnings, fmt.Sprintf("%s is deprecated; use %s", path, replacement))
	}
	if len(deprecated) > 0 {
		cfg.warnings = append(cfg.warnings, "run 'mellomting config upgrade' on this configuration to update deprecated keys")
	}
	// Defaults are left out: show-effective prints them, and its output
	// must load back without a warning.
	if r := cfg.Retry; r.MaxAttempts <= 1 && (r.InitialBackoff.Duration() != defaultRetryInitialBackoff ||
		r.MaxBackoff.Duration() != defaultRetryMaxBackoff || (r.Jitter != nil && !*r.Jitter)) {
		cfg.warnings = append(cfg.warnings, "retry: backoff settings have no effect while retry.max_attempts is 1")
	}
	if d := filepath.Dir(cfg.Auth.UsersFile); sharedDir(d) {
		cfg.warnings = append(cfg.warnings, fmt.Sprintf("auth.users_file: the sandbox grants read access to all of %s, its directory; give the users file a directory of its own", d))
	}
	return cfg, effectiveSource(doc, cfg), nil
}

// sharedDir reports whether dir is a directory many unrelated files
// live in: a users file there widens the sandbox's read grant to them.
func sharedDir(dir string) bool {
	switch dir {
	case "/etc", "/var", "/var/lib", "/usr", "/usr/local", "/usr/local/etc", "/opt", "/home", "/Users", "/tmp", "/root",
		"/private/etc", "/private/var", "/private/tmp":
		return true
	}
	home, err := os.UserHomeDir()
	return err == nil && dir == filepath.Clean(home)
}

// checkShape ensures the document is a single mapping with a single copy
// of each top-level key (see CheckSingleDocument for why one document).
func checkShape(data []byte) error {
	if err := CheckSingleDocument(data); err != nil {
		return err
	}
	var m map[string]yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&m); err != nil {
		return err
	}
	return nil
}

// CheckSingleDocument ensures data is exactly one YAML document: not
// empty and with no second document after a `---` marker. The strict
// decoders read only the first document, so anything after the marker (an
// appended `security:` block, say) would otherwise be dropped while
// validation reports success (FIX-14, PLAN §28). The config loader and the
// auth users-file loader share it.
func CheckSingleDocument(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var first any
	if err := dec.Decode(&first); err != nil {
		if err == io.EOF {
			return fmt.Errorf("empty YAML document")
		}
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multi-document YAML is not allowed")
		}
		return err
	}
	return nil
}

// CheckYAMLTree walks the full YAML tree and rejects aliases/anchors and
// non-standard tags (PLAN §28). It is the shared strictness check used by
// both the config loader and the auth users-file loader, so a wildcard
// ACL hidden inside a `<<:` merge key cannot evade review (T-M9).
func CheckYAMLTree(data []byte) error {
	_, err := checkedYAMLTree(data)
	return err
}

func checkedYAMLTree(data []byte) (*yaml.Node, error) {
	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	var walk func(n *yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return fmt.Errorf("line %d: YAML aliases and anchors are not allowed", n.Line)
		}
		if !allowedTag(n.Tag) {
			return fmt.Errorf("line %d: disallowed YAML tag %q", n.Line, n.Tag)
		}
		for _, c := range n.Content {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	return &root, walk(&root)
}

// allowedTag reports whether a YAML node tag is one of the plain
// structural/scalar tags Mellomting configuration may use.
func allowedTag(tag string) bool {
	switch {
	case tag == "":
		return true
	case strings.HasPrefix(tag, "!!"):
		tag = strings.TrimPrefix(tag, "!!")
	case strings.HasPrefix(tag, "tag:yaml.org,2002:"):
		tag = strings.TrimPrefix(tag, "tag:yaml.org,2002:")
	default:
		// Custom tags (!foo) or foreign namespaces (tag:other:x).
		return false
	}
	switch tag {
	case "", "str", "int", "float", "bool", "null", "seq", "map", "timestamp":
		return true
	}
	return false
}

// wrapYAML gives YAML errors a stable prefix.
func wrapYAML(err error) error {
	return fmt.Errorf("invalid YAML configuration: %v", err)
}
