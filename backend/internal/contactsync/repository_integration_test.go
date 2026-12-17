//go:build integration

package contactsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/secretbox"
)

func TestListDueRetriesErrorAccountsAtConfiguredInterval(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createSyncTestUser(t, ctx, pool, "due-error-accounts")
	repo := NewRepository(pool)
	now := time.Now().UTC()
	for _, tc := range []struct {
		name   string
		status string
		age    time.Duration
		want   bool
	}{
		{"stale-error", "error", 6 * time.Minute, true},
		{"recent-error", "error", time.Minute, false},
		{"reconnect", "reconnect_required", time.Hour, false},
		{"connected", "connected", time.Minute, true},
	} {
		account, err := repo.Create(authn.WithUserID(ctx, owner), &Account{
			Provider: "google", ProviderAccountID: tc.name, Status: tc.status, SyncFrequencyMinutes: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", account.ID) })
		if _, err := pool.Exec(ctx, "UPDATE sync_accounts SET updated_at = $2 WHERE id = $1", account.ID, now.Add(-tc.age)); err != nil {
			t.Fatal(err)
		}
		due, err := repo.ListDue(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, candidate := range due {
			found = found || candidate.ID == account.ID
		}
		if found != tc.want {
			t.Errorf("%s due = %v, want %v", tc.name, found, tc.want)
		}
	}
}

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

func createSyncTestUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, subject string) uuid.UUID {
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

func createSyncTestPerson(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ownerID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `INSERT INTO persons (owner_id, first_name, last_name, display_name) VALUES ($1, 'Link', 'Test', 'Link Test') RETURNING id`, ownerID).Scan(&id)
	if err != nil {
		t.Fatalf("creating test person: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM persons WHERE id = $1", id) })
	return id
}

func TestPendingMembershipRequiresCurrentPersonRevision(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createSyncTestUser(t, ctx, pool, "membership-revision-"+uuid.NewString())
	personID := createSyncTestPerson(t, ctx, pool, owner)
	account, err := NewRepository(pool).Create(authn.WithUserID(ctx, owner), &Account{
		Provider: "google", ProviderAccountID: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id=$1", account.ID) })
	links := NewRecordLinkRepository(pool)
	if _, err := links.MarkMembershipPending(ctx, account.ID, personID); err != nil {
		t.Fatal(err)
	}
	var oldRevision, newRevision time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM persons WHERE id=$1`, personID).Scan(&oldRevision); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `UPDATE persons SET updated_at=updated_at+interval '1 second' WHERE id=$1 RETURNING updated_at`, personID).Scan(&newRevision); err != nil {
		t.Fatal(err)
	}
	if err := links.ClearMembershipPending(ctx, account.ID, personID, oldRevision); !errors.Is(err, ErrMembershipRevisionChanged) {
		t.Fatalf("stale revision returned %v, want ErrMembershipRevisionChanged", err)
	}
	pending, err := links.ListPendingMemberships(ctx, account.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("concurrent edit lost pending retry: pending=%v err=%v", pending, err)
	}
	if err := links.ClearMembershipPending(ctx, account.ID, personID, newRevision); err != nil {
		t.Fatal(err)
	}
	pending, err = links.ListPendingMemberships(ctx, account.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("current revision did not clear retry: pending=%v err=%v", pending, err)
	}
}

func TestRecordLinkBaselineIsolationAndConflicts(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	ownerA := createSyncTestUser(t, ctx, pool, "baseline-owner-a")
	ownerB := createSyncTestUser(t, ctx, pool, "baseline-owner-b")
	personID := createSyncTestPerson(t, ctx, pool, ownerA)
	accounts := NewRepository(pool)
	links := NewRecordLinkRepository(pool)
	accountA, err := accounts.Create(authn.WithUserID(ctx, ownerA), &Account{Provider: "google", ProviderAccountID: "baseline-a"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", accountA.ID) })
	accountB, err := accounts.Create(authn.WithUserID(ctx, ownerB), &Account{Provider: "google", ProviderAccountID: "baseline-b"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", accountB.ID) })
	for _, entry := range []struct {
		account uuid.UUID
		remote  string
		value   string
	}{{accountA.ID, "remote-a", `{"value":"a"}`}, {accountB.ID, "remote-b", `{"value":"b"}`}} {
		if err := links.Upsert(ctx, &RecordLink{SyncAccountID: entry.account, PersonID: personID, RemoteID: entry.remote}); err != nil {
			t.Fatal(err)
		}
		link, err := links.Get(ctx, entry.account, personID)
		if err != nil || len(link.Baseline) != 0 || link.BaselineRevision != 0 {
			t.Fatalf("new baseline = %+v, err=%v", link, err)
		}
		if err := links.SetBaseline(ctx, link.ID, link.BaselineRevision, json.RawMessage(entry.value)); err != nil {
			t.Fatal(err)
		}
		if err := links.SetBaseline(ctx, link.ID, link.BaselineRevision, json.RawMessage(`{"value":"stale"}`)); !errors.Is(err, ErrBaselineConflict) {
			t.Fatalf("stale write = %v", err)
		}
	}
	a, err := links.GetByRemoteID(ctx, accountA.ID, "remote-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountA.ID, PersonID: personID, RemoteID: "remote-a"}); err != nil {
		t.Fatal(err)
	}
	same, err := links.Get(ctx, accountA.ID, personID)
	if err != nil || string(same.Baseline) != `{"value": "a"}` || same.BaselineRevision != a.BaselineRevision {
		t.Fatalf("same link baseline = %+v, err=%v", same, err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountA.ID, PersonID: personID, RemoteID: "replacement"}); err != nil {
		t.Fatal(err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountA.ID, PersonID: personID, RemoteID: "remote-a"}); err != nil {
		t.Fatal(err)
	}
	if err := links.SetBaseline(ctx, a.ID, a.BaselineRevision, json.RawMessage(`{"value":"stale"}`)); !errors.Is(err, ErrBaselineConflict) {
		t.Fatalf("write after replacement = %v", err)
	}
	a, err = links.Get(ctx, accountA.ID, personID)
	if err != nil || len(a.Baseline) != 0 {
		t.Fatalf("replacement baseline = %+v, err=%v", a, err)
	}
	b, err := links.Get(ctx, accountB.ID, personID)
	if err != nil || string(b.Baseline) != `{"value": "b"}` {
		t.Fatalf("other account baseline = %+v, err=%v", b, err)
	}
	for _, invalid := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`[]`), json.RawMessage(`{`)} {
		if err := links.SetBaseline(ctx, a.ID, a.BaselineRevision, invalid); err == nil {
			t.Fatalf("accepted invalid baseline %q", invalid)
		}
	}
	results := make(chan error, 2)
	for _, value := range []string{`{"value":"first"}`, `{"value":"second"}`} {
		go func(value string) {
			results <- links.SetBaseline(ctx, a.ID, a.BaselineRevision, json.RawMessage(value))
		}(value)
	}
	successes, conflicts := 0, 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if errors.Is(err, ErrBaselineConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent writes: %d successes, %d conflicts", successes, conflicts)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM sync_record_links WHERE id = $1", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountA.ID, PersonID: personID, RemoteID: "remote-a"}); err != nil {
		t.Fatal(err)
	}
	if err := links.SetBaseline(ctx, a.ID, a.BaselineRevision, json.RawMessage(`{"value":"stale"}`)); !errors.Is(err, ErrBaselineConflict) {
		t.Fatalf("write after deletion and recreation = %v", err)
	}
}

// TestRepositoryListLinkedToPerson guards the cross-owner sync fan-out
// feature: a shared contact synced to two different accounts' own Google
// connections must resolve to *both* sync accounts regardless of which
// owner each was created under, and must not include unrelated accounts.
func TestRepositoryListLinkedToPerson(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	links := NewRecordLinkRepository(pool)
	ctx := context.Background()

	ownerA := createSyncTestUser(t, ctx, pool, "link-owner-a")
	ownerB := createSyncTestUser(t, ctx, pool, "link-owner-b")
	personID := createSyncTestPerson(t, ctx, pool, ownerA)
	unrelatedPersonID := createSyncTestPerson(t, ctx, pool, ownerA)

	accountA, err := repo.Create(authn.WithUserID(ctx, ownerA), &Account{Provider: "google", ProviderAccountID: "link-google-a"})
	if err != nil {
		t.Fatalf("create account A: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", accountA.ID) })

	accountB, err := repo.Create(authn.WithUserID(ctx, ownerB), &Account{Provider: "google", ProviderAccountID: "link-google-b"})
	if err != nil {
		t.Fatalf("create account B: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", accountB.ID) })

	unrelatedAccount, err := repo.Create(authn.WithUserID(ctx, ownerA), &Account{Provider: "google", ProviderAccountID: "link-google-unrelated"})
	if err != nil {
		t.Fatalf("create unrelated account: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", unrelatedAccount.ID) })

	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountA.ID, PersonID: personID, RemoteID: "remote-a"}); err != nil {
		t.Fatalf("link account A: %v", err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: accountB.ID, PersonID: personID, RemoteID: "remote-b"}); err != nil {
		t.Fatalf("link account B: %v", err)
	}
	if err := links.Upsert(ctx, &RecordLink{SyncAccountID: unrelatedAccount.ID, PersonID: unrelatedPersonID, RemoteID: "remote-unrelated"}); err != nil {
		t.Fatalf("link unrelated account: %v", err)
	}

	got, err := repo.ListLinkedToPerson(ctx, personID)
	if err != nil {
		t.Fatalf("ListLinkedToPerson: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListLinkedToPerson returned %d accounts, want 2: %+v", len(got), got)
	}
	seen := map[uuid.UUID]bool{}
	for _, a := range got {
		seen[a.ID] = true
	}
	if !seen[accountA.ID] || !seen[accountB.ID] {
		t.Fatalf("expected both accountA and accountB, got %+v", got)
	}
	if seen[unrelatedAccount.ID] {
		t.Fatalf("unrelated account leaked into results: %+v", got)
	}
}

// TestRepositoryListSharedWithAccountsForPerson guards the edit-propagation
// feature: editing a Person shared with another account must be able to
// reach that recipient's own connected accounts even before any of them
// have ever linked/synced this particular record - ListLinkedToPerson alone
// can't see them yet in that case.
func TestRepositoryListSharedWithAccountsForPerson(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	owner := createSyncTestUser(t, ctx, pool, "share-owner")
	recipient := createSyncTestUser(t, ctx, pool, "share-recipient")
	stranger := createSyncTestUser(t, ctx, pool, "share-stranger")
	personID := createSyncTestPerson(t, ctx, pool, owner)

	recipientAccount, err := repo.Create(authn.WithUserID(ctx, recipient), &Account{Provider: "google", ProviderAccountID: "share-google-recipient"})
	if err != nil {
		t.Fatalf("create recipient account: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", recipientAccount.ID) })

	strangerAccount, err := repo.Create(authn.WithUserID(ctx, stranger), &Account{Provider: "google", ProviderAccountID: "share-google-stranger"})
	if err != nil {
		t.Fatalf("create stranger account: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", strangerAccount.ID) })

	if _, err := pool.Exec(ctx, `INSERT INTO person_shares (person_id, shared_with_user_id) VALUES ($1, $2)`, personID, recipient); err != nil {
		t.Fatalf("creating share: %v", err)
	}

	got, err := repo.ListSharedWithAccountsForPerson(ctx, personID)
	if err != nil {
		t.Fatalf("ListSharedWithAccountsForPerson: %v", err)
	}
	if len(got) != 1 || got[0].ID != recipientAccount.ID {
		t.Fatalf("ListSharedWithAccountsForPerson = %+v, want only recipient's account %v", got, recipientAccount.ID)
	}
}

// TestJobRepositoryListPendingRetriesFailedJobsWithBackoff guards the retry
// mechanism: a failed job must not be retried immediately (respecting its
// exponential backoff window), must be retried once that window elapses, and
// must stop being retried once MaxJobAttempts is reached (a dead letter).
func TestJobRepositoryListPendingRetriesFailedJobsWithBackoff(t *testing.T) {
	pool := newTestPool(t)
	jobs := NewJobRepository(pool)
	ctx := context.Background()
	owner := createSyncTestUser(t, ctx, pool, "job-backoff-owner")
	personID := createSyncTestPerson(t, ctx, pool, owner)

	job, err := jobs.Create(ctx, &Job{PersonID: personID, Kind: ChangeKindUpdated})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_jobs WHERE id = $1", job.ID) })

	if err := jobs.MarkFailed(ctx, job.ID, "boom"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	pending, err := jobs.ListPending(ctx, 50)
	if err != nil {
		t.Fatalf("list pending (fresh failure): %v", err)
	}
	for _, p := range pending {
		if p.ID == job.ID {
			t.Fatalf("job retried before its backoff window elapsed: %+v", p)
		}
	}

	// Backdate updated_at past the 1-attempt (2 minute) backoff window.
	if _, err := pool.Exec(ctx, "UPDATE sync_jobs SET updated_at = now() - interval '10 minutes' WHERE id = $1", job.ID); err != nil {
		t.Fatalf("backdating job: %v", err)
	}
	pending, err = jobs.ListPending(ctx, 50)
	if err != nil {
		t.Fatalf("list pending (after backoff): %v", err)
	}
	found := false
	for _, p := range pending {
		if p.ID == job.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected job to be retried after its backoff window elapsed, got %+v", pending)
	}

	// Exhaust attempts: once at MaxJobAttempts, it must never be retried again.
	if _, err := pool.Exec(ctx, "UPDATE sync_jobs SET attempts = $2, updated_at = now() - interval '1000 minutes' WHERE id = $1", job.ID, MaxJobAttempts); err != nil {
		t.Fatalf("exhausting attempts: %v", err)
	}
	pending, err = jobs.ListPending(ctx, 50)
	if err != nil {
		t.Fatalf("list pending (exhausted): %v", err)
	}
	for _, p := range pending {
		if p.ID == job.ID {
			t.Fatalf("dead-lettered job was retried past MaxJobAttempts: %+v", p)
		}
	}
}

func TestJobRepositoryDoesNotScheduleSupersededJobs(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createSyncTestUser(t, ctx, pool, "superseded-job-owner")
	ownerCtx := authn.WithUserID(ctx, owner)
	personID := createSyncTestPerson(t, ctx, pool, owner)
	jobs := NewJobRepository(pool)
	job, err := jobs.Create(ownerCtx, &Job{PersonID: personID, Kind: ChangeKindUpdated, Status: JobStatusSuperseded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_jobs WHERE id = $1", job.ID) })

	pending, err := jobs.ListPending(ownerCtx, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range pending {
		if entry.ID == job.ID {
			t.Fatal("superseded job was scheduled")
		}
	}
}

func TestJobRepositoryDefersWithoutConsumingAttemptsAndKeepsDeliveries(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := createSyncTestUser(t, ctx, pool, "deferred-job-owner")
	other := createSyncTestUser(t, ctx, pool, "deferred-job-other")
	ownerCtx := authn.WithUserID(ctx, owner)
	personID := createSyncTestPerson(t, ctx, pool, owner)
	accounts := NewRepository(pool)
	account, err := accounts.Create(ownerCtx, &Account{Provider: "google", ProviderAccountID: "deferred-job-google"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", account.ID) })
	jobs := NewJobRepository(pool)
	job, err := jobs.Create(ownerCtx, &Job{PersonID: personID, Kind: ChangeKindUpdated})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.MarkFailed(ownerCtx, job.ID, "real failure"); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Defer(authn.WithUserID(ctx, other), job.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deferring another owner's job: %v", err)
	}
	for range 2 {
		if err := jobs.Defer(ownerCtx, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	var status string
	var attempts int
	if err := pool.QueryRow(ctx, "SELECT status, attempts FROM sync_jobs WHERE id = $1", job.ID).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != JobStatusDeferred || attempts != 1 {
		t.Fatalf("deferred state = %s attempts=%d", status, attempts)
	}
	count, err := jobs.CountPendingForPerson(ctx, &owner, personID)
	if err != nil || count != 1 {
		t.Fatalf("pending count = %d, err=%v", count, err)
	}
	list, err := jobs.ListPending(ownerCtx, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range list {
		if pending.ID == job.ID {
			t.Fatal("deferred job returned before its delay")
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE sync_jobs SET updated_at = now() - interval '1 minute' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	list, err = jobs.ListPending(ownerCtx, 50)
	if err != nil || len(list) != 1 || list[0].ID != job.ID {
		t.Fatalf("deferred job after delay = %+v, err=%v", list, err)
	}
	for range 2 {
		if err := jobs.MarkDelivered(ownerCtx, job.ID, account.ID); err != nil {
			t.Fatal(err)
		}
	}
	delivered, err := jobs.DeliveredAccounts(ownerCtx, job.ID)
	if err != nil || len(delivered) != 1 || !delivered[account.ID] {
		t.Fatalf("deliveries = %v, err=%v", delivered, err)
	}
	if err := jobs.Delete(ownerCtx, job.ID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM sync_job_deliveries WHERE job_id = $1", job.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("deliveries after job deletion = %d, err=%v", remaining, err)
	}
}

// TestUpdateSyncStateDoesNotClobberUserSettings guards a real production
// incident: a user changed sync_frequency_minutes via PATCH /sync-accounts
// while a long-running Sync() was still in flight for that account (a
// large/rate-limited pull can run for hours, holding its own in-memory
// Account snapshot from before the user's change the whole time). When
// that in-flight run later persisted its own sync state (token refresh,
// or the final "sync finished" update), the old blanket Update wrote back
// its own stale sync_frequency_minutes/display_name too, silently
// reverting the user's change. UpdateSyncState must never touch those
// user-editable fields, only sync execution state.
func TestUpdateSyncStateDoesNotClobberUserSettings(t *testing.T) {
	pool := newTestPool(t)
	repo := NewRepository(pool)
	ctx := context.Background()

	name := "Original Name"
	created, err := repo.Create(ctx, &Account{
		Provider:             "google",
		ProviderAccountID:    "sync-state-test-" + uuid.NewString(),
		DisplayName:          &name,
		SyncFrequencyMinutes: 5,
		Status:               "connected",
	})
	if err != nil {
		t.Fatalf("creating account: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM sync_accounts WHERE id = $1", created.ID) })

	// Simulate a long-running Sync() call that loaded its own snapshot
	// before the user's settings change below.
	stale := *created

	// The user changes their settings via the API while that sync is
	// still (conceptually) in flight.
	newName := "User Renamed This"
	created.DisplayName = &newName
	created.SyncFrequencyMinutes = 60
	if _, err := repo.Update(ctx, created); err != nil {
		t.Fatalf("simulating user PATCH: %v", err)
	}

	// The stale in-flight sync now persists its own sync-execution state
	// using its old snapshot.
	token := "refreshed-token"
	stale.AccessToken = &token
	if _, err := repo.UpdateSyncState(ctx, &stale); err != nil {
		t.Fatalf("UpdateSyncState: %v", err)
	}

	got, err := repo.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.SyncFrequencyMinutes != 60 {
		t.Errorf("SyncFrequencyMinutes = %d, want 60 (must survive the stale sync's UpdateSyncState call)", got.SyncFrequencyMinutes)
	}
	if got.DisplayName == nil || *got.DisplayName != newName {
		t.Errorf("DisplayName = %v, want %q (must survive the stale sync's UpdateSyncState call)", got.DisplayName, newName)
	}
	if got.AccessToken == nil || *got.AccessToken != token {
		t.Errorf("AccessToken = %v, want %q (UpdateSyncState must still persist its own fields)", got.AccessToken, token)
	}
}

// TestRepositoryEncryptsTokensAtRest checks that OAuth tokens never reach the
// database as plaintext once a cipher is configured, and that rows stored
// before encryption was enabled are encrypted without breaking reads.
func TestRepositoryEncryptsTokensAtRest(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	box, err := secretbox.New(bytes.Repeat([]byte{9}, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	plainRepo := NewRepository(pool)
	repo := NewRepository(pool, WithTokenCipher(box))
	owner := createSyncTestUser(t, ctx, pool, "token-crypto-owner")
	ownerCtx := authn.WithUserID(ctx, owner)

	rawTokens := func(id uuid.UUID) (string, string) {
		t.Helper()
		var access, refresh string
		if err := pool.QueryRow(ctx, `SELECT access_token, refresh_token FROM sync_accounts WHERE id = $1`, id).Scan(&access, &refresh); err != nil {
			t.Fatal(err)
		}
		return access, refresh
	}
	access, refresh := "ya29.access", "1//refresh"

	created, err := repo.Create(ownerCtx, &Account{Provider: "google", ProviderAccountID: "crypto-new", AccessToken: &access, RefreshToken: &refresh})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", created.ID) })
	if *created.AccessToken != access || *created.RefreshToken != refresh {
		t.Fatal("Create must return plaintext tokens")
	}
	if a, r := rawTokens(created.ID); !secretbox.IsSealed(a) || !secretbox.IsSealed(r) {
		t.Fatalf("tokens stored as plaintext: %q %q", a, r)
	}
	got, err := repo.GetByID(ownerCtx, created.ID)
	if err != nil || *got.AccessToken != access || *got.RefreshToken != refresh {
		t.Fatalf("GetByID = %+v, %v", got, err)
	}
	if _, err := plainRepo.GetByID(ownerCtx, created.ID); !errors.Is(err, secretbox.ErrNoKey) {
		t.Fatalf("reading encrypted tokens without a key: want ErrNoKey, got %v", err)
	}

	newAccess := "ya29.refreshed"
	got.AccessToken = &newAccess
	if _, err := repo.UpdateSyncState(ownerCtx, got); err != nil {
		t.Fatalf("UpdateSyncState: %v", err)
	}
	if a, _ := rawTokens(created.ID); !secretbox.IsSealed(a) {
		t.Fatalf("UpdateSyncState stored plaintext: %q", a)
	}

	legacy, err := plainRepo.Create(ownerCtx, &Account{Provider: "google", ProviderAccountID: "crypto-legacy", AccessToken: &access, RefreshToken: &refresh})
	if err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM sync_accounts WHERE id = $1", legacy.ID) })
	if a, _ := rawTokens(legacy.ID); a != access {
		t.Fatalf("legacy row should start as plaintext, got %q", a)
	}
	if got, err := repo.GetByID(ownerCtx, legacy.ID); err != nil || *got.RefreshToken != refresh {
		t.Fatalf("reading legacy plaintext with a key: %+v, %v", got, err)
	}
	n, err := repo.EncryptPlaintextTokens(ctx)
	if err != nil || n < 1 {
		t.Fatalf("EncryptPlaintextTokens = %d, %v", n, err)
	}
	if a, r := rawTokens(legacy.ID); !secretbox.IsSealed(a) || !secretbox.IsSealed(r) {
		t.Fatalf("legacy tokens not encrypted: %q %q", a, r)
	}
	if got, err := repo.GetByID(ownerCtx, legacy.ID); err != nil || *got.AccessToken != access {
		t.Fatalf("reading re-encrypted legacy row: %+v, %v", got, err)
	}
	if n, err := repo.EncryptPlaintextTokens(ctx); err != nil || n != 0 {
		t.Fatalf("second EncryptPlaintextTokens = %d, %v; want 0", n, err)
	}
}
