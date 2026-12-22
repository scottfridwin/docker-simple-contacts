//go:build integration

package google

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
	"github.com/scottfridlund/contacts/backend/internal/secretbox"
)

// These tests run only with `-tags=integration` and require TEST_DATABASE_URL
// pointing at a migrated PostgreSQL instance. They exercise the full
// Adapter.Sync() flow (no unit-level shortcuts) against a real Postgres-backed
// person.Service and a fake in-memory Google People API
// (fake_server_test.go), so no real network access or Google credentials are
// needed. See docs/testing/google-sync-test-scenarios.md for the scenario
// list these tests are built from.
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

// createTestUser inserts a real users row (persons.owner_id and
// sync_accounts.owner_id have a foreign key to it) and registers its
// cleanup - called before any per-test persons/accounts are created, so
// (thanks to t.Cleanup's LIFO order) the user row is deleted last, after
// everything referencing it.
func createTestUser(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	subject := "google-sync-scenario-" + uuid.New().String()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `INSERT INTO users (subject, email, display_name) VALUES ($1, $1 || '@example.com', $1) RETURNING id`, subject).Scan(&id)
	if err != nil {
		t.Fatalf("creating test user: %v", err)
	}
	t.Cleanup(func() {
		for _, query := range []string{
			"DELETE FROM sync_jobs WHERE owner_id = $1",
			"DELETE FROM persons WHERE owner_id = $1",
			"DELETE FROM users WHERE id = $1",
		} {
			if _, err := pool.Exec(context.Background(), query, id); err != nil {
				t.Errorf("cleaning scenario user: %v", err)
			}
		}
	})
	return id
}

// scenario bundles everything one test needs: a real Postgres-backed person
// service, the real sync_accounts/sync_record_links repositories, a fake
// Google server, and an Adapter wired directly to it (bypassing NewAdapter's
// real OIDC discovery call, which needs real network access). The account
// is a real persisted row (not just an in-memory struct), since
// sync_record_links.sync_account_id has a foreign key to sync_accounts(id) -
// linking a contact to a made-up account ID silently no-ops.
//
// Every operation runs under a context scoped to a dedicated test user
// (authn.WithUserID), the same way a real request is scoped to the logged-in
// account - without this, exportLocal's unscoped List() would see every
// Person left in the shared test database by every other test, not just
// this one.
type scenario struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	people   *person.Service
	links    *contactsync.RecordLinkRepository
	server   *fakeGoogleServer
	adapter  *Adapter
	accounts *contactsync.Repository
	account  contactsync.Account
}

func TestScenario_RenamePreservesLinkedRelationships(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cross   bool
		reverse bool
	}{
		{"same-owner-forward", false, false},
		{"same-owner-reverse", false, true},
		{"cross-owner-forward", true, false},
		{"cross-owner-reverse", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newScenario(t)
			b := a
			if tc.cross {
				b = newScenario(t)
			}
			alex, remoteID := a.linked("Alex", "Owner")
			tom := b.createLocal("Tom", "Eckhardt")
			if tc.cross {
				ownerA, _ := authn.UserID(a.ctx)
				ownerB, _ := authn.UserID(b.ctx)
				var emailA, emailB string
				if err := a.pool.QueryRow(context.Background(), `SELECT (SELECT email FROM users WHERE id=$1), (SELECT email FROM users WHERE id=$2)`, ownerA, ownerB).Scan(&emailA, &emailB); err != nil {
					t.Fatal(err)
				}
				if _, validation, err := a.people.CreateShare(a.ctx, alex.ID, emailB); err != nil || validation.HasErrors() {
					t.Fatalf("share Alex: %v %v", validation, err)
				}
				if _, validation, err := b.people.CreateShare(b.ctx, tom.ID, emailA); err != nil || validation.HasErrors() {
					t.Fatalf("share Tom: %v %v", validation, err)
				}
			}
			creator, source, target, relationType := a, alex.ID, tom.ID, person.RelationParent
			if tc.reverse {
				creator, source, target, relationType = b, tom.ID, alex.ID, person.RelationChild
			}
			relationship, validation, err := creator.people.CreateRelationship(creator.ctx, source, person.RelationshipInput{Type: relationType, RelatedPersonID: &target})
			if err != nil || validation.HasErrors() {
				t.Fatalf("create relationship: %v %v", validation, err)
			}
			var before int
			if err := a.pool.QueryRow(context.Background(), `SELECT count(*) FROM sync_jobs WHERE person_id = $1`, alex.ID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Thomas", "Thom"} {
				if _, validation, err := b.people.Update(b.ctx, tom.ID, person.UpdateInput{FirstNameSet: true, FirstName: &name}); err != nil || validation.HasErrors() {
					t.Fatalf("rename: %v %v", validation, err)
				}
			}
			var queued int
			if err := a.pool.QueryRow(context.Background(), `SELECT count(*) FROM sync_jobs WHERE person_id = $1 AND owner_id = $2`, alex.ID, alex.OwnerID).Scan(&queued); err != nil || queued != before+2 {
				t.Fatalf("related contact jobs = %d, want %d: %v", queued, before+2, err)
			}
			// A different current contact with the old name must not steal the link.
			a.createLocal("Tom", "Eckhardt")
			for _, oldName := range []string{"Tom Eckhardt", "Thomas Eckhardt"} {
				a.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
					p.Relations = []googleRelation{{Type: "parent", Person: oldName}, {Type: "sibling", Person: "Other Person"}}
				})
				if err := a.sync(contactsync.Job{}); err != nil {
					t.Fatal(err)
				}
				views, err := a.people.ListRelationships(a.ctx, alex.ID)
				if err != nil || len(views) != 2 {
					t.Fatalf("relationships after stale %q: %+v %v", oldName, views, err)
				}
				var linked, unrelated bool
				for _, view := range views {
					linked = linked || (view.ID == relationship.ID && view.RelatedPersonID != nil && *view.RelatedPersonID == tom.ID && view.RelatedPersonName == "Thom Eckhardt")
					unrelated = unrelated || (view.RelatedPersonID == nil && view.RelatedPersonName == "Other Person")
				}
				if !linked || !unrelated {
					t.Fatalf("relationship identity or unrelated name lost after stale %q: %+v", oldName, views)
				}
			}
			a.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) { p.Relations = nil })
			if err := a.sync(contactsync.Job{}); err != nil {
				t.Fatal(err)
			}
			views, err := a.people.ListRelationships(a.ctx, alex.ID)
			if err != nil || len(views) != 1 || views[0].ID != relationship.ID || views[0].RelatedPersonID == nil || *views[0].RelatedPersonID != tom.ID {
				t.Fatalf("Google omission removed local relationship: %+v %v", views, err)
			}
			if err := a.sync(contactsync.Job{PersonID: alex.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
				t.Fatal(err)
			}
			remote, _ := a.server.get(remoteID)
			var updated bool
			for _, rel := range remote.Relations {
				updated = updated || (rel.Type == "parent" && rel.Person == "Thom Eckhardt")
				if rel.Person == "Tom Eckhardt" || rel.Person == "Thomas Eckhardt" {
					t.Fatalf("stale Google relation: %+v", remote.Relations)
				}
			}
			if !updated {
				t.Fatalf("renamed Google relationship missing: %+v", remote.Relations)
			}
			var beforeDeleteA, beforeDeleteB int
			if err := a.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM sync_jobs WHERE person_id=$1), (SELECT count(*) FROM sync_jobs WHERE person_id=$2)`, alex.ID, tom.ID).Scan(&beforeDeleteA, &beforeDeleteB); err != nil {
				t.Fatal(err)
			}
			if err := creator.people.DeleteRelationship(creator.ctx, source, relationship.ID); err != nil {
				t.Fatal(err)
			}
			var afterDeleteA, afterDeleteB int
			if err := a.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM sync_jobs WHERE person_id=$1), (SELECT count(*) FROM sync_jobs WHERE person_id=$2)`, alex.ID, tom.ID).Scan(&afterDeleteA, &afterDeleteB); err != nil || afterDeleteA != beforeDeleteA+1 || afterDeleteB != beforeDeleteB+1 {
				t.Fatalf("relationship deletion jobs = %d, %d (before %d, %d): %v", afterDeleteA, afterDeleteB, beforeDeleteA, beforeDeleteB, err)
			}
			for _, name := range []string{"Tom Eckhardt", "Thomas Eckhardt", "Thom Eckhardt"} {
				a.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
					p.Relations = []googleRelation{{Type: "parent", Person: name}}
				})
				if err := a.sync(contactsync.Job{}); err != nil {
					t.Fatal(err)
				}
				views, err := a.people.ListRelationships(a.ctx, alex.ID)
				if err != nil || len(views) != 0 {
					t.Fatalf("Google resurrected deleted relationship %q: %+v %v", name, views, err)
				}
			}
			if err := a.sync(contactsync.Job{PersonID: alex.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
				t.Fatal(err)
			}
			remote, _ = a.server.get(remoteID)
			if len(remote.Relations) != 0 {
				t.Fatalf("deleted relationship remains in Google: %+v", remote.Relations)
			}
			recreated, validation, err := creator.people.CreateRelationship(creator.ctx, source, person.RelationshipInput{Type: relationType, RelatedPersonID: &target})
			if err != nil || validation.HasErrors() {
				t.Fatalf("recreate relationship: %v %v", validation, err)
			}
			a.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
				p.Relations = []googleRelation{{Type: "parent", Person: "Tom Eckhardt"}}
			})
			if err := a.sync(contactsync.Job{}); err != nil {
				t.Fatal(err)
			}
			views, err = a.people.ListRelationships(a.ctx, alex.ID)
			if err != nil || len(views) != 1 || views[0].ID != recreated.ID || views[0].RelatedPersonID == nil || *views[0].RelatedPersonID != tom.ID {
				t.Fatalf("recreated relationship lost after stale Google data: %+v %v", views, err)
			}
		})
	}
}

func TestScenario_GoogleRenameQueuesRelatedContact(t *testing.T) {
	sc := newScenario(t)
	alex, alexRemote := sc.linked("Alex", "Owner")
	tom, tomRemote := sc.linked("Tom", "Eckhardt")
	rel, validation, err := sc.people.CreateRelationship(sc.ctx, alex.ID, person.RelationshipInput{Type: person.RelationSpouse, RelatedPersonID: &tom.ID})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create relationship: %v %v", validation, err)
	}
	var before int
	if err := sc.pool.QueryRow(context.Background(), `SELECT count(*) FROM sync_jobs WHERE person_id = $1 AND status = 'pending'`, alex.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	sc.server.mutate(tomRemote, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Names = []googleName{{GivenName: "Thomas", FamilyName: "Eckhardt"}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	views, err := sc.people.ListRelationships(sc.ctx, alex.ID)
	if err != nil || len(views) != 1 || views[0].ID != rel.ID || views[0].RelatedPersonName != "Thomas Eckhardt" {
		t.Fatalf("relationship after Google rename: %+v %v", views, err)
	}
	var jobs int
	if err := sc.pool.QueryRow(context.Background(), `SELECT count(*) FROM sync_jobs WHERE person_id = $1 AND status = 'pending'`, alex.ID).Scan(&jobs); err != nil || jobs != before+1 {
		t.Fatalf("related contact jobs = %d, want %d: %v", jobs, before+1, err)
	}
	if err := sc.sync(contactsync.Job{PersonID: alex.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
		t.Fatal(err)
	}
	remote, _ := sc.server.get(alexRemote)
	if len(remote.Relations) != 1 || remote.Relations[0].Person != "Thomas Eckhardt" {
		t.Fatalf("related Google contact after rename: %+v", remote.Relations)
	}
}

func TestScenario_CrossOwnerRelationshipSync(t *testing.T) {
	a, b := newScenario(t), newScenario(t)
	personA, remoteA := a.linked("Alex", "Owner")
	personB, remoteB := b.linked("Blair", "Owner")
	ownerA, _ := authn.UserID(a.ctx)
	ownerB, _ := authn.UserID(b.ctx)
	var emailA, emailB string
	if err := a.pool.QueryRow(context.Background(), `SELECT (SELECT email FROM users WHERE id=$1), (SELECT email FROM users WHERE id=$2)`, ownerA, ownerB).Scan(&emailA, &emailB); err != nil {
		t.Fatal(err)
	}
	share, errs, err := a.people.CreateShare(a.ctx, personA.ID, emailB)
	if err != nil || errs.HasErrors() {
		t.Fatalf("share A: %v %v", errs, err)
	}
	if _, errs, err := b.people.CreateShare(b.ctx, personB.ID, emailA); err != nil || errs.HasErrors() {
		t.Fatalf("share B: %v %v", errs, err)
	}
	relationship, errs, err := a.people.CreateRelationship(a.ctx, personA.ID, person.RelationshipInput{Type: person.RelationSpouse, RelatedPersonID: &personB.ID})
	if err != nil || errs.HasErrors() {
		t.Fatalf("create relationship: %v %v", errs, err)
	}
	for _, tc := range []struct {
		sc       *scenario
		id       uuid.UUID
		remoteID string
		want     string
	}{{a, personA.ID, remoteA, "Blair Owner"}, {b, personB.ID, remoteB, "Alex Owner"}} {
		if err := tc.sc.sync(contactsync.Job{PersonID: tc.id, Kind: contactsync.ChangeKindUpdated}); err != nil {
			t.Fatal(err)
		}
		remote, ok := tc.sc.server.get(tc.remoteID)
		if !ok || len(remote.Relations) != 1 || remote.Relations[0].Person != tc.want {
			t.Fatalf("remote relationships = %+v, want %s", remote.Relations, tc.want)
		}
		views, err := tc.sc.people.ListRelationships(tc.sc.ctx, tc.id)
		if err != nil || len(views) != 1 || views[0].RelatedPersonID == nil {
			t.Fatalf("local relationship after Google pull: %+v, %v", views, err)
		}
	}
	if err := a.people.DeleteShare(a.ctx, personA.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sc       *scenario
		id       uuid.UUID
		remoteID string
		want     int
	}{{a, personA.ID, remoteA, 1}, {b, personB.ID, remoteB, 0}} {
		if err := tc.sc.sync(contactsync.Job{PersonID: tc.id, Kind: contactsync.ChangeKindUpdated}); err != nil {
			t.Fatal(err)
		}
		remote, ok := tc.sc.server.get(tc.remoteID)
		if !ok || len(remote.Relations) != tc.want {
			t.Fatalf("remote relationships after revoke = %+v, want %d", remote.Relations, tc.want)
		}
		views, err := tc.sc.people.ListRelationships(tc.sc.ctx, tc.id)
		if err != nil || len(views) != tc.want {
			t.Fatalf("local relationships after revoke: %+v, %v; want %d", views, err, tc.want)
		}
	}
	if _, errs, err := a.people.CreateShare(a.ctx, personA.ID, emailB); err != nil || errs.HasErrors() {
		t.Fatalf("re-share A: %v %v", errs, err)
	}
	if err := b.people.DeleteRelationship(b.ctx, personB.ID, relationship.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sc       *scenario
		id       uuid.UUID
		remoteID string
	}{{a, personA.ID, remoteA}, {b, personB.ID, remoteB}} {
		if err := tc.sc.sync(contactsync.Job{PersonID: tc.id, Kind: contactsync.ChangeKindUpdated}); err != nil {
			t.Fatal(err)
		}
		remote, _ := tc.sc.server.get(tc.remoteID)
		if len(remote.Relations) != 0 {
			t.Fatalf("remote relationships after delete = %+v", remote.Relations)
		}
	}
}

func TestScenario_SharedRecipientRelationshipSync(t *testing.T) {
	a, b, recipient := newScenario(t), newScenario(t), newScenario(t)
	personA := a.createLocal("Alex", "Owner")
	personB := b.createLocal("Blair", "Owner")
	recipientID, _ := authn.UserID(recipient.ctx)
	var emailRecipient string
	if err := a.pool.QueryRow(context.Background(), `SELECT email FROM users WHERE id=$1`, recipientID).Scan(&emailRecipient); err != nil {
		t.Fatal(err)
	}
	if _, errs, err := a.people.CreateShare(a.ctx, personA.ID, emailRecipient); err != nil || errs.HasErrors() {
		t.Fatalf("share A with recipient: %v %v", errs, err)
	}
	if _, errs, err := b.people.CreateShare(b.ctx, personB.ID, emailRecipient); err != nil || errs.HasErrors() {
		t.Fatalf("share B with recipient: %v %v", errs, err)
	}

	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("initial recipient sync: %v", err)
	}
	relationship, errs, err := recipient.people.CreateRelationship(recipient.ctx, personA.ID, person.RelationshipInput{
		Type: person.RelationSpouse, RelatedPersonID: &personB.ID,
	})
	if err != nil || errs.HasErrors() {
		t.Fatalf("recipient creates relationship: %v %v", errs, err)
	}
	if relationship.RelatedPersonName != "Blair Owner" {
		t.Fatalf("relationship related name = %q", relationship.RelatedPersonName)
	}

	for _, id := range []uuid.UUID{personA.ID, personB.ID} {
		if err := recipient.sync(contactsync.Job{PersonID: id, Kind: contactsync.ChangeKindUpdated}); err != nil {
			t.Fatalf("sync shared person %s: %v", id, err)
		}
		link, err := recipient.links.Get(recipient.ctx, recipient.account.ID, id)
		if err != nil {
			t.Fatalf("get recipient's link for %s: %v", id, err)
		}
		remote, ok := recipient.server.get(link.RemoteID)
		if !ok || len(remote.Relations) != 1 || remote.Relations[0].Type != "spouse" {
			t.Fatalf("recipient's Google relationship for %s = %+v", id, remote.Relations)
		}
	}
}

func TestScenario_SharedRelationshipSyncRespectsEndpointAccess(t *testing.T) {
	share := func(owner, recipient *scenario, p *person.Person) {
		t.Helper()
		recipientID, _ := authn.UserID(recipient.ctx)
		var email string
		if err := owner.pool.QueryRow(context.Background(), `SELECT email FROM users WHERE id=$1`, recipientID).Scan(&email); err != nil {
			t.Fatal(err)
		}
		if _, errs, err := owner.people.CreateShare(owner.ctx, p.ID, email); err != nil || errs.HasErrors() {
			t.Fatalf("share %s with recipient: %v %v", p.ID, errs, err)
		}
	}
	setRemoteRelationship := func(recipient *scenario, source *person.Person, relatedName string) {
		t.Helper()
		link, err := recipient.links.Get(recipient.ctx, recipient.account.ID, source.ID)
		if err != nil {
			t.Fatalf("get recipient's link for %s: %v", source.ID, err)
		}
		recipient.server.mutate(link.RemoteID, time.Now().UTC().Add(time.Hour), func(remote *googlePerson) {
			remote.Relations = []googleRelation{{Type: "spouse", Person: relatedName}}
		})
		if err := recipient.sync(contactsync.Job{}); err != nil {
			t.Fatalf("sync remote relationship for %s: %v", source.ID, err)
		}
	}

	t.Run("shared endpoints resolve to a linked relationship", func(t *testing.T) {
		owner, recipient := newScenario(t), newScenario(t)
		source := owner.createLocal("Morgan", "Source")
		related := owner.createLocal("Riley", "Related")
		share(owner, recipient, source)
		share(owner, recipient, related)
		if err := recipient.sync(contactsync.Job{}); err != nil {
			t.Fatalf("initial recipient sync: %v", err)
		}

		setRemoteRelationship(recipient, source, related.DisplayName)
		views, err := recipient.people.ListRelationships(recipient.ctx, source.ID)
		if err != nil || len(views) != 1 || views[0].RelatedPersonID == nil || *views[0].RelatedPersonID != related.ID {
			t.Fatalf("recipient's relationship view = %+v, %v; want one link to shared contact %s", views, err, related.ID)
		}
	})

	t.Run("private related endpoint is not imported or exported", func(t *testing.T) {
		owner, recipient := newScenario(t), newScenario(t)
		source := owner.createLocal("Taylor", "Shared")
		private := owner.createLocal("Jordan", "Private")
		if _, errs, err := owner.people.CreateRelationship(owner.ctx, source.ID, person.RelationshipInput{
			Type: person.RelationSpouse, RelatedPersonID: &private.ID,
		}); err != nil || errs.HasErrors() {
			t.Fatalf("create owner's private relationship: %v %v", errs, err)
		}
		share(owner, recipient, source)
		if err := recipient.sync(contactsync.Job{}); err != nil {
			t.Fatalf("initial recipient sync: %v", err)
		}
		link, err := recipient.links.Get(recipient.ctx, recipient.account.ID, source.ID)
		if err != nil {
			t.Fatalf("get recipient's source link: %v", err)
		}
		remote, ok := recipient.server.get(link.RemoteID)
		if !ok || len(remote.Relations) != 0 {
			t.Fatalf("recipient's Google relationship for a private contact = %+v", remote.Relations)
		}

		privateName := private.DisplayName
		if _, errs, err := recipient.people.CreateRelationship(recipient.ctx, source.ID, person.RelationshipInput{
			Type: person.RelationSpouse, RelatedPersonName: &privateName,
		}); err != nil || errs.HasErrors() {
			t.Fatalf("seed stale name-only relationship: %v %v", errs, err)
		}
		setRemoteRelationship(recipient, source, private.DisplayName)
		views, err := recipient.people.ListRelationships(recipient.ctx, source.ID)
		if err != nil || len(views) != 0 {
			t.Fatalf("recipient sees relationship to a private contact: %+v, %v", views, err)
		}
		ownerViews, err := owner.people.ListRelationships(owner.ctx, source.ID)
		if err != nil || len(ownerViews) != 1 || ownerViews[0].RelatedPersonID == nil || *ownerViews[0].RelatedPersonID != private.ID {
			t.Fatalf("owner's relationship view = %+v, %v; want original private link preserved", ownerViews, err)
		}
	})
}

func TestScenario_ConcurrentPhotoChangesDuringDownload(t *testing.T) {
	for _, action := range []string{"replace", "delete", "add-and-delete"} {
		t.Run(action, func(t *testing.T) {
			sc := newScenario(t)
			sc.adapter.cfg.PhotoSyncEnabled = true
			local := sc.createLocal("Mary", "Jackson")
			if action != "add-and-delete" {
				if err := sc.people.UpsertPhoto(sc.ctx, local.ID, []byte("old"), "image/png", strings.Repeat("a", 64), time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			photo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch action {
				case "replace", "add-and-delete":
					if err := sc.people.UpsertPhoto(sc.ctx, local.ID, []byte("local"), "image/png", strings.Repeat("b", 64), time.Now()); err != nil {
						t.Errorf("local photo edit: %v", err)
						http.Error(w, "local edit failed", http.StatusInternalServerError)
						return
					}
				}
				if action != "replace" {
					if err := sc.people.DeletePhoto(sc.ctx, local.ID); err != nil {
						t.Errorf("local photo delete: %v", err)
						http.Error(w, "local delete failed", http.StatusInternalServerError)
						return
					}
				}
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write([]byte("remote"))
			}))
			defer photo.Close()
			remote := contactsync.ProviderRecord{Record: contactsync.Record{Fields: map[string]contactsync.FieldState{
				"photo": {IsSet: true, Value: photo.URL, UpdatedAt: time.Now()},
			}}}
			err := sc.adapter.reconcileRemotePhoto(sc.ctx, contactsync.AuthSession{AccessToken: "test"}, local.ID, remote)
			var conflict *person.ConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("photo import error = %v, want conflict", err)
			}
			data, _, _, _, err := sc.people.GetPhoto(sc.ctx, local.ID)
			want := ""
			if action == "replace" {
				want = "local"
			}
			if err != nil || string(data) != want {
				t.Fatalf("local photo = %q, err=%v, want %q", data, err, want)
			}
		})
	}
}

func TestScenario_PeriodicSyncPreservesPhotoEditedDuringDownload(t *testing.T) {
	sc := newScenario(t)
	sc.adapter.cfg.PhotoSyncEnabled = true
	local, remoteID := sc.linked("Dorothy", "Johnson")
	var logs bytes.Buffer
	sc.adapter.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	photo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := sc.people.UpsertPhoto(sc.ctx, local.ID, []byte("local"), "image/png", strings.Repeat("a", 64), time.Now()); err != nil {
			t.Errorf("local photo edit: %v", err)
			http.Error(w, "local edit failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("remote"))
	}))
	defer photo.Close()
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Photos = []googlePhoto{{URL: photo.URL}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	data, _, _, _, err := sc.people.GetPhoto(sc.ctx, local.ID)
	if err != nil || string(data) != "local" {
		t.Fatalf("local photo = %q, err=%v", data, err)
	}
	if !strings.Contains(logs.String(), "failed to store google photo for existing person") {
		t.Fatalf("photo conflict was not logged: %s", logs.String())
	}
}

func TestScenario_GooglePhotoImportAndDelete(t *testing.T) {
	sc := newScenario(t)
	sc.adapter.cfg.PhotoSyncEnabled = true
	local, remoteID := sc.linked("Dorothy", "Johnson")
	photo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("remote"))
	}))
	defer photo.Close()
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Photos = []googlePhoto{{URL: photo.URL}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	data, _, _, _, err := sc.people.GetPhoto(sc.ctx, local.ID)
	if err != nil || string(data) != "remote" {
		t.Fatalf("imported photo = %q, err=%v", data, err)
	}
	_, _, revision, err := sc.people.GetPhotoRevision(sc.ctx, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := sc.server.get(remoteID)
	if err := sc.adapter.reconcileRemotePhoto(sc.ctx, contactsync.AuthSession{AccessToken: "test"}, local.ID, toProviderRecord(remote, nil)); err != nil {
		t.Fatal(err)
	}
	_, _, sameRevision, err := sc.people.GetPhotoRevision(sc.ctx, local.ID)
	if err != nil || sameRevision != revision {
		t.Fatalf("unchanged photo revision = %d, want %d, err=%v", sameRevision, revision, err)
	}
	remote.Photos = nil
	if err := sc.adapter.reconcileRemotePhoto(sc.ctx, contactsync.AuthSession{AccessToken: "test"}, local.ID, toProviderRecord(remote, nil)); err != nil {
		t.Fatal(err)
	}
	data, _, _, _, err = sc.people.GetPhoto(sc.ctx, local.ID)
	if err != nil || len(data) != 0 {
		t.Fatalf("deleted photo = %q, err=%v", data, err)
	}
}

func TestScenario_GooglePhotoImportRecordsOriginAccount(t *testing.T) {
	sc := newScenario(t)
	sc.adapter.cfg.PhotoSyncEnabled = true
	local, remoteID := sc.linked("Dorothy", "Johnson")
	sc.people = person.NewService(person.NewRepository(sc.pool), contactsync.NewService(contactsync.NewJobRepository(sc.pool)))
	sc.adapter.people = sc.people
	photo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("remote photo"))
	}))
	defer photo.Close()
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Photos = []googlePhoto{{URL: photo.URL}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	var total, withOrigin int
	err := sc.pool.QueryRow(sc.ctx, `
		SELECT count(*), count(*) FILTER (WHERE origin_account_id = $2)
		FROM sync_jobs WHERE person_id = $1`, local.ID, sc.account.ID).Scan(&total, &withOrigin)
	if err != nil || total != 1 || withOrigin != 1 {
		t.Fatalf("photo sync jobs = %d, tagged = %d, err = %v; want one origin-tagged job", total, withOrigin, err)
	}
}

func TestScenario_DisabledPhotoSyncPreservesPhotosAndSyncsContacts(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Dorothy", "Johnson")
	if err := sc.people.UpsertPhoto(sc.ctx, local.ID, []byte("local photo"), "image/png", strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err := sc.people.GetPhotoRevision(sc.ctx, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	photo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("disabled photo sync downloaded an image")
		http.Error(w, "unexpected photo download", http.StatusInternalServerError)
	}))
	defer photo.Close()
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Photos = []googlePhoto{{URL: photo.URL}}
		p.Biographies = []googleBiography{{Value: "remote note", ContentType: "TEXT_PLAIN"}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || after.Notes == nil || *after.Notes != "remote note" {
		t.Fatalf("remote note was not imported: %+v, %v", after, err)
	}
	data, _, _, _, err := sc.people.GetPhoto(sc.ctx, local.ID)
	if err != nil || string(data) != "local photo" {
		t.Fatalf("local photo changed: %q, %v", data, err)
	}
	_, _, afterRevision, err := sc.people.GetPhotoRevision(sc.ctx, local.ID)
	if err != nil || afterRevision != revision {
		t.Fatalf("photo revision = %d, want %d: %v", afterRevision, revision, err)
	}
	note := "local note"
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{NotesSet: true, Notes: &note}); err != nil || validation.HasErrors() {
		t.Fatalf("update note: %v, %v", validation, err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
		t.Fatal(err)
	}
	remote, ok := sc.server.get(remoteID)
	if !ok || len(remote.Photos) != 1 || remote.Photos[0].URL != photo.URL {
		t.Fatalf("Google photo changed: %+v", remote.Photos)
	}
	if len(remote.Biographies) != 1 || remote.Biographies[0].Value != note {
		t.Fatalf("local note was not exported: %+v", remote.Biographies)
	}
}

func TestScenario_ImportPreservesGoogleRelationships(t *testing.T) {
	for _, staleTag := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale_tag_%t", staleTag), func(t *testing.T) {
			sc := newScenario(t)
			remote := googlePerson{
				Names:       []googleName{{GivenName: "Mary", FamilyName: "Jackson"}},
				Relations:   []googleRelation{{Type: "sibling", Person: "Katherine Johnson"}},
				UserDefined: []googleUserDefined{{Key: "hobby", Value: "math"}},
			}
			if staleTag {
				remote.UserDefined = append(remote.UserDefined, googleUserDefined{Key: localIDUserDefinedKey, Value: uuid.NewString()})
			}
			id := sc.server.seed(remote)
			remote, _ = sc.server.get(id)
			var pending []pendingRelationship
			session := contactsync.AuthSession{AccessToken: "test-access-token"}
			if err := sc.adapter.mergeRemoteRecord(sc.ctx, sc.account.ID, session, toProviderRecord(remote, nil), &pending); err != nil {
				t.Fatal(err)
			}
			if len(pending) != 1 {
				t.Fatalf("pending relationships = %+v", pending)
			}
			personID := pending[0].PersonID
			t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", personID) })
			written, _ := sc.server.get(id)
			if len(written.Relations) != 1 || written.Relations[0] != remote.Relations[0] {
				t.Fatalf("Google relationships after tagging = %+v", written.Relations)
			}
			tags := map[string]string{}
			for _, field := range written.UserDefined {
				tags[field.Key] = field.Value
			}
			metadata, present, valid := parseGoogleSyncMetadata(written.UserDefined)
			if !present || !valid || metadata.LocalID != personID.String() || tags["hobby"] != "math" {
				t.Fatalf("Google user-defined fields after tagging = %+v", written.UserDefined)
			}
			if _, err := sc.links.Get(sc.ctx, sc.account.ID, personID); err != nil {
				t.Fatalf("imported contact not linked: %v", err)
			}
			sc.adapter.reconcileRelationships(sc.ctx, personID, pending[0].Fields)
			relations, err := sc.people.ListRelationships(sc.ctx, personID)
			if err != nil || len(relations) != 1 || relations[0].RelatedPersonName != "Katherine Johnson" {
				t.Fatalf("local relationships = %+v, err=%v", relations, err)
			}
		})
	}
}

func TestScenario_FullSyncImportsGoogleRelationships(t *testing.T) {
	sc := newScenario(t)
	id := sc.server.seed(googlePerson{
		Names:     []googleName{{GivenName: "Mary", FamilyName: "Jackson"}},
		Relations: []googleRelation{{Type: "sibling", Person: "Katherine Johnson"}},
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil || len(people) != 1 {
		t.Fatalf("imported contacts = %d, err=%v", len(people), err)
	}
	personID := people[0].ID
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", personID) })
	relations, err := sc.people.ListRelationships(sc.ctx, personID)
	if err != nil || len(relations) != 1 || relations[0].RelatedPersonName != "Katherine Johnson" {
		t.Fatalf("local relationships = %+v, err=%v", relations, err)
	}
	remote, _ := sc.server.get(id)
	if len(remote.Relations) != 1 || remote.Relations[0].Person != "Katherine Johnson" {
		t.Fatalf("Google relationships = %+v", remote.Relations)
	}
}

func newScenario(t *testing.T) *scenario {
	t.Helper()
	pool := newTestPool(t)
	ownerID := createTestUser(t, pool)
	ctx := authn.WithUserID(context.Background(), ownerID)

	server := newFakeGoogleServer()
	t.Cleanup(server.Close)

	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatalf("creating test token cipher: %v", err)
	}
	accounts := contactsync.NewRepository(pool, contactsync.WithTokenCipher(box))
	links := contactsync.NewRecordLinkRepository(pool)
	people := person.NewService(person.NewRepository(pool))

	adapter := &Adapter{
		cfg:      Config{PeopleBaseURL: server.URL},
		http:     http.DefaultClient,
		accounts: accounts,
		people:   people,
		links:    links,
		logger:   slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	token := "test-access-token"
	created, err := accounts.Create(ctx, &contactsync.Account{
		Provider:             "google",
		ProviderAccountID:    fmt.Sprintf("test-subject-%s", uuid.New()),
		AccessToken:          &token,
		SyncFrequencyMinutes: 5,
		Status:               "connected",
	})
	if err != nil {
		t.Fatalf("creating sync account: %v", err)
	}
	t.Cleanup(func() {
		// sync_record_links rows cascade-delete with the account.
		_, _ = pool.Exec(context.Background(), "DELETE FROM sync_accounts WHERE id = $1", created.ID)
	})

	return &scenario{
		t:        t,
		ctx:      ctx,
		pool:     pool,
		people:   people,
		links:    links,
		server:   server,
		adapter:  adapter,
		accounts: accounts,
		account:  *created,
	}
}

// sync runs one Adapter.Sync() call and reloads the account afterward so
// SyncCursor/Status/etc. thread forward for the next call, the way the real
// scheduler would across ticks.
func (sc *scenario) sync(job contactsync.Job) error {
	sc.t.Helper()
	err := sc.adapter.Sync(sc.ctx, sc.account, job)
	if refreshed, getErr := sc.accounts.GetByID(sc.ctx, sc.account.ID); getErr == nil {
		sc.account = *refreshed
	}
	return err
}

// createLocal creates a local Person directly (bypassing sync), for
// scenarios that start with a local-only contact.
func (sc *scenario) createLocal(first, last string) *person.Person {
	sc.t.Helper()
	p, verrs, err := sc.people.Create(sc.ctx, person.CreateInput{FirstName: first, LastName: last})
	if err != nil || verrs.HasErrors() {
		sc.t.Fatalf("createLocal: verrs=%v err=%v", verrs, err)
	}
	sc.t.Cleanup(func() {
		_, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", p.ID)
	})
	return p
}

// linked seeds a contact directly in the fake Google server (as if it
// already existed there) and runs one sync so it gets imported and linked -
// the common starting point ("already-synced contact") for scenarios 3-11.
func (sc *scenario) linked(first, last string) (*person.Person, string) {
	sc.t.Helper()
	resourceName := sc.server.seed(googlePerson{
		Names: []googleName{{GivenName: first, FamilyName: last}},
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		sc.t.Fatalf("initial sync: %v", err)
	}
	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100, SortField: "created_at"})
	if err != nil {
		sc.t.Fatalf("listing persons: %v", err)
	}
	for i := range people {
		if people[i].FirstName == first && people[i].LastName == last {
			p := people[i]
			sc.t.Cleanup(func() {
				_, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", p.ID)
			})
			return &p, resourceName
		}
	}
	sc.t.Fatalf("expected %s %s to be imported", first, last)
	return nil, ""
}

func findPersonByName(t *testing.T, people []person.Person, first, last string) (person.Person, bool) {
	t.Helper()
	for _, p := range people {
		if p.FirstName == first && p.LastName == last {
			return p, true
		}
	}
	return person.Person{}, false
}

func TestScenario_BusinessContactsSync(t *testing.T) {
	sc := newScenario(t)
	local, validation, err := sc.people.Create(sc.ctx, person.CreateInput{
		Organization: &contactsync.Organization{Name: "Bob's Plumbing"},
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create local business: validation=%v err=%v", validation, err)
	}
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", local.ID) })
	remoteID := sc.server.seed(googlePerson{Organizations: []googleOrganization{{Name: "Bob's Plumbing"}}})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	people, total, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil || total != 2 {
		t.Fatalf("expected two distinct businesses, got %d: %+v, err=%v", total, people, err)
	}
	var imported person.Person
	for _, p := range people {
		if p.ID != local.ID {
			imported = p
		}
	}
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", imported.ID) })
	if imported.DisplayName != "Bob's Plumbing" || imported.FirstName != "" || imported.LastName != "" {
		t.Fatalf("imported business = %+v", imported)
	}
	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	if err != nil {
		t.Fatalf("local export link: %v", err)
	}
	exported, ok := sc.server.get(link.RemoteID)
	if !ok || len(exported.Names) != 1 || exported.Names[0].GivenName != "Bob's Plumbing" ||
		len(exported.Organizations) != 1 || exported.Organizations[0].Name != "Bob's Plumbing" {
		t.Fatalf("exported business = %+v, exists=%v", exported, ok)
	}
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Organizations[0].Name = "Bob's Heating"
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	updated, err := sc.people.Get(sc.ctx, imported.ID)
	if err != nil || updated.DisplayName != "Bob's Heating" || updated.FirstName != "" {
		t.Fatalf("renamed business = %+v, err=%v", updated, err)
	}
}

// --- Scenario 1: new contact added in Google ---

func TestScenario_NewContactInGoogle(t *testing.T) {
	sc := newScenario(t)
	resourceName := sc.server.seed(googlePerson{
		Names: []googleName{{GivenName: "Grace", FamilyName: "Hopper"}},
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100, SortField: "created_at"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	imported, ok := findPersonByName(t, people, "Grace", "Hopper")
	if !ok {
		t.Fatalf("expected Grace Hopper to be imported from Google, got %+v", people)
	}
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", imported.ID) })

	link, err := sc.links.Get(sc.ctx, sc.account.ID, imported.ID)
	if err != nil || link.RemoteID != resourceName {
		t.Fatalf("expected sync_record_links row for %s -> %s, got %+v err=%v", imported.ID, resourceName, link, err)
	}

	remote, ok := sc.server.get(resourceName)
	if !ok {
		t.Fatal("expected the Google contact to still exist")
	}
	metadata, present, valid := parseGoogleSyncMetadata(remote.UserDefined)
	if !present || !valid || metadata.LocalID != imported.ID.String() {
		t.Errorf("expected Google contact sync metadata to contain local ID %s, got %+v", imported.ID, remote.UserDefined)
	}
}

func TestExpiredSyncTokenRecoversAcrossInterruptedFullPulls(t *testing.T) {
	sc := newScenario(t)
	sc.linked("Grace", "Hopper")
	local := sc.createLocal("Ada", "Lovelace")
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Mary", FamilyName: "Jackson"}}})
	sc.server.setListPageSize(1)

	expirations, failedPage := 0, false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/people/me/connections" {
			if r.URL.Query().Get("syncToken") != "" && expirations < 2 {
				expirations++
				http.Error(w, `{"error":{"code":400,"status":"FAILED_PRECONDITION","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"EXPIRED_SYNC_TOKEN","domain":"people.googleapis.com"}]}}`, http.StatusBadRequest)
				return
			}
			if r.URL.Query().Get("pageToken") != "" && !failedPage {
				failedPage = true
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
		}
		sc.server.handle(w, r)
	}))
	defer proxy.Close()
	sc.adapter.cfg.PeopleBaseURL = proxy.URL

	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("expected interrupted full pull to fail")
	}
	if cursor := decodeContactSyncCursor(sc.account.SyncCursor); cursor.PageToken == "" || !cursor.FullPull {
		t.Fatalf("full pull progress was not retained: %+v", cursor)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("resume full pull: %v", err)
	}
	if _, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID); err != nil {
		t.Fatalf("local contact was not exported after resuming full pull: %v", err)
	}
	if sc.account.Status != "connected" || sc.account.SyncCursor == "" {
		t.Fatalf("account did not recover: status=%q cursor=%q", sc.account.Status, sc.account.SyncCursor)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("recover from a second expiration: %v", err)
	}
	if expirations != 2 {
		t.Fatalf("expirations handled = %d, want 2", expirations)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("incremental sync after recovery: %v", err)
	}
	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil || len(people) != 3 || len(sc.server.all()) != 3 {
		t.Fatalf("recovery duplicated or lost contacts: local=%d remote=%d err=%v", len(people), len(sc.server.all()), err)
	}
}

func TestExpiredSyncTokenRestartIsBounded(t *testing.T) {
	sc := newScenario(t)
	sc.linked("Grace", "Hopper")
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Mary", FamilyName: "Jackson"}}})
	sc.server.setListPageSize(1)
	calls := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/people/me/connections" {
			calls++
			if r.URL.Query().Get("syncToken") != "" || r.URL.Query().Get("pageToken") != "" {
				http.Error(w, `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"EXPIRED_SYNC_TOKEN","domain":"people.googleapis.com"}]}}`, http.StatusBadRequest)
				return
			}
		}
		sc.server.handle(w, r)
	}))
	defer proxy.Close()
	sc.adapter.cfg.PeopleBaseURL = proxy.URL

	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("expected repeated expiration to be reported")
	}
	if calls != 3 {
		t.Fatalf("list calls = %d, want one restart and 3 calls", calls)
	}
	if cursor := decodeContactSyncCursor(sc.account.SyncCursor); cursor.PageToken == "" || !cursor.FullPull {
		t.Fatalf("full pull progress was not retained: %+v", cursor)
	}
}

type failingExportListService struct{ personService }

func (s failingExportListService) List(context.Context, person.ListParams) ([]person.Person, int, error) {
	return nil, 0, errors.New("temporary list failure")
}

func TestFullPullRetriesExportAfterFailure(t *testing.T) {
	sc := newScenario(t)
	sc.linked("Grace", "Hopper")
	local := sc.createLocal("Ada", "Lovelace")
	sc.account.SyncCursor = ""
	sc.adapter.people = failingExportListService{sc.people}
	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("expected export failure")
	}
	if sc.account.SyncCursor != "" {
		t.Fatalf("failed full export retained cursor %q", sc.account.SyncCursor)
	}
	sc.adapter.people = sc.people
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry full sync: %v", err)
	}
	if _, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID); err != nil {
		t.Fatalf("local contact was not exported on retry: %v", err)
	}
}

func TestExportReportsIndividualFailureAndContinues(t *testing.T) {
	sc := newScenario(t)
	_, remoteID := sc.linked("Grace", "Hopper")
	other := sc.createLocal("Ada", "Lovelace")
	sc.server.failNextUpdate(remoteID, 1)
	session := contactsync.AuthSession{AccessToken: "test-access-token"}

	if err := sc.adapter.exportLocal(sc.ctx, &sc.account, session, false, false); err == nil {
		t.Fatal("expected an individual export failure to be reported")
	}
	if _, err := sc.links.Get(sc.ctx, sc.account.ID, other.ID); err != nil {
		t.Fatalf("other contact was not exported: %v", err)
	}
	if err := sc.adapter.exportLocal(sc.ctx, &sc.account, session, false, false); err != nil {
		t.Fatalf("retry export: %v", err)
	}
}

func TestFullSyncRetriesIndividualExportFailure(t *testing.T) {
	sc := newScenario(t)
	first := sc.createLocal("Ada", "Lovelace")
	second := sc.createLocal("Grace", "Hopper")
	failed := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/people:createContact" && !failed {
			failed = true
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		sc.server.handle(w, r)
	}))
	defer proxy.Close()
	sc.adapter.cfg.PeopleBaseURL = proxy.URL

	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("expected full sync to report an export failure")
	}
	if sc.account.Status != "error" || sc.account.SyncCursor != "" {
		t.Fatalf("failed sync state = %q, cursor %q", sc.account.Status, sc.account.SyncCursor)
	}
	if len(sc.server.all()) != 1 {
		t.Fatalf("expected the other contact to be exported, got %d", len(sc.server.all()))
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry full sync: %v", err)
	}
	if sc.account.Status != "connected" || len(sc.server.all()) != 2 {
		t.Fatalf("retry state = %q, remote contacts = %d", sc.account.Status, len(sc.server.all()))
	}
	for _, p := range []*person.Person{first, second} {
		if _, err := sc.links.Get(sc.ctx, sc.account.ID, p.ID); err != nil {
			t.Fatalf("contact %s has no link after retry: %v", p.ID, err)
		}
	}
}

func TestOAuthRefreshRetriesTransientFailure(t *testing.T) {
	sc := newScenario(t)
	available := false
	refreshCalls := 0
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshCalls++
		w.Header().Set("Content-Type", "application/json")
		if !available {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"new-access-token","refresh_token":"rotated-refresh-token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenServer.Close()
	sc.adapter.cfg.TokenURL = tokenServer.URL
	sc.adapter.cfg.ClientID = "test-client"
	sc.adapter.cfg.ClientSecret = "test-secret"
	refresh := "original-refresh-token"
	expired := time.Now().Add(-time.Hour)
	sc.account.RefreshToken = &refresh
	sc.account.ExpiresAt = &expired

	if err := sc.sync(contactsync.Job{}); err == nil || sc.account.Status != "error" {
		t.Fatalf("transient refresh failure: status=%q err=%v", sc.account.Status, err)
	}
	available = true
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry refresh: %v", err)
	}
	if sc.account.Status != "connected" || sc.account.AccessToken == nil || *sc.account.AccessToken != "new-access-token" ||
		sc.account.RefreshToken == nil || *sc.account.RefreshToken != "rotated-refresh-token" || refreshCalls < 2 {
		t.Fatalf("refreshed credentials were not persisted: status=%q calls=%d", sc.account.Status, refreshCalls)
	}
}

// TestPullRemoteDoesNotDuplicateOnRetryAfterAPartialFailure guards a real
// production incident: syncing an account with many contacts, one record's
// write-back to Google kept failing (a persistent error outliving a.do's
// own retries). The old pullRemote aborted the whole pull on that single
// failure and rolled the cursor back to before the run started, so the
// next sync attempt replayed the entire batch - including contacts that had
// already been successfully created and linked - and duplicated them,
// since findUnlinkedMatch won't reuse a match already linked to this same
// account (by design, to avoid cross-linking a different resourceName onto
// it) and so treats the replay as brand new.
func TestPullRemoteDoesNotDuplicateOnRetryAfterAPartialFailure(t *testing.T) {
	sc := newScenario(t)
	sc.createLocal("Local", "Only")
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Jason", FamilyName: "Cummings"}}})
	badName := sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Bad", FamilyName: "Record"}}})
	sc.server.failNextUpdate(badName, 20)

	if err := sc.sync(contactsync.Job{}); err == nil || sc.account.Status != "error" {
		t.Fatalf("first sync should report pending import: status=%q err=%v", sc.account.Status, err)
	}
	if sc.account.SyncCursor == "" {
		t.Fatal("expected the sync cursor to advance despite the other record's persistent failure")
	}
	foundLocalExport := false
	for _, remote := range sc.server.all() {
		if len(remote.Names) > 0 && strings.Contains(remote.Names[0].GivenName, "Local") {
			foundLocalExport = true
		}
	}
	if !foundLocalExport {
		t.Fatal("unrelated local contact was not exported during a partial pull failure")
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100, SortField: "created_at"})
	if err != nil {
		t.Fatalf("list after first sync: %v", err)
	}
	jason, ok := findPersonByName(t, people, "Jason", "Cummings")
	if !ok {
		t.Fatalf("expected Jason Cummings to be imported despite the other record's failure, got %+v", people)
	}
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", jason.ID) })
	bad, ok := findPersonByName(t, people, "Bad", "Record")
	if !ok {
		t.Fatal("expected the failed import's local contact to remain linked")
	}
	t.Cleanup(func() { _, _ = sc.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", bad.ID) })
	before, _ := sc.server.get(badName)
	if err := sc.sync(contactsync.Job{PersonID: bad.ID, Kind: contactsync.ChangeKindUpdated}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("job overwrote contact awaiting pull: %v", err)
	}
	after, _ := sc.server.get(badName)
	if after.ETag != before.ETag {
		t.Fatal("job wrote to Google while the import was pending")
	}

	// A second sync attempt (still failing the same record) must not
	// re-create Jason Cummings.
	sc.server.failNextUpdate(badName, 20)
	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("second sync should still report the pending import")
	}
	people, _, err = sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100, SortField: "created_at"})
	if err != nil {
		t.Fatalf("list after second sync: %v", err)
	}
	count := 0
	for _, p := range people {
		if p.FirstName == "Jason" && p.LastName == "Cummings" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 Jason Cummings after a second sync, got %d: %+v", count, people)
	}
	sc.server.failNextUpdate(badName, 0)
	sc.adapter = &Adapter{
		cfg: sc.adapter.cfg, http: sc.adapter.http, accounts: sc.accounts,
		people: sc.people, links: sc.links, logger: sc.adapter.logger,
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry after restart: %v", err)
	}
	people, _, err = sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	badCount := 0
	for _, p := range people {
		if p.FirstName == "Bad" && p.LastName == "Record" {
			badCount++
		}
	}
	if badCount != 1 {
		t.Fatalf("failed import created %d local contacts, want 1", badCount)
	}
	pending, err := sc.links.CountPullFailures(sc.ctx, sc.account.ID)
	if err != nil || pending != 0 || sc.account.Status != "connected" {
		t.Fatalf("pull failure did not clear: pending=%d status=%q err=%v", pending, sc.account.Status, err)
	}
}

// --- Scenario 2: new contact added in Contacts ---

func TestScenario_NewContactInContacts(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Ada", "Lovelace")

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindCreated, Snapshot: local.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	all := sc.server.all()
	if len(all) != 1 {
		t.Fatalf("expected exactly 1 Google contact (no duplicate from the same-tick pull), got %d: %+v", len(all), all)
	}
	if all[0].Names[0].GivenName != "Ada Lovelace" || all[0].Names[0].FamilyName != "" {
		t.Errorf("unexpected exported contact: %+v", all[0])
	}
}

// --- Scenario 3: modify contact in Google ---

func TestScenario_ModifyInGoogle(t *testing.T) {
	sc := newScenario(t)
	_, resourceName := sc.linked("Marie", "Curie")

	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.PhoneNumbers = []googlePhoneNumber{{Value: "+1-555-0100", Type: "mobile"}}
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	updated, ok := findPersonByName(t, people, "Marie", "Curie")
	if !ok {
		t.Fatal("expected Marie Curie to still exist")
	}
	if len(updated.PhoneNumbers) != 1 || updated.PhoneNumbers[0].Value != "+1-555-0100" {
		t.Errorf("expected the Google-side phone number to be applied locally, got %+v", updated.PhoneNumbers)
	}
}

func TestScenario_GoogleDisplayNameEditWithoutExistingOverride(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Marie", "Curie")
	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Names[0].GivenName = "Madame Curie"
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	updated, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || updated.FirstName != "Marie" || updated.DisplayNameOverride == nil ||
		*updated.DisplayNameOverride != "Madame Curie" || updated.DisplayName != "Madame Curie" {
		t.Fatalf("Google display-name edit = %+v, err=%v", updated, err)
	}
}

// TestScenario_ModifyNicknameAndBirthdateInGoogle guards a real sync gap:
// nickname and birthdate were only ever mapped at contact creation - editing
// either field directly in Google after the initial sync never reached the
// local copy, since reconcileExisting's "remote wins" merge (fieldAwareUpdate)
// didn't include them.
func TestScenario_ModifyNicknameAndBirthdateInGoogle(t *testing.T) {
	sc := newScenario(t)
	_, resourceName := sc.linked("Ada", "Lovelace")

	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Nicknames = []googleNickname{{Value: "Countess"}}
		p.Birthdays = []googleBirthday{{Date: &googleDate{Year: 1815, Month: 12, Day: 10}}}
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	updated, ok := findPersonByName(t, people, "Ada", "Lovelace")
	if !ok {
		t.Fatal("expected Ada Lovelace to still exist")
	}
	if updated.Nickname == nil || *updated.Nickname != "Countess" {
		t.Errorf("expected the Google-side nickname to be applied locally, got %+v", updated.Nickname)
	}
	if updated.Birthdate == nil || *updated.Birthdate != "1815-12-10" {
		t.Errorf("expected the Google-side birthdate to be applied locally, got %+v", updated.Birthdate)
	}
}

// TestScenario_NoOpRemoteMergeDoesNotLoop guards against an infinite
// ping-pong between two accounts linked to the same Person: Google bumps a
// contact's own updateTime on every write, including our own exports - so
// without a content-equality check, a pull that sees a "newer" remote
// timestamp but IDENTICAL field data would still reapply the update, bump
// local.UpdatedAt, and raise a fresh sync job that gets exported right back
// to the other linked account - making its remote timestamp look newer
// yet again, forever.
func TestScenario_NoOpRemoteMergeDoesNotLoop(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Grace", "Hopper")
	updatedAtAfterCreate := local.UpdatedAt

	// Bump Google's own updateTime without changing any field - simulating
	// the contact's own earlier export bouncing back on the next pull.
	sc.server.setUpdateTime(resourceName, time.Now().Add(time.Hour))

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !after.UpdatedAt.Equal(updatedAtAfterCreate) {
		t.Fatalf("UpdatedAt changed from %v to %v for a no-op remote merge - this would loop forever between linked accounts", updatedAtAfterCreate, after.UpdatedAt)
	}

	jobs := contactsync.NewJobRepository(sc.pool)
	count, err := jobs.CountPendingForPerson(sc.ctx, nil, local.ID)
	if err != nil {
		t.Fatalf("CountPendingForPerson: %v", err)
	}
	if count != 0 {
		t.Fatalf("pending sync jobs for person = %d, want 0 (a no-op merge must not raise a job)", count)
	}
}

func TestRemoteMergeDoesNotOverwriteConcurrentLocalEdit(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Grace", "Hopper")
	note := "local edit"
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Notes: &note, NotesSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("local edit: validation=%v err=%v", validation, err)
	}
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Biographies = []googleBiography{{Value: "remote edit"}}
	})
	remote, _ := sc.server.get(remoteID)
	resolver, err := sc.adapter.groupResolverFor(sc.ctx, contactsync.AuthSession{AccessToken: "test-access-token"})
	if err != nil {
		t.Fatal(err)
	}
	providerRecord := toProviderRecord(remote, resolver)
	remoteModel, _ := remoteToLocal(providerRecord)
	var pending []pendingRelationship
	err = sc.adapter.reconcileExisting(sc.ctx, sc.account.ID, contactsync.AuthSession{AccessToken: "test-access-token"}, local, remoteModel, providerRecord, &pending)
	var conflict *person.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("remote merge error = %v, want conflict", err)
	}
	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || after.Notes == nil || *after.Notes != note {
		t.Fatalf("local note after conflict = %v, err=%v", after, err)
	}
}

// TestScenario_PronounsSyncBothWays guards the pronouns sync feature: since
// the People API has no native pronouns concept, pronouns round-trip through
// a reserved userDefined entry (Pronouns) instead of a normal
// custom field - it must not show up in CustomFields, and an edit made
// directly in Google must reach the local copy on a later sync.
func TestScenario_PronounsSyncBothWays(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Alex", "Rivera")
	pronouns := "they/them"
	updated, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Pronouns: &pronouns, PronounsSet: true})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("seeding pronouns: verrs=%v err=%v", verrs, err)
	}

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindCreated, Snapshot: updated.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	all := sc.server.all()
	if len(all) != 1 {
		t.Fatalf("expected exactly 1 Google contact, got %d: %+v", len(all), all)
	}
	resourceName := all[0].ResourceName
	remoteFields := map[string]string{}
	for _, ud := range all[0].UserDefined {
		remoteFields[ud.Key] = ud.Value
	}
	if remoteFields[pronounsUserDefinedKey] != pronouns {
		t.Fatalf("expected pronouns exported under the reserved key, got %+v", remoteFields)
	}

	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		for i := range p.UserDefined {
			if p.UserDefined[i].Key == pronounsUserDefinedKey {
				p.UserDefined[i].Value = "she/they"
			}
		}
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	merged, ok := findPersonByName(t, people, "Alex", "Rivera")
	if !ok {
		t.Fatal("expected Alex Rivera to still exist")
	}
	if merged.Pronouns == nil || *merged.Pronouns != "she/they" {
		t.Errorf("expected the Google-side pronouns edit to be applied locally, got %+v", merged.Pronouns)
	}
	if _, leaked := merged.CustomFields[pronounsUserDefinedKey]; leaked {
		t.Errorf("pronouns leaked into custom_fields: %+v", merged.CustomFields)
	}
}

func TestScenario_NamePresentationSyncAndRecovery(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("John", "Doe")
	suffix, override, annotation := "Jr.", "Johnny Q Doe", "Neighbor"
	middle := []string{"Anne Marie"}
	updated, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		Suffix: &suffix, SuffixSet: true, MiddleNames: &middle, MiddleNamesSet: true,
		DisplayNameOverride: &override, DisplayNameOverrideSet: true, Annotation: &annotation, AnnotationSet: true,
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("update: %v %v", err, validation)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
		t.Fatal(err)
	}
	all := sc.server.all()
	if len(all) != 1 || len(all[0].Names) != 1 {
		t.Fatalf("exported contacts = %+v", all)
	}
	remote := all[0]
	if name := remote.Names[0]; name.GivenName != "Johnny Q Doe (Neighbor)" || name.MiddleName != "" || name.FamilyName != "" || name.HonorificSuffix != "" {
		t.Fatalf("exported name = %+v", name)
	}

	recovery := newScenario(t)
	recovery.server.seed(remote)
	if err := recovery.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	recovered, _, err := recovery.people.List(recovery.ctx, person.ListParams{Page: 1, PageSize: 10})
	if err != nil || len(recovered) != 1 {
		t.Fatalf("recovered contacts = %+v: %v", recovered, err)
	}
	t.Cleanup(func() {
		_, _ = recovery.pool.Exec(context.Background(), "DELETE FROM persons WHERE id = $1", recovered[0].ID)
	})
	if p := recovered[0]; p.FirstName != "John" || p.LastName != "Doe" || len(p.MiddleNames) != 1 || p.MiddleNames[0] != "Anne Marie" || p.DisplayNameOverride == nil || *p.DisplayNameOverride != override || p.Annotation == nil || *p.Annotation != annotation || p.Suffix == nil || *p.Suffix != suffix {
		t.Fatalf("recovered contact = %+v", p)
	}

	newOverride := "Jack Doe"
	updated, validation, err = sc.people.Update(sc.ctx, local.ID, person.UpdateInput{DisplayNameOverride: &newOverride, DisplayNameOverrideSet: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("change override: %v %v", err, validation)
	}
	sc.server.setUpdateTime(remote.ResourceName, time.Now().Add(time.Hour))
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	afterStalePull, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || afterStalePull.DisplayNameOverride == nil || *afterStalePull.DisplayNameOverride != newOverride {
		t.Fatalf("stale Google metadata reverted local override: %+v: %v", afterStalePull, err)
	}
	updated, validation, err = sc.people.Update(sc.ctx, local.ID, person.UpdateInput{DisplayNameOverride: &override, DisplayNameOverrideSet: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("restore override: %v %v", err, validation)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: updated.Snapshot(nil)}); err != nil {
		t.Fatal(err)
	}
	sc.server.mutate(remote.ResourceName, time.Now().Add(time.Hour), func(p *googlePerson) { p.Names[0].GivenName = "Jonathan" })
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	merged, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || merged.FirstName != "John" || merged.Suffix == nil || *merged.Suffix != suffix || merged.DisplayNameOverride == nil || *merged.DisplayNameOverride != "Jonathan" {
		t.Fatalf("Google-side edit = %+v: %v", merged, err)
	}
	acknowledged, ok := sc.server.get(remote.ResourceName)
	if !ok || fieldBool(toProviderRecord(acknowledged, nil).Record.Fields, "name_presentation_override_changed") {
		t.Fatal("Google edit was not acknowledged in metadata")
	}
	updated, validation, err = sc.people.Update(sc.ctx, local.ID, person.UpdateInput{DisplayNameOverride: &newOverride, DisplayNameOverrideSet: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("change override after Google edit: %v %v", err, validation)
	}
	sc.server.setUpdateTime(remote.ResourceName, time.Now().Add(time.Hour))
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	afterAck, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || afterAck.DisplayNameOverride == nil || *afterAck.DisplayNameOverride != newOverride {
		t.Fatalf("acknowledged Google edit reverted newer local override: %+v: %v", afterAck, err)
	}
	updated, validation, err = sc.people.Update(sc.ctx, local.ID, person.UpdateInput{DisplayNameOverrideSet: true, AnnotationSet: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("clear presentation: %v %v", err, validation)
	}
	sc.server.setUpdateTime(remote.ResourceName, time.Now().Add(2*time.Hour))
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	afterClear, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || afterClear.DisplayNameOverride != nil || afterClear.Annotation != nil || afterClear.FirstName != "John" {
		t.Fatalf("stale Google metadata restored cleared fields: %+v: %v", afterClear, err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: updated.Snapshot(nil)}); err != nil {
		t.Fatal(err)
	}
	cleared, ok := sc.server.get(remote.ResourceName)
	if !ok || cleared.Names[0].GivenName != "John Doe Jr." || cleared.Names[0].HonorificSuffix != "" {
		t.Fatalf("cleared Google name = %+v", cleared)
	}
	clearedFields := toProviderRecord(cleared, nil).Record.Fields
	if !fieldBool(clearedFields, "name_presentation") ||
		fieldRawString(clearedFields, "display_name_override") != "" ||
		fieldRawString(clearedFields, "annotation") != "" ||
		fieldRawString(clearedFields, "suffix") != "Jr." {
		t.Fatalf("canonical name metadata was not retained after clearing: %+v", clearedFields)
	}
}

func TestScenario_NamePresentationAcrossAccountsConverges(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("John", "Doe")
	override := "Johnny Doe"
	updated, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{DisplayNameOverride: &override, DisplayNameOverrideSet: true})
	if err != nil || validation.HasErrors() {
		t.Fatalf("update: %v %v", err, validation)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: updated.Snapshot(nil)}); err != nil {
		t.Fatal(err)
	}
	remoteA := sc.server.all()[0]

	serverB := newFakeGoogleServer()
	t.Cleanup(serverB.Close)
	token := "test-access-token"
	accountB, err := sc.accounts.Create(sc.ctx, &contactsync.Account{Provider: "google", ProviderAccountID: uuid.NewString(), AccessToken: &token, SyncFrequencyMinutes: 5, Status: "connected"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = sc.pool.Exec(context.Background(), "DELETE FROM sync_accounts WHERE id = $1", accountB.ID)
	})
	adapterB := &Adapter{cfg: Config{PeopleBaseURL: serverB.URL}, http: http.DefaultClient, accounts: sc.accounts, people: sc.people, links: sc.links, logger: sc.adapter.logger}
	if err := adapterB.Sync(sc.ctx, *accountB, contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
		t.Fatal(err)
	}
	sc.server.mutate(remoteA.ResourceName, time.Now().Add(time.Hour), func(p *googlePerson) { p.Names[0].GivenName = "Jonathan" })
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	merged, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || merged.FirstName != "John" || merged.DisplayNameOverride == nil || *merged.DisplayNameOverride != "Jonathan" {
		t.Fatalf("merged = %+v: %v", merged, err)
	}
	if err := adapterB.Sync(sc.ctx, *accountB, contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err != nil {
		t.Fatal(err)
	}
	remoteB := serverB.all()
	if len(remoteB) != 1 || remoteB[0].Names[0].GivenName != "Jonathan" {
		t.Fatalf("second account = %+v", remoteB)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatal(err)
	}
	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || !after.UpdatedAt.Equal(merged.UpdatedAt) {
		t.Fatalf("replayed merge did not converge: before=%+v after=%+v err=%v", merged, after, err)
	}
}

// --- Scenario 4: modify contact in Contacts ---

func TestScenario_ModifyInContacts(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Alan", "Turing")

	notes := "Met at a conference."
	updated, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Notes: &notes, NotesSet: true})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("update: verrs=%v err=%v", verrs, err)
	}

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: updated.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	remote, ok := sc.server.get(resourceName)
	if !ok {
		t.Fatal("expected the Google contact to still exist")
	}
	if len(remote.Biographies) != 1 || remote.Biographies[0].Value != notes {
		t.Errorf("expected the local note to be pushed to Google, got %+v", remote.Biographies)
	}
}

func TestScenario_ClearedOptionalFieldsStayClearedAfterGoogleRoundTrip(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Ada", "Lovelace")
	nickname, pronouns, birthdate, notes := "Countess", "she/her", "1815-12-10", "Mathematician"
	populated, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		Nickname: &nickname, NicknameSet: true, Pronouns: &pronouns, PronounsSet: true,
		Birthdate: &birthdate, BirthdateSet: true, Notes: &notes, NotesSet: true,
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("set fields: validation=%v err=%v", validation, err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: populated.Snapshot(nil)}); err != nil {
		t.Fatalf("export populated fields: %v", err)
	}
	remote, _ := sc.server.get(remoteID)
	if len(remote.Nicknames) != 1 || len(remote.Birthdays) != 1 || len(remote.Biographies) != 1 || fieldString(toProviderRecord(remote, nil).Record.Fields, "pronouns") != pronouns {
		t.Fatalf("fields were not initially exported: %+v", remote)
	}

	cleared, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		NicknameSet: true, PronounsSet: true, BirthdateSet: true, NotesSet: true,
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("clear fields: validation=%v err=%v", validation, err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: cleared.Snapshot(nil)}); err != nil {
		t.Fatalf("export cleared fields: %v", err)
	}
	remote, _ = sc.server.get(remoteID)
	if len(remote.Nicknames) != 0 || len(remote.Birthdays) != 0 || len(remote.Biographies) != 0 || fieldString(toProviderRecord(remote, nil).Record.Fields, "pronouns") != "" {
		t.Fatalf("Google fields were not cleared: %+v", remote)
	}
	sc.server.setUpdateTime(remoteID, time.Now().Add(time.Hour))
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("pull cleared fields: %v", err)
	}
	result, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || result.Nickname != nil || result.Pronouns != nil || result.Birthdate != nil || result.Notes != nil || result.DisplayName != "Ada Lovelace" {
		t.Fatalf("cleared fields did not survive round trip: person=%+v err=%v", result, err)
	}
}

// TestScenario_CustomFieldsSyncBothWays guards the full bidirectional
// custom_fields <-> Google userDefined mapping: exporting a local custom
// field of each supported type (string/number/boolean) produces plain-text
// userDefined entries under the exact same key (no snake_case requirement,
// no prefix), and a field added/edited directly in Google - including one
// Google itself never saw before - gets pulled back in with its type
// sniffed from the raw text, without disturbing our combined sync metadata.
func TestScenario_CustomFieldsSyncBothWays(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Katherine", "Johnson")
	updated, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		CustomFields:    map[string]any{"Shoe Size": 10.5, "Is VIP": true, "Note": "hello"},
		CustomFieldsSet: true,
	})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("seeding custom fields: verrs=%v err=%v", verrs, err)
	}

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindCreated, Snapshot: updated.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	all := sc.server.all()
	if len(all) != 1 {
		t.Fatalf("expected exactly 1 Google contact, got %d: %+v", len(all), all)
	}
	resourceName := all[0].ResourceName
	remoteFields := map[string]string{}
	for _, ud := range all[0].UserDefined {
		remoteFields[ud.Key] = ud.Value
	}
	if remoteFields["Shoe Size"] != "10.5" || remoteFields["Is VIP"] != "true" || remoteFields["Note"] != "hello" {
		t.Fatalf("expected custom fields exported verbatim as plain text, got %+v", remoteFields)
	}
	metadata, present, valid := parseGoogleSyncMetadata(all[0].UserDefined)
	if !present || !valid || metadata.LocalID == "" {
		t.Fatalf("expected combined sync metadata with local ID, got %+v", remoteFields)
	}

	// Edit one field and add a brand new one directly in Google, with a
	// later timestamp so Google's copy wins the merge.
	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		for i := range p.UserDefined {
			if p.UserDefined[i].Key == "Note" {
				p.UserDefined[i].Value = "edited in google"
			}
		}
		p.UserDefined = append(p.UserDefined, googleUserDefined{Key: "Nickname Pref", Value: "Kat"})
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	merged, ok := findPersonByName(t, people, "Katherine", "Johnson")
	if !ok {
		t.Fatal("expected Katherine Johnson to still exist")
	}
	want := map[string]any{"Shoe Size": 10.5, "Is VIP": true, "Note": "edited in google", "Nickname Pref": "Kat"}
	for key, wantValue := range want {
		if got := merged.CustomFields[key]; got != wantValue {
			t.Errorf("custom_fields[%q] = %#v (%T), want %#v (%T)", key, got, got, wantValue, wantValue)
		}
	}
	if len(merged.CustomFields) != len(want) {
		t.Errorf("custom_fields = %+v, want exactly %+v", merged.CustomFields, want)
	}
}

// TestScenario_LabelsAndFavoriteSyncBothWays guards the Labels feature: a
// local Person's labels/is_favorite export as Google contactGroups
// membership (creating a group per new label, and using the pre-existing
// "starred" system group for is_favorite), and group membership changes
// made directly in Google (unstarring, leaving one group, joining another)
// import back as Person.Labels/IsFavorite - with myContacts and other
// system groups never leaking into Labels.
func TestScenario_LabelsAndFavoriteSyncBothWays(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Ada", "Lovelace")
	isFavorite := true
	updated, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		Labels:        &[]string{"Family", "VIP"},
		LabelsSet:     true,
		IsFavorite:    &isFavorite,
		IsFavoriteSet: true,
	})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("seeding labels: verrs=%v err=%v", verrs, err)
	}

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindCreated, Snapshot: updated.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	all := sc.server.all()
	if len(all) != 1 {
		t.Fatalf("expected exactly 1 Google contact, got %d: %+v", len(all), all)
	}
	resourceName := all[0].ResourceName

	got := sc.server.groupsFor(resourceName)
	want := map[string]bool{"starred": true, "Family": true, "VIP": true}
	if len(got) != len(want) {
		t.Fatalf("groupsFor(%s) = %+v, want exactly %+v", resourceName, got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected group membership %q", g)
		}
	}

	// Simulate changes made directly in Google Contacts: unstar, leave
	// "VIP", and join a brand new group "Friends" - all with a later
	// timestamp so Google's copy wins the merge.
	sc.server.setStarred(resourceName, false)
	sc.server.removeFromGroup(resourceName, "VIP")
	sc.server.addToGroup(resourceName, "Friends")
	sc.server.setUpdateTime(resourceName, time.Now().Add(time.Hour))

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	merged, ok := findPersonByName(t, people, "Ada", "Lovelace")
	if !ok {
		t.Fatal("expected Ada Lovelace to still exist")
	}
	if merged.IsFavorite {
		t.Error("expected is_favorite to be false after unstarring directly in google")
	}
	wantLabels := []string{"Family", "Friends"}
	if len(merged.Labels) != len(wantLabels) || merged.Labels[0] != wantLabels[0] || merged.Labels[1] != wantLabels[1] {
		t.Errorf("labels = %+v, want %+v", merged.Labels, wantLabels)
	}
}

func TestScenario_MembershipFailureSurvivesPullAndRetries(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Ada", "Lovelace")
	labels := []string{"Family"}
	favorite := true
	updated, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{
		Labels: &labels, LabelsSet: true, IsFavorite: &favorite, IsFavoriteSet: true,
	})
	if err != nil || validation.HasErrors() {
		t.Fatalf("update contact: validation=%v err=%v", validation, err)
	}
	sc.server.failNextMemberships(2)
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err == nil {
		t.Fatal("membership failure was reported as success")
	}
	sc.adapter = &Adapter{
		cfg: sc.adapter.cfg, http: sc.adapter.http, accounts: sc.accounts,
		people: sc.people, links: sc.links, logger: sc.adapter.logger,
	}
	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("failed periodic retry was reported as success")
	}
	current, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || len(current.Labels) != 1 || current.Labels[0] != "Family" || !current.IsFavorite {
		t.Fatalf("intervening pull overwrote local memberships: person=%+v err=%v", current, err)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry memberships: %v", err)
	}
	groups := sc.server.groupsFor(remoteID)
	if len(groups) != 2 || groups[0] != "Family" || groups[1] != "starred" {
		t.Fatalf("remote memberships = %v", groups)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("round-trip pull: %v", err)
	}
	current, err = sc.people.Get(sc.ctx, updated.ID)
	if err != nil || len(current.Labels) != 1 || current.Labels[0] != "Family" || !current.IsFavorite {
		t.Fatalf("round-trip memberships = %+v, err=%v", current, err)
	}
	pending, err := sc.links.ListPendingMemberships(sc.ctx, sc.account.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending memberships after success = %v, err=%v", pending, err)
	}
}

func TestScenario_CreatedContactMembershipRetryDoesNotDuplicate(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Ada", "Lovelace")
	labels := []string{"Family"}
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Labels: &labels, LabelsSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("update labels: validation=%v err=%v", validation, err)
	}
	sc.server.failNextMemberships(1)
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindCreated}); err == nil {
		t.Fatal("membership failure was reported as success")
	}
	if len(sc.server.all()) != 1 {
		t.Fatalf("expected one partially-created Google contact, got %d", len(sc.server.all()))
	}
	// Simulate a crash after Google created the contact but before its link was saved.
	if err := sc.links.Delete(sc.ctx, sc.account.ID, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry partially-created contact: %v", err)
	}
	contacts := sc.server.all()
	if len(contacts) != 1 {
		t.Fatalf("retry created duplicate Google contacts: %d", len(contacts))
	}
	groups := sc.server.groupsFor(contacts[0].ResourceName)
	if len(groups) != 1 || groups[0] != "Family" {
		t.Fatalf("remote memberships = %v", groups)
	}
}

func TestScenario_MembershipRetryPreservesRemoteEdits(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Ada", "Lovelace")
	labels := []string{"Family"}
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Labels: &labels, LabelsSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("update labels: validation=%v err=%v", validation, err)
	}
	sc.server.failNextMemberships(1)
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err == nil {
		t.Fatal("membership failure was reported as success")
	}
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(remote *googlePerson) {
		remote.Biographies = []googleBiography{{Value: "Edited in Google"}}
	})
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry memberships and pull remote edit: %v", err)
	}
	remote, _ := sc.server.get(remoteID)
	if len(remote.Biographies) != 1 || remote.Biographies[0].Value != "Edited in Google" {
		t.Fatalf("retry overwrote remote edit: %+v", remote.Biographies)
	}
	current, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || current.Notes == nil || *current.Notes != "Edited in Google" || len(current.Labels) != 1 || current.Labels[0] != "Family" {
		t.Fatalf("remote edit or label did not converge: person=%+v err=%v", current, err)
	}
}

func TestScenario_PendingLabelsDoNotBlockRecipientFavorite(t *testing.T) {
	owner := newScenario(t)
	recipient := newScenario(t)
	local, _ := owner.linked("Ada", "Lovelace")
	var email string
	if err := owner.pool.QueryRow(owner.ctx, `SELECT email FROM users WHERE id=$1`, recipient.account.OwnerID).Scan(&email); err != nil {
		t.Fatal(err)
	}
	share, validation, err := owner.people.CreateShare(owner.ctx, local.ID, email)
	if err != nil || validation.HasErrors() {
		t.Fatalf("share contact: validation=%v err=%v", validation, err)
	}
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync recipient: %v", err)
	}
	recipientLink, err := recipient.links.Get(recipient.ctx, recipient.account.ID, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	labels := []string{"Family"}
	if _, validation, err := owner.people.Update(owner.ctx, local.ID, person.UpdateInput{Labels: &labels, LabelsSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("update labels: validation=%v err=%v", validation, err)
	}
	owner.server.failNextMemberships(1)
	if err := owner.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err == nil {
		t.Fatal("membership failure was reported as success")
	}
	recipient.server.setStarred(recipientLink.RemoteID, true)
	recipient.server.setUpdateTime(recipientLink.RemoteID, time.Now().Add(time.Hour))
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("pull recipient favorite: %v", err)
	}
	recipientView, err := recipient.people.Get(recipient.ctx, local.ID)
	if err != nil || !recipientView.IsFavorite || len(recipientView.Labels) != 1 || recipientView.Labels[0] != "Family" {
		t.Fatalf("recipient favorite or pending label lost: person=%+v err=%v", recipientView, err)
	}
	ownerView, err := owner.people.Get(owner.ctx, local.ID)
	if err != nil || ownerView.IsFavorite {
		t.Fatalf("recipient favorite changed owner's favorite: person=%+v err=%v", ownerView, err)
	}
	if _, err := recipient.links.MarkMembershipPending(recipient.ctx, recipient.account.ID, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := owner.people.DeleteShare(owner.ctx, local.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	pending, err := recipient.links.ListPendingMemberships(recipient.ctx, recipient.account.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("revoked recipient retained membership retry: pending=%v err=%v", pending, err)
	}
	pending, err = owner.links.ListPendingMemberships(owner.ctx, owner.account.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("revocation removed owner's pending retry: pending=%v err=%v", pending, err)
	}
}

func TestScenario_RevokingShareRemovesRecipientImportRetry(t *testing.T) {
	for _, recipientLeaves := range []bool{false, true} {
		t.Run(fmt.Sprintf("recipient_leaves_%t", recipientLeaves), func(t *testing.T) {
			owner := newScenario(t)
			recipient := newScenario(t)
			local, ownerRemote := owner.linked("Ada", "Lovelace")
			var email string
			if err := owner.pool.QueryRow(owner.ctx, `SELECT email FROM users WHERE id=$1`, recipient.account.OwnerID).Scan(&email); err != nil {
				t.Fatal(err)
			}
			share, validation, err := owner.people.CreateShare(owner.ctx, local.ID, email)
			if err != nil || validation.HasErrors() {
				t.Fatalf("share: validation=%v err=%v", validation, err)
			}
			if err := recipient.sync(contactsync.Job{}); err != nil {
				t.Fatal(err)
			}
			link, err := recipient.links.Get(recipient.ctx, recipient.account.ID, local.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := recipient.links.SavePullFailure(recipient.ctx, recipient.account.ID, link.RemoteID, false, "pending"); err != nil {
				t.Fatal(err)
			}
			if err := owner.links.SavePullFailure(owner.ctx, owner.account.ID, ownerRemote, false, "pending"); err != nil {
				t.Fatal(err)
			}
			if recipientLeaves {
				err = recipient.people.LeaveShare(recipient.ctx, local.ID)
			} else {
				err = owner.people.DeleteShare(owner.ctx, local.ID, share.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			recipientCount, err := recipient.links.CountPullFailures(recipient.ctx, recipient.account.ID)
			if err != nil || recipientCount != 0 {
				t.Fatalf("recipient retained import retry: count=%d err=%v", recipientCount, err)
			}
			ownerCount, err := owner.links.CountPullFailures(owner.ctx, owner.account.ID)
			if err != nil || ownerCount != 1 {
				t.Fatalf("owner import retry was removed: count=%d err=%v", ownerCount, err)
			}
		})
	}
}

func TestScenario_FailedContactWriteIsNotBlindlyRetried(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Ada", "Lovelace")
	labels := []string{"Family"}
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Labels: &labels, LabelsSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("update labels: validation=%v err=%v", validation, err)
	}
	sc.server.failNextUpdate(remoteID, 1)
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}); err == nil {
		t.Fatal("contact write failure was reported as success")
	}
	sc.server.mutate(remoteID, time.Now().Add(time.Hour), func(remote *googlePerson) {
		remote.Biographies = []googleBiography{{Value: "Edited in Google"}}
	})
	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("unreconciled contact write was reported as success")
	}
	remote, _ := sc.server.get(remoteID)
	if len(remote.Biographies) != 1 || remote.Biographies[0].Value != "Edited in Google" {
		t.Fatalf("periodic retry overwrote Google edit: %+v", remote.Biographies)
	}
	current, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil || current.Notes == nil || *current.Notes != "Edited in Google" || len(current.Labels) != 1 || current.Labels[0] != "Family" {
		t.Fatalf("pull lost Google edit or pending label: person=%+v err=%v", current, err)
	}
	if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindDeleted}); err != nil {
		t.Fatalf("sync deletion after failed write: %v", err)
	}
	pending, err := sc.links.ListPendingMemberships(sc.ctx, sc.account.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("deleted contact retained membership retry: pending=%v err=%v", pending, err)
	}
}

// --- Scenario 5: delete contact in Google ---

func TestScenario_DeleteInGoogle(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Rosalind", "Franklin")

	sc.server.delete(resourceName, time.Now().Add(time.Hour))

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var deletedAt *time.Time
	if err := sc.pool.QueryRow(context.Background(), "SELECT deleted_at FROM persons WHERE id = $1", local.ID).Scan(&deletedAt); err != nil {
		t.Fatalf("query: %v", err)
	}
	if deletedAt == nil {
		t.Error("expected the Google-side delete to soft-delete the local Person")
	}
}

type failingLeaveShareService struct {
	personService
	err error
}

func (s *failingLeaveShareService) LeaveShare(context.Context, uuid.UUID) error {
	return s.err
}

func TestScenario_SharedFavoritesStayWithEachUser(t *testing.T) {
	owner := newScenario(t)
	recipient := newScenario(t)
	contact := owner.createLocal("Shared", "Contact")
	favorite := true
	if _, errs, err := owner.people.Update(owner.ctx, contact.ID, person.UpdateInput{IsFavorite: &favorite, IsFavoriteSet: true}); err != nil || errs.HasErrors() {
		t.Fatalf("favorite owner contact: %v %v", errs, err)
	}
	recipientID, _ := authn.UserID(recipient.ctx)
	var email string
	if err := owner.pool.QueryRow(owner.ctx, "SELECT email FROM users WHERE id = $1", recipientID).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if _, errs, err := owner.people.CreateShare(owner.ctx, contact.ID, email); err != nil || errs.HasErrors() {
		t.Fatalf("share: %v %v", errs, err)
	}
	if err := owner.sync(contactsync.Job{}); err != nil {
		t.Fatalf("owner sync: %v", err)
	}
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("recipient sync: %v", err)
	}
	ownerLink, err := owner.links.Get(owner.ctx, owner.account.ID, contact.ID)
	if err != nil {
		t.Fatal(err)
	}
	recipientLink, err := recipient.links.Get(recipient.ctx, recipient.account.ID, contact.ID)
	if err != nil {
		t.Fatal(err)
	}
	if groups := owner.server.groupsFor(ownerLink.RemoteID); !slices.Contains(groups, "starred") {
		t.Fatalf("owner Google groups = %v, want starred", groups)
	}
	if groups := recipient.server.groupsFor(recipientLink.RemoteID); slices.Contains(groups, "starred") {
		t.Fatalf("recipient Google groups = %v, want unstarred", groups)
	}
	recipient.server.setStarred(recipientLink.RemoteID, true)
	recipient.server.mutate(recipientLink.RemoteID, time.Now().Add(time.Hour), func(*googlePerson) {})
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("recipient pull: %v", err)
	}
	recipientPerson, err := recipient.people.Get(recipient.ctx, contact.ID)
	if err != nil || !recipientPerson.IsFavorite {
		t.Fatalf("recipient favorite = %+v, err=%v", recipientPerson, err)
	}
	recipient.server.setStarred(recipientLink.RemoteID, false)
	recipient.server.mutate(recipientLink.RemoteID, time.Now().Add(2*time.Hour), func(*googlePerson) {})
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("recipient unstar pull: %v", err)
	}
	recipientPerson, err = recipient.people.Get(recipient.ctx, contact.ID)
	if err != nil || recipientPerson.IsFavorite {
		t.Fatalf("recipient unstarred contact = %+v, err=%v", recipientPerson, err)
	}
	ownerPerson, err := owner.people.Get(owner.ctx, contact.ID)
	if err != nil || !ownerPerson.IsFavorite {
		t.Fatalf("owner favorite changed by recipient Google: %+v, err=%v", ownerPerson, err)
	}
	recipient.server.setStarred(recipientLink.RemoteID, true)
	recipient.server.mutate(recipientLink.RemoteID, time.Now().Add(3*time.Hour), func(*googlePerson) {})
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("recipient restar pull: %v", err)
	}
	favorite = false
	if _, errs, err := owner.people.Update(owner.ctx, contact.ID, person.UpdateInput{IsFavorite: &favorite, IsFavoriteSet: true}); err != nil || errs.HasErrors() {
		t.Fatalf("unfavorite owner contact: %v %v", errs, err)
	}
	job := contactsync.Job{PersonID: contact.ID, Kind: contactsync.ChangeKindUpdated}
	if err := owner.sync(job); err != nil {
		t.Fatalf("owner export: %v", err)
	}
	if err := recipient.sync(job); err != nil {
		t.Fatalf("recipient export: %v", err)
	}
	if groups := owner.server.groupsFor(ownerLink.RemoteID); slices.Contains(groups, "starred") {
		t.Fatalf("owner Google groups = %v, want unstarred", groups)
	}
	if groups := recipient.server.groupsFor(recipientLink.RemoteID); !slices.Contains(groups, "starred") {
		t.Fatalf("recipient Google groups = %v, want starred", groups)
	}
}

func TestScenario_DeleteSharedContactInGoogleLeavesShare(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deletedAt time.Duration
		failOnce  bool
		fullSync  bool
		expired   bool
		dryRun    bool
	}{
		{name: "newer deletion", deletedAt: time.Hour},
		{name: "older deletion and retry", deletedAt: -time.Hour, failOnce: true},
		{name: "full sync and retry", deletedAt: time.Hour, fullSync: true, failOnce: true},
		{name: "expired sync token", deletedAt: time.Hour, expired: true},
		{name: "full sync in dry run", deletedAt: time.Hour, fullSync: true, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newScenario(t)
			local := sc.createLocal("Jane", "Doe")
			if err := sc.sync(contactsync.Job{}); err != nil {
				t.Fatalf("sync owner: %v", err)
			}
			ownerLink, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
			if err != nil {
				t.Fatalf("owner link: %v", err)
			}
			ownerRemote, ok := sc.server.get(ownerLink.RemoteID)
			if !ok {
				t.Fatal("owner Google contact missing")
			}
			ownerBefore, err := sc.people.Get(sc.ctx, local.ID)
			if err != nil {
				t.Fatalf("owner contact: %v", err)
			}

			recipientID := createTestUser(t, sc.pool)
			recipientCtx := authn.WithUserID(context.Background(), recipientID)
			var email string
			if err := sc.pool.QueryRow(sc.ctx, "SELECT email FROM users WHERE id = $1", recipientID).Scan(&email); err != nil {
				t.Fatalf("recipient email: %v", err)
			}
			if _, verrs, err := sc.people.CreateShare(sc.ctx, local.ID, email); err != nil || verrs.HasErrors() {
				t.Fatalf("share: errors=%v err=%v", verrs, err)
			}
			otherRecipientID := createTestUser(t, sc.pool)
			var otherEmail string
			if err := sc.pool.QueryRow(sc.ctx, "SELECT email FROM users WHERE id = $1", otherRecipientID).Scan(&otherEmail); err != nil {
				t.Fatalf("other recipient email: %v", err)
			}
			if _, verrs, err := sc.people.CreateShare(sc.ctx, local.ID, otherEmail); err != nil || verrs.HasErrors() {
				t.Fatalf("other share: errors=%v err=%v", verrs, err)
			}

			token := "recipient-token"
			account, err := sc.accounts.Create(recipientCtx, &contactsync.Account{
				Provider: "google", ProviderAccountID: uuid.NewString(), AccessToken: &token,
			})
			if err != nil {
				t.Fatalf("recipient account: %v", err)
			}
			t.Cleanup(func() {
				_, _ = sc.pool.Exec(context.Background(), "DELETE FROM sync_accounts WHERE id = $1", account.ID)
			})
			otherAccount, err := sc.accounts.Create(recipientCtx, &contactsync.Account{
				Provider: "google", ProviderAccountID: uuid.NewString(), AccessToken: &token,
			})
			if err != nil {
				t.Fatalf("second recipient account: %v", err)
			}
			t.Cleanup(func() {
				_, _ = sc.pool.Exec(context.Background(), "DELETE FROM sync_accounts WHERE id = $1", otherAccount.ID)
			})
			if err := sc.links.Upsert(recipientCtx, &contactsync.RecordLink{SyncAccountID: otherAccount.ID, PersonID: local.ID, RemoteID: "people/other"}); err != nil {
				t.Fatalf("second recipient link: %v", err)
			}

			server := newFakeGoogleServer()
			t.Cleanup(server.Close)
			adapter := &Adapter{
				cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient,
				accounts: sc.accounts, people: sc.people, links: sc.links, logger: slog.Default(),
			}
			if err := adapter.Sync(recipientCtx, *account, contactsync.Job{}); err != nil {
				t.Fatalf("initial recipient sync: %v", err)
			}
			account, err = sc.accounts.GetByID(recipientCtx, account.ID)
			if err != nil {
				t.Fatalf("reload recipient account: %v", err)
			}
			recipientLink, err := sc.links.Get(recipientCtx, account.ID, local.ID)
			if err != nil {
				t.Fatalf("recipient link: %v", err)
			}
			server.delete(recipientLink.RemoteID, time.Now().Add(tc.deletedAt))

			if tc.fullSync {
				server.mu.Lock()
				delete(server.contacts, recipientLink.RemoteID)
				server.mu.Unlock()
				account.SyncCursor = ""
			}
			adapter.cfg.DryRun = tc.dryRun
			if tc.expired {
				expired := false
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !expired && r.URL.Path == "/people/me/connections" && r.URL.Query().Get("syncToken") != "" {
						expired = true
						http.Error(w, "expired sync token", http.StatusGone)
						return
					}
					server.handle(w, r)
				}))
				t.Cleanup(proxy.Close)
				adapter.cfg.PeopleBaseURL = proxy.URL
			}
			if tc.failOnce {
				adapter.people = &failingLeaveShareService{personService: sc.people, err: errors.New("temporary database failure")}
				if err := adapter.Sync(recipientCtx, *account, contactsync.Job{}); !errors.Is(err, errLeaveShare) {
					t.Fatalf("failed unshare should fail sync: %v", err)
				}
				refreshed, err := sc.accounts.GetByID(recipientCtx, account.ID)
				if err != nil || refreshed.SyncCursor != account.SyncCursor {
					t.Fatalf("failed unshare advanced cursor: account=%+v err=%v", refreshed, err)
				}
				if refreshed.Status != "connected" {
					t.Fatalf("failed unshare will not be retried: status=%q", refreshed.Status)
				}
				if _, err := sc.people.Get(recipientCtx, local.ID); err != nil {
					t.Fatalf("failed unshare removed access: %v", err)
				}
				account = refreshed
				adapter.people = sc.people
			}
			if err := adapter.Sync(recipientCtx, *account, contactsync.Job{}); err != nil {
				t.Fatalf("sync deletion: %v", err)
			}
			if _, err := sc.people.Get(recipientCtx, local.ID); !errors.Is(err, person.ErrNotFound) {
				t.Fatalf("recipient still has access: %v", err)
			}
			if _, err := sc.people.Get(authn.WithUserID(context.Background(), otherRecipientID), local.ID); err != nil {
				t.Fatalf("other recipient lost access: %v", err)
			}
			ownerAfter, err := sc.people.Get(sc.ctx, local.ID)
			if err != nil || ownerAfter.UpdatedAt != ownerBefore.UpdatedAt || ownerAfter.DeletedAt != nil {
				t.Fatalf("owner contact changed: %+v err=%v", ownerAfter, err)
			}
			ownerRemoteAfter, ok := sc.server.get(ownerLink.RemoteID)
			if !ok || ownerRemoteAfter.Metadata.Deleted || ownerRemoteAfter.ETag != ownerRemote.ETag {
				t.Fatalf("owner Google contact changed: %+v", ownerRemoteAfter)
			}
			for _, id := range []uuid.UUID{account.ID, otherAccount.ID} {
				if _, err := sc.links.Get(recipientCtx, id, local.ID); !errors.Is(err, contactsync.ErrLinkNotFound) {
					t.Fatalf("recipient link %s retained: %v", id, err)
				}
			}
			linked, err := sc.accounts.ListLinkedToPerson(sc.ctx, local.ID)
			if err != nil || len(linked) != 1 || linked[0].ID != sc.account.ID {
				t.Fatalf("unexpected linked accounts after unshare: %+v err=%v", linked, err)
			}
			if err := adapter.syncLocalJob(recipientCtx, account.ID, contactsync.AuthSession{AccessToken: token}, contactsync.Job{
				PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: local.Snapshot(local.OwnerID),
			}); err != nil {
				t.Fatalf("stale recipient job: %v", err)
			}
			if got := server.all(); len(got) != 0 {
				t.Fatalf("stale job recreated recipient contact: %+v", got)
			}
		})
	}
}

// --- Scenario 6: delete contact in Contacts ---

func TestScenario_DeleteInContacts(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Katherine", "Johnson")

	if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}

	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindDeleted, Snapshot: local.Snapshot(nil)}
	if err := sc.sync(job); err != nil {
		t.Fatalf("sync: %v", err)
	}

	remote, ok := sc.server.get(resourceName)
	if !ok || !remote.Metadata.Deleted {
		t.Errorf("expected the Google contact to be deleted, got ok=%v remote=%+v", ok, remote)
	}
}

func TestScenario_DelayedUpdateExportsCurrentLocalState(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Katherine", "Johnson")
	oldJob := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: local.Snapshot(nil)}
	nickname := "Latest"
	if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Nickname: &nickname, NicknameSet: true}); err != nil || validation.HasErrors() {
		t.Fatalf("edit local contact: validation=%v err=%v", validation, err)
	}
	if err := sc.sync(oldJob); err != nil {
		t.Fatalf("sync delayed update: %v", err)
	}
	remote, ok := sc.server.get(remoteID)
	if !ok || len(remote.Nicknames) != 1 || remote.Nicknames[0].Value != nickname {
		t.Fatalf("delayed update exported stale contact: %+v", remote.Nicknames)
	}
}

func TestPermanentDeletionDeliversRemoteTombstone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		purge      bool
		remoteGone bool
	}{
		{name: "hard delete"},
		{name: "retention purge", purge: true},
		{name: "already deleted remotely", remoteGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newScenario(t)
			local, remoteID := sc.linked("Grace", "Hopper")
			jobs := contactsync.NewJobRepository(sc.pool)
			sc.people = person.NewService(person.NewRepository(sc.pool), contactsync.NewService(jobs))
			sc.adapter.people = sc.people
			t.Cleanup(func() {
				_, _ = sc.pool.Exec(context.Background(), `DELETE FROM sync_jobs WHERE person_id=$1`, local.ID)
				_, _ = sc.pool.Exec(context.Background(), `DELETE FROM sync_record_links WHERE person_id=$1`, local.ID)
			})
			if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
				t.Fatal(err)
			}
			if tc.purge {
				if _, err := sc.pool.Exec(sc.ctx, `UPDATE persons SET deleted_at=now()-interval '2 days' WHERE id=$1`, local.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := sc.people.PurgeExpired(sc.ctx, 24*time.Hour); err != nil {
					t.Fatal(err)
				}
			} else if err := sc.people.HardDelete(sc.ctx, local.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID); err != nil {
				t.Fatalf("remote link was lost before deletion delivery: %v", err)
			}
			pending, err := jobs.ListPending(sc.ctx, 50)
			if err != nil {
				t.Fatal(err)
			}
			var deletion contactsync.Job
			for _, job := range pending {
				if job.PersonID == local.ID && job.Kind == contactsync.ChangeKindHardDeleted {
					deletion = job
				}
			}
			if deletion.ID == uuid.Nil {
				t.Fatal("permanent deletion was not queued")
			}
			var totalJobs int
			if err := sc.pool.QueryRow(sc.ctx, `SELECT count(*) FROM sync_jobs WHERE person_id=$1`, local.ID).Scan(&totalJobs); err != nil {
				t.Fatal(err)
			}
			if totalJobs != 1 || deletion.Snapshot.FirstName != "" || deletion.Snapshot.LastName != "" || deletion.Snapshot.DisplayName != "" {
				t.Fatalf("permanent deletion retained previous jobs or personal data: jobs=%d snapshot=%+v", totalJobs, deletion.Snapshot)
			}
			sc.account.SyncCursor = ""
			if err := sc.sync(contactsync.Job{}); err != nil {
				t.Fatalf("pull before delete delivery: %v", err)
			}
			if _, err := sc.people.Get(sc.ctx, local.ID); !errors.Is(err, person.ErrNotFound) {
				t.Fatalf("full pull recreated deleted contact: %v", err)
			}
			if tc.remoteGone {
				sc.server.mu.Lock()
				delete(sc.server.contacts, remoteID)
				delete(sc.server.versions, remoteID)
				sc.server.mu.Unlock()
			}
			if err := sc.sync(deletion); err != nil {
				t.Fatalf("sync permanent deletion: %v", err)
			}
			if remote, exists := sc.server.get(remoteID); exists && !remote.Metadata.Deleted {
				t.Fatal("remote contact was not deleted")
			}
			if _, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID); !errors.Is(err, contactsync.ErrLinkNotFound) {
				t.Fatalf("delivered tombstone still has a link: %v", err)
			}
			if err := sc.sync(deletion); err != nil {
				t.Fatalf("repeat permanent deletion: %v", err)
			}
			if _, err := sc.people.Get(sc.ctx, local.ID); !errors.Is(err, person.ErrNotFound) {
				t.Fatalf("deleted local contact reappeared: %v", err)
			}
		})
	}
}

func TestPermanentDeletionReachesSharedAccounts(t *testing.T) {
	owner := newScenario(t)
	recipient := newScenario(t)
	local, ownerRemoteID := owner.linked("Grace", "Hopper")
	jobs := contactsync.NewJobRepository(owner.pool)
	owner.people = person.NewService(person.NewRepository(owner.pool), contactsync.NewService(jobs))
	owner.adapter.people = owner.people

	var email string
	if err := owner.pool.QueryRow(owner.ctx, `SELECT email FROM users WHERE id=$1`, recipient.account.OwnerID).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if _, validation, err := owner.people.CreateShare(owner.ctx, local.ID, email); err != nil || validation.HasErrors() {
		t.Fatalf("share contact: validation=%v err=%v", validation, err)
	}
	if err := recipient.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync shared contact: %v", err)
	}
	recipientLink, err := recipient.links.Get(recipient.ctx, recipient.account.ID, local.ID)
	if err != nil {
		t.Fatalf("shared contact link: %v", err)
	}
	if err := owner.people.Delete(owner.ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	if err := owner.people.HardDelete(owner.ctx, local.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.pool.Exec(context.Background(), `DELETE FROM sync_jobs WHERE person_id=$1`, local.ID)
		_, _ = owner.pool.Exec(context.Background(), `DELETE FROM sync_record_links WHERE person_id=$1`, local.ID)
	})
	pending, err := jobs.ListPending(owner.ctx, 50)
	if err != nil || len(pending) != 1 || pending[0].Kind != contactsync.ChangeKindHardDeleted {
		t.Fatalf("permanent deletion jobs = %+v, err=%v", pending, err)
	}
	if err := owner.sync(pending[0]); err != nil {
		t.Fatalf("deliver to owner: %v", err)
	}
	if _, err := recipient.links.Get(recipient.ctx, recipient.account.ID, local.ID); err != nil {
		t.Fatalf("recipient link lost before delivery: %v", err)
	}
	if err := recipient.sync(pending[0]); err != nil {
		t.Fatalf("deliver to recipient: %v", err)
	}
	for _, entry := range []struct {
		sc       *scenario
		remoteID string
	}{
		{owner, ownerRemoteID},
		{recipient, recipientLink.RemoteID},
	} {
		if remote, exists := entry.sc.server.get(entry.remoteID); exists && !remote.Metadata.Deleted {
			t.Errorf("remote contact %s was not deleted", entry.remoteID)
		}
		if _, err := entry.sc.links.Get(entry.sc.ctx, entry.sc.account.ID, local.ID); !errors.Is(err, contactsync.ErrLinkNotFound) {
			t.Errorf("delivered contact still has a link: %v", err)
		}
	}
}

func TestScenario_RestoreDeletedGoogleContact(t *testing.T) {
	for _, purged := range []bool{false, true} {
		t.Run(fmt.Sprintf("purged=%t", purged), func(t *testing.T) {
			sc := newScenario(t)
			local, oldRemoteID := sc.linked("Grace", "Hopper")
			cursorBeforeDelete := sc.account.SyncCursor
			if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
				t.Fatalf("delete local: %v", err)
			}
			if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindDeleted, Snapshot: local.Snapshot(nil)}); err != nil {
				t.Fatalf("sync deletion: %v", err)
			}
			if purged {
				sc.server.mu.Lock()
				delete(sc.server.contacts, oldRemoteID)
				delete(sc.server.versions, oldRemoteID)
				sc.server.mu.Unlock()
			}
			if err := sc.people.Restore(sc.ctx, local.ID); err != nil {
				t.Fatalf("restore local: %v", err)
			}
			restored, err := sc.people.Get(sc.ctx, local.ID)
			if err != nil {
				t.Fatalf("get restored: %v", err)
			}
			job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindRestored, Snapshot: restored.Snapshot(restored.OwnerID)}
			nickname := "Amazing Grace"
			if _, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Nickname: &nickname, NicknameSet: true}); err != nil || verrs.HasErrors() {
				t.Fatalf("edit after restore: errors=%v err=%v", verrs, err)
			}
			// Replay the old tombstone after recreating, as can happen with a
			// delayed or repeated incremental response.
			sc.account.SyncCursor = cursorBeforeDelete
			if err := sc.sync(job); err != nil {
				t.Fatalf("sync restore: %v", err)
			}
			link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
			if err != nil || link.RemoteID == "" || link.RemoteID == oldRemoteID {
				t.Fatalf("expected replacement link, got %+v err=%v", link, err)
			}
			if err := sc.sync(job); err != nil {
				t.Fatalf("repeat restore: %v", err)
			}
			remotes := sc.server.all()
			if len(remotes) != 1 || remotes[0].ResourceName != link.RemoteID {
				t.Fatalf("expected one replacement Google contact, got %+v", remotes)
			}
			if len(remotes[0].Nicknames) != 1 || remotes[0].Nicknames[0].Value != nickname {
				t.Fatalf("latest local edit was not exported: %+v", remotes[0].Nicknames)
			}
		})
	}
}

func TestScenario_RestoreKeepsExistingGoogleContact(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Katherine", "Johnson")
	if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := sc.people.Restore(sc.ctx, local.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindRestored, Snapshot: local.Snapshot(nil)}); err != nil {
		t.Fatalf("sync restore: %v", err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindDeleted, Snapshot: local.Snapshot(nil)}); err != nil {
		t.Fatalf("sync delayed deletion: %v", err)
	}
	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	remotes := sc.server.all()
	if err != nil || link.RemoteID != remoteID || len(remotes) != 1 || remotes[0].Metadata.Deleted {
		t.Fatalf("existing Google contact was not preserved: link=%+v err=%v", link, err)
	}
}

func TestScenario_RestoreDoesNotRecreateOnUnrelated404(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Mary", "Jackson")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/contactGroups" {
			http.Error(w, "group lookup not found", http.StatusNotFound)
			return
		}
		sc.server.handle(w, r)
	}))
	defer proxy.Close()
	sc.adapter.cfg.PeopleBaseURL = proxy.URL
	err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindRestored, Snapshot: local.Snapshot(nil)})
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected original group lookup error, got %v", err)
	}
	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	if err != nil || link.RemoteID != remoteID || len(sc.server.all()) != 1 {
		t.Fatalf("unrelated 404 changed Google contact: link=%+v err=%v", link, err)
	}
}

func TestScenario_UpdateDoesNotRecreateDeletedGoogleContact(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Mary", "Jackson")
	sc.server.delete(remoteID, time.Now())
	err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated, Snapshot: local.Snapshot(nil)})
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected deleted Google contact error, got %v", err)
	}
	if remotes := sc.server.all(); len(remotes) != 0 {
		t.Fatalf("ordinary update recreated a deleted Google contact: %+v", remotes)
	}
}

type failingLinkWriteStore struct {
	recordLinkStore
	err error
}

type failingPullFailureStore struct {
	recordLinkStore
	err error
}

type failingRelationshipReadService struct {
	personService
	err error
}

type failingNameMatchService struct {
	personService
	err error
}

func (s *failingNameMatchService) FindByExactName(context.Context, string, string) ([]person.Person, error) {
	return nil, s.err
}

func TestScenario_UnlinkedImportFailureDefersNewExportsUntilRecovery(t *testing.T) {
	sc := newScenario(t)
	stable, stableID := sc.linked("Grace", "Hopper")
	sc.account.SyncCursor = ""
	matching := sc.createLocal("Ada", "Lovelace")
	unrelated := sc.createLocal("Local", "Only")
	remoteID := sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Ada", FamilyName: "Lovelace"}}})
	readErr := errors.New("name lookup unavailable")
	sc.adapter.people = &failingNameMatchService{personService: sc.people, err: readErr}
	if err := sc.sync(contactsync.Job{}); err == nil {
		t.Fatal("expected unresolved import error")
	}
	if len(sc.server.all()) != 2 {
		t.Fatalf("unlinked contacts exported during unresolved import: %+v", sc.server.all())
	}
	if !decodeContactSyncCursor(sc.account.SyncCursor).FullPull {
		t.Fatal("initial export was not retained for retry")
	}
	if err := sc.sync(contactsync.Job{PersonID: matching.ID, Kind: contactsync.ChangeKindUpdated}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("unlinked job should be deferred: %v", err)
	}
	before, _ := sc.server.get(stableID)
	err := sc.sync(contactsync.Job{PersonID: stable.ID, Kind: contactsync.ChangeKindUpdated})
	after, _ := sc.server.get(stableID)
	if err != nil || before.ETag == after.ETag {
		t.Fatalf("unrelated linked contact did not export: err=%v", err)
	}
	sc.adapter.people = sc.people
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("retry after name lookup recovery: %v", err)
	}
	matchLink, err := sc.links.Get(sc.ctx, sc.account.ID, matching.ID)
	if err != nil || matchLink.RemoteID != remoteID {
		t.Fatalf("existing remote contact was not matched: link=%+v err=%v", matchLink, err)
	}
	if _, err := sc.links.Get(sc.ctx, sc.account.ID, unrelated.ID); err != nil || len(sc.server.all()) != 3 {
		t.Fatalf("deferred unrelated contact was not exported: err=%v contacts=%+v", err, sc.server.all())
	}
}

func (s *failingRelationshipReadService) ListRelationships(context.Context, uuid.UUID) ([]person.RelationshipView, error) {
	return nil, s.err
}

func TestScenario_RelationshipReadFailureDoesNotLoseExport(t *testing.T) {
	sc := newScenario(t)
	local, remoteID := sc.linked("Grace", "Hopper")
	before, _ := sc.server.get(remoteID)
	readErr := errors.New("relationship storage unavailable")
	sc.adapter.people = &failingRelationshipReadService{personService: sc.people, err: readErr}
	job := contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindUpdated}
	if err := sc.sync(job); !errors.Is(err, readErr) {
		t.Fatalf("export error = %v, want relationship read failure", err)
	}
	after, _ := sc.server.get(remoteID)
	if before.ETag != after.ETag {
		t.Fatal("export wrote Google contact despite relationship read failure")
	}
	sc.adapter.people = sc.people
	if err := sc.sync(job); err != nil {
		t.Fatalf("retry export: %v", err)
	}
}

func (s *failingPullFailureStore) SavePullFailure(context.Context, uuid.UUID, string, bool, string) error {
	return s.err
}

func TestScenario_PullCursorDoesNotAdvanceWhenRetryCannotBeSaved(t *testing.T) {
	sc := newScenario(t)
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Healthy", FamilyName: "Contact"}}})
	bad := sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Bad", FamilyName: "Contact"}}})
	sc.server.failNextUpdate(bad, 1)
	storageErr := errors.New("injected retry storage failure")
	sc.adapter.links = &failingPullFailureStore{recordLinkStore: sc.links, err: storageErr}
	if err := sc.sync(contactsync.Job{}); !errors.Is(err, storageErr) {
		t.Fatalf("sync error = %v, want retry storage failure", err)
	}
	if sc.account.SyncCursor != "" {
		t.Fatalf("cursor advanced despite lost retry: %q", sc.account.SyncCursor)
	}
	sc.adapter.links = sc.links
	waiting, err := sc.links.GetByRemoteID(sc.ctx, sc.account.ID, bad)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.sync(contactsync.Job{PersonID: waiting.PersonID, Kind: contactsync.ChangeKindUpdated}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("job did not wait for untagged import: %v", err)
	}
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("replay after retry storage recovery: %v", err)
	}
	people, total, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 10})
	if err != nil || total != 2 {
		t.Fatalf("replay created duplicate contacts: total=%d people=%+v err=%v", total, people, err)
	}
	link, err := sc.links.GetByRemoteID(sc.ctx, sc.account.ID, bad)
	if err != nil || link.NeedsTag {
		t.Fatalf("import tag still pending: link=%+v err=%v", link, err)
	}
	session := contactsync.AuthSession{ProviderAccountID: sc.account.ProviderAccountID, AccessToken: "test-access-token"}
	remote, err := sc.adapter.FetchRecord(sc.ctx, session, bad)
	if err != nil || fieldString(remote.Record.Fields, "local_id") != link.PersonID.String() {
		t.Fatalf("replay did not tag imported contact: remote=%+v err=%v", remote, err)
	}
}

func TestScenario_MissingRemoteDuringImportRetry(t *testing.T) {
	for _, localEdit := range []bool{false, true} {
		t.Run(fmt.Sprintf("local_edit_%t", localEdit), func(t *testing.T) {
			sc := newScenario(t)
			local, remoteID := sc.linked("Grace", "Hopper")
			if err := sc.links.SavePullFailure(sc.ctx, sc.account.ID, remoteID, false, "temporary failure"); err != nil {
				t.Fatal(err)
			}
			if localEdit {
				note := "edited after import failed"
				if _, validation, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Notes: &note, NotesSet: true}); err != nil || validation.HasErrors() {
					t.Fatalf("local edit: validation=%v err=%v", validation, err)
				}
			}
			sc.server.mu.Lock()
			delete(sc.server.contacts, remoteID)
			delete(sc.server.versions, remoteID)
			sc.server.mu.Unlock()
			if err := sc.sync(contactsync.Job{}); err != nil {
				t.Fatalf("retry missing remote: %v", err)
			}
			updated, err := sc.people.Get(sc.ctx, local.ID)
			if localEdit {
				if err != nil || updated.Notes == nil || *updated.Notes != "edited after import failed" {
					t.Fatalf("newer local edit lost: person=%+v err=%v", updated, err)
				}
				link, linkErr := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
				if linkErr != nil || link.RemoteID == remoteID || len(sc.server.all()) != 1 {
					t.Fatalf("contact not recreated remotely: link=%+v err=%v", link, linkErr)
				}
			} else if !errors.Is(err, person.ErrNotFound) {
				t.Fatalf("remote deletion did not delete unchanged local contact: person=%+v err=%v", updated, err)
			}
		})
	}
}

func TestScenario_PullFailuresAreBoundedAndRemovedOnDisconnect(t *testing.T) {
	sc := newScenario(t)
	_, err := sc.pool.Exec(sc.ctx, `
		INSERT INTO sync_pull_failures (sync_account_id, remote_id, last_error, last_attempted_at)
		SELECT $1, 'people/' || n, 'test', now() - n * interval '1 second'
		FROM generate_series(1, 101) AS n`, sc.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	first, err := sc.links.ListPullFailures(sc.ctx, sc.account.ID, 100)
	if err != nil || len(first) != 100 || first[0].RemoteID != "people/101" {
		t.Fatalf("unexpected first retry batch: count=%d err=%v", len(first), err)
	}
	if err := sc.links.SavePullFailure(sc.ctx, sc.account.ID, first[0].RemoteID, false, "still failing"); err != nil {
		t.Fatal(err)
	}
	second, err := sc.links.ListPullFailures(sc.ctx, sc.account.ID, 100)
	if err != nil || len(second) != 100 || second[99].RemoteID != "people/1" {
		t.Fatalf("unattempted failure did not enter retry batch: count=%d err=%v", len(second), err)
	}
	if err := sc.accounts.Delete(sc.ctx, sc.account.ID); err != nil {
		t.Fatal(err)
	}
	count, err := sc.links.CountPullFailures(sc.ctx, sc.account.ID)
	if err != nil || count != 0 {
		t.Fatalf("disconnect left pull failures: count=%d err=%v", count, err)
	}
}

func (s *failingLinkWriteStore) Upsert(context.Context, *contactsync.RecordLink) error {
	return s.err
}

func TestScenario_ImportRollsBackWhenLinkWriteFails(t *testing.T) {
	sc := newScenario(t)
	sc.people = person.NewService(person.NewRepository(sc.pool), contactsync.NewService(contactsync.NewJobRepository(sc.pool)))
	sc.adapter.people = sc.people
	remoteID := sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Ada", FamilyName: "Lovelace"}}})
	linkErr := errors.New("injected link failure")
	sc.adapter.links = &failingLinkWriteStore{recordLinkStore: sc.links, err: linkErr}
	session := contactsync.AuthSession{ProviderAccountID: sc.account.ProviderAccountID, AccessToken: "test-access-token"}
	remote, err := sc.adapter.FetchRecord(sc.ctx, session, remoteID)
	if err != nil {
		t.Fatal(err)
	}
	var pending []pendingRelationship
	if err := sc.adapter.mergeRemoteRecord(sc.ctx, sc.account.ID, session, remote, &pending); !errors.Is(err, linkErr) {
		t.Fatalf("import error = %v, want link failure", err)
	}
	people, total, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 10})
	if err != nil || total != 0 {
		t.Fatalf("failed link left imported contact: total=%d people=%+v err=%v", total, people, err)
	}
	var jobs int
	if err := sc.pool.QueryRow(sc.ctx, "SELECT count(*) FROM sync_jobs WHERE owner_id=$1", sc.account.OwnerID).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("failed link left sync jobs: count=%d err=%v", jobs, err)
	}
	sc.adapter.links = sc.links
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("import after recovery: %v", err)
	}
	_, total, err = sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 10})
	if err != nil || total != 1 {
		t.Fatalf("recovered import count=%d, err=%v", total, err)
	}
}

func TestScenario_RestoreReportsLinkFailure(t *testing.T) {
	sc := newScenario(t)
	local, _ := sc.linked("Dorothy", "Vaughan")
	if err := sc.people.Delete(sc.ctx, local.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindDeleted, Snapshot: local.Snapshot(nil)}); err != nil {
		t.Fatalf("sync deletion: %v", err)
	}
	if err := sc.people.Restore(sc.ctx, local.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	linkErr := errors.New("link storage unavailable")
	sc.adapter.links = &failingLinkWriteStore{recordLinkStore: sc.links, err: linkErr}
	err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindRestored, Snapshot: local.Snapshot(nil)})
	if !errors.Is(err, linkErr) {
		t.Fatalf("expected link error, got %v", err)
	}
	sc.adapter.links = sc.links
	if err := sc.sync(contactsync.Job{PersonID: local.ID, Kind: contactsync.ChangeKindRestored, Snapshot: local.Snapshot(nil)}); err != nil {
		t.Fatalf("retry restore: %v", err)
	}
	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	remotes := sc.server.all()
	if err != nil || len(remotes) != 1 || link.RemoteID != remotes[0].ResourceName {
		t.Fatalf("retry should link the already-created contact: link=%+v remotes=%+v err=%v", link, remotes, err)
	}
}

func TestRestoreRejectsMultipleTaggedReplacements(t *testing.T) {
	sc := newScenario(t)
	local, _ := sc.linked("Dorothy", "Vaughan")
	sc.server.seed(googlePerson{
		Names:       []googleName{{GivenName: "Dorothy", FamilyName: "Vaughan"}},
		UserDefined: []googleUserDefined{{Key: localIDUserDefinedKey, Value: local.ID.String()}},
	})
	_, err := sc.adapter.findRestoredRemote(sc.ctx, contactsync.AuthSession{
		AccessToken: *sc.account.AccessToken, ProviderAccountID: sc.account.ProviderAccountID,
	}, sc.account.ID, local.ID)
	if err == nil || !strings.Contains(err.Error(), "multiple google contacts") {
		t.Fatalf("expected ambiguous replacement error, got %v", err)
	}
}

// --- Scenario 7: new contact added in both locations (matched by exact name) ---

// TestScenario_NewInBothLocationsMatchesByExactName guards the fix: a
// contact that already exists on both sides (added independently, before
// either was ever linked) is matched by an exact first+last name match
// instead of creating a duplicate.
func TestScenario_NewInBothLocationsMatchesByExactName(t *testing.T) {
	sc := newScenario(t)
	local := sc.createLocal("Jane", "Doe")
	resourceName := sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Jane", FamilyName: "Doe"}}})

	// One full sync pass: pulls the seeded Google contact, matches it to the
	// pre-existing local Person by exact name instead of creating a second
	// one, then (since this is the account's first-ever sync) exports every
	// local Person - which now finds the just-linked one already has a
	// remote id, so it's updated in place rather than duplicated.
	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	janeCount := 0
	for _, p := range people {
		if p.FirstName == "Jane" && p.LastName == "Doe" {
			janeCount++
			if p.ID != local.ID {
				t.Errorf("expected the matched Person to be the pre-existing one (%s), got a different id %s", local.ID, p.ID)
			}
		}
	}
	if janeCount != 1 {
		t.Errorf("expected exact-name matching to dedup to 1 local Jane Doe, got %d", janeCount)
	}

	remoteCount := 0
	for _, p := range sc.server.all() {
		if len(p.Names) > 0 && p.Names[0].GivenName == "Jane Doe" && p.Names[0].FamilyName == "" {
			remoteCount++
		}
	}
	if remoteCount != 1 {
		t.Errorf("expected exact-name matching to dedup to 1 Google Jane Doe, got %d", remoteCount)
	}

	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	if err != nil || link.RemoteID != resourceName {
		t.Errorf("expected the pre-existing Person to be linked to the seeded contact %s, got %+v err=%v", resourceName, link, err)
	}
}

// --- Scenario 8: complementary modifications are merged per field ---

// TestScenario_ComplementaryEditsAreMergedPerField guards the fix: a field
// Google's own payload never reported (IsSet false) must not wipe out a
// local edit to that same field just because the record as a whole is
// newer on Google's side. Fields Google *did* report still apply normally.
func TestScenario_ComplementaryEditsAreMergedPerField(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Hedy", "Lamarr")

	notes := "Added locally."
	locallyUpdated, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Notes: &notes, NotesSet: true})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("local update: verrs=%v err=%v", verrs, err)
	}
	if locallyUpdated.Notes == nil || *locallyUpdated.Notes != notes {
		t.Fatalf("local note wasn't saved before the sync even ran")
	}

	// Complementary Google-side edit (a field Google never had a note on),
	// stamped clearly newer so it "wins" the whole-record comparison.
	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.PhoneNumbers = []googlePhoneNumber{{Value: "+1-555-0199", Type: "work"}}
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(after.PhoneNumbers) != 1 || after.PhoneNumbers[0].Value != "+1-555-0199" {
		t.Errorf("expected the Google-side phone number to apply, got %+v", after.PhoneNumbers)
	}
	if after.Notes == nil || *after.Notes != notes {
		t.Errorf("expected the local note to survive the merge (Google never set notes), got %v", after.Notes)
	}
}

// --- Scenario 9: conflicting modifications to the same field ---

func TestScenario_ConflictingEditsWholeRecordLastWriteWins(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Grace", "Hopper")

	localNote := "Local edit"
	if _, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Notes: &localNote, NotesSet: true}); err != nil || verrs.HasErrors() {
		t.Fatalf("local update: verrs=%v err=%v", verrs, err)
	}

	sc.server.mutate(resourceName, time.Now().Add(time.Hour), func(p *googlePerson) {
		p.Biographies = []googleBiography{{Value: "Google edit", ContentType: "TEXT_PLAIN"}}
	})

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Notes == nil || *after.Notes != "Google edit" {
		t.Errorf("expected the newer (Google-side) edit to win the conflict, got notes=%v", after.Notes)
	}
}

// --- Scenario 10: deleted in Google but modified locally ---

// TestScenario_DeletedInGoogleButEditedLocally guards a real bug found via
// this scenario (see docs/testing/google-sync-test-scenarios.md, scenario
// 10): a newer local edit used to be pushed back to the resourceName Google
// had already tombstoned, which 404s and used to abort the whole account's
// sync run. mergeRemoteRecord now recreates the contact instead, the same
// way an *unmapped* tombstone is already handled
// (TestMergeRemoteRecordSkipsUnknownTombstone).
func TestScenario_DeletedInGoogleButEditedLocally(t *testing.T) {
	sc := newScenario(t)
	local, resourceName := sc.linked("Barbara", "Liskov")

	// Google-side delete, deliberately stamped OLDER than the local edit
	// below so the local edit "wins" the tombstone-vs-edit comparison.
	sc.server.delete(resourceName, time.Now().Add(-time.Hour))

	newNickname := "Barb"
	if _, verrs, err := sc.people.Update(sc.ctx, local.ID, person.UpdateInput{Nickname: &newNickname, NicknameSet: true}); err != nil || verrs.HasErrors() {
		t.Fatalf("local update: verrs=%v err=%v", verrs, err)
	}

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync failed (the tombstoned-resourceName 404 regressed): %v", err)
	}

	after, err := sc.people.Get(sc.ctx, local.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Nickname == nil || *after.Nickname != newNickname {
		t.Errorf("expected the local edit to survive, got nickname=%v", after.Nickname)
	}

	link, err := sc.links.Get(sc.ctx, sc.account.ID, local.ID)
	if err != nil {
		t.Fatalf("expected a new remote link to be recorded, got: %v", err)
	}
	if link.RemoteID == "" || link.RemoteID == resourceName {
		t.Errorf("expected the contact to be recreated under a new resourceName, got %q (old was %q)", link.RemoteID, resourceName)
	}
	if _, ok := sc.server.get(link.RemoteID); !ok {
		t.Errorf("expected the new resourceName %q to exist in Google", link.RemoteID)
	}
}

// memLinkStore is a minimal in-memory recordLinkStore fake, keyed by
// (accountID, personID) - used to exercise mergeRemoteRecord directly
// without a real Postgres, for a faster companion to the full scenario test
// above.
type memLinkStore struct {
	noopMembershipStore
	links map[string]*contactsync.RecordLink
}

func newMemLinkStore() *memLinkStore {
	return &memLinkStore{links: map[string]*contactsync.RecordLink{}}
}

func linkKey(accountID, personID uuid.UUID) string {
	return accountID.String() + "|" + personID.String()
}

func (s *memLinkStore) Get(_ context.Context, accountID, personID uuid.UUID) (*contactsync.RecordLink, error) {
	link, ok := s.links[linkKey(accountID, personID)]
	if !ok {
		return nil, contactsync.ErrLinkNotFound
	}
	return link, nil
}

func (s *memLinkStore) GetByRemoteID(_ context.Context, accountID uuid.UUID, remoteID string) (*contactsync.RecordLink, error) {
	for _, link := range s.links {
		if link.SyncAccountID == accountID && link.RemoteID == remoteID {
			return link, nil
		}
	}
	return nil, contactsync.ErrLinkNotFound
}

// Upsert mirrors the real schema's UNIQUE (sync_account_id, remote_id)
// constraint, so a test can't accidentally link two different persons to
// the same remote record without noticing.
func (s *memLinkStore) Upsert(_ context.Context, link *contactsync.RecordLink) error {
	for _, existing := range s.links {
		if existing.SyncAccountID == link.SyncAccountID && existing.RemoteID == link.RemoteID && existing.PersonID != link.PersonID {
			return fmt.Errorf("remote id %s already linked to a different person on this account", link.RemoteID)
		}
	}
	s.links[linkKey(link.SyncAccountID, link.PersonID)] = link
	return nil
}

func (s *memLinkStore) Delete(_ context.Context, accountID, personID uuid.UUID) error {
	delete(s.links, linkKey(accountID, personID))
	return nil
}

// TestMergeRemoteRecordRecreatesAfterTombstonedResourceNameConflict is a
// faster, DB-free companion to TestScenario_DeletedInGoogleButEditedLocally,
// exercising mergeRemoteRecord directly against an in-memory personService
// fake instead of a real Postgres-backed one.
func TestMergeRemoteRecordRecreatesAfterTombstonedResourceNameConflict(t *testing.T) {
	server := newFakeGoogleServer()
	defer server.Close()

	localID := uuid.New()
	local := &person.Person{ID: localID, FirstName: "Barbara", LastName: "Liskov", UpdatedAt: time.Now()}
	people := &relPersonService{stubPersonService: stubPersonService{t: t}, getResult: local}
	links := newMemLinkStore()
	accountID := uuid.New()

	resourceName := server.seed(googlePerson{Names: []googleName{{GivenName: "Barbara", FamilyName: "Liskov"}}})
	oldTime := time.Now().Add(-time.Hour)
	server.delete(resourceName, oldTime)

	adapter := &Adapter{
		cfg:    Config{PeopleBaseURL: server.URL},
		http:   http.DefaultClient,
		people: people,
		links:  links,
		logger: slog.Default(),
	}

	remote := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: resourceName,
			Tombstone:  contactsync.Tombstone{Deleted: true, UpdatedAt: oldTime},
			Fields: map[string]contactsync.FieldState{
				"local_id":           {IsSet: true, Value: localID.String()},
				"_google_updated_at": {IsSet: true, Value: oldTime.UTC().Format(time.RFC3339Nano)},
			},
		},
	}

	var pending []pendingRelationship
	if err := adapter.mergeRemoteRecord(context.Background(), accountID, contactsync.AuthSession{}, remote, &pending); err != nil {
		t.Fatalf("mergeRemoteRecord: %v", err)
	}

	link, err := links.Get(context.Background(), accountID, localID)
	if err != nil {
		t.Fatalf("expected a new link to be recorded: %v", err)
	}
	if link.RemoteID == "" || link.RemoteID == resourceName {
		t.Errorf("expected a new resourceName, got %q (old was %q)", link.RemoteID, resourceName)
	}
	if _, ok := server.get(link.RemoteID); !ok {
		t.Errorf("expected the new resourceName %q to exist", link.RemoteID)
	}
}

// TestSyncRejectsConcurrentRunsForSameAccount guards a real production
// incident: a large contact list under heavy rate-limiting can take far
// longer than the scheduler's tick interval, so the periodic due-account
// scan and the "sync immediately after connecting" background trigger could
// both invoke Sync() for the same account before either finished and
// persisted LastSyncedAt/SyncCursor. Two overlapping full pulls each treat
// the other's not-yet-committed local-ID metadata as absent, and
// findUnlinkedMatch excludes a match already linked to this account, so the
// second pass ended up creating a duplicate Person for nearly every
// contact. Sync() must reject a second concurrent call for the same account
// outright rather than let two pulls race.
func TestSyncRejectsConcurrentRunsForSameAccount(t *testing.T) {
	sc := newScenario(t)
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Con", FamilyName: "Current"}}})

	ready := make(chan struct{})
	release := make(chan struct{})
	sc.server.blockNextList(ready, release)

	var wg1, wg2 sync.WaitGroup
	results := make([]error, 2)
	wg1.Add(1)
	go func() {
		defer wg1.Done()
		results[0] = sc.adapter.Sync(sc.ctx, sc.account, contactsync.Job{})
	}()

	<-ready // the first Sync() call is now blocked inside its list request

	wg2.Add(1)
	go func() {
		defer wg2.Done()
		results[1] = sc.adapter.Sync(sc.ctx, sc.account, contactsync.Job{})
	}()
	wg2.Wait() // the second call must return immediately without blocking

	close(release)
	wg1.Wait() // let the (unblocked) first call finish normally

	if results[0] != nil {
		t.Fatalf("first Sync() = %v, want nil", results[0])
	}
	if results[1] != nil {
		t.Fatalf("second (concurrent) Sync() = %v, want nil (skipped, not an error)", results[1])
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	count := 0
	for _, p := range people {
		if p.FirstName == "Con" && p.LastName == "Current" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 Con Current, got %d: %+v", count, people)
	}
}

// TestSyncJobScopedCallReturnsRetryableErrorWhenAccountAlreadySyncing guards
// against a job's edit being silently dropped: a job-scoped Sync() call that
// loses the same-account race above must not return nil like a plain
// periodic/full sync does - the caller (Runner.runJob) would otherwise mark
// the job "done" even though syncLocalJob never ran and the edit was never
// pushed for that account. It must return ErrSyncInProgress so the job's
// existing retry/backoff machinery tries again shortly instead.
func TestSyncJobScopedCallReturnsRetryableErrorWhenAccountAlreadySyncing(t *testing.T) {
	sc := newScenario(t)
	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Race", FamilyName: "Job"}}})

	ready := make(chan struct{})
	release := make(chan struct{})
	sc.server.blockNextList(ready, release)

	var wg1, wg2 sync.WaitGroup
	var firstErr, secondErr error
	wg1.Add(1)
	go func() {
		defer wg1.Done()
		firstErr = sc.adapter.Sync(sc.ctx, sc.account, contactsync.Job{})
	}()

	<-ready // the first Sync() call is now blocked inside its list request

	wg2.Add(1)
	go func() {
		defer wg2.Done()
		// A job-scoped call (PersonID set), unlike the plain full-sync case.
		secondErr = sc.adapter.Sync(sc.ctx, sc.account, contactsync.Job{PersonID: uuid.New()})
	}()
	wg2.Wait() // the second call must return immediately without blocking

	close(release)
	wg1.Wait() // let the (unblocked) first call finish normally

	if firstErr != nil {
		t.Fatalf("first Sync() = %v, want nil", firstErr)
	}
	if !errors.Is(secondErr, ErrSyncInProgress) {
		t.Fatalf("second (job-scoped, concurrent) Sync() = %v, want ErrSyncInProgress", secondErr)
	}
}

// TestPullRemoteRefreshesExpiringTokenMidRun guards a real production
// incident: a large/slow pull (heavy 429 backoff) can outlive the access
// token's remaining lifetime, since previously the only refresh check
// happened once at the very top of Sync() - a request made later in the
// same run then failed with 401 UNAUTHENTICATED even though the account's
// refresh token was perfectly valid. pullRemote is called directly here
// (bypassing Sync()'s own top-level refresh) so any refresh-endpoint call
// proves pullRemote itself now re-checks/refreshes before fetching a page.
func TestPullRemoteRefreshesExpiringTokenMidRun(t *testing.T) {
	sc := newScenario(t)

	refreshCalls := 0
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "refreshed-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenServer.Close()
	sc.adapter.cfg.TokenURL = tokenServer.URL
	sc.adapter.cfg.ClientID = "test-client"
	sc.adapter.cfg.ClientSecret = "test-secret"

	sc.server.seed(googlePerson{Names: []googleName{{GivenName: "Ada", FamilyName: "Lovelace"}}})

	refreshToken := "test-refresh-token"
	expired := time.Now().Add(-time.Hour)
	sc.account.RefreshToken = &refreshToken
	sc.account.ExpiresAt = &expired

	session, err := sessionFromAccount(sc.account)
	if err != nil {
		t.Fatalf("sessionFromAccount: %v", err)
	}

	if _, _, _, err := sc.adapter.pullRemote(sc.ctx, &sc.account, session, ""); err != nil {
		t.Fatalf("pullRemote: %v", err)
	}

	if refreshCalls == 0 {
		t.Fatal("expected pullRemote to refresh the expiring access token before fetching a page")
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, ok := findPersonByName(t, people, "Ada", "Lovelace"); !ok {
		t.Fatal("expected the pull to still succeed after refreshing mid-run")
	}
}

// TestPullRemoteTerminatesAcrossMultiplePages guards a real production
// incident: a pull with more than one page of contacts never reached
// HasMore=false and ran for 10+ hours, because the second and later page
// requests sent Google's nextPageToken value through the syncToken query
// parameter instead of pageToken - an invalid/unrecognized syncToken made
// Google silently restart the whole listing from the beginning every time.
// Seeds enough contacts to force multiple pages and asserts the pull
// actually terminates (bounded number of list calls) with every contact
// imported exactly once.
func TestPullRemoteTerminatesAcrossMultiplePages(t *testing.T) {
	sc := newScenario(t)
	sc.server.setListPageSize(2)

	const total = 5
	for i := 0; i < total; i++ {
		sc.server.seed(googlePerson{Names: []googleName{{GivenName: fmt.Sprintf("Person%d", i), FamilyName: "Test"}}})
	}

	if err := sc.sync(contactsync.Job{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// 5 contacts at 2 per page is 3 pages; allow a little slack but this
	// must be small and bounded - the old bug made it grow without limit.
	if calls := sc.server.listCallCount(); calls == 0 || calls > 10 {
		t.Fatalf("listCallCount = %d, want a small bounded number (~3), not endless restarts", calls)
	}

	people, _, err := sc.people.List(sc.ctx, person.ListParams{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	count := 0
	for _, p := range people {
		if p.LastName == "Test" {
			count++
		}
	}
	if count != total {
		t.Fatalf("imported %d persons, want exactly %d (one per seeded contact)", count, total)
	}
}
