package config

import (
	"strings"
	"testing"
	"time"
)

const connectorsBase = `version: 1
server:
  listen: {network: tcp, address: "127.0.0.1:8080"}
auth:
  users_file: /etc/mellomting/users.yaml
  pepper_file: /etc/mellomting/auth.pepper
`

func TestConnectorsOnlyConfig(t *testing.T) {
	cfg, err := Parse([]byte(connectorsBase + "connectors:\n  enabled: true\n"))
	if err != nil {
		t.Fatalf("connectors-only edge must be valid: %v", err)
	}
	if cfg.Connectors.MaxAttachments != defaultConnectorMaxAttachments || cfg.Connectors.MaxConcurrency != defaultMaxConcurrency || cfg.Connectors.MaxModels != defaultConnectorMaxModels ||
		cfg.Connectors.MaxQuotaTokens != defaultConnectorMaxQuotaTokens {
		t.Fatalf("defaults not applied: %+v", cfg.Connectors)
	}
	if _, err := Parse([]byte(connectorsBase)); err == nil {
		t.Fatal("no servers, no models and connectors disabled must be refused")
	}
}

// Attached backends get connectors.stream_idle_timeout, ten minutes when it
// is unset.
func TestConnectorStreamIdleTimeout(t *testing.T) {
	cfg, err := Parse([]byte(connectorsBase + "connectors:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ConnectorBackend(cfg.Connectors).StreamIdleTimeout.Duration(); got != 10*time.Minute {
		t.Fatalf("default %s", got)
	}
	cfg, err = Parse([]byte(connectorsBase + "connectors:\n  enabled: true\n  stream_idle_timeout: 15m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ConnectorBackend(cfg.Connectors).StreamIdleTimeout.Duration(); got != 15*time.Minute {
		t.Fatalf("configured %s", got)
	}
}

func TestConnectorsValidation(t *testing.T) {
	for doc, want := range map[string]string{
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nconnectors:\n  max_attachments: 4\n":      "connectors.enabled is false",
		"connectors:\n  enabled: true\n  max_attachments: 999\n":                                                                  "connectors.max_attachments",
		"connectors:\n  enabled: true\n  max_concurrency: 5000\n":                                                                 "connectors.max_concurrency",
		"connectors:\n  enabled: true\n  max_models: 1000\n":                                                                      "connectors.max_models",
		"connectors:\n  enabled: true\n  stream_idle_timeout: 31m\n":                                                              "connectors.stream_idle_timeout",
		"connectors:\n  enabled: true\n  max_quota_tokens: -1\n":                                                                  "connectors.max_quota_tokens",
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nconnectors:\n  max_quota_tokens: 9\n":     "connectors.enabled is false",
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nconnectors:\n  stream_idle_timeout: 5m\n": "connectors.enabled is false",
	} {
		_, err := Parse([]byte(connectorsBase + doc))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want error containing %q", doc, err, want)
		}
	}
}

func TestConnectorNamespaceAndNames(t *testing.T) {
	for ns, ok := range map[string]bool{"lab": true, "exp-1.a_b": true, "*": true, "": false, "Lab": false, "a/b": false, "-x": false} {
		if got := ValidateConnectorNamespace(ns) == nil; got != ok {
			t.Errorf("ValidateConnectorNamespace(%q) ok=%v, want %v", ns, got, ok)
		}
	}
	if ConnectorModelName("lab", "org/m") != "lab/org/m" || ConnectorModelName("*", "m") != "m" {
		t.Fatal("ConnectorModelName")
	}
	if ValidateModelName("lab/*") == nil {
		t.Fatal(`a model named "lab/*" would read as a namespace grant`)
	}
}

func TestPolicyContextLength(t *testing.T) {
	model := func(policy string) string {
		return connectorsBase + "servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m:\n    servers: [a]\n    policy: {" + policy + "}\n"
	}
	cfg, err := Parse([]byte(model("context_length: 196608, max_output_tokens: 32768")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models["m"].Policy.ContextLength != 196608 {
		t.Fatalf("policy %+v", cfg.Models["m"].Policy)
	}
	for policy, want := range map[string]string{
		"context_length: -1":                            "policy.context_length",
		"context_length: 4294967296":                    "policy.context_length",
		"context_length: 4096, max_output_tokens: 8192": "exceeds policy.context_length",
	} {
		if _, err := Parse([]byte(model(policy))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", policy, err, want)
		}
	}
}

// A configuration from before the rename, with agents:, loads as
// connectors:; naming both is refused.
func TestLegacyAgentsSection(t *testing.T) {
	cfg, err := Parse([]byte(connectorsBase + "agents:\n  enabled: true\n  max_concurrency: 6\n"))
	if err != nil {
		t.Fatalf("agents: must still load: %v", err)
	}
	if !cfg.Connectors.Enabled || cfg.Connectors.MaxConcurrency != 6 {
		t.Fatalf("connectors %+v", cfg.Connectors)
	}
	// Both names are refused whatever the new section says: one that
	// turns connectors off must not lose to a leftover agents: block.
	for _, conn := range []string{"connectors:\n  enabled: true\n", "connectors:\n  enabled: false\n", "connectors: {}\n"} {
		_, err = Parse([]byte(connectorsBase + "agents:\n  enabled: true\n" + conn))
		if err == nil || !strings.Contains(err.Error(), "give only connectors") {
			t.Fatalf("both sections, %q: %v", conn, err)
		}
	}
}
