package policy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"

	"github.com/indexdata/crosslink/directory/policy"
)

func loadPolicy(t *testing.T) *policy.Policy {
	t.Helper()
	spec, err := openapi3.NewLoader().LoadFromFile("../api.yaml")
	require.NoError(t, err)
	compiled, err := policy.Compile(spec)
	require.NoError(t, err)
	return compiled
}

func TestCompilePolicyTable(t *testing.T) {
	p := loadPolicy(t)
	require.Equal(t, []string{"catalogConfig", "discoveryConfig", "holdingsPolicy", "illConfig", "lmsConfig"}, p.Containers())
	all := []string{policy.TypeConsortium, policy.TypeInstitution, policy.TypeBranch}
	for _, tc := range []struct {
		container, child string
		root             string
		editable         []string
		unit             string
	}{
		{"catalogConfig", "profile", policy.TypeInstitution, []string{policy.TypeConsortium, policy.TypeInstitution}, ""},
		{"catalogConfig", "sru", policy.TypeInstitution, []string{policy.TypeConsortium, policy.TypeInstitution}, "catalogEndpoint"},
		{"catalogConfig", "zoom", policy.TypeInstitution, []string{policy.TypeConsortium, policy.TypeInstitution}, "catalogEndpoint"},
		{"lmsConfig", "itemLocation", policy.TypeInstitution, []string{policy.TypeInstitution}, ""},
		{"lmsConfig", "address", policy.TypeInstitution, []string{policy.TypeInstitution}, "ncipConnection"},
		{"lmsConfig", "fromAgencyAuthentication", policy.TypeInstitution, []string{policy.TypeInstitution}, "ncipConnection"},
		{"lmsConfig", "requesterPickupLocation", policy.RootNone, []string{policy.TypeInstitution, policy.TypeBranch}, ""},
		{"lmsConfig", "supplierPickupLocation", policy.RootNone, []string{policy.TypeInstitution, policy.TypeBranch}, ""},
		{"lmsConfig", "pickLocationCodes", policy.RootNone, []string{policy.TypeInstitution, policy.TypeBranch}, ""},
		{"illConfig", "maxRequestsPerPatron", policy.TypeConsortium, []string{policy.TypeConsortium, policy.TypeInstitution}, ""},
		{"illConfig", "iso18626Url", policy.TypeInstitution, []string{policy.TypeConsortium, policy.TypeInstitution}, "iso18626Peer"},
		{"illConfig", "iso18626Vendor", policy.TypeInstitution, []string{policy.TypeConsortium, policy.TypeInstitution}, "iso18626Peer"},
		{"illConfig", "isPickupLocation", policy.RootNone, []string{policy.TypeInstitution, policy.TypeBranch}, ""},
		{"illConfig", "loadBalancingPolicy", policy.RootNone, []string{policy.TypeConsortium}, ""},
	} {
		container, ok := p.Container(tc.container)
		require.True(t, ok, tc.container)
		field := container.Child(tc.child)
		require.Equal(t, tc.root, field.Root, "%s.%s root", tc.container, tc.child)
		require.Equal(t, tc.editable, field.EditableOn, "%s.%s editable", tc.container, tc.child)
		require.Equal(t, tc.unit, field.Unit, "%s.%s unit", tc.container, tc.child)
		for _, entryType := range all {
			require.Equal(t, contains(tc.editable, entryType), field.Editable(entryType), "%s.%s on %s", tc.container, tc.child, entryType)
		}
	}
	holdings, _ := p.Container("holdingsPolicy")
	require.True(t, holdings.Atomic)
	require.Equal(t, policy.TypeInstitution, holdings.Root)
	lms, _ := p.Container("lmsConfig")
	require.True(t, lms.Child("fromAgencyAuthentication").Protected)
	require.JSONEq(t, `"default"`, string(lms.Child("ncipVersion").OffValue))
	ill, _ := p.Container("illConfig")
	require.JSONEq(t, `0`, string(ill.Child("defaultLoanPeriod").OffValue))
	require.Nil(t, ill.Child("minimumCost").OffValue)
	require.Equal(t, policy.ListsHide, ill.Child("lendersOfLastResort").Lists, "arrays hide ancestors' arrays by default")

	closures, ok := p.List("closures")
	require.True(t, ok)
	require.Equal(t, policy.TypeConsortium, closures.Root)
	require.Equal(t, policy.ListsMerge, closures.Lists)
	_, ok = p.List("symbols")
	require.False(t, ok, "unannotated entry lists do not inherit")
}

func TestCompileRejectsInvalidAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*openapi3.T)
		err  string
	}{
		{"unknown root", func(s *openapi3.T) {
			s.Components.Schemas["EntryProperties"].Value.Properties["lmsConfig"].Value.Extensions["x-inheritance-root"] = "Region"
		}, `unknown x-inheritance-root "Region"`},
		{"branch root", func(s *openapi3.T) {
			s.Components.Schemas["EntryProperties"].Value.Properties["lmsConfig"].Value.Extensions["x-inheritance-root"] = "Branch"
		}, `unknown x-inheritance-root "Branch"`},
		{"unknown editable type", func(s *openapi3.T) {
			s.Components.Schemas["EntryProperties"].Value.Properties["lmsConfig"].Value.Extensions["x-editable-on"] = []any{"Library"}
		}, `unknown entry type "Library"`},
		{"variant annotation", func(s *openapi3.T) {
			s.Components.Schemas["EntryPatch"].Value.Properties["lmsConfig"].Value.Extensions = map[string]any{"x-editable-on": []any{"Branch"}}
		}, "declare policy on EntryProperties only"},
		{"variant field without policy", func(s *openapi3.T) {
			s.Components.Schemas["LmsConfigPatch"].Value.Properties["unknownSetting"] = openapi3.NewStringSchema().NewRef()
		}, "lmsConfig.unknownSetting has no canonical policy"},
		{"inconsistent unit", func(s *openapi3.T) {
			s.Components.Schemas["IllConfig"].Value.Properties["iso18626Url"].Value.Extensions["x-inheritance-root"] = "Consortium"
		}, "merge unit iso18626Peer mixes"},
		{"unknown lists mode", func(s *openapi3.T) {
			setExtension(illConfigProperty(s, "lendersOfLastResort"), "x-inherit-lists", "append")
		}, "x-inherit-lists must be hide or merge"},
		{"lists on non-array", func(s *openapi3.T) {
			setExtension(illConfigProperty(s, "minimumCost"), "x-inherit-lists", "merge")
		}, "illConfig.minimumCost: x-inherit-lists is only supported on arrays"},
		{"merge in unit", func(s *openapi3.T) {
			field := illConfigProperty(s, "lendersOfLastResort")
			setExtension(field, "x-inherit-lists", "merge")
			setExtension(field, "x-merge-unit", "lenders")
		}, "x-inherit-lists merge cannot be combined with x-merge-unit"},
		{"merge with off value", func(s *openapi3.T) {
			field := illConfigProperty(s, "lendersOfLastResort")
			setExtension(field, "x-inherit-lists", "merge")
			setExtension(field, "x-off-value", []any{})
		}, "x-inherit-lists merge cannot be combined with x-off-value"},
		{"merge on protected", func(s *openapi3.T) {
			field := illConfigProperty(s, "lendersOfLastResort")
			setExtension(field, "x-inherit-lists", "merge")
			setExtension(field, "x-oapi-codegen-extra-tags", map[string]any{"protected": "true"})
		}, "x-inherit-lists merge is not supported on protected fields"},
		{"merge on atomic container", func(s *openapi3.T) {
			setExtension(s.Components.Schemas["EntryProperties"].Value.Properties["holdingsPolicy"].Value, "x-inherit-lists", "merge")
		}, "holdingsPolicy: x-inherit-lists merge is not supported on an atomic container"},
		{"entry list without root", func(s *openapi3.T) {
			delete(entryProperty(s, "closures").Extensions, "x-inheritance-root")
		}, "Entry.closures declares policy without x-inheritance-root"},
		{"entry list editability", func(s *openapi3.T) {
			setExtension(entryProperty(s, "closures"), "x-editable-on", []any{"Branch"})
		}, "Entry.closures: x-editable-on is not supported on entry lists"},
		{"entry list without resolver", func(s *openapi3.T) {
			setExtension(entryProperty(s, "addresses"), "x-inheritance-root", "Consortium")
		}, "Entry.addresses: inheritance is not implemented for this entry list"},
		{"merge on protected entry list", func(s *openapi3.T) {
			setExtension(entryProperty(s, "closures"), "x-oapi-codegen-extra-tags", map[string]any{"protected": "true"})
		}, "Entry.closures: x-inherit-lists merge is not supported on protected fields"},
		{"entry policy on non-array", func(s *openapi3.T) {
			setExtension(entryProperty(s, "id"), "x-inheritance-root", "Consortium")
		}, "Entry.id: entry policy is only supported on arrays"},
		{"variant list annotation", func(s *openapi3.T) {
			setExtension(s.Components.Schemas["EntryPatch"].Value.Properties["closures"].Value, "x-inherit-lists", "merge")
		}, "EntryPatch.closures: declare policy on EntryProperties only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := openapi3.NewLoader().LoadFromFile("../api.yaml")
			require.NoError(t, err)
			tc.edit(spec)
			_, err = policy.Compile(spec)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func illConfigProperty(s *openapi3.T, name string) *openapi3.Schema {
	return s.Components.Schemas["IllConfig"].Value.Properties[name].Value
}

// entryProperty returns a property that the Entry schema declares itself.
func entryProperty(s *openapi3.T, name string) *openapi3.Schema {
	for _, member := range s.Components.Schemas["Entry"].Value.AllOf {
		if property, ok := member.Value.Properties[name]; ok {
			return property.Value
		}
	}
	panic("Entry property not found: " + name)
}

func setExtension(schema *openapi3.Schema, name string, value any) {
	if schema.Extensions == nil {
		schema.Extensions = map[string]any{}
	}
	schema.Extensions[name] = value
}

func level(entryType string, tenant string, configs string) policy.Level {
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(configs), &parsed); err != nil {
		panic(err)
	}
	var owner *string
	if tenant != "" {
		owner = &tenant
	}
	return policy.Level{Type: entryType, Tenant: owner, Configs: parsed}
}

func resolve(t *testing.T, p *policy.Policy, chain ...policy.Level) map[string]any {
	t.Helper()
	resolved, err := p.Resolve(chain)
	require.NoError(t, err)
	data, err := json.Marshal(resolved)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

func TestResolveBoundariesAndExceptions(t *testing.T) {
	p := loadPolicy(t)
	consortium := level(policy.TypeConsortium, "C", `{
		"illConfig": {"maxRequestsPerPatron": 10, "iso18626Url": "https://consortium/iso", "loadBalancingPolicy": "deficit", "isPickupLocation": true, "lendersOfLastResort": [{"authority":"ISIL","symbol":"LAST"}]},
		"catalogConfig": {"profile": "Koha"}
	}`)
	institution := level(policy.TypeInstitution, "T", `{
		"illConfig": {"iso18626Url": "https://inst/iso"},
		"lmsConfig": {"vendor": "Horizon", "address": "https://ncip", "fromAgency": "INST", "fromAgencyAuthentication": "secret", "requesterPickupLocation": "MAIN", "itemLocation": "STACKS"},
		"holdingsPolicy": {"locations": []}
	}`)
	branch := level(policy.TypeBranch, "T", `{"lmsConfig": {"requesterPickupLocation": "BR1"}, "name": "kept"}`)

	got := resolve(t, p, institution, consortium)
	require.Equal(t, map[string]any{
		"maxRequestsPerPatron": 10.0,
		"iso18626Url":          "https://inst/iso",
		"lendersOfLastResort":  []any{map[string]any{"authority": "ISIL", "symbol": "LAST"}},
	}, got["illConfig"], "consortium ILL values inherit except ISO peer, load balancing and pickup flag")
	require.NotContains(t, got, "catalogConfig", "consortium catalog configuration is not inherited")

	got = resolve(t, p, branch, institution, consortium)
	require.Equal(t, "kept", got["name"], "unannotated values pass through")
	require.Equal(t, map[string]any{
		"vendor": "Horizon", "address": "https://ncip", "fromAgency": "INST", "fromAgencyAuthentication": "secret",
		"requesterPickupLocation": "BR1", "itemLocation": "STACKS",
	}, got["lmsConfig"])
	require.Equal(t, map[string]any{
		"maxRequestsPerPatron": 10.0,
		"iso18626Url":          "https://inst/iso",
		"lendersOfLastResort":  []any{map[string]any{"authority": "ISIL", "symbol": "LAST"}},
	}, got["illConfig"])
	require.Equal(t, map[string]any{"locations": []any{}}, got["holdingsPolicy"])

	got = resolve(t, p, level(policy.TypeInstitution, "", `{}`))
	require.Empty(t, got, "nothing to inherit leaves fields unset")
}

func TestResolveMergeUnitsAndArrays(t *testing.T) {
	p := loadPolicy(t)
	institution := level(policy.TypeInstitution, "T", `{
		"lmsConfig": {"vendor": "Horizon", "ncipVersion": "1.0", "address": "A", "fromAgency": "INST", "fromAgencyAuthentication": "secret"},
		"catalogConfig": {"sru": {"address": "https://sru"}, "queryConfig": {"type": "cql", "title": "t={term}"}},
		"illConfig": {"lendersOfLastResort": [{"authority":"ISIL","symbol":"LAST"}]}
	}`)
	branch := level(policy.TypeBranch, "T", `{
		"lmsConfig": {"address": "B", "fromAgency": "BR"},
		"catalogConfig": {"zoom": {"address": "z3950"}},
		"illConfig": {"lendersOfLastResort": []}
	}`)
	got := resolve(t, p, branch, institution)
	require.Equal(t, map[string]any{"address": "B", "fromAgency": "BR"}, got["lmsConfig"],
		"a partial legacy unit is taken as a whole and never combined with inherited credentials")
	require.Equal(t, map[string]any{"zoom": map[string]any{"address": "z3950"}, "queryConfig": map[string]any{"type": "cql", "title": "t={term}"}},
		got["catalogConfig"], "the endpoint unit comes from one entry; other fields still inherit")
	require.Equal(t, map[string]any{"lendersOfLastResort": []any{}}, got["illConfig"], "an empty array blocks inheritance")
}

// TestResolveMergedContainerList checks x-inherit-lists merge on a container
// array, here lendersOfLastResort, which the specification does not merge.
func TestResolveMergedContainerList(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromFile("../api.yaml")
	require.NoError(t, err)
	setExtension(illConfigProperty(spec, "lendersOfLastResort"), "x-inherit-lists", "merge")
	p, err := policy.Compile(spec)
	require.NoError(t, err)
	ill, _ := p.Container("illConfig")
	require.Equal(t, policy.ListsMerge, ill.Child("lendersOfLastResort").Lists)

	lenders := func(symbols ...string) string {
		items := make([]string, len(symbols))
		for i, symbol := range symbols {
			items[i] = `{"authority":"ISIL","symbol":"` + symbol + `"}`
		}
		return `{"illConfig": {"lendersOfLastResort": [` + strings.Join(items, ",") + `]}}`
	}
	want := func(symbols ...string) map[string]any {
		items := make([]any, len(symbols))
		for i, symbol := range symbols {
			items[i] = map[string]any{"authority": "ISIL", "symbol": symbol}
		}
		return map[string]any{"lendersOfLastResort": items}
	}
	consortium := level(policy.TypeConsortium, "", lenders("C1", "C2"))
	institution := level(policy.TypeInstitution, "T", lenders("I1", "C1"))
	branch := level(policy.TypeBranch, "T", lenders("B1"))

	require.Equal(t, want("C1", "C2"), resolve(t, p, consortium)["illConfig"])
	require.Equal(t, want("C1", "C2", "I1"), resolve(t, p, institution, consortium)["illConfig"],
		"ancestors come first and exact duplicates are dropped")
	require.Equal(t, want("C1", "C2", "I1", "B1"), resolve(t, p, branch, institution, consortium)["illConfig"])

	empty := level(policy.TypeInstitution, "T", lenders())
	require.Equal(t, want("C1", "C2"), resolve(t, p, empty, consortium)["illConfig"], "an empty array does not block merging")
	require.Equal(t, want(), resolve(t, p, empty)["illConfig"], "a stored empty array with nothing to merge stays empty")
	require.Equal(t, want("C1", "C2"), resolve(t, p, level(policy.TypeInstitution, "T", `{"illConfig": {"lendersOfLastResort": null}}`), consortium)["illConfig"])
	require.NotContains(t, resolve(t, p, level(policy.TypeInstitution, "T", `{"illConfig": {"maxRequestsPerPatron": 1}}`))["illConfig"], "lendersOfLastResort",
		"nothing stored leaves the list unset")

	_, err = p.Resolve([]policy.Level{level(policy.TypeInstitution, "T", `{"illConfig": {"lendersOfLastResort": {"symbol": "X"}}}`)})
	require.ErrorContains(t, err, "decode illConfig.lendersOfLastResort")
}

func resolveList[T any](t *testing.T, field policy.Field, types []string, lists [][]T) []T {
	t.Helper()
	result, err := policy.ResolveList(field, types, lists)
	require.NoError(t, err)
	return result
}

func TestResolveList(t *testing.T) {
	types := []string{policy.TypeBranch, policy.TypeInstitution, policy.TypeConsortium}
	lists := [][]string{{"B1"}, {"I1", "I2"}, {"C1", "I1"}}
	merge := policy.Field{Root: policy.TypeConsortium, Lists: policy.ListsMerge}
	require.Equal(t, []string{"C1", "I1", "I2", "B1"}, resolveList(t, merge, types, lists))
	require.Equal(t, []string{"C1", "I1"}, resolveList(t, merge, types, [][]string{nil, {}, {"C1", "I1"}}))
	require.Equal(t, []string{}, resolveList(t, merge, types[:1], [][]string{{}}))
	require.Nil(t, resolveList(t, merge, types, [][]string{nil, nil, nil}))

	institutionRoot := policy.Field{Root: policy.TypeInstitution, Lists: policy.ListsMerge}
	require.Equal(t, []string{"I1", "I2", "B1"}, resolveList(t, institutionRoot, types, lists), "merging stops at the inheritance root")
	require.Equal(t, []string{"B1"}, resolveList(t, policy.Field{Root: policy.RootNone, Lists: policy.ListsMerge}, types, lists))

	hide := policy.Field{Root: policy.TypeConsortium, Lists: policy.ListsHide}
	require.Equal(t, []string{"B1"}, resolveList(t, hide, types, lists))
	require.Equal(t, []string{"I1", "I2"}, resolveList(t, hide, types, [][]string{nil, {"I1", "I2"}, {"C1"}}))
	require.Equal(t, []string{}, resolveList(t, hide, types, [][]string{{}, {"I1"}}), "with hide an empty array blocks inheritance")

	type item struct {
		Code string
		Tags map[string]int
	}
	maps := [][]item{{{"A", map[string]int{"x": 1, "y": 2}}}, {{"A", map[string]int{"y": 2, "x": 1}}, {"B", nil}}}
	require.Equal(t, []item{{"A", map[string]int{"x": 1, "y": 2}}, {"B", nil}}, resolveList(t, merge, types, maps),
		"equal values are duplicates whatever their map order")

	_, err := policy.ResolveList(merge, types, [][]any{{func() {}}})
	require.ErrorContains(t, err, "encode list item")
}

func TestResolveOffValuesAfterResolution(t *testing.T) {
	p := loadPolicy(t)
	consortium := level(policy.TypeConsortium, "", `{"illConfig": {"defaultLoanPeriod": 30, "minimumCost": 5}}`)
	institution := level(policy.TypeInstitution, "T", `{"illConfig": {"defaultLoanPeriod": 0, "minimumCost": 0}, "lmsConfig": {"vendor": "Horizon", "ncipVersion": "default"}}`)
	branch := level(policy.TypeBranch, "T", `{}`)
	require.Equal(t, map[string]any{"defaultLoanPeriod": 30.0, "minimumCost": 5.0}, resolve(t, p, consortium)["illConfig"])
	for _, chain := range [][]policy.Level{{institution, consortium}, {branch, institution, consortium}} {
		got := resolve(t, p, chain...)
		require.Equal(t, map[string]any{"minimumCost": 0.0}, got["illConfig"],
			"a winning off value is omitted and never replaced by a further ancestor's value")
		require.Equal(t, map[string]any{"vendor": "Horizon"}, got["lmsConfig"])
	}
}

func TestResolveProtectedValues(t *testing.T) {
	p := loadPolicy(t)
	institution := level(policy.TypeInstitution, "T", `{"lmsConfig": {"address": "A", "fromAgency": "INST", "fromAgencyAuthentication": "secret"}}`)
	otherTenantBranch := level(policy.TypeBranch, "OTHER", `{}`)
	require.Equal(t, map[string]any{"address": "A", "fromAgency": "INST"}, resolve(t, p, otherTenantBranch, institution)["lmsConfig"],
		"protected values never cross a tenant boundary")

	redacted := institution
	redacted.Redact = true
	require.Equal(t, map[string]any{"address": "A", "fromAgency": "INST", "fromAgencyAuthentication": policy.Mask},
		resolve(t, p, level(policy.TypeBranch, "T", `{}`), redacted)["lmsConfig"], "a hidden ancestor value is resolved as the mask")

	empty := level(policy.TypeInstitution, "T", `{"lmsConfig": {"address": "A", "fromAgency": "INST", "fromAgencyAuthentication": ""}}`)
	empty.Redact = true
	require.Equal(t, map[string]any{"address": "A", "fromAgency": "INST", "fromAgencyAuthentication": policy.Mask},
		resolve(t, p, level(policy.TypeBranch, "T", `{}`), empty)["lmsConfig"], "a hidden empty value is masked too")

	unset := level(policy.TypeInstitution, "T", `{"lmsConfig": {"vendor": "Horizon"}}`)
	unset.Redact = true
	branch := level(policy.TypeBranch, "T", `{"lmsConfig": {"toAgency": "BR"}}`)
	require.Equal(t, map[string]any{"toAgency": "BR"}, resolve(t, p, branch, unset)["lmsConfig"],
		"redaction does not change which entry supplies a merge unit")

	unowned := level(policy.TypeInstitution, "", `{"lmsConfig": {"fromAgencyAuthentication": "secret"}}`)
	require.Equal(t, map[string]any{"fromAgencyAuthentication": "secret"}, resolve(t, p, level(policy.TypeBranch, "", `{}`), unowned)["lmsConfig"])
}

func TestCheckWrite(t *testing.T) {
	p := loadPolicy(t)
	parse := func(document string) map[string]json.RawMessage {
		var parsed map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(document), &parsed))
		return parsed
	}
	stored := parse(`{"lmsConfig": {"address": "LEGACY"}, "holdingsPolicy": {"locations": []}}`)
	for _, tc := range []struct {
		name, entryType, body string
		want                  []string
	}{
		{"branch pickup code", policy.TypeBranch, `{"lmsConfig": {"requesterPickupLocation": "BR1"}, "illConfig": {"isPickupLocation": true}}`, nil},
		{"branch nulls clear restricted values", policy.TypeBranch, `{"lmsConfig": {"address": null, "fromAgency": null}, "illConfig": null, "holdingsPolicy": null}`, nil},
		{"branch resubmits stored value", policy.TypeBranch, `{"lmsConfig": {"address": "LEGACY"}, "holdingsPolicy": {"locations": []}}`, nil},
		{"branch prohibited values", policy.TypeBranch, `{"lmsConfig": {"address": "NEW", "requesterPickupLocation": "BR1"}, "illConfig": {"maxRequestsPerPatron": 5}, "holdingsPolicy": {"locations": [{"code": "X"}]}, "name": "ignored"}`,
			[]string{"holdingsPolicy", "illConfig.maxRequestsPerPatron", "lmsConfig.address"}},
		{"institution load balancing", policy.TypeInstitution, `{"illConfig": {"loadBalancingPolicy": "deficit", "maxRequestsPerPatron": 5}}`, []string{"illConfig.loadBalancingPolicy"}},
		{"consortium lms", policy.TypeConsortium, `{"lmsConfig": {"vendor": "Koha"}, "catalogConfig": {"profile": "Koha"}}`, []string{"lmsConfig.vendor"}},
		{"mask written back", policy.TypeInstitution, `{"lmsConfig": {"fromAgencyAuthentication": "` + policy.Mask + `"}}`, []string{"lmsConfig.fromAgencyAuthentication"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := p.CheckWrite(tc.entryType, parse(tc.body), stored)
			require.NoError(t, err)
			var paths []string
			for _, violation := range violations {
				paths = append(paths, violation.Path)
				require.Equal(t, tc.entryType, violation.EntryType)
			}
			require.Equal(t, tc.want, paths)
		})
	}
	violations, _ := p.CheckWrite(policy.TypeBranch, parse(`{"illConfig": {"maxRequestsPerPatron": 5}}`), nil)
	require.Equal(t, "illConfig.maxRequestsPerPatron is not editable on Branch", policy.ViolationMessage(violations))
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
