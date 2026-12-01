package config

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"
)

// decodeStrict decodes a mapping node with unknown fields refused, for a
// type whose UnmarshalYAML also takes a short scalar form. Node.Decode
// starts a decoder of its own that does not inherit KnownFields, so a
// typo under such a field would otherwise be dropped in silence (PLAN
// §28). field names the key in errors: line numbers here count from the
// re-encoded fragment, not the file.
func decodeStrict(node *yaml.Node, field string, out any) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}
