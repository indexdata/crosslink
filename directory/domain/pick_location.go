package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/indexdata/crosslink/directory/db"
	"github.com/indexdata/crosslink/directory/storedconfig"
)

// PickLocationCodeClash returns a validation message naming the first conflicting
// code and its owner, or an empty string if all codes are available to this entry.
// It uses the proposed type, parent, and configuration so a move checks the
// destination institution. It skips consortia and parentless branches because
// neither belongs to an institution.
//
// The writing transaction must hold the institution row lock through commit.
// Branches share this lock so concurrent writes cannot claim the same code.
func PickLocationCodeClash(ctx context.Context, queries *db.Queries, entry uuid.UUID, entryType string, parent *uuid.UUID, configs storedconfig.Configs) (string, error) {
	var institution uuid.UUID
	switch {
	case entryType == "Institution":
		institution = entry
	case entryType == "Branch" && parent != nil:
		institution = *parent
	default:
		return "", nil
	}
	codes, err := storedconfig.PickLocationCodes(configs[storedconfig.LmsConfig])
	if err != nil {
		return "", err
	}
	if len(codes) == 0 {
		return "", nil
	}
	holder, err := queries.PickLocationCodeHolder(ctx, db.PickLocationCodeHolderParams{Institution: institution, Entry: entry, Codes: codes})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look up pick location codes: %w", err)
	}
	return fmt.Sprintf("pick location code %q is already listed by entry %q (%s)", holder.Code, holder.Name, holder.ID), nil
}
