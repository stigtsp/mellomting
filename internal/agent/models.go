package agent

import (
	"fmt"
	"io"
	"strings"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

const (
	// maxDiscoveryBytes bounds a model list.
	maxDiscoveryBytes = 1 << 20
	// probeMaxModels bounds the agent's own reading of its server's list;
	// the edge applies agents.max_models.
	probeMaxModels = 1024
)

// readModelList parses a model list with the same strict, fuzzed parser
// `mellomting init` uses (discovery.ParseModelCards): IDs sorted, the
// context window when the server reports one, nothing else.
func readModelList(r io.Reader, maxModels int) ([]discovery.Model, error) {
	return discovery.ParseModelCards(r, maxDiscoveryBytes, maxModels)
}

// validAgentModelID is config.ValidAgentModelID (PLAN §104.6).
func validAgentModelID(id string) bool { return config.ValidAgentModelID(id) }

func modelIDs(ms []discovery.Model) []string {
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	return ids
}

// cardSummary lists models for a log line, each with its context window
// and capabilities when known, as the edge logs them.
func cardSummary(ms []discovery.Model) string {
	parts := make([]string, len(ms))
	for i, m := range ms {
		parts[i] = m.ID + modelDetail(m.ContextLength, m.Caps)
	}
	return strings.Join(parts, ",")
}

// modelDetail is "(ctx N tools reasoning image)", with the parts that
// are known; "" when none is.
func modelDetail(window int, c discovery.Capabilities) string {
	var f []string
	if window > 0 {
		f = append(f, fmt.Sprintf("ctx %d", window))
	}
	f = append(f, c.Parameters()...)
	if c.Known {
		f = append(f, c.InputModalities()[1:]...) // text is implied
		if c.Embedding {
			f = append(f, "embeddings")
		}
	}
	if len(f) == 0 {
		return ""
	}
	return "(" + strings.Join(f, " ") + ")"
}
