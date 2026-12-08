package policy

import (
	"encoding/json"
	"fmt"
)

// Mask is what a caller who may not see a protected value gets in its place
// when the value is set. An unset or empty value is left as it is, so the
// mask also tells such a caller that there is a value.
const Mask = "***"

var (
	maskedValue = json.RawMessage(`"` + Mask + `"`)
	emptyString = json.RawMessage(`""`)
)

// redact returns what a caller who may not see the protected value gets in
// its place.
func redact(value json.RawMessage) json.RawMessage {
	if isNull(value) || jsonEqual(value, emptyString) {
		return value
	}
	return maskedValue
}

// Level is one entry's stored configuration within an inheritance chain.
type Level struct {
	// Type is the entry type.
	Type string
	// Tenant is the owning tenant; nil for an unowned entry.
	Tenant *string
	// Configs maps a container name to its stored JSON object. A missing
	// container means the entry stores no value for it.
	Configs map[string]json.RawMessage
	// Redact hides this entry's protected values: one that is set is resolved
	// as Mask, so that redaction never changes which entry supplies a merge
	// unit.
	Redact bool
}

// Resolve merges the annotated containers of chain[0] with the values its
// ancestors may pass down. chain lists the entry first, then its parent and
// grandparent; a chain may stop early when a parent is missing.
//
// Containers without a policy are returned exactly as chain[0] stores them.
// For each field or merge unit, the nearest entry that stores any of its
// fields supplies all of them. A winning off value is omitted. Protected
// values are never taken from an entry with a different tenant. Arrays with
// x-inherit-lists merge are resolved with ResolveList.
func (p *Policy) Resolve(chain []Level) (map[string]json.RawMessage, error) {
	if len(chain) == 0 {
		return nil, fmt.Errorf("resolve inheritance: empty chain")
	}
	result := map[string]json.RawMessage{}
	for name, value := range chain[0].Configs {
		if _, annotated := p.containers[name]; !annotated {
			result[name] = value
		}
	}
	for _, name := range p.names {
		value, err := p.containers[name].resolve(chain)
		if err != nil {
			return nil, err
		}
		if value != nil {
			result[name] = value
		}
	}
	return result, nil
}

func (c *Container) resolve(chain []Level) (json.RawMessage, error) {
	if c.Atomic {
		for i, level := range chain {
			if i > 0 && !c.Eligible(level.Type) {
				break
			}
			if value, ok := level.Configs[c.Name]; ok && !isNull(value) {
				return value, nil
			}
		}
		return nil, nil
	}

	levels := make([]map[string]json.RawMessage, len(chain))
	for i, level := range chain {
		value, ok := level.Configs[c.Name]
		if !ok || isNull(value) {
			continue
		}
		if err := json.Unmarshal(value, &levels[i]); err != nil {
			return nil, fmt.Errorf("resolve inheritance: decode %s: %w", c.Name, err)
		}
		if levels[i] == nil {
			levels[i] = map[string]json.RawMessage{}
		}
	}

	merged := map[string]json.RawMessage{}
	done := map[string]bool{}
	for _, children := range levels {
		for child := range children {
			field := c.Child(child)
			item := child
			if field.Unit != "" {
				item = "unit:" + field.Unit
			}
			if done[item] {
				continue
			}
			done[item] = true
			if field.Lists == ListsMerge {
				if err := c.resolveMergedList(chain, levels, child, field, merged); err != nil {
					return nil, err
				}
				continue
			}
			members := []string{child}
			if field.Unit != "" {
				members = c.unitMembers(field.Unit)
			}
			c.resolveItem(chain, levels, field, members, merged)
		}
	}

	for child, value := range merged {
		if offValue := c.Child(child).OffValue; offValue != nil && jsonEqual(value, offValue) {
			delete(merged, child)
		}
	}
	if len(merged) == 0 && levels[0] == nil {
		return nil, nil
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("resolve inheritance: encode %s: %w", c.Name, err)
	}
	return data, nil
}

// resolveItem copies the members of one field or merge unit from the nearest
// eligible entry that stores any of them.
func (c *Container) resolveItem(chain []Level, levels []map[string]json.RawMessage, field Field, members []string, merged map[string]json.RawMessage) {
	for i, children := range levels {
		if i > 0 && (field.Root == RootNone || !field.Eligible(chain[i].Type)) {
			return
		}
		if !storesAny(children, members) {
			continue
		}
		for _, member := range members {
			value, ok := children[member]
			if !ok {
				continue
			}
			if c.Child(member).Protected {
				if i > 0 && !sameTenant(chain[0].Tenant, chain[i].Tenant) {
					continue
				}
				if chain[i].Redact {
					value = redact(value)
				}
			}
			merged[member] = value
		}
		return
	}
}

// resolveMergedList joins the arrays that the eligible entries store for child.
func (c *Container) resolveMergedList(chain []Level, levels []map[string]json.RawMessage, child string, field Field, merged map[string]json.RawMessage) error {
	types := make([]string, len(chain))
	lists := make([][]any, len(chain))
	for i, children := range levels {
		types[i] = chain[i].Type
		value, ok := children[child]
		if !ok || isNull(value) {
			continue
		}
		if err := json.Unmarshal(value, &lists[i]); err != nil {
			return fmt.Errorf("resolve inheritance: decode %s.%s: %w", c.Name, child, err)
		}
		if lists[i] == nil {
			lists[i] = []any{}
		}
	}
	result, err := ResolveList(field, types, lists)
	if err != nil {
		return fmt.Errorf("resolve inheritance: %s.%s: %w", c.Name, child, err)
	}
	if result == nil {
		return nil
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("resolve inheritance: encode %s.%s: %w", c.Name, child, err)
	}
	merged[child] = data
	return nil
}

// ResolveList resolves an array field along an inheritance chain. types lists
// the entry type of each level, the entry first; lists holds each level's
// stored array, where nil means the level stores none.
//
// Ancestors are consulted up to field.Root. With ListsHide, the nearest
// stored array is returned. With ListsMerge, the stored arrays are joined,
// ancestors first, and exact duplicates are dropped, keeping the first; an
// empty array adds nothing and blocks nothing. Items are compared by their
// JSON encoding. The result is nil when no consulted level stores an array.
// With ListsHide the result is the stored slice itself; copy it before
// modifying it.
func ResolveList[T any](field Field, types []string, lists [][]T) ([]T, error) {
	var consulted [][]T
	for i, list := range lists {
		if i > 0 && (field.Root == RootNone || i >= len(types) || !field.Eligible(types[i])) {
			break
		}
		if list == nil {
			continue
		}
		if field.Lists != ListsMerge {
			return list, nil
		}
		consulted = append(consulted, list)
	}
	if consulted == nil {
		return nil, nil
	}
	result := []T{}
	seen := map[string]bool{}
	for i := len(consulted) - 1; i >= 0; i-- {
		for _, item := range consulted[i] {
			// encoding/json sorts map keys, so equal values encode equally.
			key, err := json.Marshal(item)
			if err != nil {
				return nil, fmt.Errorf("encode list item: %w", err)
			}
			if !seen[string(key)] {
				seen[string(key)] = true
				result = append(result, item)
			}
		}
	}
	return result, nil
}

func (c *Container) unitMembers(unit string) []string {
	var members []string
	for name, field := range c.Children {
		if field.Unit == unit {
			members = append(members, name)
		}
	}
	return members
}

func storesAny(children map[string]json.RawMessage, members []string) bool {
	for _, member := range members {
		if _, ok := children[member]; ok {
			return true
		}
	}
	return false
}

// sameTenant treats two unowned entries as belonging to the same tenant: no
// tenant boundary is crossed between entries that only consortial
// administrators manage.
func sameTenant(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
