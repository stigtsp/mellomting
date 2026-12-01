package config

import (
	"strings"
	"testing"
	"time"
)

const agentsBase = `version: 1
server:
  listen: {network: tcp, address: "127.0.0.1:8080"}
auth:
  users_file: /etc/mellomting/users.yaml
  pepper_file: /etc/mellomting/auth.pepper
`

func TestAgentsOnlyConfig(t *testing.T) {
	cfg, err := Parse([]byte(agentsBase + "agents:\n  enabled: true\n"))
	if err != nil {
		t.Fatalf("agents-only edge must be valid: %v", err)
	}
	if cfg.Agents.MaxAttachments != defaultAgentMaxAttachments || cfg.Agents.MaxConcurrency != defaultMaxConcurrency || cfg.Agents.MaxModels != defaultAgentMaxModels ||
		cfg.Agents.MaxQuotaTokens != defaultAgentMaxQuotaTokens {
		t.Fatalf("defaults not applied: %+v", cfg.Agents)
	}
	if _, err := Parse([]byte(agentsBase)); err == nil {
		t.Fatal("no servers, no models and agents disabled must be refused")
	}
}

// Attached backends get agents.stream_idle_timeout, ten minutes when it
// is unset.
func TestAgentStreamIdleTimeout(t *testing.T) {
	cfg, err := Parse([]byte(agentsBase + "agents:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := AgentBackend(cfg.Agents).StreamIdleTimeout.Duration(); got != 10*time.Minute {
		t.Fatalf("default %s", got)
	}
	cfg, err = Parse([]byte(agentsBase + "agents:\n  enabled: true\n  stream_idle_timeout: 15m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := AgentBackend(cfg.Agents).StreamIdleTimeout.Duration(); got != 15*time.Minute {
		t.Fatalf("configured %s", got)
	}
}

func TestAgentsValidation(t *testing.T) {
	for doc, want := range map[string]string{
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nagents:\n  max_attachments: 4\n":      "agents.enabled is false",
		"agents:\n  enabled: true\n  max_attachments: 999\n":                                                                  "agents.max_attachments",
		"agents:\n  enabled: true\n  max_concurrency: 5000\n":                                                                 "agents.max_concurrency",
		"agents:\n  enabled: true\n  max_models: 1000\n":                                                                      "agents.max_models",
		"agents:\n  enabled: true\n  stream_idle_timeout: 31m\n":                                                              "agents.stream_idle_timeout",
		"agents:\n  enabled: true\n  max_quota_tokens: -1\n":                                                                  "agents.max_quota_tokens",
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nagents:\n  max_quota_tokens: 9\n":     "agents.enabled is false",
		"servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m: {servers: [a]}\nagents:\n  stream_idle_timeout: 5m\n": "agents.enabled is false",
	} {
		_, err := Parse([]byte(agentsBase + doc))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want error containing %q", doc, err, want)
		}
	}
}

func TestAgentNamespaceAndNames(t *testing.T) {
	for ns, ok := range map[string]bool{"lab": true, "exp-1.a_b": true, "*": true, "": false, "Lab": false, "a/b": false, "-x": false} {
		if got := ValidateAgentNamespace(ns) == nil; got != ok {
			t.Errorf("ValidateAgentNamespace(%q) ok=%v, want %v", ns, got, ok)
		}
	}
	if AgentModelName("lab", "org/m") != "lab/org/m" || AgentModelName("*", "m") != "m" {
		t.Fatal("AgentModelName")
	}
	if ValidateModelName("lab/*") == nil {
		t.Fatal(`a model named "lab/*" would read as a namespace grant`)
	}
}

func TestPolicyContextLength(t *testing.T) {
	model := func(policy string) string {
		return agentsBase + "servers:\n  a: {url: \"http://127.0.0.1:8000\"}\nmodels:\n  m:\n    servers: [a]\n    policy: {" + policy + "}\n"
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
