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
)

// ErrLinkNotFound is returned when no remote mapping exists for a person on a
// given sync account.
var ErrLinkNotFound = errors.New("sync record link not found")

// ErrBaselineConflict means the link or baseline changed since it was read.
var ErrBaselineConflict = errors.New("sync record baseline changed")

// RecordLink maps one local Person to its remote record on one sync account,
// so the same Person can be linked to multiple accounts (even multiple
// accounts of the same provider) without colliding on a single shared field.
type RecordLink struct {
	ID               uuid.UUID
	SyncAccountID    uuid.UUID
	PersonID         uuid.UUID
	RemoteID         string
	RemoteUpdatedAt  *time.Time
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

// Get returns the remote mapping for a person on a specific sync account.
func (r *RecordLinkRepository) Get(ctx context.Context, syncAccountID, personID uuid.UUID) (*RecordLink, error) {
	const q = `
		SELECT id, sync_account_id, person_id, remote_id, remote_updated_at, baseline, baseline_revision, created_at, updated_at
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
		SELECT id, sync_account_id, person_id, remote_id, remote_updated_at, baseline, baseline_revision, created_at, updated_at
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
		INSERT INTO sync_record_links (sync_account_id, person_id, remote_id, remote_updated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (sync_account_id, person_id)
		DO UPDATE SET remote_id = EXCLUDED.remote_id, remote_updated_at = EXCLUDED.remote_updated_at,
			baseline = CASE WHEN sync_record_links.remote_id = EXCLUDED.remote_id THEN sync_record_links.baseline ELSE NULL END,
			baseline_revision = CASE WHEN sync_record_links.remote_id = EXCLUDED.remote_id THEN sync_record_links.baseline_revision ELSE sync_record_links.baseline_revision + 1 END,
			updated_at = now()
		RETURNING id, created_at, updated_at`
	return r.pool.QueryRow(ctx, q, link.SyncAccountID, link.PersonID, link.RemoteID, link.RemoteUpdatedAt).
		Scan(&link.ID, &link.CreatedAt, &link.UpdatedAt)
}

// Delete removes a mapping after its remote tombstone has been delivered.
func (r *RecordLinkRepository) Delete(ctx context.Context, syncAccountID, personID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM sync_record_links WHERE sync_account_id = $1 AND person_id = $2`, syncAccountID, personID); err != nil {
		return fmt.Errorf("deleting sync record link: %w", err)
	}
	return nil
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
	if err := row.Scan(&link.ID, &link.SyncAccountID, &link.PersonID, &link.RemoteID, &link.RemoteUpdatedAt, &link.Baseline, &link.BaselineRevision, &link.CreatedAt, &link.UpdatedAt); err != nil {
		return nil, err
	}
	return &link, nil
}
