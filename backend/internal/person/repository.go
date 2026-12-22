package person

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/db"
)

// ErrNotFound is returned when a Person does not exist or is soft-deleted.
var ErrNotFound = errors.New("person not found")

// ConflictError reports that a conditional update used a stale updated_at
// value. Current contains the latest accessible version returned by the server.
type ConflictError struct {
	Current *Person
}

func (e *ConflictError) Error() string {
	return "person changed since it was loaded"
}

// Repository provides persistence for Person records backed by PostgreSQL.
type Repository struct {
	pool repositoryPool
}

type repositoryPool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Begin(context.Context) (pgx.Tx, error)
	Ping(context.Context) error
}

type repositoryExecutor interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Begin(context.Context) (pgx.Tx, error)
}

func (r *Repository) executor(ctx context.Context) repositoryExecutor {
	if tx, ok := db.Transaction(ctx); ok {
		return tx
	}
	return r.pool
}

// InTransaction commits a contact mutation and its sync notification together.
func (r *Repository) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	if _, ok := db.Transaction(ctx); ok {
		return fn(ctx)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning contact mutation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(db.WithTransaction(ctx, tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing contact mutation: %w", err)
	}
	return nil
}

// NewRepository constructs a Repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// allowedSortFields maps a UI-facing sort key to the SQL columns used to
// order by, in priority order. "last_name" sorts by last name then first
// name so ties break predictably (the default: "Last Name, First Name").
var allowedSortFields = map[string][]string{
	"display_name": {"display_name"},
	"first_name":   {"first_name"},
	"last_name":    {"last_name", "first_name"},
	"created_at":   {"created_at"},
	"updated_at":   {"updated_at"},
}

// buildOrderBy resolves a sort key to a full ORDER BY clause (without the
// "ORDER BY" keyword), applying the requested direction to every column and
// always breaking remaining ties on id for stable pagination.
func buildOrderBy(sortField string, desc bool) string {
	cols := allowedSortFields[sortField]
	if len(cols) == 0 {
		cols = allowedSortFields["last_name"]
	}
	direction := "ASC"
	if desc {
		direction = "DESC"
	}
	parts := make([]string, 0, len(cols)+1)
	for _, c := range cols {
		parts = append(parts, c+" "+direction)
	}
	parts = append(parts, "id ASC")
	return strings.Join(parts, ", ")
}

func literalSearchPattern(value string) string {
	escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.TrimSpace(value))
	return "%" + escaped + "%"
}

// Create inserts a new Person and returns the stored record.
func (r *Repository) Create(ctx context.Context, p *Person) (*Person, error) {
	normalizePersonSlices(p)
	ownerID, owned := authn.UserID(ctx)
	const qOwned = `
		INSERT INTO persons (owner_id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels, display_name_override, annotation)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		RETURNING id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		          display_name_override, annotation, created_at, updated_at, deleted_at`
	const qLegacy = `
		INSERT INTO persons (first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels, display_name_override, annotation)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
		RETURNING id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		          display_name_override, annotation, created_at, updated_at, deleted_at`
	var row pgx.Row
	if owned {
		row = r.executor(ctx).QueryRow(ctx, qOwned, ownerID, p.FirstName, p.MiddleNames, p.LastName, p.Suffix, p.DisplayName, p.Nickname, p.Pronouns, p.Birthdate, p.Emails, p.PhoneNumbers, p.Addresses, p.Organization, p.Notes, p.CustomFields, p.IsFavorite, p.Labels, p.DisplayNameOverride, p.Annotation)
	} else {
		row = r.executor(ctx).QueryRow(ctx, qLegacy, p.FirstName, p.MiddleNames, p.LastName, p.Suffix, p.DisplayName, p.Nickname, p.Pronouns, p.Birthdate, p.Emails, p.PhoneNumbers, p.Addresses, p.Organization, p.Notes, p.CustomFields, p.IsFavorite, p.Labels, p.DisplayNameOverride, p.Annotation)
	}
	created, err := scanPerson(row)
	if err != nil {
		return nil, err
	}
	// A freshly created Person is always owned by its creator.
	created.IsOwner = true
	return created, nil
}

// GetByID returns a single non-deleted Person by ID.
func (r *Repository) GetByID(ctx context.Context, id uuid.UUID) (*Person, error) {
	q := `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at
		FROM persons
		WHERE id = $1 AND deleted_at IS NULL`
	args := []any{id}
	if ownerID, ok := authn.UserID(ctx); ok {
		q = strings.Replace(q, "WHERE id = $1", "WHERE id = $1 AND owner_id = $2", 1)
		args = append(args, ownerID)
	}
	person, err := scanPerson(r.executor(ctx).QueryRow(ctx, q, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return person, err
}

// GetAccessible returns a single non-deleted Person the current account
// either owns or has been granted a share for. When accessed via a share,
// IsOwner is false and OwnerDisplayName is populated so the UI can show
// "Shared by <name>". With no authenticated account (single-tenant/legacy
// mode), it behaves exactly like GetByID.
func (r *Repository) GetAccessible(ctx context.Context, id uuid.UUID) (*Person, error) {
	viewerID, ok := authn.UserID(ctx)
	if !ok {
		return r.GetByID(ctx, id)
	}
	const q = `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields,
		       CASE WHEN owner_id = $2 THEN is_favorite ELSE (SELECT ps.is_favorite FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2) END, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at, owner_id,
		       (SELECT display_name FROM users WHERE id = persons.owner_id) AS owner_display_name
		FROM persons
		WHERE id = $1 AND deleted_at IS NULL
		  AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
	person, err := scanPersonAccessible(r.executor(ctx).QueryRow(ctx, q, id, viewerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	applyOwnership(person, viewerID, true)
	return person, nil
}

// GetDeletedByID returns a soft-deleted Person by ID.
func (r *Repository) GetDeletedByID(ctx context.Context, id uuid.UUID) (*Person, error) {
	q := `
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at
		FROM persons
		WHERE id = $1 AND deleted_at IS NOT NULL`
	args := []any{id}
	if ownerID, ok := authn.UserID(ctx); ok {
		q = strings.Replace(q, "WHERE id = $1", "WHERE id = $1 AND owner_id = $2", 1)
		args = append(args, ownerID)
	}
	person, err := scanPerson(r.executor(ctx).QueryRow(ctx, q, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return person, err
}

// List returns a page of non-deleted Persons and the total matching count.
func (r *Repository) List(ctx context.Context, params ListParams) ([]Person, int, error) {
	where := []string{"deleted_at IS NULL"}
	args := []any{}
	idx := 1
	viewerID, viewerOK := authn.UserID(ctx)
	favoriteExpr := "is_favorite"
	if viewerOK {
		where = append(where, fmt.Sprintf("(owner_id = $%d OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $%d))", idx, idx))
		args = append(args, viewerID)
		idx++
		favoriteExpr = "CASE WHEN owner_id = $1 THEN is_favorite ELSE (SELECT ps.is_favorite FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $1) END"
	}

	if strings.TrimSpace(params.Search) != "" {
		where = append(where, fmt.Sprintf(`concat_ws(' ',
			first_name, middle_names::text, last_name, suffix, display_name,
			nickname, pronouns, birthdate, emails::text, phone_numbers::text,
			addresses::text, organization::text, notes, custom_fields::text,
			labels::text, display_name_override, annotation
		) ILIKE $%d ESCAPE '!'`, idx))
		args = append(args, literalSearchPattern(params.Search))
		idx++
	}

	if params.FirstName != "" {
		where = append(where, fmt.Sprintf("(first_name ILIKE $%d OR display_name_override ILIKE $%d)", idx, idx))
		args = append(args, "%"+params.FirstName+"%")
		idx++
	}

	if params.LastName != "" {
		where = append(where, fmt.Sprintf("(last_name ILIKE $%d OR display_name_override ILIKE $%d)", idx, idx))
		args = append(args, "%"+params.LastName+"%")
		idx++
	}

	if params.Favorite != nil {
		where = append(where, fmt.Sprintf("(%s) = $%d", favoriteExpr, idx))
		args = append(args, *params.Favorite)
		idx++
	}
	whereClause := strings.Join(where, " AND ")

	var total int
	countQ := "SELECT COUNT(*) FROM persons WHERE " + whereClause
	if err := r.executor(ctx).QueryRow(ctx, countQ, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting persons: %w", err)
	}

	orderBy := buildOrderBy(params.SortField, params.SortDesc)

	limit := params.PageSize
	offset := (params.Page - 1) * params.PageSize

	// Secondary sort on id keeps ordering deterministic across pages.
	listQ := fmt.Sprintf(`
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, %s, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at, owner_id,
		       (SELECT display_name FROM users WHERE id = persons.owner_id) AS owner_display_name
		FROM persons
		WHERE %s
		ORDER BY %s
		LIMIT $%d OFFSET $%d`, favoriteExpr, whereClause, orderBy, idx, idx+1)
	args = append(args, limit, offset)

	rows, err := r.executor(ctx).Query(ctx, listQ, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing persons: %w", err)
	}
	defer rows.Close()

	persons := make([]Person, 0, limit)
	for rows.Next() {
		p, scanErr := scanPersonAccessible(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		applyOwnership(p, viewerID, viewerOK)
		persons = append(persons, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating persons: %w", err)
	}
	return persons, total, nil
}

// ListDeleted returns a page of soft-deleted Persons.
func (r *Repository) ListDeleted(ctx context.Context, params ListParams) ([]Person, int, error) {
	where := []string{"deleted_at IS NOT NULL"}
	args := []any{}
	idx := 1
	if ownerID, ok := authn.UserID(ctx); ok {
		where = append(where, fmt.Sprintf("owner_id = $%d", idx))
		args = append(args, ownerID)
		idx++
	}
	whereClause := strings.Join(where, " AND ")

	var total int
	countQ := "SELECT COUNT(*) FROM persons WHERE " + whereClause
	if err := r.pool.QueryRow(ctx, countQ, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting deleted persons: %w", err)
	}
	orderBy := buildOrderBy(params.SortField, params.SortDesc)
	pageSize := params.PageSize
	if pageSize < 1 {
		pageSize = 1
	}
	if pageSize > 100 {
		pageSize = 100
	}
	q := fmt.Sprintf(`
		SELECT id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		       display_name_override, annotation, created_at, updated_at, deleted_at
		FROM persons WHERE %s
		ORDER BY %s LIMIT $%d OFFSET $%d`, whereClause, orderBy, idx, idx+1)
	args = append(args, pageSize, (params.Page-1)*pageSize)
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing deleted persons: %w", err)
	}
	defer rows.Close()
	persons := make([]Person, 0, 100)
	for rows.Next() {
		p, scanErr := scanPerson(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		persons = append(persons, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating deleted persons: %w", err)
	}
	return persons, total, nil
}

// Update applies a patch to an existing Person and returns the updated record.
// The WHERE clause allows either the owner or a share recipient (view+edit
// access) to persist changes.
func (r *Repository) Update(ctx context.Context, id uuid.UUID, p *Person) (*Person, error) {
	normalizePersonSlices(p)
	tx, err := r.executor(ctx).Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning person update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	viewerID, viewerOK := authn.UserID(ctx)
	lockQuery := `SELECT display_name, true FROM persons WHERE id = $1 AND deleted_at IS NULL`
	lockArgs := []any{id}
	if viewerOK {
		lockQuery = `SELECT display_name, COALESCE(owner_id = $2, false) FROM persons WHERE id = $1 AND deleted_at IS NULL`
		lockQuery += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares WHERE person_id = persons.id AND shared_with_user_id = $2))`
		lockArgs = append(lockArgs, viewerID)
	}
	lockQuery += ` FOR NO KEY UPDATE`
	var previousName string
	var isOwner bool
	if err := tx.QueryRow(ctx, lockQuery, lockArgs...).Scan(&previousName, &isOwner); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("locking person for update: %w", err)
	}
	q := `
		UPDATE persons
		SET first_name = $2, middle_names = $3, last_name = $4,
		    suffix = $5, display_name = $6, nickname = $7, pronouns = $8, birthdate = $9,
		    emails = $10, phone_numbers = $11, addresses = $12, organization = $13, notes = $14, custom_fields = $15, is_favorite = CASE WHEN $18 THEN $16 ELSE is_favorite END, labels = $17, display_name_override = $19, annotation = $20, updated_at = now()
		WHERE id = $1 AND deleted_at IS NULL
		RETURNING id, first_name, middle_names, last_name, suffix, display_name, nickname, pronouns, birthdate, emails, phone_numbers, addresses, organization, notes, custom_fields, is_favorite, labels,
		          display_name_override, annotation, created_at, updated_at, deleted_at`
	args := []any{id, p.FirstName, p.MiddleNames, p.LastName, p.Suffix, p.DisplayName, p.Nickname, p.Pronouns, p.Birthdate, p.Emails, p.PhoneNumbers, p.Addresses, p.Organization, p.Notes, p.CustomFields, p.IsFavorite, p.Labels, p.FavoriteSet && isOwner, p.DisplayNameOverride, p.Annotation}
	if p.ExpectedUpdatedAt != nil {
		q = strings.Replace(q, "WHERE id = $1 AND deleted_at IS NULL", "WHERE id = $1 AND deleted_at IS NULL AND updated_at = $21", 1)
		args = append(args, *p.ExpectedUpdatedAt)
	}
	if viewerOK {
		ownerPlaceholder := "$21"
		if p.ExpectedUpdatedAt != nil {
			ownerPlaceholder = "$22"
		}
		q = strings.Replace(q, "WHERE id = $1", "WHERE id = $1 AND (owner_id = "+ownerPlaceholder+" OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = "+ownerPlaceholder+"))", 1)
		args = append(args, viewerID)
	}
	person, err := scanPerson(tx.QueryRow(ctx, q, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		if p.ExpectedUpdatedAt != nil {
			if err := tx.Rollback(ctx); err != nil {
				return nil, fmt.Errorf("rolling back conflicting person update: %w", err)
			}
			current, currentErr := r.GetAccessible(ctx, id)
			if currentErr == nil {
				return nil, &ConflictError{Current: current}
			}
			if !errors.Is(currentErr, ErrNotFound) {
				return nil, fmt.Errorf("loading conflicting person: %w", currentErr)
			}
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if viewerOK && !isOwner {
		if p.FavoriteSet {
			tag, err := tx.Exec(ctx, `UPDATE person_shares SET is_favorite = $3 WHERE person_id = $1 AND shared_with_user_id = $2`, id, viewerID, p.IsFavorite)
			if err != nil {
				return nil, fmt.Errorf("updating shared favorite: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return nil, ErrNotFound
			}
		}
		if err := tx.QueryRow(ctx, `SELECT is_favorite FROM person_shares WHERE person_id = $1 AND shared_with_user_id = $2`, id, viewerID).Scan(&person.IsFavorite); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrNotFound
			}
			return nil, fmt.Errorf("reading shared favorite: %w", err)
		}
	}
	if previousName != person.DisplayName {
		if err := recordRelationshipRename(ctx, tx, id, previousName); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing person update: %w", err)
	}
	return person, nil
}

// SoftDelete marks a Person as deleted (recycle bin). Returns ErrNotFound when
// the record does not exist or is already deleted.
func (r *Repository) SoftDelete(ctx context.Context, id uuid.UUID) error {
	q := `UPDATE persons SET deleted_at = now() WHERE id = $1 AND deleted_at IS NULL`
	args := []any{id}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND owner_id = $2`
		args = append(args, ownerID)
	}
	tag, err := r.executor(ctx).Exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("soft deleting person: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Restore makes a soft-deleted Person active again.
func (r *Repository) Restore(ctx context.Context, id uuid.UUID) error {
	q := `UPDATE persons SET deleted_at = NULL, updated_at = now() WHERE id = $1 AND deleted_at IS NOT NULL`
	args := []any{id}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND owner_id = $2`
		args = append(args, ownerID)
	}
	tag, err := r.executor(ctx).Exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("restoring person: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// HardDelete permanently removes a soft-deleted Person.
func (r *Repository) HardDelete(ctx context.Context, id uuid.UUID) error {
	q := `WITH target AS (
		SELECT id FROM persons WHERE id = $1 AND deleted_at IS NOT NULL`
	args := []any{id}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND owner_id = $2`
		args = append(args, ownerID)
	}
	q += ` FOR UPDATE
	), removed_jobs AS (
		DELETE FROM sync_jobs WHERE person_id IN (SELECT id FROM target)
	), removed AS (
		DELETE FROM persons WHERE id IN (SELECT id FROM target) RETURNING id
	)
	SELECT count(*) FROM removed`
	var count int
	if err := r.executor(ctx).QueryRow(ctx, q, args...).Scan(&count); err != nil {
		return fmt.Errorf("permanently deleting person: %w", err)
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

// PurgeExpired permanently removes records soft-deleted before the cutoff. It
// returns the id and owner of every purged record, so the caller can notify
// sync (deleting the corresponding remote contact, if any) for each one.
func (r *Repository) PurgeExpired(ctx context.Context, olderThan time.Duration) ([]Person, error) {
	const q = `WITH target AS (
		SELECT id FROM persons WHERE deleted_at IS NOT NULL AND deleted_at < $1 FOR UPDATE
	), removed_jobs AS (
		DELETE FROM sync_jobs WHERE person_id IN (SELECT id FROM target)
	), removed AS (
		DELETE FROM persons WHERE id IN (SELECT id FROM target) RETURNING id, owner_id
	)
	SELECT id, owner_id FROM removed`
	cutoff := time.Now().Add(-olderThan)
	rows, err := r.executor(ctx).Query(ctx, q, cutoff)
	if err != nil {
		return nil, fmt.Errorf("purging expired persons: %w", err)
	}
	defer rows.Close()

	purged := make([]Person, 0)
	for rows.Next() {
		var p Person
		var ownerID *uuid.UUID
		if err := rows.Scan(&p.ID, &ownerID); err != nil {
			return nil, fmt.Errorf("scanning purged person: %w", err)
		}
		p.OwnerID = ownerID
		purged = append(purged, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating purged persons: %w", err)
	}
	return purged, nil
}

// Ping verifies database connectivity for readiness checks.
func (r *Repository) Ping(ctx context.Context) error {
	return r.pool.Ping(ctx)
}

// GetPhoto returns the canonical photo for a Person without exposing it in
// normal person list payloads.
func (r *Repository) GetPhoto(ctx context.Context, personID uuid.UUID) ([]byte, string, string, *time.Time, error) {
	q := `SELECT photo_data, photo_mime_type, photo_sha256, photo_updated_at FROM persons WHERE id = $1 AND deleted_at IS NULL`
	args := []any{personID}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
		args = append(args, ownerID)
	}
	var data []byte
	var mimeType, sha256 *string
	var updatedAt *time.Time
	if err := r.pool.QueryRow(ctx, q, args...).Scan(&data, &mimeType, &sha256, &updatedAt); errors.Is(err, pgx.ErrNoRows) {
		return nil, "", "", nil, ErrNotFound
	} else if err != nil {
		return nil, "", "", nil, err
	}
	if len(data) == 0 {
		return nil, "", "", nil, nil
	}
	mime := ""
	if mimeType != nil {
		mime = *mimeType
	}
	hash := ""
	if sha256 != nil {
		hash = *sha256
	}
	return data, mime, hash, updatedAt, nil
}

// UpsertPhoto stores or replaces the canonical photo for a Person.
func (r *Repository) UpsertPhoto(ctx context.Context, personID uuid.UUID, data []byte, mimeType, sha256 string, updatedAt time.Time) error {
	q := `UPDATE persons SET photo_data = $2, photo_mime_type = $3, photo_sha256 = $4, photo_updated_at = $5,
	       updated_at = GREATEST(updated_at, $5), photo_revision = photo_revision + 1
	       WHERE id = $1 AND deleted_at IS NULL
	         AND (photo_data IS DISTINCT FROM $2 OR photo_sha256 IS DISTINCT FROM $4 OR photo_mime_type IS DISTINCT FROM $3)`
	args := []any{personID, data, mimeType, sha256, updatedAt}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND (owner_id = $6 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $6))`
		args = append(args, ownerID)
	}
	tag, err := r.pool.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		existsQ := `SELECT EXISTS(SELECT 1 FROM persons WHERE id = $1 AND deleted_at IS NULL`
		existsArgs := []any{personID}
		if ownerID, ok := authn.UserID(ctx); ok {
			existsQ += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
			existsArgs = append(existsArgs, ownerID)
		}
		existsQ += `)`
		var exists bool
		if err := r.pool.QueryRow(ctx, existsQ, existsArgs...).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// GetPhotoRevision reads the photo state and its revision together.
func (r *Repository) GetPhotoRevision(ctx context.Context, personID uuid.UUID) (bool, string, int64, error) {
	q := `SELECT COALESCE(octet_length(photo_data), 0) > 0, COALESCE(photo_sha256, ''), photo_revision
	      FROM persons WHERE id = $1 AND deleted_at IS NULL`
	args := []any{personID}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
		args = append(args, ownerID)
	}
	var exists bool
	var hash string
	var revision int64
	if err := r.pool.QueryRow(ctx, q, args...).Scan(&exists, &hash, &revision); errors.Is(err, pgx.ErrNoRows) {
		return false, "", 0, ErrNotFound
	} else if err != nil {
		return false, "", 0, err
	}
	return exists, hash, revision, nil
}

// ReplacePhotoIfRevision applies a photo change only to the observed revision.
func (r *Repository) ReplacePhotoIfRevision(ctx context.Context, personID uuid.UUID, revision int64, data []byte, mimeType, sha256 string, updatedAt time.Time) error {
	var newMIME, newSHA, photoAt any
	if len(data) > 0 {
		newMIME, newSHA, photoAt = mimeType, sha256, updatedAt
	} else {
		data = nil
	}
	q := `UPDATE persons SET photo_data = $3, photo_mime_type = $4, photo_sha256 = $5, photo_updated_at = $6,
	      updated_at = CASE WHEN $3::bytea IS NULL THEN now() ELSE GREATEST(updated_at, $6::timestamptz) END,
	      photo_revision = photo_revision + 1
	      WHERE id = $1 AND deleted_at IS NULL AND photo_revision = $2`
	args := []any{personID, revision, data, newMIME, newSHA, photoAt}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND (owner_id = $7 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $7))`
		args = append(args, ownerID)
	}
	tag, err := r.pool.Exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("conditionally replacing photo: %w", err)
	}
	if tag.RowsAffected() == 0 {
		current, err := r.GetAccessible(ctx, personID)
		if err != nil {
			return err
		}
		return &ConflictError{Current: current}
	}
	return nil
}

// DeletePhoto removes the canonical photo for a Person.
func (r *Repository) DeletePhoto(ctx context.Context, personID uuid.UUID) error {
	q := `UPDATE persons SET photo_data = NULL, photo_mime_type = NULL, photo_sha256 = NULL, photo_updated_at = NULL,
	       updated_at = now(), photo_revision = photo_revision + 1
	       WHERE id = $1 AND deleted_at IS NULL AND photo_data IS NOT NULL`
	args := []any{personID}
	if ownerID, ok := authn.UserID(ctx); ok {
		q += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
		args = append(args, ownerID)
	}
	tag, err := r.pool.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		existsQ := `SELECT EXISTS(SELECT 1 FROM persons WHERE id = $1 AND deleted_at IS NULL`
		existsArgs := []any{personID}
		if ownerID, ok := authn.UserID(ctx); ok {
			existsQ += ` AND (owner_id = $2 OR EXISTS (SELECT 1 FROM person_shares ps WHERE ps.person_id = persons.id AND ps.shared_with_user_id = $2))`
			existsArgs = append(existsArgs, ownerID)
		}
		existsQ += `)`
		var exists bool
		if err := r.pool.QueryRow(ctx, existsQ, existsArgs...).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanPerson(s scanner) (*Person, error) {
	var p Person
	if err := s.Scan(
		&p.ID, &p.FirstName, &p.MiddleNames, &p.LastName, &p.Suffix, &p.DisplayName,
		&p.Nickname, &p.Pronouns, &p.Birthdate, &p.Emails, &p.PhoneNumbers, &p.Addresses, &p.Organization, &p.Notes,
		&p.CustomFields, &p.IsFavorite, &p.Labels, &p.DisplayNameOverride, &p.Annotation, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt,
	); err != nil {
		return nil, err
	}
	normalizePersonSlices(&p)
	if p.CustomFields == nil {
		p.CustomFields = map[string]any{}
	}
	return &p, nil
}

// scanPersonAccessible scans a row that additionally carries owner_id and a
// computed owner_display_name column (see GetAccessible/List).
func scanPersonAccessible(s scanner) (*Person, error) {
	var p Person
	var ownerDisplayName *string
	if err := s.Scan(
		&p.ID, &p.FirstName, &p.MiddleNames, &p.LastName, &p.Suffix, &p.DisplayName,
		&p.Nickname, &p.Pronouns, &p.Birthdate, &p.Emails, &p.PhoneNumbers, &p.Addresses, &p.Organization, &p.Notes,
		&p.CustomFields, &p.IsFavorite, &p.Labels, &p.DisplayNameOverride, &p.Annotation, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt,
		&p.OwnerID, &ownerDisplayName,
	); err != nil {
		return nil, err
	}
	normalizePersonSlices(&p)
	if p.CustomFields == nil {
		p.CustomFields = map[string]any{}
	}
	p.OwnerDisplayName = ownerDisplayName
	return &p, nil
}

// applyOwnership sets IsOwner based on the current viewer, clearing
// OwnerDisplayName when the viewer is the owner (it's only meaningful for
// shared access).
func applyOwnership(p *Person, viewerID uuid.UUID, viewerOK bool) {
	if !viewerOK {
		p.IsOwner = true
		p.OwnerDisplayName = nil
		return
	}
	p.IsOwner = p.OwnerID == nil || *p.OwnerID == viewerID
	if p.IsOwner {
		p.OwnerDisplayName = nil
	}
}

// normalizePersonSlices ensures nil slices become empty slices, since the
// JSONB columns backing these fields are NOT NULL.
func normalizePersonSlices(p *Person) {
	if p.MiddleNames == nil {
		p.MiddleNames = []string{}
	}
	if p.Emails == nil {
		p.Emails = []contactsync.LabeledValue{}
	}
	if p.PhoneNumbers == nil {
		p.PhoneNumbers = []contactsync.LabeledValue{}
	}
	if p.Addresses == nil {
		p.Addresses = []contactsync.Address{}
	}
	if p.Labels == nil {
		p.Labels = []string{}
	}
}
