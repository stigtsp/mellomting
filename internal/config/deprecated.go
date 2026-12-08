package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// RewriteDeprecatedKeys updates schema keys in a configuration document and
// returns their original paths. Backend and model names are operator data,
// even when a name happens to be "servers" or "agents".
func RewriteDeprecatedKeys(root *yaml.Node) ([]string, error) {
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	var paths []string
	rename := func(mapping *yaml.Node, prefix, old, current string) error {
		if mapping.Kind != yaml.MappingNode {
			return nil
		}
		var former *yaml.Node
		var hasCurrent bool
		for i := 0; i < len(mapping.Content); i += 2 {
			key := mapping.Content[i]
			if key.Kind != yaml.ScalarNode {
				continue
			}
			switch key.Value {
			case old:
				former = key
			case current:
				hasCurrent = true
			}
		}
		if former == nil {
			return nil
		}
		if hasCurrent {
			return fmt.Errorf("%s%s: the former name of %s; give only %s", prefix, old, current, current)
		}
		former.Value = current
		paths = append(paths, prefix+old)
		return nil
	}
	if err := rename(root, "", "agents", "connectors"); err != nil {
		return nil, err
	}
	if err := rename(root, "", "servers", "backends"); err != nil {
		return nil, err
	}
	if root.Kind != yaml.MappingNode {
		return paths, nil
	}
	for i := 0; i < len(root.Content); i += 2 {
		section := root.Content[i+1]
		switch root.Content[i].Value {
		case "attach":
			if err := rename(section, "attach.", "servers", "backends"); err != nil {
				return nil, err
			}
		case "models":
			if section.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j < len(section.Content); j += 2 {
				if err := rename(section.Content[j+1], "models."+section.Content[j].Value+".", "servers", "backends"); err != nil {
					return nil, err
				}
			}
		}
	}
	return paths, nil
}
