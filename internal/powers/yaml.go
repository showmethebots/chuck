package powers

import (
	"bytes"
	"errors"
	"io"

	"go.yaml.in/yaml/v3"
)

// Bounds on a YAML file: how many values it holds, keys and what its
// aliases stand for counted, how much text, and how deep they nest.
const (
	MaxYAMLValues = 20_000
	MaxYAMLText   = 256 << 10
	MaxYAMLDepth  = 20
)

// ReadYAML reads one YAML document without decoding it, and refuses one no
// real file is like: over the bounds, or with a key that repeats or is not a
// plain value. Decoding costs far more than the file's size when it is made
// to (an error for every pair of equal keys, an alias of aliases), so this
// comes first for a file a pull request can write.
func ReadYAML(b []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc, more yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one YAML document")
	}
	var c yamlCount
	if err := c.add(&doc, 0); err != nil {
		return nil, err
	}
	return &doc, nil
}

// yamlCount is what a walk of a file has seen so far.
type yamlCount struct{ values, text int }

// add walks a value, its aliases followed. It stops at the first bound it
// passes, so an alias inside itself ends too.
func (c *yamlCount) add(n *yaml.Node, depth int) error {
	if n.Kind == yaml.AliasNode {
		return c.add(n.Alias, depth)
	}
	c.values++
	c.text += len(n.Value)
	if c.values > MaxYAMLValues || c.text > MaxYAMLText || depth > MaxYAMLDepth+1 {
		return errors.New("more YAML than chuck reads: too many values, too much text or too deep")
	}
	keys := map[string]bool{}
	for i, v := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 {
			k := v
			if k.Kind == yaml.AliasNode {
				k = k.Alias
			}
			if k.Kind != yaml.ScalarNode {
				return errors.New("a YAML key that is not a plain value")
			}
			if keys[k.Value] {
				return errors.New("a YAML key given twice")
			}
			keys[k.Value] = true
		}
		if err := c.add(v, depth+1); err != nil {
			return err
		}
	}
	return nil
}
