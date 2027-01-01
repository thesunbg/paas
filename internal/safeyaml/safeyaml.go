// Package safeyaml decodes YAML files written by tenants with bounded cost.
package safeyaml

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// Limits of a file. Aliases and merge keys count each time they are used: what
// is bounded is the size of the expanded document.
const (
	MaxSize      = 256 << 10
	maxNodes     = 20_000
	maxKeys      = 1000
	maxTextBytes = 4 << 20
)

var errTooLarge = errors.New("the file is too large once its aliases are expanded")

// Unmarshal is yaml.Unmarshal for untrusted input. yaml.v3 compares all the keys
// of a mapping with each other, and panics on some keys that are not scalars, so
// the parsed tree is checked before it is decoded.
func Unmarshal(data []byte, out any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("invalid YAML: %v", p)
		}
	}()
	if len(data) > MaxSize {
		return fmt.Errorf("the file is larger than %d KB", MaxSize>>10)
	}
	var doc yaml.Node // the plain tree: no aliases followed, no key checks
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if doc.Kind == 0 {
		return nil // empty file
	}
	if err := (&checker{open: map[*yaml.Node]bool{}}).check(&doc); err != nil {
		return err
	}
	return doc.Decode(out)
}

type checker struct {
	nodes, text int
	open        map[*yaml.Node]bool // anchors being expanded
}

func (c *checker) check(n *yaml.Node) error {
	c.nodes++
	c.text += len(n.Value)
	if c.nodes > maxNodes || c.text > maxTextBytes {
		return errTooLarge
	}
	switch n.Kind {
	case yaml.AliasNode:
		if n.Alias == nil || c.open[n.Alias] {
			return fmt.Errorf("line %d: anchor %q contains itself", n.Line, n.Value)
		}
		c.open[n.Alias] = true
		defer delete(c.open, n.Alias)
		return c.check(n.Alias)
	case yaml.MappingNode:
		if len(n.Content)/2 > maxKeys {
			return fmt.Errorf("line %d: more than %d keys", n.Line, maxKeys)
		}
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.AliasNode && k.Alias != nil {
				k = k.Alias
			}
			if k.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: a key must be a plain value", n.Content[i].Line)
			}
			if seen[k.Value] && k.Tag != "!!merge" {
				return fmt.Errorf("line %d: key %q is repeated", n.Content[i].Line, k.Value)
			}
			seen[k.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := c.check(child); err != nil {
			return err
		}
	}
	return nil
}
