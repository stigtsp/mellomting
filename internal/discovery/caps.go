package discovery

import (
	"bytes"
	"encoding/json"
	"slices"
)

// Capabilities are what a server reports a model can do, in the
// spelling OpenRouter's model list uses: supported_parameters for
// request features and architecture.input_modalities for what a prompt
// may contain. vLLM reports none of this; SGLang's and Ollama's own APIs
// do, and an agent relays what they report on its cards
// (MODEL_METADATA_DESIGN §3a).
type Capabilities struct {
	// Known is false when the server reported nothing; the flags are
	// then all false and mean "unknown", not "unsupported".
	Known     bool
	Tools     bool // supported_parameters "tools"
	Reasoning bool // supported_parameters "reasoning"
	Image     bool // input_modalities "image"
	Audio     bool // input_modalities "audio"
	Video     bool // input_modalities "video"
	Embedding bool // output_modalities "embeddings": not a chat model
}

// Bounds on the capability fields of one card. A list longer than this,
// as OpenRouter-style servers send with every sampling parameter, is
// read up to the bound.
const (
	maxCapEntries   = 64
	maxCapNameBytes = 64
)

type architectureEntry struct {
	InputModalities  json.RawMessage `json:"input_modalities"`
	OutputModalities json.RawMessage `json:"output_modalities"`
}

// capabilities reads a card's capability fields; values other than the
// ones Capabilities names are ignored. They are advisory:
// unlike the context window, a malformed one is ignored rather than
// failing the list, since a server that sends them in some other shape
// still serves its models.
func capabilities(params, arch json.RawMessage) Capabilities {
	var c Capabilities
	if p, ok := stringList(params); ok {
		c.Known = true
		c.Tools = slices.Contains(p, "tools")
		c.Reasoning = slices.Contains(p, "reasoning")
	}
	if a := bytes.TrimSpace(arch); len(a) > 0 && a[0] == '{' {
		var e architectureEntry
		if json.Unmarshal(a, &e) == nil {
			if in, ok := stringList(e.InputModalities); ok {
				c.Known = true
				c.Image = slices.Contains(in, "image")
				c.Audio = slices.Contains(in, "audio")
				c.Video = slices.Contains(in, "video")
			}
			if out, ok := stringList(e.OutputModalities); ok {
				c.Known = true
				c.Embedding = slices.Contains(out, "embeddings") && !slices.Contains(out, "text")
			}
		}
	}
	return c
}

// stringList decodes a JSON array of short strings, keeping the first
// maxCapEntries; false when raw is absent, null or not such an array.
func stringList(raw json.RawMessage) ([]string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var all []json.RawMessage
	if json.Unmarshal(raw, &all) != nil {
		return nil, false
	}
	out := make([]string, 0, min(len(all), maxCapEntries))
	for _, r := range all[:min(len(all), maxCapEntries)] {
		s, err := decodeJSONString(r)
		if err != nil || len(s) > maxCapNameBytes {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// Parameters is the supported_parameters list for c, in a fixed order;
// nil when unknown.
func (c Capabilities) Parameters() []string {
	if !c.Known {
		return nil
	}
	out := []string{}
	if c.Tools {
		out = append(out, "tools")
	}
	if c.Reasoning {
		out = append(out, "reasoning")
	}
	return out
}

// InputModalities is the input_modalities list for c; nil when unknown.
func (c Capabilities) InputModalities() []string {
	if !c.Known {
		return nil
	}
	if c.Embedding && !c.Image && !c.Audio && !c.Video {
		return []string{"text"}
	}
	out := []string{"text"}
	if c.Image {
		out = append(out, "image")
	}
	if c.Audio {
		out = append(out, "audio")
	}
	if c.Video {
		out = append(out, "video")
	}
	return out
}

// OutputModalities is the output_modalities list for c; nil when
// unknown.
func (c Capabilities) OutputModalities() []string {
	if !c.Known {
		return nil
	}
	if c.Embedding {
		return []string{"embeddings"}
	}
	return []string{"text"}
}

// Intersect is what every one of several replicas can do: a request may
// land on any of them. Replicas that report nothing do not veto the
// others, as for the context window (MODEL_METADATA_DESIGN §1).
func Intersect(cs ...Capabilities) Capabilities {
	var out Capabilities
	for _, c := range cs {
		if !c.Known {
			continue
		}
		if !out.Known {
			out = c
			continue
		}
		out.Tools = out.Tools && c.Tools
		out.Reasoning = out.Reasoning && c.Reasoning
		out.Image = out.Image && c.Image
		out.Audio = out.Audio && c.Audio
		out.Video = out.Video && c.Video
		out.Embedding = out.Embedding && c.Embedding
	}
	return out
}
