package accounting

import "encoding/json"

// Anthropic excludes cache reads and writes from input_tokens. Only
// reads count as cache hits, but both contribute to the prompt size.
type messageCounts struct {
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Read    *int64 `json:"cache_read_input_tokens"`
	Created *int64 `json:"cache_creation_input_tokens"`
}

func (c messageCounts) usage() Usage {
	if c.Input == nil || c.Output == nil || *c.Input < 0 || *c.Output < 0 {
		return Usage{}
	}
	input := clampUsage(*c.Input)
	var cached int64
	if c.Read != nil {
		cached = clampUsage(*c.Read)
		input += cached
	}
	if c.Created != nil {
		input += clampUsage(*c.Created)
	}
	u := normalizeUsage(input, *c.Output, 0, nil, nil)
	u.Cached = cached
	return u
}

// ParseMessageUsage reads a buffered Messages reply.
func ParseMessageUsage(body []byte) Usage {
	var msg struct {
		Usage messageCounts `json:"usage"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return Usage{}
	}
	return msg.Usage.usage()
}

// MessageStream retains the input counts across SSE events. The initial
// output count is provisional, so a disconnect before message_delta
// still incurs the unknown-usage charge.
type MessageStream struct {
	start messageCounts
}

// Observe returns a complete snapshot when a cumulative output count arrives.
func (s *MessageStream) Observe(data []byte) Usage {
	var event struct {
		Type    string `json:"type"`
		Message struct {
			Usage messageCounts `json:"usage"`
		} `json:"message"`
		Usage messageCounts `json:"usage"`
	}
	if len(data) == 0 || json.Unmarshal(data, &event) != nil {
		return Usage{}
	}
	switch event.Type {
	case "message_start":
		s.start = event.Message.Usage
	case "message_delta":
		c := event.Usage
		if c.Input == nil {
			c.Input = s.start.Input
		}
		if c.Read == nil {
			c.Read = s.start.Read
		}
		if c.Created == nil {
			c.Created = s.start.Created
		}
		return c.usage()
	}
	return Usage{}
}
