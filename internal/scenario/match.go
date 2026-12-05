package scenario

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// Sentinels for an expectation: the key must hold a non-empty string, or must not be there at all. A key that
// holds false is not absent, which is how a payment result tells "not retryable" from "no flag".
const (
	nonEmpty = "<nonempty>"
	absent   = "<absent>"
)

// match checks got against want. A map in want is a subset of the keys in got; a list must have the same length
// and match element by element; anything else must be equal after both go through JSON, so 200 in the file
// equals the JSON number 200.
func match(want, got any, path string) error {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want an object, got %s", label(path), show(got))
		}
		// Sorted, so the first mismatch reported is the same on every run.
		for _, k := range slices.Sorted(maps.Keys(w)) {
			sub := path + "." + k
			gv, present := g[k]
			if w[k] == absent {
				if present {
					return fmt.Errorf("%s: want it absent, got %s", sub, show(gv))
				}
				continue
			}
			if !present {
				return fmt.Errorf("%s: missing", sub)
			}
			if err := match(w[k], gv, sub); err != nil {
				return err
			}
		}
		return nil
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return fmt.Errorf("%s: want a list of %d, got %s", label(path), len(w), show(got))
		}
		for i := range w {
			if err := match(w[i], g[i], fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	case string:
		if w == nonEmpty {
			if s, ok := got.(string); !ok || s == "" {
				return fmt.Errorf("%s: want a non-empty string, got %s", label(path), show(got))
			}
			return nil
		}
	}
	if show(want) != show(got) {
		return fmt.Errorf("%s: want %s, got %s", label(path), show(want), show(got))
	}
	return nil
}

func label(path string) string {
	if path == "" {
		return "result"
	}
	return path
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
