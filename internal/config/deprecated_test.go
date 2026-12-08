package config

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBackendKeyCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, former string
		warnings     []string
	}{
		{"explicit", "version: 1\nserver: {listen: '127.0.0.1:8080'}\nservers: {local: {url: 'http://127.0.0.1:8000'}}\nmodels: {chat: {servers: [local]}}\n",
			[]string{"servers is deprecated; use backends", "models.chat.servers is deprecated; use backends"}},
		{"discovered", "version: 1\nserver: {listen: '127.0.0.1:8080'}\nservers: {local: {url: 'http://127.0.0.1:8000', namespace: lab}}\n",
			[]string{"servers is deprecated; use backends"}},
		{"connector", "version: 1\nattach: {edge: 'https://edge.example.org', key_file: /k, servers: ['http://127.0.0.1:8000']}\n",
			[]string{"attach.servers is deprecated; use backends"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, effective, err := ParseEffective([]byte(tc.former))
			if err != nil {
				t.Fatal(err)
			}
			tc.warnings = append(tc.warnings, "run 'mellomting config upgrade' on this configuration to update deprecated keys")
			if !slices.Equal(old.Warnings(), tc.warnings) {
				t.Fatalf("warnings %q, want %q", old.Warnings(), tc.warnings)
			}
			current, wantEffective, err := ParseEffective([]byte(strings.ReplaceAll(tc.former, "servers:", "backends:")))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(effective, wantEffective) || bytes.Contains(effective, []byte("servers:")) {
				t.Fatalf("unexpected effective output:\n%s", effective)
			}
			old.warnings = nil
			if !reflect.DeepEqual(old, current) {
				t.Fatal("schema spelling changed the normalized configuration")
			}
			roundTrip, err := Parse(effective)
			if err != nil || !reflect.DeepEqual(current, roundTrip) {
				t.Fatalf("effective config failed to round trip: %v", err)
			}
		})
	}
}

func TestDeprecatedKeysConflict(t *testing.T) {
	for _, tc := range []struct{ doc, path string }{
		{"servers: {}\nbackends: {}", "servers"},
		{"backends: null\nservers: null", "servers"},
		{"models: {m: {backends: [b], servers: []}}", "models.m.servers"},
		{"attach: {servers: null, backends: []}", "attach.servers"},
		{"agents: null\nconnectors: {}", "agents"},
	} {
		if _, err := Parse([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.path+": the former name of") {
			t.Fatalf("%s: %v", tc.doc, err)
		}
	}
}

// The node rewrite also drives config upgrade. Names and values matching a
// former key, including keys in unrelated mappings, must survive that edit.
func TestRewriteDeprecatedKeys(t *testing.T) {
	const doc = `version: 1
"servers": # keep this comment
    servers: {url: 'http://127.0.0.1:8000'}
models:
    servers: {servers: [servers], upstream_model: servers}
agents: {enabled: true}
`
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &root); err != nil {
		t.Fatal(err)
	}
	paths, err := RewriteDeprecatedKeys(&root)
	if err != nil || !slices.Equal(paths, []string{"agents", "servers", "models.servers.servers"}) {
		t.Fatalf("rewrite: %q %v", paths, err)
	}
	if again, err := RewriteDeprecatedKeys(&root); err != nil || len(again) != 0 {
		t.Fatalf("second rewrite: %q %v", again, err)
	}
	data, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"backends": # keep this comment`, "servers: {url:", "servers: {backends: [servers], upstream_model: servers}", "connectors: {enabled: true}"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Fatalf("upgrade omitted %q:\n%s", want, data)
		}
	}
}

func TestDeprecatedKeysKeepStrictYAML(t *testing.T) {
	for _, malformed := range []string{
		"servers: &unused {local: {url: 'http://127.0.0.1:8000'}}",
		"servers: {local: &ref {url: 'http://127.0.0.1:8000'}, copy: *ref}",
		"servers: {local: {<<: {url: 'http://127.0.0.1:8000'}}}",
		"servers: {local: {url: 'http://127.0.0.1:8000', unexpected: true}}",
		"servers: [wrong-shape]",
		"servers: {local: {url: 'http://127.0.0.1:8000'}}\nmodels: {m: {servers: [local], servers: [local]}}",
		"servers: {local: {url: 'http://127.0.0.1:8000'}}\n---\nversion: 1",
	} {
		if _, err := Parse([]byte(connectorsBase + malformed)); err == nil {
			t.Fatalf("accepted invalid configuration: %s", malformed)
		}
	}
}
