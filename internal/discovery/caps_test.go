package discovery

import (
	"strings"
	"testing"
)

func parseOne(t *testing.T, card string) Model {
	t.Helper()
	ms, err := ParseModelCards(strings.NewReader(`{"object":"list","data":[`+card+`]}`), MaxResponseBytes, 4)
	if err != nil || len(ms) != 1 {
		t.Fatalf("%s: %v %v", card, ms, err)
	}
	return ms[0]
}

func TestCapabilitiesParsed(t *testing.T) {
	m := parseOne(t, `{"object":"model","id":"a","supported_parameters":["temperature","tools","reasoning","made-up"],
		"architecture":{"input_modalities":["text","image","audio"],"output_modalities":["text"]}}`)
	want := Capabilities{Known: true, Tools: true, Reasoning: true, Image: true, Audio: true}
	if m.Caps != want {
		t.Fatalf("caps %+v", m.Caps)
	}
	if got := strings.Join(m.Caps.Parameters(), ","); got != "tools,reasoning" {
		t.Fatalf("parameters %s", got)
	}
	if got := strings.Join(m.Caps.InputModalities(), ","); got != "text,image,audio" {
		t.Fatalf("inputs %s", got)
	}
	if e := parseOne(t, `{"object":"model","id":"e","architecture":{"output_modalities":["embeddings"]}}`); !e.Caps.Embedding {
		t.Fatalf("embedding %+v", e.Caps)
	}
}

// Capabilities are advisory: absent ones are unknown, and malformed ones
// are ignored rather than failing the list the way a bad window does.
func TestCapabilitiesMalformedIgnored(t *testing.T) {
	for _, card := range []string{
		`{"object":"model","id":"a"}`,
		`{"object":"model","id":"a","supported_parameters":"tools"}`,
		`{"object":"model","id":"a","supported_parameters":[1,2]}`,
		`{"object":"model","id":"a","supported_parameters":["` + strings.Repeat("x", 100) + `"]}`,
		`{"object":"model","id":"a","architecture":["image"]}`,
		`{"object":"model","id":"a","architecture":{"input_modalities":"image"}}`,
		`{"object":"model","id":"a","supported_parameters":null}`,
	} {
		if m := parseOne(t, card); m.Caps != (Capabilities{}) {
			t.Errorf("%s: %+v", card, m.Caps)
		}
	}
}

// A model served by several replicas claims only what all of those that
// report can do.
func TestIntersect(t *testing.T) {
	a := Capabilities{Known: true, Tools: true, Reasoning: true, Image: true}
	b := Capabilities{Known: true, Tools: true}
	if got := Intersect(a, Capabilities{}, b); got != (Capabilities{Known: true, Tools: true}) {
		t.Fatalf("got %+v", got)
	}
	if got := Intersect(Capabilities{}, Capabilities{}); got.Known {
		t.Fatalf("got %+v", got)
	}
}
