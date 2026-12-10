package catalog

import (
	"strings"

	dirapi "github.com/indexdata/crosslink/directory/api"
	"github.com/indexdata/crosslink/iso18626"
)

func fixupBibliographicItem(info *[]iso18626.BibliographicItemId, code string, value string, replace bool) {
	if value == "" {
		return
	}
	for i, id := range *info {
		if id.BibliographicItemIdentifierCode.Text == code {
			if replace || (*info)[i].BibliographicItemIdentifier == "" {
				(*info)[i].BibliographicItemIdentifier = value
			}
			return
		}
	}
	*info = append(*info, iso18626.BibliographicItemId{
		BibliographicItemIdentifierCode: iso18626.TypeSchemeValuePair{Text: code},
		BibliographicItemIdentifier:     value,
	})
}

func fixupString(src string, dst *string, replace bool) {
	if src == "" {
		return
	}
	if replace || *dst == "" {
		*dst = src
	}
}

func MetadataRequestUpdate(illRequest *iso18626.BibliographicInfo, metadata Metadata, params LookupParams, mode dirapi.MetadataUpdateMode) error {
	if mode == dirapi.None {
		return nil
	}
	if mode == dirapi.Auto {
		if params.Identifier != "" {
			mode = dirapi.Replace
		} else {
			mode = dirapi.Merge
		}
	}
	replace := mode == dirapi.Replace
	fixupString(metadata.Title, &illRequest.Title, replace)
	fixupString(metadata.Subtitle, &illRequest.Subtitle, replace)
	fixupString(metadata.Author, &illRequest.Author, replace)
	fixupString(metadata.Identifier, &illRequest.SupplierUniqueRecordId, replace)
	fixupString(metadata.Edition, &illRequest.Edition, replace)
	fixupBibliographicItem(&illRequest.BibliographicItemId, "ISBN", metadata.Isbn, replace)
	fixupBibliographicItem(&illRequest.BibliographicItemId, "ISSN", metadata.Issn, replace)
	return nil
}

// PublicationYear extracts a four-digit year from a free-text publication date
// such as "[2004]", "c2004", "2004." or "2004-2006". It returns the first run of
// exactly four ASCII digits, or "" when the date contains no such run (for
// example "[199-?]").
func PublicationYear(date string) string {
	start := -1
	for i := 0; i <= len(date); i++ {
		if i < len(date) && date[i] >= '0' && date[i] <= '9' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 && i-start == 4 {
			return date[start:i]
		}
		start = -1
	}
	return ""
}

// LookupParamsFromBibliographicInfo collects request lookup values. The
// publication date is reduced to its year (see PublicationYear); dates without
// an extractable year leave Year empty so year filtering is skipped.
func LookupParamsFromBibliographicInfo(info iso18626.BibliographicInfo, serviceInfo *iso18626.ServiceInfo, publicationInfo *iso18626.PublicationInfo) LookupParams {
	var serviceType string
	if serviceInfo != nil {
		serviceType = string(serviceInfo.ServiceType)
	}
	params := LookupParams{
		Identifier:  info.SupplierUniqueRecordId,
		Title:       info.Title,
		ServiceType: serviceType,
	}
	if publicationInfo != nil {
		params.Year = PublicationYear(publicationInfo.PublicationDate)
	}
	for _, id := range info.BibliographicItemId {
		switch strings.TrimSpace(id.BibliographicItemIdentifierCode.Text) {
		case "ISBN":
			params.Isbn = id.BibliographicItemIdentifier
		case "ISSN":
			params.Issn = id.BibliographicItemIdentifier
		}
	}
	return params
}
