package discovery

import (
	"strings"
	"testing"
)

func TestParseModelCardsContextWindow(t *testing.T) {
	ok := `{"object":"list","data":[
		{"object":"model","id":"vllm","max_model_len":32768,"root":"/srv/models/x","owned_by":"vllm"},
		{"object":"model","id":"openrouter","context_length":131072},
		{"object":"model","id":"both","max_model_len":4096,"context_length":8192},
		{"object":"model","id":"null-falls-back","max_model_len":null,"context_length":2048},
		{"object":"model","id":"none"}]}`
	cards, err := ParseModelCards(strings.NewReader(ok), 1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"vllm": 32768, "openrouter": 131072, "both": 4096, "null-falls-back": 2048, "none": 0}
	if len(cards) != len(want) {
		t.Fatalf("got %d cards", len(cards))
	}
	for i, c := range cards {
		if i > 0 && cards[i-1].ID > c.ID {
			t.Fatal("cards must be sorted by ID")
		}
		if c.ContextLength != want[c.ID] {
			t.Errorf("%s: window %d, want %d", c.ID, c.ContextLength, want[c.ID])
		}
	}
	for _, bad := range []string{"4096.0", `"4096"`, "-1", "0", "2147483648", "4e3", "true"} {
		doc := `{"object":"list","data":[{"object":"model","id":"m","max_model_len":` + bad + `}]}`
		if _, err := ParseModelCards(strings.NewReader(doc), 1<<20, 16); err == nil {
			t.Errorf("window %s accepted; a malformed window must fail the response", bad)
		}
	}
}

// llama-server's list, as get_res_models builds it: an Ollama-shaped
// models array beside data, and the per-slot window in meta.n_ctx, not
// the trained n_ctx_train. A router's entry has no meta, and its
// context_length is the trained length, so its window is unknown.
func TestParseModelCardsLlamaCpp(t *testing.T) {
	single := `{"models":[{"name":"qwen3.8-9b","model":"qwen3.8-9b","modified_at":"","size":"","digest":"",
		"type":"model","description":"","tags":[""],"capabilities":["completion","multimodal"],"parameters":"",
		"details":{"parent_model":"","format":"gguf","family":"","families":[""],"parameter_size":"","quantization_level":""}}],
	"object":"list","data":[{"id":"qwen3.8-9b","aliases":[],"tags":[],"object":"model",
		"architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},
		"created":1796000000,"owned_by":"llamacpp",
		"meta":{"vocab_type":2,"n_vocab":151936,"n_ctx":32768,"n_ctx_train":262144,"n_embd":4096,
			"n_params":9000000000,"size":9500000000,"ftype":"Q8_0"}}]}`
	cards, err := ParseModelCards(strings.NewReader(single), 1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].ContextLength != 32768 || !cards[0].Caps.Known || !cards[0].Caps.Image {
		t.Fatalf("got %+v", cards)
	}

	router := `{"object":"list","data":[{"id":"glm-5.3-flash","aliases":[],"tags":[],"object":"model",
		"owned_by":"llamacpp","created":1796000000,"status":{"value":"loaded","args":[]},
		"architecture":{"input_modalities":["text"],"output_modalities":["text"]},
		"source":"local","can_remove":false,"context_length":262144}]}`
	cards, err = ParseModelCards(strings.NewReader(router), 1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].ContextLength != 0 {
		t.Fatalf("router: got %+v, want the trained length ignored", cards)
	}

	for meta, want := range map[string]int{`{"n_ctx":0}`: 0, `null`: 0, `[]`: 0, `{}`: 0, `{"n_ctx":4096}`: 4096} {
		doc := `{"object":"list","data":[{"object":"model","id":"m","owned_by":"llamacpp","meta":` + meta + `}]}`
		cards, err := ParseModelCards(strings.NewReader(doc), 1<<20, 16)
		if err != nil || cards[0].ContextLength != want {
			t.Errorf("meta %s: %+v %v, want %d", meta, cards, err, want)
		}
	}
	doc := `{"object":"list","data":[{"object":"model","id":"m","owned_by":"llamacpp","meta":{"n_ctx":"4096"}}]}`
	if _, err := ParseModelCards(strings.NewReader(doc), 1<<20, 16); err == nil {
		t.Error("a malformed n_ctx must fail the response, as any window does")
	}
	// meta.n_ctx from another server is not read.
	doc = `{"object":"list","data":[{"object":"model","id":"m","owned_by":"other","meta":{"n_ctx":4096}}]}`
	if cards, err := ParseModelCards(strings.NewReader(doc), 1<<20, 16); err != nil || cards[0].ContextLength != 0 {
		t.Errorf("other server's meta read: %+v %v", cards, err)
	}
}
