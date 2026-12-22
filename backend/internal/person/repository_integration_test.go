//go:build integration

package person

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
)

// These tests run only with `-tags=integration` and require TEST_DATABASE_URL
// pointing at a migrated PostgreSQL instance.
func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration tests")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestRepositoryCRUD(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	created, err := repo.Create(ctx, &Person{
		FirstName:    "Integration",
		MiddleNames:  []string{"Q"},
		LastName:     "Tester",
		DisplayName:  "Integration Q Tester",
		PhoneNumbers: []contactsync.LabeledValue{{Label: "mobile", Value: "+1-555-0100"}},
		CustomFields: map[string]any{"blood_type": "O+", "age": float64(30)},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	got, err := repo.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.FirstName != "Integration" || len(got.MiddleNames) != 1 {
		t.Errorf("unexpected record: %+v", got)
	}

	stale := *got
	got.LastName = "Updated"
	updated, err := repo.Update(ctx, created.ID, got)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.LastName != "Updated" {
		t.Errorf("LastName = %q", updated.LastName)
	}

	stale.LastName = "Stale"
	staleExpected := stale.UpdatedAt
	stale.ExpectedUpdatedAt = &staleExpected
	if _, err := repo.Update(ctx, created.ID, &stale); err == nil {
		t.Fatal("stale conditional update succeeded, want ConflictError")
	} else {
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("stale update error = %v, want ConflictError", err)
		}
		if conflict.Current == nil || conflict.Current.LastName != "Updated" {
			t.Fatalf("conflict current = %+v, want latest LastName Updated", conflict.Current)
		}
	}

	list, total, err := repo.List(ctx, ListParams{Page: 1, PageSize: 25, SortField: "display_name", SortDesc: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total < 1 || len(list) < 1 {
		t.Errorf("expected at least one record, got total=%d", total)
	}

	if err := repo.SoftDelete(ctx, created.ID); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if _, err := repo.GetByID(ctx, created.ID); err != ErrNotFound {
		t.Errorf("expected ErrNotFound after soft delete, got %v", err)
	}

	// Purge with a zero window should remove the just-deleted record.
	if _, err := repo.PurgeExpired(ctx, -time.Hour); err != nil {
		t.Fatalf("purge: %v", err)
	}
}

func TestBusinessContactPersistence(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	svc := NewService(NewRepository(pool))
	created, validation, err := svc.Create(ctx, CreateInput{
		Organization: &contactsync.Organization{Name: "Bob's Plumbing"},
		PhoneNumbers: []contactsync.LabeledValue{{Value: "555-0100"}},
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create business: validation=%v err=%v", validation, err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })
	got, err := svc.Get(ctx, created.ID)
	if err != nil || got.FirstName != "" || got.LastName != "" || got.DisplayName != "Bob's Plumbing" || got.Organization == nil || got.Organization.Name != "Bob's Plumbing" || len(got.PhoneNumbers) != 1 {
		t.Fatalf("stored business = %+v, err=%v", got, err)
	}
}

func TestNamePresentationPersistenceAndSearch(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createTestUser(t, ctx, pool, "presentation-"+uuid.NewString())
	ctx = authn.WithUserID(ctx, owner)
	svc := NewService(NewRepository(pool))
	override, annotation, suffix := "Johnny Alias", "Neighbor", "Jr."
	created, validation, err := svc.Create(ctx, CreateInput{FirstName: "John", LastName: "Doe", Suffix: &suffix, DisplayNameOverride: &override, Annotation: &annotation})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create: %v %v", validation, err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", created.ID) })
	got, err := svc.Get(ctx, created.ID)
	if err != nil || got.DisplayName != "Johnny Alias (Neighbor)" || got.DisplayNameOverride == nil || *got.DisplayNameOverride != override || got.Annotation == nil || *got.Annotation != annotation {
		t.Fatalf("get: %+v %v", got, err)
	}
	for _, params := range []ListParams{
		{FirstName: "ALIAS"}, {LastName: "johnny"}, {FirstName: "john", LastName: "alias"},
		{FirstName: "john", LastName: "doe"},
	} {
		params.Page, params.PageSize = 1, 25
		list, total, err := svc.List(ctx, params)
		if err != nil || total != 1 || len(list) != 1 || list[0].ID != created.ID {
			t.Fatalf("search %+v: %v %+v %v", params, total, list, err)
		}
	}
	got, validation, err = svc.Update(ctx, created.ID, UpdateInput{DisplayNameOverrideSet: true, AnnotationSet: true})
	if err != nil || validation.HasErrors() || got.DisplayName != "John Doe Jr." || got.DisplayNameOverride != nil || got.Annotation != nil {
		t.Fatalf("clear: %+v %v %v", got, validation, err)
	}
	got, err = svc.Get(ctx, created.ID)
	if err != nil || got.DisplayNameOverride != nil || got.Annotation != nil {
		t.Fatalf("get cleared: %+v %v", got, err)
	}
	list, total, err := svc.List(ctx, ListParams{Page: 1, PageSize: 25, LastName: "alias"})
	if err != nil || total != 0 || len(list) != 0 {
		t.Fatalf("search cleared: %d %+v %v", total, list, err)
	}
}

func TestPhotoRevisionProtectsConcurrentReplacementAndAuthorization(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	owner := createTestUser(t, ctx, pool, "photo-revision-owner")
	other := createTestUser(t, ctx, pool, "photo-revision-other")
	ownerCtx := authn.WithUserID(ctx, owner)
	otherCtx := authn.WithUserID(ctx, other)
	created, validation, err := NewService(repo).Create(ownerCtx, CreateInput{FirstName: "Photo", LastName: "Test"})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create person: %v %v", validation, err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })
	hasPhoto, _, revision, err := repo.GetPhotoRevision(ownerCtx, created.ID)
	if err != nil || hasPhoto {
		t.Fatalf("initial photo state = %v, %d, %v", hasPhoto, revision, err)
	}
	if err := repo.ReplacePhotoIfRevision(otherCtx, created.ID, revision, []byte("other"), "image/png", strings.Repeat("a", 64), time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unauthorized replacement = %v", err)
	}
	if err := repo.ReplacePhotoIfRevision(ownerCtx, created.ID, revision, []byte("first"), "image/png", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err = repo.GetPhotoRevision(ownerCtx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertPhoto(ownerCtx, created.ID, []byte("new"), "image/png", strings.Repeat("b", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	err = repo.ReplacePhotoIfRevision(ownerCtx, created.ID, revision, nil, "", "", time.Time{})
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale remote delete = %v, want conflict", err)
	}
	data, _, _, _, err := repo.GetPhoto(ownerCtx, created.ID)
	if err != nil || string(data) != "new" {
		t.Fatalf("photo after conflict = %q, err=%v", data, err)
	}
	_, _, revision, err = repo.GetPhotoRevision(ownerCtx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplacePhotoIfRevision(ownerCtx, created.ID, revision, nil, "", "", time.Time{}); err != nil {
		t.Fatalf("remote delete: %v", err)
	}
	data, _, _, _, err = repo.GetPhoto(ownerCtx, created.ID)
	if err != nil || len(data) != 0 {
		t.Fatalf("photo after delete = %q, err=%v", data, err)
	}
	var email string
	if err := pool.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", other).Scan(&email); err != nil {
		t.Fatal(err)
	}
	_, validation, err = NewService(repo).CreateShare(ownerCtx, created.ID, email)
	if err != nil || validation.HasErrors() {
		t.Fatalf("share person: %v %v", validation, err)
	}
	_, _, revision, err = repo.GetPhotoRevision(otherCtx, created.ID)
	if err != nil {
		t.Fatalf("shared photo state: %v", err)
	}
	if err := repo.ReplacePhotoIfRevision(otherCtx, created.ID, revision, []byte("shared"), "image/png", strings.Repeat("c", 64), time.Now()); err != nil {
		t.Fatalf("shared photo replacement: %v", err)
	}
	data, _, _, _, err = repo.GetPhoto(ownerCtx, created.ID)
	if err != nil || string(data) != "shared" {
		t.Fatalf("owner photo after shared replacement = %q, err=%v", data, err)
	}
}

// TestRepositoryDeletedRecordsAreOwnerScoped guards against cross-tenant
// access to the recycle bin: one user's soft-deleted contacts must not be
// listable, restorable, or permanently-deletable by another user.
func TestRepositoryDeletedRecordsAreOwnerScoped(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	ownerA := createTestUser(t, ctx, pool, "owner-a")
	ownerB := createTestUser(t, ctx, pool, "owner-b")
	ctxA := authn.WithUserID(ctx, ownerA)
	ctxB := authn.WithUserID(ctx, ownerB)

	created, err := repo.Create(ctxA, &Person{FirstName: "Owner", LastName: "A", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	if err := repo.SoftDelete(ctxA, created.ID); err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	// Owner B must not see owner A's deleted contact in the recycle bin.
	deletedForB, _, err := repo.ListDeleted(ctxB, ListParams{Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("list deleted (owner B): %v", err)
	}
	for _, p := range deletedForB {
		if p.ID == created.ID {
			t.Fatal("owner B can see owner A's deleted contact")
		}
	}

	// Owner A must see it.
	deletedForA, _, err := repo.ListDeleted(ctxA, ListParams{Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("list deleted (owner A): %v", err)
	}
	found := false
	for _, p := range deletedForA {
		if p.ID == created.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("owner A cannot see their own deleted contact")
	}

	// Owner B must not be able to restore or hard-delete owner A's contact.
	if err := repo.Restore(ctxB, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner B restore = %v, want ErrNotFound", err)
	}
	if err := repo.HardDelete(ctxB, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner B hard delete = %v, want ErrNotFound", err)
	}

	// Owner A can restore and then hard-delete their own contact.
	if err := repo.Restore(ctxA, created.ID); err != nil {
		t.Fatalf("owner A restore: %v", err)
	}
	if err := repo.SoftDelete(ctxA, created.ID); err != nil {
		t.Fatalf("re-soft-delete: %v", err)
	}
	if err := repo.HardDelete(ctxA, created.ID); err != nil {
		t.Fatalf("owner A hard delete: %v", err)
	}
}

func createTestUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, subject string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `INSERT INTO users (subject, email, display_name) VALUES ($1, $1 || '@example.com', $1) RETURNING id`, subject).Scan(&id)
	if err != nil {
		t.Fatalf("creating test user %q: %v", subject, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM sync_jobs WHERE owner_id = $1", id)
		_, _ = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", id)
	})
	return id
}

func TestExportContactsIncludesAllAccessibleContactsAndRelationships(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	suffix := uuid.NewString()
	owner := createTestUser(t, ctx, pool, "export-owner-"+suffix)
	viewerSubject := "export-viewer-" + suffix
	viewer := createTestUser(t, ctx, pool, viewerSubject)
	ownerCtx := authn.WithUserID(ctx, owner)
	viewerCtx := authn.WithUserID(ctx, viewer)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM persons WHERE owner_id = ANY($1::uuid[])", []uuid.UUID{owner, viewer})
	})
	var linkedID uuid.UUID
	for i := 0; i < 105; i++ {
		p, err := repo.Create(viewerCtx, &Person{FirstName: fmt.Sprintf("Contact %03d", i), DisplayName: fmt.Sprintf("Contact %03d", i), CustomFields: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			linkedID = p.ID
		}
	}
	shared, err := repo.Create(ownerCtx, &Person{FirstName: "Shared", DisplayName: "Shared", IsFavorite: true, CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	private, err := repo.Create(ownerCtx, &Person{FirstName: "Private", DisplayName: "Private", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := repo.Create(viewerCtx, &Person{FirstName: "Deleted", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SoftDelete(viewerCtx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateShare(ownerCtx, shared.ID, viewerSubject+"@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRelationship(ownerCtx, shared.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &private.ID}); err != nil {
		t.Fatal(err)
	}
	name := "Free text"
	if _, err := repo.CreateRelationship(ownerCtx, shared.ID, RelationshipInput{Type: RelationParent, RelatedPersonName: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRelationship(viewerCtx, shared.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &linkedID}); err != nil {
		t.Fatal(err)
	}

	contacts, err := repo.ExportContacts(viewerCtx)
	if err != nil {
		t.Fatal(err)
	}
	if len(contacts) != 106 {
		t.Fatalf("exported %d contacts, want 106", len(contacts))
	}
	var foundShared, foundReverse bool
	for _, c := range contacts {
		if c.Person.ID == deleted.ID || c.Person.ID == private.ID {
			t.Fatalf("inaccessible or deleted contact exported: %s", c.Person.ID)
		}
		if c.Person.ID == shared.ID {
			foundShared = true
			if c.Person.IsOwner || c.Person.IsFavorite {
				t.Fatalf("shared viewer status = %+v", c.Person)
			}
			if len(c.Relationships) != 2 {
				t.Fatalf("shared relationships = %+v", c.Relationships)
			}
			var freeText, linked bool
			for _, rel := range c.Relationships {
				freeText = freeText || (rel.RelatedPersonName == name && rel.Type == RelationParent && rel.RelatedPersonID == nil)
				linked = linked || (rel.RelatedPersonID != nil && *rel.RelatedPersonID == linkedID && rel.Type == RelationParent)
			}
			if !freeText || !linked {
				t.Fatalf("shared relationships = %+v", c.Relationships)
			}
		}
		if c.Person.ID == linkedID {
			foundReverse = len(c.Relationships) == 1 && c.Relationships[0].Type == RelationChild &&
				c.Relationships[0].RelatedPersonID != nil && *c.Relationships[0].RelatedPersonID == shared.ID
		}
	}
	if !foundShared {
		t.Fatal("shared contact missing")
	}
	if !foundReverse {
		t.Fatal("reverse linked relationship missing")
	}
}

type rejectingSyncNotifier struct {
	delegate *contactsync.Service
	err      error
}

func (n rejectingSyncNotifier) RecordChanged(ctx context.Context, change contactsync.PersonChange) error {
	if err := n.delegate.RecordChanged(ctx, change); err != nil {
		return err
	}
	return n.err
}

func TestContactMutationsRollbackWhenSyncEnqueueFails(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createTestUser(t, ctx, pool, "atomic-sync-"+uuid.NewString())
	ctx = authn.WithUserID(ctx, owner)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM sync_jobs WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(context.Background(), `DELETE FROM persons WHERE owner_id = $1`, owner)
	})
	queue := contactsync.NewService(contactsync.NewJobRepository(pool))
	repo := NewRepository(pool)
	normal := NewService(repo, queue)
	boom := errors.New("injected enqueue failure")
	reject := NewService(repo, rejectingSyncNotifier{delegate: queue, err: boom})

	if _, _, err := reject.Create(ctx, CreateInput{FirstName: "RolledBack"}); !errors.Is(err, boom) {
		t.Fatalf("create error = %v, want enqueue error", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM persons WHERE owner_id=$1`, owner).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed create persisted %d people, err=%v", count, err)
	}
	created, validation, err := normal.Create(ctx, CreateInput{FirstName: "Original"})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create: validation=%v err=%v", validation, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM sync_record_links WHERE person_id=$1`, created.ID)
	})

	newName := "Changed"
	if _, _, err := reject.Update(ctx, created.ID, UpdateInput{FirstName: &newName, FirstNameSet: true}); !errors.Is(err, boom) {
		t.Fatalf("update error = %v, want enqueue error", err)
	}
	current, err := normal.Get(ctx, created.ID)
	if err != nil || current.FirstName != "Original" {
		t.Fatalf("failed update persisted: person=%+v err=%v", current, err)
	}
	if err := reject.Delete(ctx, created.ID); !errors.Is(err, boom) {
		t.Fatalf("delete error = %v, want enqueue error", err)
	}
	if _, err := normal.Get(ctx, created.ID); err != nil {
		t.Fatalf("failed delete persisted: %v", err)
	}
	if err := normal.Delete(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if err := reject.Restore(ctx, created.ID); !errors.Is(err, boom) {
		t.Fatalf("restore error = %v, want enqueue error", err)
	}
	if err := reject.HardDelete(ctx, created.ID); !errors.Is(err, boom) {
		t.Fatalf("hard delete error = %v, want enqueue error", err)
	}
	if _, err := repo.GetDeletedByID(ctx, created.ID); err != nil {
		t.Fatalf("failed restore or hard delete persisted: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE persons SET deleted_at=now()-interval '2 days' WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := reject.PurgeExpired(ctx, 24*time.Hour); !errors.Is(err, boom) {
		t.Fatalf("purge error = %v, want enqueue error", err)
	}
	if _, err := repo.GetDeletedByID(ctx, created.ID); err != nil {
		t.Fatalf("failed purge persisted: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sync_jobs WHERE owner_id=$1`, owner).Scan(&count); err != nil || count != 2 {
		t.Fatalf("queue after rolled-back changes = %d, want 2, err=%v", count, err)
	}
}

// TestRepositoryRelationships exercises the real UNION-based
// forward/reverse query, the unique-linked-relationship constraint, cascade
// deletion when the related person is hard-deleted, and cross-owner
// isolation against a real Postgres instance (the in-memory fakes used by
// unit tests can't catch SQL-level bugs).
func TestRepositoryRelationships(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	owner := createTestUser(t, ctx, pool, "rel-owner")
	other := createTestUser(t, ctx, pool, "rel-other")
	ownerCtx := authn.WithUserID(ctx, owner)
	otherCtx := authn.WithUserID(ctx, other)

	a, err := repo.Create(ownerCtx, &Person{FirstName: "A", LastName: "Parent", DisplayName: "A Parent", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := repo.Create(ownerCtx, &Person{FirstName: "B", LastName: "Child", DisplayName: "B Child", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id IN ($1, $2)", a.ID, b.ID)
	})

	view, err := repo.CreateRelationship(ownerCtx, a.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID})
	if err != nil {
		t.Fatalf("CreateRelationship: %v", err)
	}
	if view.Type != RelationParent || view.RelatedPersonName != "B Child" {
		t.Fatalf("unexpected view: %+v", view)
	}

	// Duplicate linked relationship of the same type is rejected.
	if _, err := repo.CreateRelationship(ownerCtx, a.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID}); !errors.Is(err, ErrRelationshipExists) {
		t.Fatalf("expected ErrRelationshipExists, got %v", err)
	}

	// B's list shows the computed inverse via the real UNION query.
	bViews, err := repo.ListRelationships(ownerCtx, b.ID)
	if err != nil {
		t.Fatalf("ListRelationships(B): %v", err)
	}
	if len(bViews) != 1 || bViews[0].Type != RelationChild || bViews[0].RelatedPersonName != "A Parent" {
		t.Fatalf("B's relationships = %+v", bViews)
	}

	// ListIncomingRelationships(B) returns the same computed-inverse row (used
	// by the Google sync adapter to dedupe symmetric relationships), but A's
	// own copy is empty since A owns the row rather than receiving it.
	bIncoming, err := repo.ListIncomingRelationships(ownerCtx, b.ID)
	if err != nil {
		t.Fatalf("ListIncomingRelationships(B): %v", err)
	}
	if len(bIncoming) != 1 || bIncoming[0].Type != RelationChild || bIncoming[0].RelatedPersonID == nil || *bIncoming[0].RelatedPersonID != a.ID {
		t.Fatalf("B's incoming relationships = %+v", bIncoming)
	}
	aIncoming, err := repo.ListIncomingRelationships(ownerCtx, a.ID)
	if err != nil {
		t.Fatalf("ListIncomingRelationships(A): %v", err)
	}
	if len(aIncoming) != 0 {
		t.Fatalf("expected no incoming relationships for A (it owns the row), got %+v", aIncoming)
	}

	// A different owner must not see this relationship at all.
	otherViews, err := repo.ListRelationships(otherCtx, a.ID)
	if err != nil {
		t.Fatalf("ListRelationships (other owner): %v", err)
	}
	if len(otherViews) != 0 {
		t.Fatalf("expected no relationships visible to a different owner, got %+v", otherViews)
	}

	// Hard-deleting the related person cascades and removes the relationship.
	if err := repo.SoftDelete(ownerCtx, b.ID); err != nil {
		t.Fatalf("soft delete B: %v", err)
	}
	if err := repo.HardDelete(ownerCtx, b.ID); err != nil {
		t.Fatalf("hard delete B: %v", err)
	}
	aViews, err := repo.ListRelationships(ownerCtx, a.ID)
	if err != nil {
		t.Fatalf("ListRelationships(A) after related person hard-deleted: %v", err)
	}
	if len(aViews) != 0 {
		t.Fatalf("expected relationship to cascade-delete with the related person, got %+v", aViews)
	}
}

func TestCrossOwnerRelationships(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	ownerA := createTestUser(t, ctx, pool, "cross-rel-a")
	ownerB := createTestUser(t, ctx, pool, "cross-rel-b")
	other := createTestUser(t, ctx, pool, "cross-rel-other")
	ctxA := authn.WithUserID(ctx, ownerA)
	ctxB := authn.WithUserID(ctx, ownerB)
	ctxOther := authn.WithUserID(ctx, other)
	a, err := repo.Create(ctxA, &Person{FirstName: "A", DisplayName: "A", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.Create(ctxB, &Person{FirstName: "B", DisplayName: "B", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id IN ($1, $2)", a.ID, b.ID) })

	input := RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID}
	if _, err := repo.CreateRelationship(ctxA, a.ID, input); !errors.Is(err, ErrRelatedPersonNotFound) {
		t.Fatalf("unshared target: %v", err)
	}
	shareA, err := repo.CreateShare(ctxA, a.ID, "cross-rel-b@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRelationship(ctxA, a.ID, input); !errors.Is(err, ErrRelatedPersonNotFound) {
		t.Fatalf("one-way share: %v", err)
	}
	if _, err := repo.CreateShare(ctxB, b.ID, "cross-rel-a@example.com"); err != nil {
		t.Fatal(err)
	}
	svc := NewService(repo)
	rel, validation, err := svc.CreateRelationship(ctxB, a.ID, input)
	if err != nil || validation.HasErrors() || rel.RelatedPersonName != "B" {
		t.Fatalf("create relationship: %+v, %v", rel, err)
	}
	assertJobs := func(want int) {
		t.Helper()
		var count int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM sync_jobs
			WHERE (person_id = $1 AND owner_id = $2) OR (person_id = $3 AND owner_id = $4)`,
			a.ID, ownerA, b.ID, ownerB).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("owner-scoped sync jobs = %d, want %d: %v", count, want, err)
		}
	}
	assertJobs(4)
	for _, tc := range []struct {
		ctx  context.Context
		id   uuid.UUID
		want RelationType
	}{{ctxA, a.ID, RelationParent}, {ctxB, b.ID, RelationChild}} {
		views, err := repo.ListRelationships(tc.ctx, tc.id)
		if err != nil || len(views) != 1 || views[0].Type != tc.want || !views[0].CrossOwner {
			t.Fatalf("relationships for %s: %+v, %v", tc.id, views, err)
		}
	}
	if views, err := repo.ListRelationships(ctxOther, a.ID); err != nil || len(views) != 0 {
		t.Fatalf("unrelated account sees relationships: %+v, %v", views, err)
	}
	if _, err := repo.CreateRelationship(ctxB, b.ID, RelationshipInput{Type: RelationChild, RelatedPersonID: &a.ID}); !errors.Is(err, ErrRelationshipExists) {
		t.Fatalf("reverse duplicate: %v", err)
	}
	if err := repo.DeleteRelationship(ctxOther, a.ID, rel.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unauthorized delete: %v", err)
	}
	if err := repo.ReplaceRelationships(ctxA, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	if views, err := repo.ListRelationships(ctxA, a.ID); err != nil || len(views) != 1 {
		t.Fatalf("provider replacement removed cross-owner link: %+v, %v", views, err)
	}
	if err := repo.DeleteShare(ctxA, a.ID, shareA.ID); err != nil {
		t.Fatal(err)
	}
	assertJobs(6)
	if views, err := repo.ListRelationships(ctxA, a.ID); err != nil || len(views) != 1 {
		t.Fatalf("owner should still see a relationship to a contact they can access: %+v, %v", views, err)
	}
	if views, err := repo.ListRelationships(ctxB, b.ID); err != nil || len(views) != 0 {
		t.Fatalf("recipient still sees a relationship after losing access to its other contact: %+v, %v", views, err)
	}
	if _, err := repo.CreateShare(ctxA, a.ID, "cross-rel-b@example.com"); err != nil {
		t.Fatal(err)
	}
	assertJobs(8)
	if views, err := repo.ListRelationships(ctxB, b.ID); err != nil || len(views) != 1 {
		t.Fatalf("relationship not restored after re-share: %+v, %v", views, err)
	}
	if err := repo.DeleteShareByRecipient(ctxB, a.ID); err != nil {
		t.Fatal(err)
	}
	assertJobs(10)
	if views, err := repo.ListRelationships(ctxB, b.ID); err != nil || len(views) != 0 {
		t.Fatalf("relationship visible after recipient leaves: %+v, %v", views, err)
	}
	if _, err := repo.CreateShare(ctxA, a.ID, "cross-rel-b@example.com"); err != nil {
		t.Fatal(err)
	}
	assertJobs(12)
	if err := repo.DeleteRelationship(ctxB, b.ID, rel.ID); err != nil {
		t.Fatalf("delete from reverse side: %v", err)
	}
	assertJobs(14)
	if views, err := repo.ListRelationships(ctxA, a.ID); err != nil || len(views) != 0 {
		t.Fatalf("relationship remains after reverse delete: %+v, %v", views, err)
	}
}

func TestSharedRecipientCanManageRelationshipsBetweenAccessibleContacts(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	ownerA := createTestUser(t, ctx, pool, "shared-rel-owner-a")
	ownerB := createTestUser(t, ctx, pool, "shared-rel-owner-b")
	recipient := createTestUser(t, ctx, pool, "shared-rel-recipient")
	stranger := createTestUser(t, ctx, pool, "shared-rel-stranger")
	ctxA := authn.WithUserID(ctx, ownerA)
	ctxB := authn.WithUserID(ctx, ownerB)
	ctxRecipient := authn.WithUserID(ctx, recipient)
	ctxStranger := authn.WithUserID(ctx, stranger)

	a, err := repo.Create(ctxA, &Person{FirstName: "Shared", LastName: "A", DisplayName: "Shared A", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	private, err := repo.Create(ctxA, &Person{FirstName: "Private", LastName: "A", DisplayName: "Private A", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.Create(ctxB, &Person{FirstName: "Shared", LastName: "B", DisplayName: "Shared B", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = ANY($1::uuid[])", []uuid.UUID{a.ID, private.ID, b.ID})
	})

	if _, err := repo.CreateShare(ctxA, a.ID, "shared-rel-recipient@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateShare(ctxB, b.ID, "shared-rel-recipient@example.com"); err != nil {
		t.Fatal(err)
	}
	svc := NewService(repo)

	// A shared recipient sees linked relationships only when both contacts
	// are accessible to them.
	if _, validation, err := svc.CreateRelationship(ctxA, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &private.ID}); err != nil || validation.HasErrors() {
		t.Fatalf("create private relationship: %v, %v", validation, err)
	}
	views, err := svc.ListRelationships(ctxRecipient, a.ID)
	if err != nil || len(views) != 0 {
		t.Fatalf("recipient sees a relationship to an inaccessible contact: %+v, %v", views, err)
	}

	rel, validation, err := svc.CreateRelationship(ctxRecipient, a.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID})
	if err != nil || validation.HasErrors() || rel.RelatedPersonName != "Shared B" {
		t.Fatalf("recipient create relationship: %+v, %v, %v", rel, validation, err)
	}
	views, err = svc.ListRelationships(ctxRecipient, a.ID)
	if err != nil || len(views) != 1 || views[0].ID != rel.ID || views[0].Type != RelationParent {
		t.Fatalf("recipient's relationship view: %+v, %v", views, err)
	}
	views, err = svc.ListRelationships(ctxRecipient, b.ID)
	if err != nil || len(views) != 1 || views[0].ID != rel.ID || views[0].Type != RelationChild {
		t.Fatalf("recipient's reverse relationship view: %+v, %v", views, err)
	}
	if err := repo.SoftDelete(ctxB, b.ID); err != nil {
		t.Fatal(err)
	}
	if views, err := svc.ListRelationships(ctxRecipient, a.ID); err != nil || len(views) != 0 {
		t.Fatalf("recipient sees relationship to a deleted contact: %+v, %v", views, err)
	}
	if err := repo.Restore(ctxB, b.ID); err != nil {
		t.Fatal(err)
	}
	if views, err := svc.ListRelationships(ctxRecipient, a.ID); err != nil || len(views) != 1 {
		t.Fatalf("relationship not visible after restoring its target: %+v, %v", views, err)
	}

	// Neither owner nor an unrelated account can see a link to a contact
	// outside their own access, and unrelated accounts cannot create or
	// remove relationships on shared records.
	views, err = svc.ListRelationships(ctxA, a.ID)
	if err != nil || len(views) != 1 || views[0].RelatedPersonID == nil || *views[0].RelatedPersonID != private.ID {
		t.Fatalf("owner's relationship view: %+v, %v", views, err)
	}
	if _, validation, err := svc.CreateRelationship(ctxStranger, a.ID, RelationshipInput{Type: RelationSibling, RelatedPersonID: &b.ID}); !errors.Is(err, ErrNotFound) || validation.HasErrors() {
		t.Fatalf("stranger created a relationship: %v, %v", validation, err)
	}
	if err := svc.DeleteRelationship(ctxStranger, a.ID, rel.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger deleted a relationship: %v", err)
	}
	if err := svc.DeleteRelationship(ctxRecipient, b.ID, rel.ID); err != nil {
		t.Fatalf("recipient delete from reverse side: %v", err)
	}
	if views, err := svc.ListRelationships(ctxRecipient, a.ID); err != nil || len(views) != 0 {
		t.Fatalf("relationship remains after recipient deletes it: %+v, %v", views, err)
	}
	if err := repo.SoftDelete(ctxRecipient, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient deleted a shared contact: %v", err)
	}
}

func TestCreateShareQueuesSyncWithoutRelationships(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	owner := createTestUser(t, context.Background(), pool, "share-sync-owner-"+uuid.NewString())
	recipient := createTestUser(t, context.Background(), pool, "share-sync-recipient-"+uuid.NewString())
	ownerCtx := authn.WithUserID(ctx, owner)
	contact, err := repo.Create(ownerCtx, &Person{
		FirstName: "Shared", LastName: "Contact", DisplayName: "Shared Contact",
		CustomFields: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM persons WHERE id=$1`, contact.ID) })

	var email string
	if err := pool.QueryRow(ctx, `SELECT email FROM users WHERE id=$1`, recipient).Scan(&email); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sync_jobs WHERE owner_id=$1 AND person_id=$2`, owner, contact.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateShare(ownerCtx, contact.ID, email); err != nil {
		t.Fatalf("creating share: %v", err)
	}

	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sync_jobs WHERE owner_id=$1 AND person_id=$2`, owner, contact.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("share created %d jobs, want exactly one new job", after-before)
	}
	var kind, status, displayName string
	if err := pool.QueryRow(ctx, `
		SELECT kind, status, snapshot->>'display_name'
		FROM sync_jobs WHERE owner_id=$1 AND person_id=$2
		ORDER BY created_at DESC LIMIT 1`, owner, contact.ID).Scan(&kind, &status, &displayName); err != nil {
		t.Fatalf("loading share sync job: %v", err)
	}
	if kind != string(contactsync.ChangeKindUpdated) || status != string(contactsync.JobStatusPending) || displayName != contact.DisplayName {
		t.Fatalf("share sync job = kind %q status %q display name %q", kind, status, displayName)
	}
}

func TestConflictingUpdateWithSingleConnection(t *testing.T) {
	base := newTestPool(t)
	config := base.Config().Copy()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repo := NewRepository(pool)
	created, err := repo.Create(ctx, &Person{FirstName: "Single", DisplayName: "Single", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM persons WHERE id=$1`, created.ID) }()
	stale := *created
	expected := created.UpdatedAt
	stale.ExpectedUpdatedAt = &expected
	created.FirstName = "Updated"
	if _, err := repo.Update(ctx, created.ID, created); err != nil {
		t.Fatal(err)
	}
	_, err = repo.Update(ctx, created.ID, &stale)
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Current == nil || conflict.Current.FirstName != "Updated" {
		t.Fatalf("single-connection conflict = %v", err)
	}
}

func TestRelationshipReconcileWaitsForConcurrentRename(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	owner := createTestUser(t, context.Background(), pool, "rename-lock-owner-"+uuid.NewString())
	ownerCtx := authn.WithUserID(ctx, owner)
	a, err := repo.Create(ownerCtx, &Person{FirstName: "Alex", DisplayName: "Alex", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.Create(ownerCtx, &Person{FirstName: "Tom", DisplayName: "Tom", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM persons WHERE id IN ($1, $2)", a.ID, b.ID) })
	rel, err := repo.CreateRelationship(ownerCtx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &b.ID})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM persons WHERE id = $1 FOR UPDATE`, b.ID); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	oldName := "Tom"
	go func() {
		result <- repo.ReplaceRelationships(ownerCtx, a.ID, []RelationshipInput{{
			Type: RelationSpouse, RelatedPersonName: &oldName, ProviderName: oldName,
		}})
	}()
	select {
	case err := <-result:
		t.Fatalf("reconciliation did not wait for rename: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `UPDATE persons SET first_name='Thomas', display_name='Thomas' WHERE id=$1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO relationship_name_history (relationship_id, person_id, name) VALUES ($1, $2, $3)`, rel.ID, b.ID, oldName); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("reconcile after rename: %v", err)
	}
	views, err := repo.ListRelationships(ownerCtx, a.ID)
	if err != nil || len(views) != 1 || views[0].ID != rel.ID || views[0].RelatedPersonName != "Thomas" {
		t.Fatalf("relationship after concurrent rename: %+v %v", views, err)
	}
}

// TestRepositoryRelationshipCap guards the unbounded-growth fix: once a
// Person has MaxRelationshipsPerPerson relationships recorded from its own
// perspective, one more must be rejected.
func TestRepositoryRelationshipCap(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	a, err := repo.Create(ctx, &Person{FirstName: "Cap", LastName: "Owner", DisplayName: "Cap Owner", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DELETE FROM sync_jobs WHERE person_id = $1", a.ID); err != nil {
			t.Errorf("cleaning relationship jobs: %v", err)
		}
		_, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", a.ID)
	})

	for i := 0; i < MaxRelationshipsPerPerson; i++ {
		name := fmt.Sprintf("Friend %d", i)
		if _, err := repo.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSibling, RelatedPersonName: &name}); err != nil {
			t.Fatalf("CreateRelationship #%d: %v", i, err)
		}
	}
	overflow := "One Too Many"
	if _, err := repo.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSibling, RelatedPersonName: &overflow}); !errors.Is(err, ErrTooManyRelationships) {
		t.Fatalf("relationship past the cap = %v, want ErrTooManyRelationships", err)
	}
}

func TestSharedFavoritesArePerViewer(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)
	svc := NewService(repo)
	owner := createTestUser(t, ctx, pool, "favorites-owner")
	recipient := createTestUser(t, ctx, pool, "favorites-recipient")
	other := createTestUser(t, ctx, pool, "favorites-other")
	ownerCtx := authn.WithUserID(ctx, owner)
	recipientCtx := authn.WithUserID(ctx, recipient)
	otherCtx := authn.WithUserID(ctx, other)
	created, validation, err := svc.Create(ownerCtx, CreateInput{FirstName: "Shared", IsFavorite: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create: %v %v", validation, err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })
	share, err := repo.CreateShare(ownerCtx, created.ID, "favorites-recipient@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateShare(ownerCtx, created.ID, "favorites-other@example.com"); err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, want bool) {
		t.Helper()
		p, err := svc.Get(ctx, created.ID)
		if err != nil || p.IsFavorite != want {
			t.Fatalf("get favorite = %+v, err=%v, want %v", p, err, want)
		}
		rows, total, err := svc.List(ctx, ListParams{Page: 1, PageSize: 25, Favorite: &want})
		if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != created.ID || rows[0].IsFavorite != want {
			t.Fatalf("favorite filter %v: rows=%+v total=%d err=%v", want, rows, total, err)
		}
	}
	check(ownerCtx, true)
	check(recipientCtx, false)
	check(otherCtx, false)
	notes := "shared edit"
	updated, validation, err := svc.Update(recipientCtx, created.ID, UpdateInput{Notes: &notes, NotesSet: true})
	if err != nil || validation.HasErrors() || updated.IsFavorite {
		t.Fatalf("recipient edit: %+v %v %v", updated, validation, err)
	}
	check(ownerCtx, true)
	check(recipientCtx, false)
	favorite := true
	updated, validation, err = svc.Update(recipientCtx, created.ID, UpdateInput{IsFavorite: &favorite, IsFavoriteSet: true})
	if err != nil || validation.HasErrors() || !updated.IsFavorite {
		t.Fatalf("recipient favorite: %+v %v %v", updated, validation, err)
	}
	check(ownerCtx, true)
	check(recipientCtx, true)
	check(otherCtx, false)
	favorite = false
	updated, validation, err = svc.Update(ownerCtx, created.ID, UpdateInput{IsFavorite: &favorite, IsFavoriteSet: true})
	if err != nil || validation.HasErrors() || updated.IsFavorite {
		t.Fatalf("owner unfavorite: %+v %v %v", updated, validation, err)
	}
	check(ownerCtx, false)
	check(recipientCtx, true)
	check(otherCtx, false)
	notes = "second shared edit"
	updated, validation, err = svc.Update(recipientCtx, created.ID, UpdateInput{Notes: &notes, NotesSet: true})
	if err != nil || validation.HasErrors() || !updated.IsFavorite {
		t.Fatalf("recipient edit: %+v %v %v", updated, validation, err)
	}
	check(ownerCtx, false)
	check(recipientCtx, true)
	if err := repo.DeleteShare(ownerCtx, created.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateShare(ownerCtx, created.ID, "favorites-recipient@example.com"); err != nil {
		t.Fatal(err)
	}
	check(recipientCtx, false)
}

// TestRepositorySharing is the security-critical guard for cross-account
// contact sharing: a share grants exactly the recipient view+edit access to
// the base Person record, an unrelated third account must never see it, and
// deletion/relationship-management/re-sharing stay owner-only even for the
// recipient. Run against a real Postgres instance since access control bugs
// here would be a real data-exposure vulnerability the in-memory unit-test
// fakes can't catch.
func TestRepositorySharing(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	owner := createTestUser(t, ctx, pool, "share-owner")
	recipient := createTestUser(t, ctx, pool, "share-recipient")
	stranger := createTestUser(t, ctx, pool, "share-stranger")
	ownerCtx := authn.WithUserID(ctx, owner)
	recipientCtx := authn.WithUserID(ctx, recipient)
	strangerCtx := authn.WithUserID(ctx, stranger)

	created, err := repo.Create(ownerCtx, &Person{FirstName: "Shared", LastName: "Contact", DisplayName: "Shared Contact", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	// Sharing with yourself, a nonexistent email, or the same recipient
	// twice must all be rejected.
	if _, err := repo.CreateShare(ownerCtx, created.ID, "share-owner@example.com"); !errors.Is(err, ErrCannotShareWithSelf) {
		t.Fatalf("self-share = %v, want ErrCannotShareWithSelf", err)
	}
	if _, err := repo.CreateShare(ownerCtx, created.ID, "nobody@example.com"); !errors.Is(err, ErrShareUserNotFound) {
		t.Fatalf("unknown-email share = %v, want ErrShareUserNotFound", err)
	}
	share, err := repo.CreateShare(ownerCtx, created.ID, "SHARE-RECIPIENT@example.com")
	if err != nil {
		t.Fatalf("CreateShare: %v", err)
	}
	if share.SharedWithUserID != recipient {
		t.Fatalf("share resolved to %v, want recipient %v", share.SharedWithUserID, recipient)
	}
	if _, err := repo.CreateShare(ownerCtx, created.ID, "share-recipient@example.com"); !errors.Is(err, ErrShareExists) {
		t.Fatalf("duplicate share = %v, want ErrShareExists", err)
	}

	// Recipient can view and edit the shared Person via the accessible path.
	viaRecipient, err := repo.GetAccessible(recipientCtx, created.ID)
	if err != nil {
		t.Fatalf("recipient GetAccessible: %v", err)
	}
	if viaRecipient.IsOwner {
		t.Error("expected IsOwner=false for the recipient")
	}
	if viaRecipient.OwnerDisplayName == nil || *viaRecipient.OwnerDisplayName != "share-owner" {
		t.Errorf("OwnerDisplayName = %v, want share-owner", viaRecipient.OwnerDisplayName)
	}
	viaRecipient.Notes = func() *string { s := "edited by recipient"; return &s }()
	updated, err := repo.Update(recipientCtx, created.ID, viaRecipient)
	if err != nil {
		t.Fatalf("recipient Update: %v", err)
	}
	if updated.Notes == nil || *updated.Notes != "edited by recipient" {
		t.Fatalf("expected recipient's edit to persist, got %+v", updated.Notes)
	}

	// The recipient's edit shows up for the owner too (single shared record).
	viaOwner, err := repo.GetAccessible(ownerCtx, created.ID)
	if err != nil {
		t.Fatalf("owner GetAccessible: %v", err)
	}
	if !viaOwner.IsOwner {
		t.Error("expected IsOwner=true for the owner")
	}
	if viaOwner.Notes == nil || *viaOwner.Notes != "edited by recipient" {
		t.Fatalf("owner should see the recipient's edit, got %+v", viaOwner.Notes)
	}

	// The recipient sees it merged into their own list.
	recipientList, _, err := repo.List(recipientCtx, ListParams{Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("recipient List: %v", err)
	}
	found := false
	for _, p := range recipientList {
		if p.ID == created.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("expected the shared Person to appear in the recipient's list")
	}

	// An unrelated third account must never see it via either path.
	if _, err := repo.GetAccessible(strangerCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger GetAccessible = %v, want ErrNotFound", err)
	}
	strangerList, _, err := repo.List(strangerCtx, ListParams{Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("stranger List: %v", err)
	}
	for _, p := range strangerList {
		if p.ID == created.ID {
			t.Fatal("stranger can see a Person shared with someone else")
		}
	}

	// Contact deletion and share management remain owner-only. Relationship
	// access instead follows the same ownership/share access as the contacts.
	if _, err := repo.GetByID(recipientCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient strict GetByID = %v, want ErrNotFound", err)
	}
	if _, err := repo.CreateShare(recipientCtx, created.ID, "share-stranger@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient re-share via repository = %v, want ErrNotFound", err)
	}
	if err := repo.SoftDelete(recipientCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient SoftDelete = %v, want ErrNotFound", err)
	}
	// Exercise the real service to confirm re-sharing is rejected end-to-end.
	svc := NewService(repo)
	if _, _, err := svc.CreateShare(recipientCtx, created.ID, "share-stranger@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient re-share via Service = %v, want ErrNotFound", err)
	}
	recipientRelationName := "Recipient relation"
	if _, errs, err := svc.CreateRelationship(recipientCtx, created.ID, RelationshipInput{Type: RelationSibling, RelatedPersonName: &recipientRelationName}); err != nil || errs.HasErrors() {
		t.Fatalf("recipient relationship: %v, %v", errs, err)
	}
	relatedName := "Owner relation"
	if _, _, err := svc.CreateRelationship(ownerCtx, created.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonName: &relatedName}); err != nil {
		t.Fatalf("owner relationship: %v", err)
	}
	if err := svc.ReplaceRelationships(recipientCtx, created.ID, nil); err != nil {
		t.Fatalf("recipient relationship replacement = %v", err)
	}
	relations, err := svc.ListRelationships(ownerCtx, created.ID)
	if err != nil || len(relations) != 1 {
		t.Fatalf("owner relationship lost: %+v, %v", relations, err)
	}

	accountOwners := []uuid.UUID{owner, recipient, recipient}
	accountIDs := make([]uuid.UUID, len(accountOwners))
	for i, accountOwner := range accountOwners {
		accountIDs[i] = uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO sync_accounts (id, owner_id, provider, provider_account_id)
			VALUES ($1, $2, 'google', $3)`, accountIDs[i], accountOwner, accountIDs[i].String()); err != nil {
			t.Fatal(err)
		}
		id := accountIDs[i]
		t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM sync_accounts WHERE id = $1`, id) })
		if _, err := pool.Exec(ctx, `INSERT INTO sync_record_links (sync_account_id, person_id, remote_id)
			VALUES ($1, $2, $3)`, id, created.ID, "people/"+id.String()); err != nil {
			t.Fatal(err)
		}
	}

	// Revoking the share removes access and recipient links, not the owner's link.
	if err := repo.DeleteShare(ownerCtx, created.ID, share.ID); err != nil {
		t.Fatalf("DeleteShare: %v", err)
	}
	if _, err := repo.GetAccessible(recipientCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient GetAccessible after revoke = %v, want ErrNotFound", err)
	}
	for i, id := range accountIDs {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sync_record_links WHERE sync_account_id = $1 AND person_id = $2)`,
			id, created.ID).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != (i == 0) {
			t.Fatalf("link %d exists = %v, want %v", i, exists, i == 0)
		}
	}
}

func TestRepositorySearchIncludesSharedContactsAndNonNameFields(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	owner := createTestUser(t, ctx, pool, "search-owner-"+uuid.NewString())
	recipientSubject := "search-recipient-" + uuid.NewString()
	recipient := createTestUser(t, ctx, pool, recipientSubject)
	stranger := createTestUser(t, ctx, pool, "search-stranger-"+uuid.NewString())
	ownerCtx := authn.WithUserID(ctx, owner)
	recipientCtx := authn.WithUserID(ctx, recipient)
	strangerCtx := authn.WithUserID(ctx, stranger)
	notes := "ContactSearchNotesMarker"

	created, err := repo.Create(ownerCtx, &Person{
		FirstName:   "Fiona",
		LastName:    "Search",
		DisplayName: "Fiona Search",
		Emails:      []contactsync.LabeledValue{{Label: "work", Value: "unique-contact-search@example.test"}},
		Notes:       &notes,
		CustomFields: map[string]any{
			"search_marker": "ContactSearchCustomMarker",
		},
		Labels: []string{"ContactSearchTagMarker_100%"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	nearMatch, err := repo.Create(recipientCtx, &Person{
		FirstName:    "Noisy",
		LastName:     "Match",
		DisplayName:  "Noisy Match",
		CustomFields: map[string]any{},
		Labels:       []string{"ContactSearchTagMarkerX100X"},
	})
	if err != nil {
		t.Fatalf("create near-match: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", nearMatch.ID) })

	if _, err := repo.CreateShare(ownerCtx, created.ID, recipientSubject+"@example.com"); err != nil {
		t.Fatalf("share: %v", err)
	}

	for _, term := range []string{
		"fIoNa",
		"contactsearchcustommarker",
		"CONTACTSEARCHTAGMARKER_100%",
		"contactsearchnotesmarker",
		"UNIQUE-CONTACT-SEARCH@EXAMPLE.TEST",
	} {
		list, total, err := repo.List(recipientCtx, ListParams{Page: 1, PageSize: 10, Search: term})
		if err != nil || total != 1 || len(list) != 1 || list[0].ID != created.ID || list[0].IsOwner {
			t.Errorf("shared search %q: total=%d list=%+v err=%v", term, total, list, err)
		}
	}

	list, total, err := repo.List(strangerCtx, ListParams{Page: 1, PageSize: 10, Search: "ContactSearchTagMarker"})
	if err != nil {
		t.Fatalf("stranger search: %v", err)
	}
	for _, p := range list {
		if p.ID == created.ID {
			t.Fatal("search exposed a shared contact to an unrelated account")
		}
	}
	if total != 0 {
		t.Fatalf("stranger search total = %d, want 0", total)
	}
}

func TestRevokedShareLinkMigration(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	owner, recipient, revoked := uuid.New(), uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{owner, recipient, revoked} {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, subject) VALUES ($1, $2)`, id, id.String()); err != nil {
			t.Fatal(err)
		}
	}
	personID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO persons (id, owner_id, first_name, last_name, display_name) VALUES ($1, $2, 'A', 'B', 'A B')`, personID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO person_shares (person_id, shared_with_user_id) VALUES ($1, $2)`, personID, recipient); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{owner, recipient, revoked} {
		if _, err := tx.Exec(ctx, `INSERT INTO sync_accounts (id, owner_id, provider, provider_account_id) VALUES ($1, $1, 'google', $2)`, id, id.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sync_record_links (sync_account_id, person_id, remote_id) VALUES ($1, $2, $3)`, id, personID, id.String()); err != nil {
			t.Fatal(err)
		}
	}
	migration, err := os.ReadFile("../../migrations/000015_remove_revoked_share_links.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   uuid.UUID
		want bool
	}{{owner, true}, {recipient, true}, {revoked, false}} {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sync_record_links WHERE sync_account_id = $1 AND person_id = $2)`, tc.id, personID).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != tc.want {
			t.Fatalf("link for %s exists = %v, want %v", tc.id, exists, tc.want)
		}
	}
}

// TestRepositoryLeaveShare guards the recipient-initiated self-unshare path
// against a real database: the recipient can remove their own access
// without the owner acting, an unrelated account cannot remove someone
// else's share, and the owner's own strict access is untouched.
func TestRepositoryLeaveShare(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	owner := createTestUser(t, ctx, pool, "leave-owner")
	recipient := createTestUser(t, ctx, pool, "leave-recipient")
	stranger := createTestUser(t, ctx, pool, "leave-stranger")
	ownerCtx := authn.WithUserID(ctx, owner)
	recipientCtx := authn.WithUserID(ctx, recipient)
	strangerCtx := authn.WithUserID(ctx, stranger)

	created, err := repo.Create(ownerCtx, &Person{FirstName: "Leave", LastName: "Test", DisplayName: "Leave Test", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	if _, err := repo.CreateShare(ownerCtx, created.ID, "leave-recipient@example.com"); err != nil {
		t.Fatalf("CreateShare: %v", err)
	}

	if err := repo.DeleteShareByRecipient(strangerCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated account DeleteShareByRecipient = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetAccessible(recipientCtx, created.ID); err != nil {
		t.Fatalf("recipient should still have access: %v", err)
	}

	if err := repo.DeleteShareByRecipient(recipientCtx, created.ID); err != nil {
		t.Fatalf("DeleteShareByRecipient: %v", err)
	}
	if _, err := repo.GetAccessible(recipientCtx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recipient GetAccessible after leaving = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetAccessible(ownerCtx, created.ID); err != nil {
		t.Fatalf("owner should be unaffected: %v", err)
	}
}

// TestRepositoryShareCap guards the unbounded-growth fix: once a Person is
// shared with MaxSharesPerPerson accounts, one more must be rejected.
func TestRepositoryShareCap(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	owner := createTestUser(t, ctx, pool, "cap-owner")
	ownerCtx := authn.WithUserID(ctx, owner)
	created, err := repo.Create(ownerCtx, &Person{FirstName: "Cap", LastName: "Test", DisplayName: "Cap Test", CustomFields: map[string]any{}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", created.ID) })

	for i := 0; i < MaxSharesPerPerson; i++ {
		subject := fmt.Sprintf("cap-recipient-%d", i)
		createTestUser(t, ctx, pool, subject)
		if _, err := repo.CreateShare(ownerCtx, created.ID, subject+"@example.com"); err != nil {
			t.Fatalf("CreateShare #%d: %v", i, err)
		}
	}
	createTestUser(t, ctx, pool, "cap-recipient-overflow")
	if _, err := repo.CreateShare(ownerCtx, created.ID, "cap-recipient-overflow@example.com"); !errors.Is(err, ErrTooManyShares) {
		t.Fatalf("share past the cap = %v, want ErrTooManyShares", err)
	}
}
