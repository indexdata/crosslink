package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/indexdata/crosslink/directory/auth"
	"github.com/indexdata/crosslink/directory/db"
	"github.com/indexdata/crosslink/directory/policy"
	"github.com/indexdata/crosslink/directory/storedconfig"
)

// maxAncestorDepth bounds the parent chain: a branch's grandparent is the
// consortium, the top of the entry hierarchy.
const maxAncestorDepth = 2

// loadAncestors loads the stored configuration of the parents and
// grandparents of entries, with one query per level.
func loadAncestors(ctx context.Context, queries *db.Queries, entries []Entry) (map[uuid.UUID]db.Entry, error) {
	ancestors := map[uuid.UUID]db.Entry{}
	var pending []uuid.UUID
	queued := map[uuid.UUID]bool{}
	queue := func(id *uuid.UUID) {
		if id != nil && !queued[*id] {
			queued[*id] = true
			pending = append(pending, *id)
		}
	}
	for i := range entries {
		queue(entries[i].Parent)
	}
	for depth := 0; depth < maxAncestorDepth && len(pending) > 0; depth++ {
		loaded, err := queries.EntriesByIds(ctx, pending)
		if err != nil {
			return nil, fmt.Errorf("load ancestor entries: %w", err)
		}
		pending = nil
		for _, entry := range loaded {
			ancestors[entry.ID] = entry
			queue(entry.Parent)
		}
	}
	return ancestors, nil
}

// resolveInheritance replaces each entry's configuration containers and
// annotated lists, such as closures, with their merged view. configs holds
// each entry's stored containers.
//
// Ancestors whose sensitive data the caller may not see are sanitized before
// the merge. The caller must still sanitize each resolved entry according to
// its own visibility.
func (a ApiImpl) resolveInheritance(ctx context.Context, queries *db.Queries, authData *auth.AuthData, entries []Entry, configs []storedconfig.Configs) error {
	if a.inheritance == nil || len(entries) == 0 {
		return nil
	}
	ancestors, err := loadAncestors(ctx, queries, entries)
	if err != nil {
		return err
	}
	for id, ancestor := range ancestors {
		if canSeeSensitiveEntry(authData, ancestor.Tenant) {
			continue
		}
		if ancestor.Configs, err = sanitizeConfigs(ancestor.Configs); err != nil {
			return fmt.Errorf("sanitize ancestor entry %s: %w", id, err)
		}
		ancestors[id] = ancestor
	}
	closurePolicy, inheritClosures := a.inheritance.List(policy.ListClosures)
	var ancestorClosures map[uuid.UUID][]Closure
	if inheritClosures {
		if ancestorClosures, err = loadClosures(ctx, queries, ancestors); err != nil {
			return err
		}
	}
	for i := range entries {
		entry := &entries[i]
		chain := []policy.Level{{Configs: configs[i]}}
		if entry.Type != nil {
			chain[0].Type = string(*entry.Type)
		}
		var closures [][]Closure
		if inheritClosures {
			closures = append(closures, derefOrDefault(entry.Closures, nil))
		}
		for parent := entry.Parent; parent != nil && len(chain) <= maxAncestorDepth; {
			ancestor, ok := ancestors[*parent]
			if !ok {
				break
			}
			chain = append(chain, policy.Level{
				Type:    ancestor.Type,
				Configs: ancestor.Configs,
			})
			if inheritClosures {
				closures = append(closures, ancestorClosures[ancestor.ID])
			}
			parent = ancestor.Parent
		}
		if inheritClosures {
			if entry.Closures, err = resolveClosures(closurePolicy, chain, closures); err != nil {
				return fmt.Errorf("resolve closures of entry %s: %w", entry.Id, err)
			}
		}
		resolved, err := a.inheritance.Resolve(chain)
		if err != nil {
			return fmt.Errorf("resolve entry %s: %w", entry.Id, err)
		}
		if err := applyConfigs(entry, resolved); err != nil {
			return fmt.Errorf("apply resolved configuration to entry %s: %w", entry.Id, err)
		}
	}
	return nil
}

// sanitizeConfigs returns an ancestor's stored containers with their protected
// fields hidden. The result also holds other Entry properties, which Resolve
// ignores on ancestors.
func sanitizeConfigs(configs storedconfig.Configs) (storedconfig.Configs, error) {
	var entry Entry
	if err := applyConfigs(&entry, configs); err != nil {
		return nil, err
	}
	if err := sanitizeEntry(&entry); err != nil {
		return nil, err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var sanitized storedconfig.Configs
	if err := json.Unmarshal(data, &sanitized); err != nil {
		return nil, err
	}
	return sanitized, nil
}

// loadClosures loads the closures stored on the ancestors, keyed by entry,
// with one query.
func loadClosures(ctx context.Context, queries *db.Queries, ancestors map[uuid.UUID]db.Entry) (map[uuid.UUID][]Closure, error) {
	if len(ancestors) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, 0, len(ancestors))
	for id := range ancestors {
		ids = append(ids, id)
	}
	rows, err := queries.ListClosuresByEntries(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load ancestor closures: %w", err)
	}
	closures := map[uuid.UUID][]Closure{}
	for _, row := range rows {
		closures[row.Entry] = append(closures[row.Entry], closureFromRow(row))
	}
	return closures, nil
}

// resolveClosures merges the closures stored along chain, as the closures
// policy directs, and sorts them by start date, end date and ID. levels holds
// each chain level's own closures. An entry without closures stores none, so
// empty levels are passed as nil.
func resolveClosures(field policy.Field, chain []policy.Level, levels [][]Closure) (*[]Closure, error) {
	types := make([]string, len(chain))
	for i, level := range chain {
		types[i] = level.Type
		if len(levels[i]) == 0 {
			levels[i] = nil
		}
	}
	resolved, err := policy.ResolveList(field, types, levels)
	if err != nil {
		return nil, err
	}
	if len(resolved) == 0 {
		// Omit empty arrays, as for stored closures.
		return nil, nil
	}
	// The resolved slice may be an ancestor's, shared with other entries.
	merged := slices.Clone(resolved)
	slices.SortStableFunc(merged, func(a, b Closure) int {
		if c := a.StartDate.Compare(b.StartDate.Time); c != 0 {
			return c
		}
		if c := a.EndDate.Compare(b.EndDate.Time); c != 0 {
			return c
		}
		return strings.Compare(idString(a.Id), idString(b.Id))
	})
	return &merged, nil
}

func idString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// applyConfigs replaces the entry's configuration, clearing any container
// absent from configs.
func applyConfigs(entry *Entry, configs map[string]json.RawMessage) error {
	var err error
	if entry.IllConfig, err = unmarshalJSONObject[IllConfig](configs["illConfig"]); err != nil {
		return fmt.Errorf("decode illConfig: %w", err)
	}
	if entry.LmsConfig, err = unmarshalJSONObject[LmsConfig](configs["lmsConfig"]); err != nil {
		return fmt.Errorf("decode lmsConfig: %w", err)
	}
	if entry.CatalogConfig, err = unmarshalJSONObject[CatalogConfig](configs["catalogConfig"]); err != nil {
		return fmt.Errorf("decode catalogConfig: %w", err)
	}
	if entry.HoldingsPolicy, err = unmarshalJSONObject[HoldingsPolicy](configs["holdingsPolicy"]); err != nil {
		return fmt.Errorf("decode holdingsPolicy: %w", err)
	}
	if entry.DiscoveryConfig, err = unmarshalJSONObject[DiscoveryConfig](configs["discoveryConfig"]); err != nil {
		return fmt.Errorf("decode discoveryConfig: %w", err)
	}
	return nil
}

// checkConfigWrite returns a client-facing message if the request violates the
// write policy for entryType. It compares the supplied request properties with
// the entry's local configuration (nil for a new entry).
func (a ApiImpl) checkConfigWrite(entryType string, supplied map[string]json.RawMessage, stored storedconfig.Configs) (string, error) {
	if a.inheritance == nil {
		return "", nil
	}
	violations, err := a.inheritance.CheckWrite(entryType, supplied, stored)
	if err != nil {
		return "", err
	}
	return policy.ViolationMessage(violations), nil
}

// resolveInheritParam reports whether a GET should return merged values.
func resolveInheritParam(value *bool) bool {
	return value == nil || *value
}
