package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/indexdata/crosslink/directory/import/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingRepo struct {
	entryCalls   int
	tierCalls    int
	networkCalls int
	entry        *model.EntryAggregate
	result       model.RepoResult
	err          error
	beforeEntry  func()
}

func (r *recordingRepo) ImportEntry(_ context.Context, aggregate model.EntryAggregate, _ model.ConflictPolicy) (model.RepoResult, error) {
	r.entryCalls++
	r.entry = &aggregate
	if r.beforeEntry != nil {
		r.beforeEntry()
	}
	return r.result, r.err
}

func (r *recordingRepo) ImportTier(context.Context, model.TierAggregate, model.ConflictPolicy) (model.RepoResult, error) {
	r.tierCalls++
	return r.result, r.err
}

func (r *recordingRepo) ImportNetwork(context.Context, model.NetworkAggregate, model.ConflictPolicy) (model.RepoResult, error) {
	r.networkCalls++
	return r.result, r.err
}

func TestImportDispatchesAllAggregateTypes(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	input := strings.Join([]string{validEntryRecord(), validTierRecord(), validNetworkRecord()}, "\n")

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(input))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Tiers)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Networks)
	assert.Empty(t, result.Errors)
	assert.Equal(t, 1, repo.entryCalls)
	assert.Equal(t, 1, repo.tierCalls)
	assert.Equal(t, 1, repo.networkCalls)
}

func TestImportContinuesAfterMalformedRecord(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	input := "{bad json}\n\n" + validEntryRecord() + "\n"

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(input))

	require.NoError(t, err)
	assert.Zero(t, result.Entries.Failed)
	assert.Equal(t, int32(1), result.Entries.Imported)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, int32(1), result.Errors[0].Line)
	assert.Nil(t, result.Errors[0].Type)
	assert.NotContains(t, result.Errors[0].Error, "{bad json}")
	assert.Equal(t, 1, repo.entryCalls)
}

func TestImportContinuesAfterSemanticFailure(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	badTier := strings.Replace(validTierRecord(), `"name":"Primary"`, `"name":"   "`, 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(badTier+"\n"+validTierRecord()))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1, Failed: 1}, result.Tiers)
	require.Len(t, result.Errors, 1)
	assert.Equal(t, int32(1), result.Errors[0].Line)
	require.NotNil(t, result.Errors[0].Type)
	assert.Equal(t, "tier", *result.Errors[0].Type)
	assert.Equal(t, 1, repo.tierCalls)
}

func TestImportDoesNotEchoSchemaRejectedValues(t *testing.T) {
	for name, record := range map[string]string{
		"schema violation":    strings.Replace(validTierRecord(), `"level":"standard"`, `"level":"private-secret"`, 1),
		"unknown record type": strings.Replace(validTierRecord(), `"type":"tier"`, `"type":"private-secret"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}

			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

			require.NoError(t, err)
			require.Len(t, result.Errors, 1)
			assert.NotContains(t, result.Errors[0].Error, "private-secret")
			assert.Zero(t, repo.tierCalls)
		})
	}
}

func TestImportBlankLinesDoNotIncrementRecordNumber(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	badTier := strings.Replace(validTierRecord(), `"level":"standard"`, `"level":"invalid"`, 1)
	input := "\n" + validTierRecord() + "\n\r\n" + badTier

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(input))

	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.Equal(t, int32(2), result.Errors[0].Line)
}

func TestImportReturnsFatalReaderError(t *testing.T) {
	fatal := errors.New("transport failed")
	result, err := newTestImporter(t, &recordingRepo{}).Import(context.Background(), model.ConflictPolicyFail, errorReader{err: fatal})

	require.ErrorIs(t, err, fatal)
	require.Empty(t, result.Errors)
}

func TestImportPropagatesRepositoryCancellation(t *testing.T) {
	for name, fatal := range map[string]error{
		"canceled": context.Canceled,
		"deadline": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			repo := &recordingRepo{err: fatal}
			input := validEntryRecord() + "\n" + validEntryRecord()

			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(input))

			require.ErrorIs(t, err, fatal)
			require.Equal(t, 1, repo.entryCalls)
			require.Zero(t, result.Entries.Failed)
			require.Empty(t, result.Errors)
		})
	}
}

func TestImportPropagatesCanceledContextWhenRepositoryMasksCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &recordingRepo{err: errors.New("database operation failed"), beforeEntry: cancel}
	input := validEntryRecord() + "\n" + validEntryRecord()

	result, err := newTestImporter(t, repo).Import(ctx, model.ConflictPolicyFail, strings.NewReader(input))

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, repo.entryCalls)
	require.Zero(t, result.Entries.Failed)
	require.Empty(t, result.Errors)
}

func TestImportStopsBeforeReadingWhenContextAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}

	result, err := newTestImporter(t, repo).Import(ctx, model.ConflictPolicyFail, strings.NewReader(validEntryRecord()))

	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, repo.entryCalls)
	require.Zero(t, result.Entries.Imported)
}

func TestImportRejectsMissingAndUnknownProperties(t *testing.T) {
	tests := map[string]string{
		"missing entry field": strings.Replace(validEntryRecord(), `,"timeZone":null`, "", 1),
		"unknown envelope":    strings.Replace(validTierRecord(), `"type":"tier"`, `"type":"tier","secret":"do-not-echo"`, 1),
		"null collection":     strings.Replace(validEntryRecord(), `"addresses":[]`, `"addresses":null`, 1),
		"missing child field": strings.Replace(
			strings.Replace(validEntryRecord(), `"closures":[]`, `"closures":[{"startDate":"2026-12-24","endDate":"2026-12-26","reason":"Holiday"}]`, 1),
			`,"reason":"Holiday"`, "", 1),
		"removed endpoints property": strings.Replace(validEntryRecord(), `"addresses":[]`, `"endpoints":[],"addresses":[]`, 1),
		"missing config field": strings.Replace(
			strings.Replace(validEntryRecord(), `"illConfig":null`, validILLConfig(), 1),
			`,"supplierPatronPattern":null`, "", 1),
		"missing patron profiles": strings.Replace(
			strings.Replace(validEntryRecord(), `"lmsConfig":null`, validLMSConfig(), 1),
			`,"patronProfiles":[{"code":"STAFF","canCreateRequests":true}]`, "", 1),
	}
	for name, record := range tests {
		t.Run(name, func(t *testing.T) {
			repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))
			require.NoError(t, err)
			require.Len(t, result.Errors, 1)
			assert.NotContains(t, result.Errors[0].Error, "do-not-echo")
			assert.Zero(t, repo.entryCalls+repo.tierCalls+repo.networkCalls)
		})
	}
}

func TestImportAcceptsLMSPatronProfiles(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	record := strings.Replace(validEntryRecord(), `"lmsConfig":null`, validLMSConfig(), 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Empty(t, result.Errors)
	assert.Equal(t, 1, repo.entryCalls)
	require.NotNil(t, repo.entry)
	var lms struct {
		PatronProfiles []struct {
			Code              string
			CanCreateRequests bool
		}
	}
	require.NoError(t, json.Unmarshal(repo.entry.Data.LMSConfig, &lms))
	require.Len(t, lms.PatronProfiles, 1)
	require.Equal(t, "STAFF", lms.PatronProfiles[0].Code)
	require.True(t, lms.PatronProfiles[0].CanCreateRequests)
}

func TestImportAcceptsLendToBorrowRatio(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	record := strings.Replace(validEntryRecord(), `"lmsLocationCode":null`, `"lmsLocationCode":null,"lendToBorrowRatio":"5.5:1"`, 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Empty(t, result.Errors)
	require.NotNil(t, repo.entry)
	require.NotNil(t, repo.entry.Data.LendToBorrowRatio)
	assert.Equal(t, "5.5:1", *repo.entry.Data.LendToBorrowRatio)
}

func TestImportRejectsInvalidLendToBorrowRatio(t *testing.T) {
	for _, ratio := range []string{"0:1", "10000:1", "1:10000", "00001:1", "1:00001", "1.001:1", "1:1.001", "9999.99:9999.999"} {
		t.Run(ratio, func(t *testing.T) {
			repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
			record := strings.Replace(validEntryRecord(), `"lmsLocationCode":null`, `"lmsLocationCode":null,"lendToBorrowRatio":"`+ratio+`"`, 1)
			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))
			require.NoError(t, err)
			require.Len(t, result.Errors, 1)
			assert.Zero(t, repo.entryCalls)
		})
	}
}

func TestImportAcceptsNullLMSPatronProfiles(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	lmsConfig := strings.Replace(validLMSConfig(), `"patronProfiles":[{"code":"STAFF","canCreateRequests":true}]`, `"patronProfiles":null`, 1)
	record := strings.Replace(validEntryRecord(), `"lmsConfig":null`, lmsConfig, 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Empty(t, result.Errors)
	require.NotNil(t, repo.entry)
	require.Nil(t, containerFields(t, repo.entry.Data.LMSConfig)["patronProfiles"])
}

func TestImportAcceptsPickupLocationFlag(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	config := strings.Replace(validILLConfig(), `"illConfig":{`, `"illConfig":{"isPickupLocation":true,`, 1)
	record := strings.Replace(validEntryRecord(), `"illConfig":null`, config, 1)
	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))
	require.NoError(t, err)
	assert.Empty(t, result.Errors)
	require.NotNil(t, repo.entry)
	assert.Equal(t, true, containerFields(t, repo.entry.Data.ILLConfig)["isPickupLocation"])
}

func TestImportAcceptsMaxRequestsPerPatron(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	record := strings.Replace(validEntryRecord(), `"illConfig":null`, validILLConfig(), 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Empty(t, result.Errors)
	require.NotNil(t, repo.entry)
	ill := containerFields(t, repo.entry.Data.ILLConfig)
	assert.Equal(t, float64(0), ill["maxRequestsPerPatron"])
	assert.Equal(t, 1.25, ill["minimumCost"])
}

func TestImportAcceptsNullRequestLimitAndMinimumCost(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	config := strings.Replace(validILLConfig(), `"maxRequestsPerPatron":0`, `"maxRequestsPerPatron":null`, 1)
	config = strings.Replace(config, `"minimumCost":1.25`, `"minimumCost":null`, 1)
	record := strings.Replace(validEntryRecord(), `"illConfig":null`, config, 1)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Imported: 1}, result.Entries)
	assert.Empty(t, result.Errors)
	require.NotNil(t, repo.entry)
	ill := containerFields(t, repo.entry.Data.ILLConfig)
	assert.Nil(t, ill["maxRequestsPerPatron"])
	assert.Nil(t, ill["minimumCost"])
}

// containerFields decodes a configuration container that the repository
// received.
func containerFields(t *testing.T, container json.RawMessage) map[string]any {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal(container, &fields))
	require.NotNil(t, fields)
	return fields
}

func validLMSConfig() string {
	return `"lmsConfig":{"vendor":null,"ncipNamespaceEnabled":null,"bibIdNormalization":null,"address":"https://example.test/ncip","fromAgency":"FROM","fromAgencyAuthentication":null,"toAgency":null,"lookupUserEnabled":true,"acceptItemEnabled":true,"checkInItemEnabled":true,"checkOutItemEnabled":true,"itemLocation":null,"requestItemRequestType":null,"requestItemRequestScopeType":null,"requestItemBibIdCode":null,"requestItemEnabled":true,"requestItemPickupLocationEnabled":true,"requesterPickupLocation":null,"supplierPickupLocation":null,"requesterPatronPattern":null,"patronProfiles":[{"code":"STAFF","canCreateRequests":true}]}`
}

func validILLConfig() string {
	return `"illConfig":{"iso18626Url":null,"iso18626Vendor":null,"lendersOfLastResort":[],"includeRequestingAgencyInfo":null,"includeSupplierInfo":null,"includeReturnInfo":null,"includeVendorNote":null,"useOfferedCosts":null,"noteFieldSeparator":null,"supplierPatronPattern":null,"duplicateCheckWindowHours":null,"maxRequestsPerPatron":0,"minimumCost":1.25}`
}

func TestImportAccountsForSkippedAndRepositoryFailures(t *testing.T) {
	t.Run("skipped", func(t *testing.T) {
		repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeSkipped, Diagnostic: "entry already exists"}}
		result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicySkip, strings.NewReader(validEntryRecord()))
		require.NoError(t, err)
		assert.Equal(t, model.ImportSectionResult{Skipped: 1}, result.Entries)
		require.Len(t, result.Errors, 1)
		assert.Equal(t, "entry already exists", result.Errors[0].Error)
	})

	t.Run("failed", func(t *testing.T) {
		repo := &recordingRepo{err: errors.New("entry parent does not exist")}
		result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(validEntryRecord()))
		require.NoError(t, err)
		assert.Equal(t, model.ImportSectionResult{Failed: 1}, result.Entries)
		require.Len(t, result.Errors, 1)
		assert.Equal(t, "entry parent does not exist", result.Errors[0].Error)
	})
}

func TestImportCapsFailureDetailsWhilePreservingCounters(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	badTier := strings.Replace(validTierRecord(), `"name":"Primary"`, `"name":"   "`, 1)
	input := strings.Repeat(badTier+"\n", 1005)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(input))

	require.NoError(t, err)
	require.Equal(t, model.ImportSectionResult{Failed: 1005}, result.Tiers)
	require.Len(t, result.Errors, 1000)
	require.Equal(t, int32(5), result.ErrorsOmitted)
	require.Zero(t, repo.tierCalls)
}

func TestImportCapsSkippedDetailsWhilePreservingCounters(t *testing.T) {
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeSkipped, Diagnostic: "entry already exists"}}
	input := strings.Repeat(validEntryRecord()+"\n", 1005)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicySkip, strings.NewReader(input))

	require.NoError(t, err)
	require.Equal(t, model.ImportSectionResult{Skipped: 1005}, result.Entries)
	require.Len(t, result.Errors, 1000)
	require.Equal(t, int32(5), result.ErrorsOmitted)
	require.Equal(t, 1005, repo.entryCalls)
}

func TestImportCapsRetainedErrorFieldSizes(t *testing.T) {
	repo := &recordingRepo{err: errors.New(strings.Repeat("failure", 1000))}
	longSymbol := strings.Repeat("x", 5000)
	record := strings.ReplaceAll(validEntryRecord(), `"symbol":"abc"`, `"symbol":"`+longSymbol+`"`)

	result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.NotNil(t, result.Errors[0].Key)
	require.LessOrEqual(t, len(*result.Errors[0].Key), 1024)
	require.LessOrEqual(t, len(result.Errors[0].Error), 1024)
}

func TestImportDoesNotRetainUnknownRecordType(t *testing.T) {
	unknownType := strings.Repeat("x", 5000)
	record := `{"type":"` + unknownType + `","key":{},"data":{}}`

	result, err := newTestImporter(t, &recordingRepo{}).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))

	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.Nil(t, result.Errors[0].Type)
}

func TestImportRecordLimitIsExact(t *testing.T) {
	record := validTierRecord()
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	importer := newTestImporter(t, repo)
	importer.maxRecordBytes = len(record)

	result, err := importer.Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record+"\r\n"))
	require.NoError(t, err)
	assert.Equal(t, int32(1), result.Tiers.Imported)

	repo = &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	importer = newTestImporter(t, repo)
	importer.maxRecordBytes = len(record) - 1
	_, err = importer.Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record+"\n"))
	require.ErrorIs(t, err, ErrRecordTooLarge)
	assert.Zero(t, repo.tierCalls)
}

func validEntryRecord() string {
	return `{"type":"entry","key":"d6ed641d-4f2e-43f2-b78d-1e24818c884b","data":{"name":"Library","type":"Institution","parent":null,"description":null,"organizationId":null,"contactName":null,"email":null,"fromEmail":null,"tenant":null,"phoneNumber":null,"lmsLocationCode":null,"hrid":null,"timeZone":null,"symbols":[{"authority":"ISIL","symbol":"ABC"}],"addresses":[],"closures":[],"lmsConfig":null,"catalogConfig":null,"illConfig":null,"holdingsPolicy":null}}`
}

func validTierRecord() string {
	return `{"type":"tier","key":{"consortium":"d6ed641d-4f2e-43f2-b78d-1e24818c884b","name":"Primary"},"data":{"level":"standard","type":"loan","cost":0,"entries":[]}}`
}

func validNetworkRecord() string {
	return `{"type":"network","key":{"consortium":"d6ed641d-4f2e-43f2-b78d-1e24818c884b","name":"Main"},"data":{"reciprocal":null,"entries":[]}}`
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestNewRejectsMissingImportRecordSchema(t *testing.T) {
	_, err := New(&recordingRepo{}, &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{}}})

	require.ErrorContains(t, err, "ImportEntryRecord")
}

func TestImportUsesInjectedOpenAPIRecordSchema(t *testing.T) {
	spec := loadImportSpec(t)
	minimumCost := 1.0
	schema := composedSchemaProperty(spec.Components.Schemas["ImportTierData"].Value, "cost")
	require.NotNil(t, schema)
	schema.Value.Min = &minimumCost
	repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
	importer, err := New(repo, spec)
	require.NoError(t, err)

	result, err := importer.Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(validTierRecord()))

	require.NoError(t, err)
	assert.Equal(t, model.ImportSectionResult{Failed: 1}, result.Tiers)
	require.Len(t, result.Errors, 1)
	assert.Zero(t, repo.tierCalls)
}

func newTestImporter(t *testing.T, repository Repository) *Importer {
	t.Helper()
	spec := loadImportSpec(t)
	importer, err := New(repository, spec)
	require.NoError(t, err)
	return importer
}

func loadImportSpec(t *testing.T) *openapi3.T {
	t.Helper()
	loader := openapi3.NewLoader()
	spec, err := loader.LoadFromFile("../../api.yaml")
	require.NoError(t, err)
	require.NoError(t, spec.Validate(context.Background()))
	return spec
}

func composedSchemaProperty(schema *openapi3.Schema, propertyName string) *openapi3.SchemaRef {
	if property, ok := schema.Properties[propertyName]; ok {
		return property
	}
	for _, member := range schema.AllOf {
		if property := composedSchemaProperty(member.Value, propertyName); property != nil {
			return property
		}
	}
	return nil
}

func TestImportValidatesHostSettings(t *testing.T) {
	const catalogJSON = `{"profile":"Koha","metadataUpdateMode":null,"sru":null,"zoom":null,"queryConfig":null,"metadataFormat":null,"holdingsFormat":{"marc":{"availability":[{"subfield":"7","operator":"equals","value":"0"}],"mainField":null,"callNumberSubfield":null,"itemIdSubfield":null,"locationSubfield":null,"restrictedSubfield":null,"shelvingLocationSubfield":null},"opac":null,"reservoir":null,"marc21plus1":null}}`
	const opacJSON = `{"availabilityRule":"publicNote","availablePublicNotes":[],"requireLocalLocation":false,"shelvingLocationSource":"localLocation","includeItemId":false,"includeItemLoanPolicy":false,"includeTemporaryLocation":true,"allCirculations":true}`
	for _, tc := range []struct {
		name string
		edit func(lms, catalog map[string]any)
	}{
		{"unknown vendor", func(l, c map[string]any) { l["vendor"] = "bad" }},
		{"missing vendor", func(l, c map[string]any) { delete(l, "vendor") }},
		{"unknown normalization", func(l, c map[string]any) { l["bibIdNormalization"] = "bad" }},
		{"unknown NCIP version", func(l, c map[string]any) { l["ncipVersion"] = "3.0" }},
		{"numeric NCIP version", func(l, c map[string]any) { l["ncipVersion"] = 1.0 }},
		{"namespace type", func(l, c map[string]any) { l["ncipNamespaceEnabled"] = "false" }},
		{"unknown profile", func(l, c map[string]any) { c["profile"] = "bad" }},
		{"missing profile", func(l, c map[string]any) { delete(c, "profile") }},
		{"two endpoints", func(l, c map[string]any) {
			c["sru"] = map[string]any{"address": "https://example/sru", "recordSchema": nil}
			c["zoom"] = map[string]any{"address": "example:210", "options": nil}
		}},
		{"two parsers", func(l, c map[string]any) { c["holdingsFormat"].(map[string]any)["reservoir"] = map[string]any{} }},
		{"unknown parser option", func(l, c map[string]any) {
			c["holdingsFormat"].(map[string]any)["marc"].(map[string]any)["unknown"] = true
		}},
		{"missing availability", func(l, c map[string]any) {
			delete(c["holdingsFormat"].(map[string]any)["marc"].(map[string]any), "availability")
		}},
		{"equals without value", func(l, c map[string]any) {
			c["holdingsFormat"].(map[string]any)["marc"].(map[string]any)["availability"].([]any)[0].(map[string]any)["value"] = nil
		}},
		{"invalid predicate operator", func(l, c map[string]any) {
			c["holdingsFormat"].(map[string]any)["marc"].(map[string]any)["availability"].([]any)[0].(map[string]any)["operator"] = "bad"
		}},
		{"empty predicate subfield", func(l, c map[string]any) {
			c["holdingsFormat"].(map[string]any)["marc"].(map[string]any)["availability"].([]any)[0].(map[string]any)["subfield"] = ""
		}},
		{"invalid OPAC rule", func(l, c map[string]any) {
			var opac map[string]any
			require.NoError(t, json.Unmarshal([]byte(opacJSON), &opac))
			opac["availabilityRule"] = "bad"
			h := c["holdingsFormat"].(map[string]any)
			h["marc"], h["opac"] = nil, opac
		}},
		{"invalid OPAC location", func(l, c map[string]any) {
			var opac map[string]any
			require.NoError(t, json.Unmarshal([]byte(opacJSON), &opac))
			opac["shelvingLocationSource"] = "bad"
			h := c["holdingsFormat"].(map[string]any)
			h["marc"], h["opac"] = nil, opac
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(strings.Replace(validEntryRecord(), `"lmsConfig":null`, validLMSConfig(), 1)), &record))
			data := record["data"].(map[string]any)
			var catalog map[string]any
			require.NoError(t, json.Unmarshal([]byte(catalogJSON), &catalog))
			data["catalogConfig"] = catalog
			tc.edit(data["lmsConfig"].(map[string]any), catalog)
			payload, err := json.Marshal(record)
			require.NoError(t, err)
			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(string(payload)))
			require.NoError(t, err)
			require.Equal(t, int32(1), result.Entries.Failed)
			require.Len(t, result.Errors, 1)
			require.Zero(t, repo.entryCalls)
		})
	}
}

func TestImportLoadBalancingPolicy(t *testing.T) {
	for _, value := range []string{`"proportional"`, `"deficit"`, `null`, `"invalid"`, `""`} {
		t.Run(value, func(t *testing.T) {
			repo := &recordingRepo{result: model.RepoResult{Outcome: model.OutcomeImported}}
			config := strings.Replace(validILLConfig(), `"illConfig":{`, `"illConfig":{"loadBalancingPolicy":`+value+`,`, 1)
			record := strings.Replace(validEntryRecord(), `"illConfig":null`, config, 1)
			result, err := newTestImporter(t, repo).Import(context.Background(), model.ConflictPolicyFail, strings.NewReader(record))
			require.NoError(t, err)
			if value == `"invalid"` || value == `""` {
				require.Len(t, result.Errors, 1)
				assert.Zero(t, repo.entryCalls)
				return
			}
			require.Empty(t, result.Errors)
			policy := containerFields(t, repo.entry.Data.ILLConfig)["loadBalancingPolicy"]
			if value == `null` {
				assert.Nil(t, policy)
			} else {
				assert.Equal(t, strings.Trim(value, `"`), policy)
			}
		})
	}
}
