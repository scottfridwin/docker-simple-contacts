package person

import (
	"context"
	"fmt"

	"github.com/scottfridlund/contacts/backend/internal/db"
)

// ExportContact contains a contact and the relationships visible to the viewer.
type ExportContact struct {
	Person        Person
	Relationships []RelationshipView
}

// ExportContacts reads all active, accessible contacts from one database snapshot.
func (r *Repository) ExportContacts(ctx context.Context) ([]ExportContact, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning contact export: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return nil, fmt.Errorf("setting contact export isolation: %w", err)
	}
	ctx = db.WithTransaction(ctx, tx)
	result := make([]ExportContact, 0)
	for page := 1; ; page++ {
		people, total, err := r.List(ctx, ListParams{Page: page, PageSize: 100})
		if err != nil {
			return nil, fmt.Errorf("listing contacts for export: %w", err)
		}
		for _, p := range people {
			relationships, err := r.ListRelationships(ctx, p.ID)
			if err != nil {
				return nil, fmt.Errorf("listing relationships for export: %w", err)
			}
			result = append(result, ExportContact{Person: p, Relationships: relationships})
		}
		if len(result) >= total {
			break
		}
		if len(people) == 0 {
			return nil, fmt.Errorf("contact export ended before all %d contacts were read", total)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing contact export: %w", err)
	}
	return result, nil
}
