package composefs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"

	"go.yaml.in/yaml/v3"
)

// MaxExpandedBytes bounds what the files of one import may expand to once the
// YAML aliases (YAML 1.2 §3.2.2.2: an alias is a second use of an anchored
// node) are resolved, in scalar bytes counted at every use. The compose
// loader counts nodes, not bytes: one 512 KiB scalar aliased 1000 times is a
// 522 KiB file that resolves to half a GiB. It is the size of the largest
// import, so a document that fits the input bound is never refused.
const MaxExpandedBytes = MaxTotalBytes

// ErrExpansion is the refusal of a set whose aliases expand too far.
var ErrExpansion = errors.New("composefs: YAML aliases expand to more than the allowed size")

// CheckExpansion refuses files whose YAML (or JSON) documents resolve, with
// every alias counted at every use, to more than MaxExpandedBytes of scalars.
// It never builds the resolved document: the size of each node is computed
// once (an alias reuses its target's), so the cost follows the input, not
// the expansion. A file that does not parse is left to the compose loader,
// which reports it.
func CheckExpansion(files []File) error {
	var total int64
	for _, f := range files {
		if f.Name == ".env" {
			continue
		}
		n, ok := expandedSize(f.Data)
		if !ok {
			return fmt.Errorf("%w (in %q)", ErrExpansion, f.Name)
		}
		total += n
		if total > MaxExpandedBytes {
			return fmt.Errorf("%w (in %q)", ErrExpansion, f.Name)
		}
	}
	return nil
}

// sat is the saturation value of a size: far above any bound, far below
// overflow.
const sat = int64(math.MaxInt64 / 4)

// expandedSize returns the scalar bytes of every document of data, aliases
// counted at every use, saturating; ok is false when it exceeds the bound.
func expandedSize(data []byte) (int64, bool) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var total int64
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return total, true
			}
			return total, true // unparsable: the loader refuses it
		}
		w := &sizer{memo: map[*yaml.Node]int64{}, active: map[*yaml.Node]bool{}}
		total += w.size(&doc)
		if total > MaxExpandedBytes {
			return total, false
		}
	}
}

type sizer struct {
	memo   map[*yaml.Node]int64
	active map[*yaml.Node]bool
}

// add sums two sizes, each at most sat, and saturates at sat (two sats are far
// below overflow).
func add(a, b int64) int64 { return min(a+b, sat) }

func (w *sizer) size(n *yaml.Node) int64 {
	if n == nil {
		return 0
	}
	if v, ok := w.memo[n]; ok {
		return v
	}
	var out int64
	switch n.Kind {
	case yaml.AliasNode:
		if n.Alias == nil || w.active[n.Alias] {
			return sat // unknown or cyclic: the loader refuses it; never recurse
		}
		w.active[n.Alias] = true
		out = w.size(n.Alias)
		delete(w.active, n.Alias)
	case yaml.ScalarNode:
		out = int64(len(n.Value))
	default: // document, sequence, mapping: the sum of the children
		for _, c := range n.Content {
			out = add(out, w.size(c))
			if out >= sat {
				break
			}
		}
	}
	w.memo[n] = out
	return out
}
