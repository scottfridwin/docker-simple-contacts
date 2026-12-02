package person

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
)

type scanStub struct {
	values []any
	err    error
}

func (s scanStub) Scan(dest ...any) error {
	if s.err != nil {
		return s.err
	}
	for i, value := range s.values {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = value.(uuid.UUID)
		case *string:
			*d = value.(string)
		case *[]string:
			*d = value.([]string)
		case *[]contactsync.LabeledValue:
			*d = value.([]contactsync.LabeledValue)
		case *[]contactsync.Address:
			*d = value.([]contactsync.Address)
		case **contactsync.Organization:
			*d = value.(*contactsync.Organization)
		case **string:
			*d = value.(*string)
		case *map[string]any:
			*d = value.(map[string]any)
		case *bool:
			*d = value.(bool)
		case *int64:
			*d = value.(int64)
		case *int:
			*d = value.(int)
		case *time.Time:
			*d = value.(time.Time)
		case **time.Time:
			*d = value.(*time.Time)
		case **uuid.UUID:
			*d = value.(*uuid.UUID)
		}
	}
	return nil
}

type photoPoolStub struct {
	repositoryPool
	row     pgx.Row
	tag     pgconn.CommandTag
	execErr error
	query   string
	args    []any
}

type relationshipRowsStub struct {
	pgx.Rows
	records []scanStub
	index   int
	err     error
}

func (r *relationshipRowsStub) Next() bool {
	if r.index >= len(r.records) {
		return false
	}
	r.index++
	return true
}
func (r *relationshipRowsStub) Scan(dest ...any) error { return r.records[r.index-1].Scan(dest...) }
func (r *relationshipRowsStub) Err() error             { return r.err }
func (r *relationshipRowsStub) Close()                 {}

type relationshipTxStub struct {
	pgx.Tx
	rows         []pgx.Row
	queryRows    pgx.Rows
	queryResults []pgx.Rows
	queryErr     error
	execErrAt    int
	execCount    int
	committed    bool
	rolledBack   bool
}

func (tx *relationshipTxStub) QueryRow(context.Context, string, ...any) pgx.Row {
	row := tx.rows[0]
	tx.rows = tx.rows[1:]
	return row
}
func (tx *relationshipTxStub) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if len(tx.queryResults) > 0 {
		rows := tx.queryResults[0]
		tx.queryResults = tx.queryResults[1:]
		return rows, tx.queryErr
	}
	return tx.queryRows, tx.queryErr
}
func (tx *relationshipTxStub) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	tx.execCount++
	if tx.execCount == tx.execErrAt {
		return pgconn.CommandTag{}, errors.New("sync job write failed")
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func (tx *relationshipTxStub) Commit(context.Context) error { tx.committed = true; return nil }
func (tx *relationshipTxStub) Rollback(context.Context) error {
	tx.rolledBack = true
	return nil
}

type relationshipPoolStub struct {
	repositoryPool
	tx       *relationshipTxStub
	beginErr error
}

func (p *relationshipPoolStub) Begin(context.Context) (pgx.Tx, error) {
	return p.tx, p.beginErr
}

func relationshipPersonRow(id, owner uuid.UUID) scanStub {
	now := time.Now()
	return scanStub{values: []any{id, "First", []string{}, "Last", (*string)(nil), "First Last",
		(*string)(nil), (*string)(nil), (*string)(nil),
		[]contactsync.LabeledValue{}, []contactsync.LabeledValue{}, []contactsync.Address{},
		(*contactsync.Organization)(nil), (*string)(nil), map[string]any{}, false, []string{},
		(*string)(nil), (*string)(nil), now, now, (*time.Time)(nil), &owner, (*string)(nil)}}
}

func TestCrossOwnerRelationshipOutboxIsAtomic(t *testing.T) {
	personID, relatedID, ownerA, ownerB := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "job failure"}[fail], func(t *testing.T) {
			tx := &relationshipTxStub{
				rows: []pgx.Row{
					scanStub{values: []any{"Related"}},
					scanStub{values: []any{false}},
					scanStub{values: []any{0}},
					scanStub{values: []any{uuid.New(), time.Now()}},
				},
				queryRows: &relationshipRowsStub{records: []scanStub{
					relationshipPersonRow(personID, ownerA), relationshipPersonRow(relatedID, ownerB),
				}},
			}
			if fail {
				tx.execErrAt = 5
			}
			repo := &Repository{pool: &relationshipPoolStub{tx: tx}}
			view, err := repo.CreateRelationship(authn.WithUserID(context.Background(), ownerA), personID,
				RelationshipInput{Type: RelationSpouse, RelatedPersonID: &relatedID})
			if fail {
				if err == nil || tx.committed || !tx.rolledBack {
					t.Fatalf("failed outbox must roll back: view=%+v err=%v committed=%v", view, err, tx.committed)
				}
			} else if err != nil || view == nil || view.RelatedPersonName != "Related" || !tx.committed || tx.execCount != 5 {
				t.Fatalf("create = %+v, err=%v committed=%v writes=%d", view, err, tx.committed, tx.execCount)
			}
		})
	}
}

func TestCrossOwnerRelationshipRejectsUnavailableOrDuplicate(t *testing.T) {
	id, related := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name string
		rows []pgx.Row
		want error
	}{
		{"unavailable", []pgx.Row{scanStub{err: pgx.ErrNoRows}}, ErrRelatedPersonNotFound},
		{"duplicate", []pgx.Row{scanStub{values: []any{"Related"}}, scanStub{values: []any{true}}}, ErrRelationshipExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &relationshipTxStub{rows: tc.rows}
			repo := &Repository{pool: &relationshipPoolStub{tx: tx}}
			_, err := repo.CreateRelationship(context.Background(), id, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &related})
			if !errors.Is(err, tc.want) || tx.committed || !tx.rolledBack {
				t.Fatalf("error=%v committed=%v", err, tx.committed)
			}
		})
	}
}

func TestRenameRelationshipChangesAreAtomic(t *testing.T) {
	id, related, owner := uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct {
		name        string
		previous    string
		failWrite   int
		wantWrites  int
		wantFailure bool
	}{
		{"rename", "Former Name", 0, 2, false},
		{"non-name edit", "First Last", 0, 0, false},
		{"outbox failure", "Former Name", 2, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			personRow := relationshipPersonRow(id, owner)
			tx := &relationshipTxStub{
				rows: []pgx.Row{scanStub{values: []any{tc.previous, true}}, scanStub{values: personRow.values[:20]}},
				queryResults: []pgx.Rows{
					&relationshipRowsStub{records: []scanStub{{values: []any{related}}}},
					&relationshipRowsStub{records: []scanStub{relationshipPersonRow(related, owner)}},
				},
				execErrAt: tc.failWrite,
			}
			repo := &Repository{pool: &relationshipPoolStub{tx: tx}}
			_, err := repo.Update(authn.WithUserID(context.Background(), owner), id, &Person{})
			if (err != nil) != tc.wantFailure || tx.committed == tc.wantFailure || !tx.rolledBack || tx.execCount != tc.wantWrites {
				t.Fatalf("update err=%v committed=%v rolledBack=%v writes=%d", err, tx.committed, tx.rolledBack, tx.execCount)
			}
		})
	}
}

func TestDeleteRenamedRelationshipIsAtomic(t *testing.T) {
	id, related, owner := uuid.New(), uuid.New(), uuid.New()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "tombstone failure"}[fail], func(t *testing.T) {
			tx := &relationshipTxStub{
				rows: []pgx.Row{scanStub{values: []any{id, &related, false, true, "spouse", "Alex", "Tom",
					[]string{"Old Alex"}, []string{"Old Tom"}}}},
				queryResults: []pgx.Rows{
					&relationshipRowsStub{},
					&relationshipRowsStub{records: []scanStub{
						relationshipPersonRow(id, owner), relationshipPersonRow(related, owner),
					}},
				},
			}
			if fail {
				tx.execErrAt = 2
			}
			repo := &Repository{pool: &relationshipPoolStub{tx: tx}}
			err := repo.DeleteRelationship(authn.WithUserID(context.Background(), owner), id, uuid.New())
			if (err != nil) != fail || tx.committed == fail || !tx.rolledBack {
				t.Fatalf("delete err=%v committed=%v rolledBack=%v", err, tx.committed, tx.rolledBack)
			}
		})
	}
}

func TestReplaceRelationshipsRollsBackOnWriteFailure(t *testing.T) {
	id, related := uuid.New(), uuid.New()
	name := "Former Name"
	for _, failWrite := range []int{0, 1, 2} {
		tx := &relationshipTxStub{queryRows: &relationshipRowsStub{}, execErrAt: failWrite}
		repo := &Repository{pool: &relationshipPoolStub{tx: tx}}
		err := repo.ReplaceRelationships(context.Background(), id, []RelationshipInput{
			{Type: RelationSpouse, RelatedPersonID: &related, ProviderName: name},
		})
		if (err != nil) != (failWrite != 0) || tx.committed != (failWrite == 0) || !tx.rolledBack {
			t.Fatalf("failure at write %d: err=%v committed=%v rolledBack=%v", failWrite, err, tx.committed, tx.rolledBack)
		}
	}
}

func (p *photoPoolStub) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	p.query, p.args = query, args
	return p.row
}

func (p *photoPoolStub) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	p.query, p.args = query, args
	return p.tag, p.execErr
}

func TestPhotoRevisionReadAndErrors(t *testing.T) {
	pool := &photoPoolStub{row: scanStub{values: []any{true, "hash", int64(7)}}}
	repo := &Repository{pool: pool}
	id, owner := uuid.New(), uuid.New()
	has, hash, revision, err := repo.GetPhotoRevision(authn.WithUserID(context.Background(), owner), id)
	if err != nil || !has || hash != "hash" || revision != 7 {
		t.Fatalf("photo state = %v %q %d, err=%v", has, hash, revision, err)
	}
	if !strings.Contains(pool.query, "shared_with_user_id = $2") || len(pool.args) != 2 || pool.args[1] != owner {
		t.Fatalf("missing authorization scope: query=%q args=%v", pool.query, pool.args)
	}
	pool.row = scanStub{err: pgx.ErrNoRows}
	if _, _, _, err := repo.GetPhotoRevision(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing photo owner error = %v", err)
	}
	want := errors.New("database failure")
	pool.row = scanStub{err: want}
	if _, _, _, err := repo.GetPhotoRevision(context.Background(), id); !errors.Is(err, want) {
		t.Fatalf("database error = %v", err)
	}
}

func TestConditionalPhotoReplacementParametersAndErrors(t *testing.T) {
	pool := &photoPoolStub{tag: pgconn.NewCommandTag("UPDATE 1")}
	repo := &Repository{pool: pool}
	id, owner := uuid.New(), uuid.New()
	ctx := authn.WithUserID(context.Background(), owner)
	when := time.Now()
	if err := repo.ReplacePhotoIfRevision(ctx, id, 3, []byte("photo"), "image/png", "hash", when); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pool.query, "photo_revision = $2") || !strings.Contains(pool.query, "shared_with_user_id = $7") ||
		len(pool.args) != 7 || pool.args[1] != int64(3) || pool.args[3] != "image/png" || pool.args[4] != "hash" || pool.args[5] != when || pool.args[6] != owner {
		t.Fatalf("unexpected replacement query=%q args=%v", pool.query, pool.args)
	}
	if err := repo.ReplacePhotoIfRevision(context.Background(), id, 4, nil, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(pool.args) != 6 || pool.args[3] != nil || pool.args[4] != nil || pool.args[5] != nil {
		t.Fatalf("delete arguments = %v", pool.args)
	}
	want := errors.New("write failure")
	pool.execErr = want
	if err := repo.ReplacePhotoIfRevision(ctx, id, 3, nil, "", "", time.Time{}); !errors.Is(err, want) {
		t.Fatalf("write error = %v", err)
	}
	pool.execErr = nil
	pool.tag = pgconn.NewCommandTag("UPDATE 0")
	pool.row = scanStub{err: pgx.ErrNoRows}
	if err := repo.ReplacePhotoIfRevision(ctx, id, 3, nil, "", "", time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing or inaccessible person error = %v", err)
	}
}

func TestScanPersonNormalizesNilCollections(t *testing.T) {
	now := time.Now()
	p, err := scanPerson(scanStub{values: []any{
		uuid.New(), "First", []string(nil), "Last", (*string)(nil), "First Last",
		(*string)(nil), (*string)(nil), (*string)(nil),
		[]contactsync.LabeledValue(nil), []contactsync.LabeledValue(nil), []contactsync.Address(nil),
		(*contactsync.Organization)(nil), (*string)(nil), map[string]any(nil), false, []string(nil),
		(*string)(nil), (*string)(nil), now, now, (*time.Time)(nil),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.MiddleNames) != 0 || len(p.PhoneNumbers) != 0 || len(p.CustomFields) != 0 || len(p.Labels) != 0 {
		t.Fatalf("nil collections were not normalized: %+v", p)
	}
}

func TestScanPersonReturnsScanError(t *testing.T) {
	want := errors.New("scan failed")
	if _, err := scanPerson(scanStub{err: want}); !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}

}

func TestScanPersonPreservesValues(t *testing.T) {
	now := time.Now()
	nickname := "N"
	deleted := now.Add(time.Hour)
	p, err := scanPerson(scanStub{values: []any{
		uuid.New(), "First", []string{"M"}, "Last", (*string)(nil), "First M Last",
		&nickname, (*string)(nil), &nickname,
		[]contactsync.LabeledValue{{Value: "a@example.com"}}, []contactsync.LabeledValue{{Value: "555"}}, []contactsync.Address{{City: "Springfield"}},
		&contactsync.Organization{Name: "Acme"}, &nickname, map[string]any{"x": "y"}, true, []string{"Family"},
		(*string)(nil), (*string)(nil), now, now, &deleted,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.MiddleNames) != 1 || len(p.PhoneNumbers) != 1 || p.CustomFields["x"] != "y" || p.DeletedAt == nil || !p.IsFavorite || len(p.Labels) != 1 {
		t.Fatalf("values were not preserved: %+v", p)
	}
}

func TestScanPersonAccessible(t *testing.T) {
	now := time.Now()
	ownerID := uuid.New()
	ownerName := "Bob"
	p, err := scanPersonAccessible(scanStub{values: []any{
		uuid.New(), "First", []string(nil), "Last", (*string)(nil), "First Last",
		(*string)(nil), (*string)(nil), (*string)(nil),
		[]contactsync.LabeledValue(nil), []contactsync.LabeledValue(nil), []contactsync.Address(nil),
		(*contactsync.Organization)(nil), (*string)(nil), map[string]any(nil), false, []string(nil),
		(*string)(nil), (*string)(nil), now, now, (*time.Time)(nil),
		&ownerID, &ownerName,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if p.OwnerID == nil || *p.OwnerID != ownerID {
		t.Errorf("OwnerID = %v, want %v", p.OwnerID, ownerID)
	}
	if p.OwnerDisplayName == nil || *p.OwnerDisplayName != ownerName {
		t.Errorf("OwnerDisplayName = %v, want %v", p.OwnerDisplayName, ownerName)
	}
}

func TestScanPersonAccessibleReturnsScanError(t *testing.T) {
	want := errors.New("scan failed")
	if _, err := scanPersonAccessible(scanStub{err: want}); !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

// TestApplyOwnership guards the three branches: the current viewer owns the
// Person, the current viewer only has shared access, and there's no
// authenticated viewer at all (single-tenant/legacy mode).
func TestApplyOwnership(t *testing.T) {
	ownerID := uuid.New()
	otherID := uuid.New()
	name := "Bob"

	owned := &Person{OwnerID: &ownerID, OwnerDisplayName: &name}
	applyOwnership(owned, ownerID, true)
	if !owned.IsOwner || owned.OwnerDisplayName != nil {
		t.Errorf("owner case: IsOwner=%v OwnerDisplayName=%v", owned.IsOwner, owned.OwnerDisplayName)
	}

	shared := &Person{OwnerID: &otherID, OwnerDisplayName: &name}
	applyOwnership(shared, ownerID, true)
	if shared.IsOwner || shared.OwnerDisplayName == nil {
		t.Errorf("shared case: IsOwner=%v OwnerDisplayName=%v", shared.IsOwner, shared.OwnerDisplayName)
	}

	noViewer := &Person{OwnerID: &otherID, OwnerDisplayName: &name}
	applyOwnership(noViewer, uuid.Nil, false)
	if !noViewer.IsOwner || noViewer.OwnerDisplayName != nil {
		t.Errorf("no-viewer case: IsOwner=%v OwnerDisplayName=%v", noViewer.IsOwner, noViewer.OwnerDisplayName)
	}
}

func TestBuildOrderBy(t *testing.T) {
	cases := []struct {
		field string
		desc  bool
		want  string
	}{
		{"last_name", false, "last_name ASC, first_name ASC, id ASC"},
		{"last_name", true, "last_name DESC, first_name DESC, id ASC"},
		{"first_name", false, "first_name ASC, id ASC"},
		{"display_name", true, "display_name DESC, id ASC"},
		{"created_at", false, "created_at ASC, id ASC"},
		{"updated_at", true, "updated_at DESC, id ASC"},
		{"unknown_field", false, "last_name ASC, first_name ASC, id ASC"},
	}
	for _, tc := range cases {
		if got := buildOrderBy(tc.field, tc.desc); got != tc.want {
			t.Errorf("buildOrderBy(%q, %v) = %q, want %q", tc.field, tc.desc, got, tc.want)
		}
	}
}

func TestLiteralSearchPatternEscapesWildcards(t *testing.T) {
	if got, want := literalSearchPattern("  50%_off!  "), "%50!%!_off!!%"; got != want {
		t.Errorf("literalSearchPattern() = %q, want %q", got, want)
	}
}
