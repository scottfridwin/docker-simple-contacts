package person

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
)

// ErrRelationshipExists is returned when a linked relationship of the same
// type already exists between the same two people.
var ErrRelationshipExists = errors.New("relationship already exists")

// ErrRelatedPersonNotFound is returned when related_person_id does not
// resolve to an owned Person or a mutually shared Person.
var ErrRelatedPersonNotFound = errors.New("related person not found")

// ErrTooManyRelationships is returned when a Person already has the maximum
// number of relationships recorded from its own perspective.
var ErrTooManyRelationships = errors.New("this contact has reached the maximum number of relationships")

// MaxRelationshipsPerPerson caps how many relationships can be recorded from
// a single Person's perspective, preventing unbounded growth.
const MaxRelationshipsPerPerson = 50

// p and rp are the source and target Person rows, respectively.
const visibleRelationship = `(r.related_person_id IS NULL OR p.owner_id IS NOT DISTINCT FROM rp.owner_id OR (
	EXISTS (SELECT 1 FROM person_shares WHERE person_id = p.id AND shared_with_user_id = rp.owner_id)
	AND EXISTS (SELECT 1 FROM person_shares WHERE person_id = rp.id AND shared_with_user_id = p.owner_id)
))`

// CreateRelationship stores a new relationship from personID's perspective.
func (r *Repository) CreateRelationship(ctx context.Context, personID uuid.UUID, in RelationshipInput) (*RelationshipView, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning relationship creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ownerID, owned := authn.UserID(ctx)
	var ownerArg any
	if owned {
		ownerArg = ownerID
	}
	name := ""
	if in.RelatedPersonID != nil {
		// Serialize opposite-direction creates of the same pair.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(LEAST($1::text, $2::text) || ':' || GREATEST($1::text, $2::text), 0))`, personID, *in.RelatedPersonID); err != nil {
			return nil, fmt.Errorf("locking relationship pair: %w", err)
		}
		err := tx.QueryRow(ctx, `
			SELECT target.display_name
			FROM persons source JOIN persons target ON target.id = $2
			WHERE source.id = $1 AND source.deleted_at IS NULL AND target.deleted_at IS NULL
			  AND ($3::uuid IS NULL OR source.owner_id = $3)
			  AND (source.owner_id IS NOT DISTINCT FROM target.owner_id OR (
			    EXISTS (SELECT 1 FROM person_shares WHERE person_id = source.id AND shared_with_user_id = target.owner_id)
			    AND EXISTS (SELECT 1 FROM person_shares WHERE person_id = target.id AND shared_with_user_id = source.owner_id)
			  ))
			FOR SHARE OF source, target`, personID, *in.RelatedPersonID, ownerArg).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRelatedPersonNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("looking up related person: %w", err)
		}
		var duplicate bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM person_relationships
			  WHERE (person_id = $1 AND related_person_id = $2 AND type = $3)
			     OR (person_id = $2 AND related_person_id = $1 AND type = $4))`,
			personID, *in.RelatedPersonID, string(in.Type), string(in.Type.Inverse())).Scan(&duplicate)
		if err != nil {
			return nil, fmt.Errorf("checking existing relationship: %w", err)
		}
		if duplicate {
			return nil, ErrRelationshipExists
		}
	} else if in.RelatedPersonName != nil {
		name = *in.RelatedPersonName
	}

	var relCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM person_relationships WHERE person_id = $1`, personID).Scan(&relCount); err != nil {
		return nil, fmt.Errorf("counting existing relationships: %w", err)
	}
	if relCount >= MaxRelationshipsPerPerson {
		return nil, ErrTooManyRelationships
	}

	const q = `
		INSERT INTO person_relationships (owner_id, person_id, related_person_id, related_person_name, type)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, created_at`
	var id uuid.UUID
	var createdAt time.Time
	err = tx.QueryRow(ctx, q, ownerArg, personID, in.RelatedPersonID, in.RelatedPersonName, string(in.Type)).Scan(&id, &createdAt)
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
			return nil, ErrRelationshipExists
		}
		return nil, fmt.Errorf("creating relationship: %w", err)
	}

	if in.RelatedPersonID != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO relationship_name_history (relationship_id, person_id, name)
			SELECT $1, related_person_id, name FROM relationship_name_tombstones
			WHERE (person_id = $2 AND related_person_id = $3 AND type = $4)
			   OR (person_id = $3 AND related_person_id = $2 AND type = $5)
			ON CONFLICT DO NOTHING`, id, personID, *in.RelatedPersonID, string(in.Type), string(in.Type.Inverse())); err != nil {
			return nil, fmt.Errorf("restoring relationship name history: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM relationship_name_tombstones
			WHERE (person_id = $1 AND related_person_id = $2 AND type = $3)
			   OR (person_id = $2 AND related_person_id = $1 AND type = $4)`,
			personID, *in.RelatedPersonID, string(in.Type), string(in.Type.Inverse())); err != nil {
			return nil, fmt.Errorf("clearing relationship tombstones: %w", err)
		}
	}
	if in.RelatedPersonID != nil {
		if err := enqueueRelationshipChanges(ctx, tx, []uuid.UUID{personID, *in.RelatedPersonID}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing relationship creation: %w", err)
	}
	return &RelationshipView{
		ID:                id,
		Type:              in.Type,
		RelatedPersonID:   in.RelatedPersonID,
		RelatedPersonName: name,
		CreatedAt:         createdAt,
	}, nil
}

// ListRelationships returns every relationship involving personID, from
// personID's perspective: rows it created directly, plus rows created by
// another person that name personID as the related person (with the type
// inverted, e.g. someone else's "Parent" link becomes this person's "Child").
func (r *Repository) ListRelationships(ctx context.Context, personID uuid.UUID) ([]RelationshipView, error) {
	ownerID, owned := authn.UserID(ctx)
	var ownerArg any
	if owned {
		ownerArg = ownerID
	}

	q := `
		SELECT r.id, r.type, false AS is_reverse, r.related_person_id, r.related_person_name,
		       rp.display_name, (rp.deleted_at IS NOT NULL), r.created_at,
		       (rp.id IS NOT NULL AND p.owner_id IS DISTINCT FROM rp.owner_id)
		FROM person_relationships r
		JOIN persons p ON p.id = r.person_id
		LEFT JOIN persons rp ON rp.id = r.related_person_id
		WHERE r.person_id = $1 AND ($2::uuid IS NULL OR (p.owner_id = $2 AND r.owner_id = $2))
		  AND ` + visibleRelationship + `

		UNION ALL

		SELECT r.id, r.type, true AS is_reverse, r.person_id, NULL,
		       p.display_name, (p.deleted_at IS NOT NULL), r.created_at,
		       (p.owner_id IS DISTINCT FROM rp.owner_id)
		FROM person_relationships r
		JOIN persons p ON p.id = r.person_id
		JOIN persons rp ON rp.id = r.related_person_id
		WHERE r.related_person_id = $1 AND ($2::uuid IS NULL OR rp.owner_id = $2)
		  AND ` + visibleRelationship + `

		ORDER BY created_at ASC`

	rows, err := r.pool.Query(ctx, q, personID, ownerArg)
	if err != nil {
		return nil, fmt.Errorf("listing relationships: %w", err)
	}
	defer rows.Close()

	views := make([]RelationshipView, 0)
	for rows.Next() {
		var (
			id                uuid.UUID
			relType           string
			isReverse         bool
			relatedPersonID   *uuid.UUID
			relatedPersonName *string
			resolvedName      *string
			resolvedDeleted   bool
			createdAt         time.Time
			crossOwner        bool
		)
		if err := rows.Scan(&id, &relType, &isReverse, &relatedPersonID, &relatedPersonName, &resolvedName, &resolvedDeleted, &createdAt, &crossOwner); err != nil {
			return nil, fmt.Errorf("scanning relationship: %w", err)
		}
		t := RelationType(relType)
		if isReverse {
			t = t.Inverse()
		}
		name := ""
		switch {
		case resolvedName != nil:
			name = *resolvedName
		case relatedPersonName != nil:
			name = *relatedPersonName
		}
		views = append(views, RelationshipView{
			ID:                   id,
			Type:                 t,
			RelatedPersonID:      relatedPersonID,
			RelatedPersonName:    name,
			RelatedPersonDeleted: resolvedDeleted,
			CrossOwner:           crossOwner,
			CreatedAt:            createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating relationships: %w", err)
	}
	return views, nil
}

// ListIncomingRelationships returns only the relationships someone else
// created that name personID as the related person (the computed reverse
// view), i.e. rows personID does not own. Sync adapters use this to detect
// when a relationship is already represented from the other person's side
// before adding a redundant duplicate of their own.
func (r *Repository) ListIncomingRelationships(ctx context.Context, personID uuid.UUID) ([]RelationshipView, error) {
	ownerID, owned := authn.UserID(ctx)
	var ownerArg any
	if owned {
		ownerArg = ownerID
	}

	q := `
		SELECT r.id, r.type, r.person_id, p.display_name, (p.deleted_at IS NOT NULL), r.created_at,
		       (p.owner_id IS DISTINCT FROM rp.owner_id)
		FROM person_relationships r
		JOIN persons p ON p.id = r.person_id
		JOIN persons rp ON rp.id = r.related_person_id
		WHERE r.related_person_id = $1 AND ($2::uuid IS NULL OR rp.owner_id = $2)
		  AND ` + visibleRelationship + `
		ORDER BY r.created_at ASC`

	rows, err := r.pool.Query(ctx, q, personID, ownerArg)
	if err != nil {
		return nil, fmt.Errorf("listing incoming relationships: %w", err)
	}
	defer rows.Close()

	views := make([]RelationshipView, 0)
	for rows.Next() {
		var (
			id          uuid.UUID
			relType     string
			ownerPerson uuid.UUID
			displayName string
			deleted     bool
			createdAt   time.Time
			crossOwner  bool
		)
		if err := rows.Scan(&id, &relType, &ownerPerson, &displayName, &deleted, &createdAt, &crossOwner); err != nil {
			return nil, fmt.Errorf("scanning incoming relationship: %w", err)
		}
		views = append(views, RelationshipView{
			ID:                   id,
			Type:                 RelationType(relType).Inverse(),
			RelatedPersonID:      &ownerPerson,
			RelatedPersonName:    displayName,
			RelatedPersonDeleted: deleted,
			CrossOwner:           crossOwner,
			CreatedAt:            createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating incoming relationships: %w", err)
	}
	return views, nil
}

// DeleteRelationship removes a relationship by id, scoped to the current
// owner. personID must be either the row's person_id or related_person_id,
// so a relationship can be deleted from either side's page.
func (r *Repository) DeleteRelationship(ctx context.Context, personID, relationshipID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning relationship deletion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockRelationshipContacts(ctx, tx, personID); err != nil {
		return err
	}
	q := `DELETE FROM person_relationships r
		USING persons p
		WHERE r.id = $1 AND (r.person_id = $2 OR r.related_person_id = $2) AND p.id = $2`
	args := []any{relationshipID, personID}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND p.owner_id = $3
			AND (r.owner_id = $3 OR EXISTS (
			  SELECT 1 FROM persons source JOIN persons target ON target.id = r.related_person_id
			  WHERE source.id = r.person_id
			    AND EXISTS (SELECT 1 FROM person_shares WHERE person_id = source.id AND shared_with_user_id = target.owner_id)
			    AND EXISTS (SELECT 1 FROM person_shares WHERE person_id = target.id AND shared_with_user_id = source.owner_id)
			))`
		args = append(args, ownerID)
	}
	q += ` RETURNING r.person_id, r.related_person_id,
		COALESCE((SELECT source.owner_id IS DISTINCT FROM target.owner_id
			FROM persons source JOIN persons target ON target.id = r.related_person_id
			WHERE source.id = r.person_id), false),
		EXISTS (SELECT 1 FROM relationship_name_history h WHERE h.relationship_id = r.id),
		r.type,
		COALESCE((SELECT display_name FROM persons WHERE id = r.person_id), ''),
		COALESCE((SELECT display_name FROM persons WHERE id = r.related_person_id), ''),
		ARRAY(SELECT name FROM relationship_name_history WHERE relationship_id = r.id AND person_id = r.person_id),
		ARRAY(SELECT name FROM relationship_name_history WHERE relationship_id = r.id AND person_id = r.related_person_id)`
	var sourceID uuid.UUID
	var targetID *uuid.UUID
	var crossOwner, renamed bool
	var relType, sourceName, targetName string
	var sourceNames, targetNames []string
	err = tx.QueryRow(ctx, q, args...).Scan(&sourceID, &targetID, &crossOwner, &renamed,
		&relType, &sourceName, &targetName, &sourceNames, &targetNames)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("deleting relationship: %w", err)
	}
	if renamed {
		sourceNames = append(sourceNames, sourceName)
		targetNames = append(targetNames, targetName)
		for _, tombstone := range []struct {
			personID, relatedID uuid.UUID
			kind                RelationType
			names               []string
		}{
			{sourceID, *targetID, RelationType(relType), targetNames},
			{*targetID, sourceID, RelationType(relType).Inverse(), sourceNames},
		} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO relationship_name_tombstones (person_id, related_person_id, type, name)
				SELECT $1, $2, $3, name FROM unnest($4::text[]) AS names(name)
				ON CONFLICT DO NOTHING`, tombstone.personID, tombstone.relatedID, string(tombstone.kind), tombstone.names); err != nil {
				return fmt.Errorf("recording relationship removal: %w", err)
			}
		}
	}
	if crossOwner || renamed {
		if err := enqueueRelationshipChanges(ctx, tx, []uuid.UUID{sourceID, *targetID}); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing relationship deletion: %w", err)
	}
	return nil
}

// enqueueRelationshipChanges commits both owner-scoped sync jobs with the
// relationship mutation so neither side can miss its export.
func enqueueRelationshipChanges(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns,
		       birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields,
		       is_favorite, labels, display_name_override, annotation, created_at, updated_at, deleted_at, owner_id, NULL::text
		FROM persons WHERE id = ANY($1::uuid[]) AND deleted_at IS NULL`, ids)
	if err != nil {
		return fmt.Errorf("loading relationship contacts: %w", err)
	}
	var people []*Person
	for rows.Next() {
		p, err := scanPersonAccessible(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("reading relationship contact: %w", err)
		}
		people = append(people, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("reading relationship contacts: %w", err)
	}
	for _, p := range people {
		snapshot, err := json.Marshal(p.Snapshot(p.OwnerID))
		if err != nil {
			return fmt.Errorf("marshalling relationship sync snapshot: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sync_jobs (owner_id, person_id, kind, snapshot, status)
			VALUES ($1, $2, $3, $4, $5)`, p.OwnerID, p.ID, contactsync.ChangeKindUpdated, snapshot, contactsync.JobStatusPending); err != nil {
			return fmt.Errorf("queuing relationship sync: %w", err)
		}
	}
	return nil
}

func recordRelationshipRename(ctx context.Context, tx pgx.Tx, personID uuid.UUID, oldName string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO relationship_name_history (relationship_id, person_id, name)
		SELECT id, $1, $2 FROM person_relationships
		WHERE related_person_id IS NOT NULL AND (person_id = $1 OR related_person_id = $1)
		ON CONFLICT DO NOTHING`, personID, oldName); err != nil {
		return fmt.Errorf("recording relationship name history: %w", err)
	}
	q := `
		SELECT DISTINCT CASE WHEN r.person_id = $1 THEN r.related_person_id ELSE r.person_id END
		FROM person_relationships r
		JOIN persons p ON p.id = r.person_id
		JOIN persons rp ON rp.id = r.related_person_id
		WHERE (r.person_id = $1 OR r.related_person_id = $1) AND ` + visibleRelationship
	rows, err := tx.Query(ctx, q, personID)
	if err != nil {
		return fmt.Errorf("loading contacts affected by rename: %w", err)
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("reading contact affected by rename: %w", err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("reading contacts affected by rename: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	return enqueueRelationshipChanges(ctx, tx, ids)
}

func lockRelationshipContacts(ctx context.Context, tx pgx.Tx, personID uuid.UUID) error {
	locked, err := tx.Query(ctx, `
		SELECT p.id FROM persons p
		WHERE p.id = $1 OR EXISTS (
			SELECT 1 FROM person_relationships r
			WHERE (r.person_id = $1 AND r.related_person_id = p.id)
			   OR (r.related_person_id = $1 AND r.person_id = p.id))
		ORDER BY p.id FOR NO KEY UPDATE`, personID)
	if err != nil {
		return fmt.Errorf("locking relationship contacts: %w", err)
	}
	for locked.Next() {
	}
	err = locked.Err()
	locked.Close()
	if err != nil {
		return fmt.Errorf("locking relationship contacts: %w", err)
	}
	return nil
}

// ReplaceRelationships replaces every relationship personID created (i.e.
// rows where person_id = personID) with the given set, used to reconcile
// relationships pulled from an external provider on each sync. Relationships
// created by OTHER people that reference personID (the computed reverse
// view) are left untouched, since this person doesn't own those rows.
func (r *Repository) ReplaceRelationships(ctx context.Context, personID uuid.UUID, desired []RelationshipInput) error {
	ownerID, owned := authn.UserID(ctx)
	var ownerArg any
	if owned {
		ownerArg = ownerID
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning relationship replace transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize reconciliation with renames and relationship creation, including
	// the reverse side, so a name cannot change between matching and replacement.
	if err := lockRelationshipContacts(ctx, tx, personID); err != nil {
		return err
	}

	var linkedIDs []uuid.UUID
	var linkedTypes []string
	for _, in := range desired {
		if !in.Type.Valid() {
			continue
		}
		if in.RelatedPersonID != nil && *in.RelatedPersonID != personID {
			linkedIDs = append(linkedIDs, *in.RelatedPersonID)
			linkedTypes = append(linkedTypes, string(in.Type))
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM person_relationships r WHERE person_id = $1 AND ($2::uuid IS NULL OR owner_id = $2)
		AND NOT EXISTS (SELECT 1 FROM persons source JOIN persons target ON target.id = r.related_person_id
			WHERE source.id = r.person_id AND source.owner_id IS DISTINCT FROM target.owner_id)
		AND NOT EXISTS (SELECT 1 FROM unnest($3::uuid[], $4::text[]) AS keep(id, kind)
			WHERE keep.id = r.related_person_id AND keep.kind = r.type)
		AND NOT EXISTS (SELECT 1 FROM relationship_name_history h WHERE h.relationship_id = r.id)`,
		personID, ownerArg, linkedIDs, linkedTypes); err != nil {
		return fmt.Errorf("clearing existing relationships: %w", err)
	}
	for _, in := range desired {
		if !in.Type.Valid() {
			continue
		}
		if in.RelatedPersonID != nil && *in.RelatedPersonID == personID {
			continue
		}
		q := `
			INSERT INTO person_relationships (owner_id, person_id, related_person_id, related_person_name, type)
			SELECT $1, $2, $3, $4, $5
			WHERE $6 = '' OR (NOT EXISTS (
				SELECT 1 FROM person_relationships r
				JOIN persons p ON p.id = r.person_id
				JOIN persons rp ON rp.id = r.related_person_id
				JOIN relationship_name_history h ON h.relationship_id = r.id
				WHERE h.name = $6 AND ` + visibleRelationship + `
				  AND ((r.person_id = $2 AND r.type = $5 AND h.person_id = r.related_person_id)
				    OR (r.related_person_id = $2 AND r.type = $7 AND h.person_id = r.person_id))
			) AND NOT EXISTS (
				SELECT 1 FROM relationship_name_tombstones t
				WHERE t.person_id = $2 AND t.type = $5 AND t.name = $6
			))
			ON CONFLICT DO NOTHING`
		if _, err := tx.Exec(ctx, q, ownerArg, personID, in.RelatedPersonID, in.RelatedPersonName, string(in.Type), in.ProviderName, string(in.Type.Inverse())); err != nil {
			return fmt.Errorf("inserting relationship: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing relationship replace: %w", err)
	}
	return nil
}

// FindByDisplayName returns every non-deleted, owner-scoped Person with an
// exact display_name match, used to resolve provider-supplied relationship
// names (e.g. Google's free-text relation "person" field) to a local
// contact when possible.
func (r *Repository) FindByDisplayName(ctx context.Context, name string) ([]Person, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	q := `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at
		FROM persons
		WHERE display_name = $1 AND deleted_at IS NULL`
	args := []any{name}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND owner_id = $2`
		args = append(args, ownerID)
	}
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("finding persons by display name: %w", err)
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating persons by display name: %w", err)
	}
	return out, nil
}

// FindByExactName returns every non-deleted, owner-scoped Person whose
// first and last name match exactly, used by sync adapters to resolve a
// newly-seen provider contact to an existing local contact (avoiding a
// duplicate) before falling back to creating a new one.
func (r *Repository) FindByExactName(ctx context.Context, firstName, lastName string) ([]Person, error) {
	firstName = strings.TrimSpace(firstName)
	lastName = strings.TrimSpace(lastName)
	if firstName == "" || lastName == "" {
		return nil, nil
	}
	q := `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at
		FROM persons
		WHERE first_name = $1 AND last_name = $2 AND deleted_at IS NULL`
	args := []any{firstName, lastName}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND owner_id = $3`
		args = append(args, ownerID)
	}
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("finding persons by exact name: %w", err)
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating persons by exact name: %w", err)
	}
	return out, nil
}
