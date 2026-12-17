package contactsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/scottfridlund/contacts/backend/internal/db"
)

// ErrLinkNotFound is returned when no remote mapping exists for a person on a
// given sync account.
var ErrLinkNotFound = errors.New("sync record link not found")

// ErrBaselineConflict means the link or baseline changed since it was read.
var ErrBaselineConflict = errors.New("sync record baseline changed")

// ErrMembershipRevisionChanged means the contact changed during a membership export.
var ErrMembershipRevisionChanged = errors.New("contact changed during membership export")

// RecordLink maps one local Person to its remote record on one sync account,
// so the same Person can be linked to multiple accounts (even multiple
// accounts of the same provider) without colliding on a single shared field.
type RecordLink struct {
	ID               uuid.UUID
	SyncAccountID    uuid.UUID
	PersonID         uuid.UUID
	RemoteID         string
	RemoteUpdatedAt  *time.Time
	NeedsTag         bool
	Baseline         json.RawMessage
	BaselineRevision int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// RecordLinkRepository persists per-account remote record mappings.
type RecordLinkRepository struct {
	pool *pgxpool.Pool
}

// NewRecordLinkRepository constructs a RecordLinkRepository.
func NewRecordLinkRepository(pool *pgxpool.Pool) *RecordLinkRepository {
	return &RecordLinkRepository{pool: pool}
}

// InTransaction atomically commits an imported person and its provider link.
func (r *RecordLinkRepository) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	if _, ok := db.Transaction(ctx); ok {
		return fn(ctx)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning sync transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(db.WithTransaction(ctx, tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing sync transaction: %w", err)
	}
	return nil
}

// Get returns the remote mapping for a person on a specific sync account.
func (r *RecordLinkRepository) Get(ctx context.Context, syncAccountID, personID uuid.UUID) (*RecordLink, error) {
	const q = `
		SELECT id, sync_account_id, person_id, remote_id, remote_updated_at, needs_tag, baseline, baseline_revision, created_at, updated_at
		FROM sync_record_links
		WHERE sync_account_id = $1 AND person_id = $2`
	link, err := scanRecordLink(r.pool.QueryRow(ctx, q, syncAccountID, personID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLinkNotFound
	}
	return link, err
}

// GetByRemoteID returns the person already linked to a given remote record on
// a specific sync account, if any. Used to recognize a remote record that's
// already linked (e.g. via an earlier name match) even when its own local-ID
// metadata is stale or missing, so it isn't re-created as a duplicate.
func (r *RecordLinkRepository) GetByRemoteID(ctx context.Context, syncAccountID uuid.UUID, remoteID string) (*RecordLink, error) {
	const q = `
		SELECT id, sync_account_id, person_id, remote_id, remote_updated_at, needs_tag, baseline, baseline_revision, created_at, updated_at
		FROM sync_record_links
		WHERE sync_account_id = $1 AND remote_id = $2`
	link, err := scanRecordLink(r.pool.QueryRow(ctx, q, syncAccountID, remoteID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLinkNotFound
	}
	return link, err
}

// Upsert creates or updates the remote mapping for a person on a sync account.
func (r *RecordLinkRepository) Upsert(ctx context.Context, link *RecordLink) error {
	const q = `
		INSERT INTO sync_record_links (sync_account_id, person_id, remote_id, remote_updated_at, needs_tag)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (sync_account_id, person_id)
		DO UPDATE SET remote_id = EXCLUDED.remote_id, remote_updated_at = EXCLUDED.remote_updated_at,
			needs_tag = CASE WHEN sync_record_links.remote_id = EXCLUDED.remote_id THEN sync_record_links.needs_tag OR EXCLUDED.needs_tag ELSE EXCLUDED.needs_tag END,
			baseline = CASE WHEN sync_record_links.remote_id = EXCLUDED.remote_id THEN sync_record_links.baseline ELSE NULL END,
			baseline_revision = CASE WHEN sync_record_links.remote_id = EXCLUDED.remote_id THEN sync_record_links.baseline_revision ELSE sync_record_links.baseline_revision + 1 END,
			updated_at = now()
		RETURNING id, created_at, updated_at`
	queryRow := r.pool.QueryRow
	if tx, ok := db.Transaction(ctx); ok {
		queryRow = tx.QueryRow
	}
	return queryRow(ctx, q, link.SyncAccountID, link.PersonID, link.RemoteID, link.RemoteUpdatedAt, link.NeedsTag).
		Scan(&link.ID, &link.CreatedAt, &link.UpdatedAt)
}

// MarkTagged records successful provider metadata tagging.
func (r *RecordLinkRepository) MarkTagged(ctx context.Context, accountID, personID uuid.UUID, remoteID string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE sync_record_links SET needs_tag=false WHERE sync_account_id=$1 AND person_id=$2 AND remote_id=$3`, accountID, personID, remoteID)
	if err != nil {
		return fmt.Errorf("marking google contact tagged: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLinkNotFound
	}
	return nil
}

// Delete removes a mapping after its remote tombstone has been delivered.
func (r *RecordLinkRepository) Delete(ctx context.Context, syncAccountID, personID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM sync_record_links WHERE sync_account_id = $1 AND person_id = $2`, syncAccountID, personID); err != nil {
		return fmt.Errorf("deleting sync record link: %w", err)
	}
	return nil
}

// MarkMembershipPending records an export before it can modify Google.
// The return value reports whether an earlier attempt is still outstanding.
func (r *RecordLinkRepository) MarkMembershipPending(ctx context.Context, syncAccountID, personID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		INSERT INTO sync_pending_memberships (sync_account_id, person_id) VALUES ($1, $2)
		ON CONFLICT DO NOTHING`, syncAccountID, personID)
	if err != nil {
		return false, fmt.Errorf("recording pending membership sync: %w", err)
	}
	existing := tag.RowsAffected() == 0
	if existing {
		tag, err := r.pool.Exec(ctx, `UPDATE sync_pending_memberships SET contact_synced=false WHERE sync_account_id=$1 AND person_id=$2`, syncAccountID, personID)
		if err != nil {
			return false, fmt.Errorf("preparing pending contact export: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, errors.New("pending membership sync disappeared")
		}
	}
	return existing, nil
}

// MarkContactSynced records that the contact write succeeded before retrying memberships separately.
func (r *RecordLinkRepository) MarkContactSynced(ctx context.Context, syncAccountID, personID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `UPDATE sync_pending_memberships SET contact_synced=true WHERE sync_account_id=$1 AND person_id=$2`, syncAccountID, personID)
	if err != nil {
		return fmt.Errorf("recording completed contact export: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("pending membership sync disappeared")
	}
	return nil
}

// ClearMembershipPending clears an export only if the local contact has not changed since it was read.
func (r *RecordLinkRepository) ClearMembershipPending(ctx context.Context, syncAccountID, personID uuid.UUID, revision time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM sync_pending_memberships m
		USING persons p
		WHERE m.sync_account_id=$1 AND m.person_id=$2 AND p.id=m.person_id AND p.updated_at=$3`,
		syncAccountID, personID, revision)
	if err != nil {
		return fmt.Errorf("clearing pending membership sync: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrMembershipRevisionChanged
	}
	return nil
}

// RemoveMembershipPending removes a retry for a contact the account cannot access.
func (r *RecordLinkRepository) RemoveMembershipPending(ctx context.Context, syncAccountID, personID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM sync_pending_memberships WHERE sync_account_id=$1 AND person_id=$2`, syncAccountID, personID); err != nil {
		return fmt.Errorf("removing pending membership sync: %w", err)
	}
	return nil
}

type PendingMembership struct {
	PersonID      uuid.UUID
	ContactSynced bool
}

// PullFailure is a remote contact whose import needs another attempt.
type PullFailure struct {
	RemoteID      string
	NeedsTag      bool
	FirstFailedAt time.Time
}

// SavePullFailure persists a failed import before its page cursor can advance.
func (r *RecordLinkRepository) SavePullFailure(ctx context.Context, accountID uuid.UUID, remoteID string, needsTag bool, reason string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO sync_pull_failures (sync_account_id, remote_id, needs_tag, last_error)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (sync_account_id, remote_id) DO UPDATE
		SET needs_tag=excluded.needs_tag, last_error=excluded.last_error, last_attempted_at=now()`,
		accountID, remoteID, needsTag, reason)
	if err != nil {
		return fmt.Errorf("recording failed google import: %w", err)
	}
	return nil
}

// ResolvePullFailure removes an import failure after successful reconciliation.
func (r *RecordLinkRepository) ResolvePullFailure(ctx context.Context, accountID uuid.UUID, remoteID string) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM sync_pull_failures WHERE sync_account_id=$1 AND remote_id=$2`, accountID, remoteID); err != nil {
		return fmt.Errorf("clearing failed google import: %w", err)
	}
	return nil
}

// ListPullFailures returns a bounded, oldest-attempt-first retry batch.
func (r *RecordLinkRepository) ListPullFailures(ctx context.Context, accountID uuid.UUID, limit int) ([]PullFailure, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT remote_id, needs_tag, first_failed_at FROM sync_pull_failures
		WHERE sync_account_id=$1 ORDER BY last_attempted_at, remote_id LIMIT $2`, accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing failed google imports: %w", err)
	}
	defer rows.Close()
	var failures []PullFailure
	for rows.Next() {
		var failure PullFailure
		if err := rows.Scan(&failure.RemoteID, &failure.NeedsTag, &failure.FirstFailedAt); err != nil {
			return nil, fmt.Errorf("reading failed google import: %w", err)
		}
		failures = append(failures, failure)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating failed google imports: %w", err)
	}
	return failures, nil
}

// CountPullFailures reports unresolved imports for the account.
func (r *RecordLinkRepository) CountPullFailures(ctx context.Context, accountID uuid.UUID) (int, error) {
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM sync_pull_failures WHERE sync_account_id=$1`, accountID).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting failed google imports: %w", err)
	}
	return count, nil
}

// HasPullFailure reports whether a remote contact is waiting for import.
func (r *RecordLinkRepository) HasPullFailure(ctx context.Context, accountID uuid.UUID, remoteID string) (bool, error) {
	var pending bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sync_pull_failures WHERE sync_account_id=$1 AND remote_id=$2)`, accountID, remoteID).Scan(&pending); err != nil {
		return false, fmt.Errorf("checking failed google import: %w", err)
	}
	return pending, nil
}

// HasUnlinkedPullFailures reports imports that could still match an unlinked person.
func (r *RecordLinkRepository) HasUnlinkedPullFailures(ctx context.Context, accountID uuid.UUID) (bool, error) {
	var pending bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sync_pull_failures f
			WHERE f.sync_account_id=$1 AND NOT EXISTS (
				SELECT 1 FROM sync_record_links l
				WHERE l.sync_account_id=f.sync_account_id AND l.remote_id=f.remote_id
			)
		)`, accountID).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("checking unlinked failed google imports: %w", err)
	}
	return pending, nil
}

// ListPendingMemberships returns contacts requiring another export to this account.
func (r *RecordLinkRepository) ListPendingMemberships(ctx context.Context, syncAccountID uuid.UUID) ([]PendingMembership, error) {
	rows, err := r.pool.Query(ctx, `SELECT person_id, contact_synced FROM sync_pending_memberships WHERE sync_account_id=$1 ORDER BY person_id`, syncAccountID)
	if err != nil {
		return nil, fmt.Errorf("listing pending membership syncs: %w", err)
	}
	defer rows.Close()
	var pending []PendingMembership
	for rows.Next() {
		var item PendingMembership
		if err := rows.Scan(&item.PersonID, &item.ContactSynced); err != nil {
			return nil, fmt.Errorf("reading pending membership sync: %w", err)
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating pending membership syncs: %w", err)
	}
	return pending, nil
}

// PendingMemberships reports unsent shared labels and the viewer's own favorite.
func (r *RecordLinkRepository) PendingMemberships(ctx context.Context, personID, viewerID uuid.UUID) (bool, bool, error) {
	var labels, favorite bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM sync_pending_memberships WHERE person_id=$1),
		       EXISTS (SELECT 1 FROM sync_pending_memberships m JOIN sync_accounts a ON a.id=m.sync_account_id
		               WHERE m.person_id=$1 AND a.owner_id=$2)`, personID, viewerID).Scan(&labels, &favorite)
	if err != nil {
		return false, false, fmt.Errorf("checking pending membership sync: %w", err)
	}
	return labels, favorite, nil
}

// SetBaseline stores an object only if the remote mapping and revision are unchanged.
// Callers must use the revision returned by Get or GetByRemoteID.
func (r *RecordLinkRepository) SetBaseline(ctx context.Context, linkID uuid.UUID, revision int64, baseline json.RawMessage) error {
	if len(baseline) == 0 {
		return errors.New("sync record baseline must be a JSON object")
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE sync_record_links SET baseline = $3, baseline_revision = baseline_revision + 1, updated_at = now()
		WHERE id = $1 AND baseline_revision = $2`, linkID, revision, baseline)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrBaselineConflict
	}
	return nil
}

func scanRecordLink(row pgx.Row) (*RecordLink, error) {
	var link RecordLink
	if err := row.Scan(&link.ID, &link.SyncAccountID, &link.PersonID, &link.RemoteID, &link.RemoteUpdatedAt, &link.NeedsTag, &link.Baseline, &link.BaselineRevision, &link.CreatedAt, &link.UpdatedAt); err != nil {
		return nil, err
	}
	return &link, nil
}
