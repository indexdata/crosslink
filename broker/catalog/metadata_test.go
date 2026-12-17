package catalog

import (
	"testing"

	"github.com/indexdata/crosslink/iso18626"
	"github.com/stretchr/testify/assert"
)

func TestLookupParamsPublicationYear(t *testing.T) {
	info := iso18626.BibliographicInfo{SupplierUniqueRecordId: "record"}
	assert.Empty(t, LookupParamsFromBibliographicInfo(info, nil, nil).Year)
	for date, want := range map[string]string{"": "", "2021": "2021", "2021-05-01": "2021", "[2004]": "2004", "[199-?]": ""} {
		params := LookupParamsFromBibliographicInfo(info, nil, &iso18626.PublicationInfo{PublicationDate: date})
		assert.Equal(t, want, params.Year, date)
		assert.Equal(t, "record", params.Identifier)
	}
}

func TestPublicationYear(t *testing.T) {
	for date, want := range map[string]string{
		"":                  "",
		"2004":              "2004",
		"2004.":             "2004",
		"[2004]":            "2004",
		"[2004?]":           "2004",
		"[ca. 2004]":        "2004",
		"c2004":             "2004",
		"©2004":             "2004",
		"℗2003, ©2004":      "2003",
		"2004-2006":         "2004",
		"2012/13":           "2012",
		"2021-05-01":        "2021",
		" 2021 ":            "2021",
		"20211":             "",
		"202":               "",
		"[199-?]":           "",
		"[20--]":            "",
		"abcd":              "",
		"２０２１":              "",
		"Berlin : Springer": "",
	} {
		assert.Equal(t, want, PublicationYear(date), date)
	}
}
