package person

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/scottfridlund/contacts/backend/internal/authn"
	"github.com/scottfridlund/contacts/backend/internal/contactsync"
)

// memStore is an in-memory store implementation for unit tests.
type memStore struct {
	items          map[uuid.UUID]*Person
	relationships  []storedRelationship
	shares         []storedShare
	forceDeleteErr error
}

func (m *memStore) ExportContacts(ctx context.Context) ([]ExportContact, error) {
	people, _, err := m.List(ctx, ListParams{})
	if err != nil {
		return nil, err
	}
	result := make([]ExportContact, 0, len(people))
	for _, p := range people {
		rels, err := m.ListRelationships(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		result = append(result, ExportContact{Person: p, Relationships: rels})
	}
	return result, nil
}

type storedShare struct {
	id          uuid.UUID
	personID    uuid.UUID
	email       string
	displayName string
	recipientID uuid.UUID
}

type storedRelationship struct {
	id              uuid.UUID
	personID        uuid.UUID
	relatedPersonID *uuid.UUID
	relatedName     *string
	relType         RelationType
}

type memNotifier struct {
	events []contactsync.PersonChange
}

func TestNamePresentationCreateUpdateAndClear(t *testing.T) {
	ctx := context.Background()
	notifier := &memNotifier{}
	svc := NewService(newMemStore(), notifier)
	override, annotation, suffix := "Johnny Doe", "Neighbor", "Jr."
	p, validation, err := svc.Create(ctx, CreateInput{FirstName: "John", LastName: "Doe", Suffix: &suffix, DisplayNameOverride: &override, Annotation: &annotation})
	if err != nil || validation.HasErrors() || p.DisplayName != "Johnny Doe (Neighbor)" {
		t.Fatalf("create = %+v, %v, %v", p, validation, err)
	}
	snapshot := notifier.events[0].Snapshot
	if snapshot.DisplayNameOverride == nil || *snapshot.DisplayNameOverride != override || snapshot.Annotation == nil || *snapshot.Annotation != annotation {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	first := "Jonathan"
	p, validation, err = svc.Update(ctx, p.ID, UpdateInput{FirstName: &first, FirstNameSet: true})
	if err != nil || validation.HasErrors() || p.DisplayName != "Johnny Doe (Neighbor)" {
		t.Fatalf("preserve = %+v, %v, %v", p, validation, err)
	}
	p, validation, err = svc.Update(ctx, p.ID, UpdateInput{DisplayNameOverrideSet: true})
	if err != nil || validation.HasErrors() || p.DisplayName != "Jonathan Doe Jr. (Neighbor)" || p.DisplayNameOverride != nil {
		t.Fatalf("clear override = %+v, %v, %v", p, validation, err)
	}
	p, validation, err = svc.Update(ctx, p.ID, UpdateInput{AnnotationSet: true, LastName: new(string), LastNameSet: true})
	if err != nil || validation.HasErrors() || p.DisplayName != "Jonathan Jr." || p.Annotation != nil {
		t.Fatalf("clear annotation = %+v, %v, %v", p, validation, err)
	}
}

func TestNamePresentationValidation(t *testing.T) {
	valid := strings.Repeat("é", 127) + "a"
	invalid := valid + "a"
	for _, field := range []string{"display_name_override", "annotation"} {
		in := CreateInput{FirstName: "John"}
		update := UpdateInput{}
		if field == "display_name_override" {
			in.DisplayNameOverride = &valid
			update.DisplayNameOverride, update.DisplayNameOverrideSet = &invalid, true
		} else {
			in.Annotation = &valid
			update.Annotation, update.AnnotationSet = &invalid, true
		}
		if errs := ValidateCreate(in); errs.HasErrors() {
			t.Fatalf("%s valid: %v", field, errs)
		}
		errs := ValidateUpdate(update)
		if len(errs) != 1 || errs[0].Field != field {
			t.Fatalf("%s invalid: %v", field, errs)
		}
	}
}

func TestNamePresentationNormalizesBlankInputs(t *testing.T) {
	ctx := context.Background()
	notifier := &memNotifier{}
	svc := NewService(newMemStore(), notifier)
	blank, override, annotation := " \t\u2003", "  Johnny  ", "  Neighbor  "
	p, errs, err := svc.Create(ctx, CreateInput{FirstName: "John", DisplayNameOverride: &blank, Annotation: &blank})
	if err != nil || errs.HasErrors() || p.DisplayNameOverride != nil || p.Annotation != nil || p.DisplayName != "John" {
		t.Fatalf("blank create: %+v %v %v", p, errs, err)
	}
	p, errs, err = svc.Update(ctx, p.ID, UpdateInput{DisplayNameOverride: &override, DisplayNameOverrideSet: true, Annotation: &annotation, AnnotationSet: true})
	if err != nil || errs.HasErrors() || p.DisplayNameOverride == nil || *p.DisplayNameOverride != override || p.Annotation == nil || *p.Annotation != annotation {
		t.Fatalf("nonblank patch: %+v %v %v", p, errs, err)
	}
	p, errs, err = svc.Update(ctx, p.ID, UpdateInput{DisplayNameOverride: &blank, DisplayNameOverrideSet: true, Annotation: &blank, AnnotationSet: true})
	if err != nil || errs.HasErrors() || p.DisplayNameOverride != nil || p.Annotation != nil || p.DisplayName != "John" {
		t.Fatalf("blank patch: %+v %v %v", p, errs, err)
	}
	snapshot := notifier.events[len(notifier.events)-1].Snapshot
	if snapshot.DisplayNameOverride != nil || snapshot.Annotation != nil {
		t.Fatalf("blank snapshot: %+v", snapshot)
	}
	p, errs, err = svc.Create(ctx, CreateInput{FirstName: "John", DisplayNameOverride: &override, Annotation: &annotation})
	if err != nil || errs.HasErrors() || p.DisplayNameOverride == nil || *p.DisplayNameOverride != override || p.Annotation == nil || *p.Annotation != annotation {
		t.Fatalf("nonblank create: %+v %v %v", p, errs, err)
	}
}

func TestReservedPresentationPrefixPreservesExistingFields(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	svc := NewService(store)
	for _, key := range []string{
		ReservedNamePresentationPrefix + "_1", " " + ReservedNamePresentationPrefix,
		ReservedGoogleNameFieldPrefix + "FirstName", ReservedGooglePronounsKey, LegacyGooglePronounsKey,
		ReservedGoogleSyncMetadataKey, LegacyGoogleLocalIDKey,
	} {
		_, errs, err := svc.Create(ctx, CreateInput{FirstName: "John", CustomFields: map[string]any{key: "new"}})
		if err != nil || len(errs) != 1 {
			t.Fatalf("create reserved key %q: %v %v", key, errs, err)
		}
	}
	key := ReservedNamePresentationPrefix + "_1"
	var errs ValidationErrors
	var err error
	p, _ := store.Create(ctx, &Person{FirstName: "John", DisplayName: "John", CustomFields: map[string]any{key: "legacy"}})
	p, errs, err = svc.Update(ctx, p.ID, UpdateInput{CustomFieldsSet: true, CustomFields: map[string]any{key: "legacy", "ordinary": "value"}})
	if err != nil || errs.HasErrors() || p.CustomFields[key] != "legacy" {
		t.Fatalf("preserve legacy key: %+v %v %v", p, errs, err)
	}
	for _, reservedKey := range []string{
		key + "_new", ReservedGoogleNameFieldPrefix + "FirstName",
		ReservedGooglePronounsKey, LegacyGooglePronounsKey,
		ReservedGoogleSyncMetadataKey, LegacyGoogleLocalIDKey,
	} {
		_, errs, err = svc.Update(ctx, p.ID, UpdateInput{
			CustomFieldsSet: true,
			CustomFields:    map[string]any{key: "legacy", reservedKey: "new"},
		})
		if err != nil || len(errs) != 1 {
			t.Fatalf("new reserved key %q: %v %v", reservedKey, errs, err)
		}
	}
}

func TestPresentationNameFallbacks(t *testing.T) {
	suffix, annotation, override := "Neighbor", "Friend", "Bob"
	if got := PresentationName("Bob", "", &suffix, nil, nil, nil, &annotation); got != "Bob Neighbor (Friend)" {
		t.Fatal(got)
	}
	if got := PresentationName("Bob", "", &suffix, nil, nil, &override, &annotation); got != "Bob (Friend)" {
		t.Fatal(got)
	}
	nickname, lastName := "Bobby", "Doe"
	if got := PresentationName("Robert", lastName, &suffix, &nickname, nil, nil, nil); got != "Bobby Doe" {
		t.Fatal(got)
	}
	if got := PresentationName("Robert", lastName, nil, nil, nil, nil, nil); got != "Robert Doe" {
		t.Fatal(got)
	}
	blank := "  "
	if got := PresentationName("", "", nil, nil, &contactsync.Organization{Name: "Acme"}, &blank, &blank); got != "Acme" {
		t.Fatal(got)
	}
}

func TestPresentationNameExcludesMiddleNames(t *testing.T) {
	suffix := "Jr."
	if got := DeriveDisplayName("John", "Doe", &suffix, nil, nil); got != "John Doe Jr." {
		t.Fatalf("derived display name = %q", got)
	}
}

func newMemStore() *memStore {
	return &memStore{items: make(map[uuid.UUID]*Person)}
}

func (m *memStore) Create(ctx context.Context, p *Person) (*Person, error) {
	cp := *p
	cp.ID = uuid.New()
	cp.CreatedAt = time.Now()
	cp.UpdatedAt = cp.CreatedAt
	// Mirror the real repository: owner_id comes from the request context.
	if ownerID, ok := authn.UserID(ctx); ok {
		cp.OwnerID = &ownerID
	}
	m.items[cp.ID] = &cp
	out := cp
	return &out, nil
}

func (m *memStore) GetByID(_ context.Context, id uuid.UUID) (*Person, error) {
	p, ok := m.items[id]
	if !ok || p.DeletedAt != nil {
		return nil, ErrNotFound
	}
	out := *p
	return &out, nil
}

func (m *memStore) GetAccessible(ctx context.Context, id uuid.UUID) (*Person, error) {
	return m.GetByID(ctx, id)
}

func (m *memStore) CreateShare(_ context.Context, personID uuid.UUID, email string) (*Share, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "notfound@example.com" {
		return nil, ErrShareUserNotFound
	}
	if email == "self@example.com" {
		return nil, ErrCannotShareWithSelf
	}
	if email == "toomany@example.com" {
		return nil, ErrTooManyShares
	}
	for _, s := range m.shares {
		if s.personID == personID && s.email == email {
			return nil, ErrShareExists
		}
	}
	id := uuid.New()
	recipientID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(email))
	m.shares = append(m.shares, storedShare{id: id, personID: personID, email: email, displayName: email, recipientID: recipientID})
	return &Share{ID: id, PersonID: personID, SharedWithUserID: recipientID, SharedWithEmail: email, SharedWithDisplayName: email, CreatedAt: time.Now()}, nil
}

func (m *memStore) ListShares(_ context.Context, personID uuid.UUID) ([]Share, error) {
	var out []Share
	for _, s := range m.shares {
		if s.personID == personID {
			out = append(out, Share{ID: s.id, PersonID: s.personID, SharedWithEmail: s.email, SharedWithDisplayName: s.displayName})
		}
	}
	return out, nil
}

func (m *memStore) DeleteShare(_ context.Context, personID, shareID uuid.UUID) error {
	for i, s := range m.shares {
		if s.id == shareID && s.personID == personID {
			m.shares = append(m.shares[:i], m.shares[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *memStore) DeleteShareByRecipient(ctx context.Context, personID uuid.UUID) error {
	recipientID, ok := authn.UserID(ctx)
	if !ok {
		return ErrNotFound
	}
	for i, s := range m.shares {
		if s.personID == personID && s.recipientID == recipientID {
			m.shares = append(m.shares[:i], m.shares[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (m *memStore) GetDeletedByID(_ context.Context, id uuid.UUID) (*Person, error) {
	p, ok := m.items[id]
	if !ok || p.DeletedAt == nil {
		return nil, ErrNotFound
	}
	out := *p
	return &out, nil
}

func (m *memStore) List(_ context.Context, _ ListParams) ([]Person, int, error) {
	out := make([]Person, 0, len(m.items))
	for _, p := range m.items {
		if p.DeletedAt == nil {
			out = append(out, *p)
		}

	}
	return out, len(out), nil
}

func (m *memStore) Update(_ context.Context, id uuid.UUID, p *Person) (*Person, error) {
	existing, ok := m.items[id]
	if !ok || existing.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if p.ExpectedUpdatedAt != nil && !existing.UpdatedAt.Equal(*p.ExpectedUpdatedAt) {
		current := *existing
		return nil, &ConflictError{Current: &current}
	}
	cp := *p
	cp.ID = id
	cp.UpdatedAt = time.Now()
	m.items[id] = &cp
	out := cp
	return &out, nil
}

func (m *memStore) SoftDelete(_ context.Context, id uuid.UUID) error {
	if m.forceDeleteErr != nil {
		return m.forceDeleteErr
	}
	p, ok := m.items[id]
	if !ok || p.DeletedAt != nil {
		return ErrNotFound
	}

	now := time.Now()
	p.DeletedAt = &now
	return nil
}

func (m *memStore) ListDeleted(_ context.Context, _ ListParams) ([]Person, int, error) {
	out := make([]Person, 0, len(m.items))
	for _, p := range m.items {
		if p.DeletedAt != nil {
			out = append(out, *p)
		}
	}
	return out, len(out), nil
}

func (m *memStore) Restore(_ context.Context, id uuid.UUID) error {
	if m.forceDeleteErr != nil {
		return m.forceDeleteErr
	}
	p, ok := m.items[id]
	if !ok || p.DeletedAt == nil {
		return ErrNotFound
	}
	p.DeletedAt = nil
	return nil
}

func (m *memStore) HardDelete(_ context.Context, id uuid.UUID) error {
	if m.forceDeleteErr != nil {
		return m.forceDeleteErr
	}
	p, ok := m.items[id]
	if !ok || p.DeletedAt == nil {
		return ErrNotFound
	}
	delete(m.items, id)
	return nil
}

func (m *memStore) PurgeExpired(_ context.Context, olderThan time.Duration) ([]Person, error) {
	cutoff := time.Now().Add(-olderThan)
	var purged []Person
	for id, p := range m.items {
		if p.DeletedAt != nil && p.DeletedAt.Before(cutoff) {
			purged = append(purged, *p)
			delete(m.items, id)
		}
	}
	return purged, nil
}

func (m *memStore) CreateRelationship(_ context.Context, personID uuid.UUID, in RelationshipInput) (*RelationshipView, error) {
	if in.RelatedPersonName != nil && *in.RelatedPersonName == "__too_many__" {
		return nil, ErrTooManyRelationships
	}
	for _, existing := range m.relationships {
		if existing.personID == personID && in.RelatedPersonID != nil && existing.relatedPersonID != nil &&
			*existing.relatedPersonID == *in.RelatedPersonID && existing.relType == in.Type {
			return nil, ErrRelationshipExists
		}
	}
	if in.RelatedPersonID != nil {
		if _, ok := m.items[*in.RelatedPersonID]; !ok {
			return nil, ErrRelatedPersonNotFound
		}
	}
	id := uuid.New()
	m.relationships = append(m.relationships, storedRelationship{
		id: id, personID: personID, relatedPersonID: in.RelatedPersonID, relatedName: in.RelatedPersonName, relType: in.Type,
	})
	name := ""
	if in.RelatedPersonName != nil {
		name = *in.RelatedPersonName
	}
	if in.RelatedPersonID != nil {
		if p, ok := m.items[*in.RelatedPersonID]; ok {
			name = p.DisplayName
		}
	}
	return &RelationshipView{ID: id, Type: in.Type, RelatedPersonID: in.RelatedPersonID, RelatedPersonName: name}, nil
}

func (m *memStore) ListRelationships(_ context.Context, personID uuid.UUID) ([]RelationshipView, error) {
	var views []RelationshipView
	for _, rel := range m.relationships {
		switch {
		case rel.personID == personID:
			name := ""
			if rel.relatedName != nil {
				name = *rel.relatedName
			}
			if rel.relatedPersonID != nil {
				if p, ok := m.items[*rel.relatedPersonID]; ok {
					name = p.DisplayName
				}
			}
			views = append(views, RelationshipView{ID: rel.id, Type: rel.relType, RelatedPersonID: rel.relatedPersonID, RelatedPersonName: name})
		case rel.relatedPersonID != nil && *rel.relatedPersonID == personID:
			name := ""
			if p, ok := m.items[rel.personID]; ok {
				name = p.DisplayName
			}
			id := rel.personID
			views = append(views, RelationshipView{ID: rel.id, Type: rel.relType.Inverse(), RelatedPersonID: &id, RelatedPersonName: name})
		}
	}
	return views, nil
}

func (m *memStore) ListIncomingRelationships(_ context.Context, personID uuid.UUID) ([]RelationshipView, error) {
	var views []RelationshipView
	for _, rel := range m.relationships {
		if rel.relatedPersonID == nil || *rel.relatedPersonID != personID {
			continue
		}
		name := ""
		if p, ok := m.items[rel.personID]; ok {
			name = p.DisplayName
		}
		id := rel.personID
		views = append(views, RelationshipView{ID: rel.id, Type: rel.relType.Inverse(), RelatedPersonID: &id, RelatedPersonName: name})
	}
	return views, nil
}

func (m *memStore) DeleteRelationship(_ context.Context, personID, relationshipID uuid.UUID) error {
	for i, rel := range m.relationships {
		if rel.id != relationshipID {
			continue
		}
		if rel.personID != personID && (rel.relatedPersonID == nil || *rel.relatedPersonID != personID) {
			continue
		}
		m.relationships = append(m.relationships[:i], m.relationships[i+1:]...)
		return nil
	}
	return ErrNotFound
}

func (m *memStore) ReplaceRelationships(_ context.Context, personID uuid.UUID, desired []RelationshipInput) error {
	kept := m.relationships[:0]
	for _, rel := range m.relationships {
		if rel.personID != personID {
			kept = append(kept, rel)
		}
	}
	m.relationships = kept
	for _, in := range desired {
		m.relationships = append(m.relationships, storedRelationship{
			id: uuid.New(), personID: personID, relatedPersonID: in.RelatedPersonID, relatedName: in.RelatedPersonName, relType: in.Type,
		})
	}
	return nil
}

func (m *memStore) FindByDisplayName(_ context.Context, name string) ([]Person, error) {
	var out []Person
	for _, p := range m.items {
		if p.DisplayName == name && p.DeletedAt == nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *memStore) FindByExactName(_ context.Context, firstName, lastName string) ([]Person, error) {
	var out []Person
	for _, p := range m.items {
		if p.FirstName == firstName && p.LastName == lastName && p.DeletedAt == nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *memStore) GetPhoto(_ context.Context, personID uuid.UUID) ([]byte, string, string, *time.Time, error) {
	p, ok := m.items[personID]
	if !ok {
		return nil, "", "", nil, ErrNotFound
	}
	return append([]byte(nil), p.PhotoData...), p.PhotoMIMEType, p.PhotoSHA256, p.PhotoUpdatedAt, nil
}

func (m *memStore) UpsertPhoto(_ context.Context, personID uuid.UUID, data []byte, mimeType, sha256 string, updatedAt time.Time) error {
	p, ok := m.items[personID]
	if !ok {
		return ErrNotFound
	}
	p.PhotoData = append([]byte(nil), data...)
	p.PhotoMIMEType = mimeType
	p.PhotoSHA256 = sha256
	p.PhotoUpdatedAt = &updatedAt
	m.items[personID] = p
	return nil
}

func (m *memStore) DeletePhoto(_ context.Context, personID uuid.UUID) error {
	p, ok := m.items[personID]
	if !ok {
		return ErrNotFound
	}
	p.PhotoData = nil
	p.PhotoMIMEType = ""
	p.PhotoSHA256 = ""
	p.PhotoUpdatedAt = nil
	m.items[personID] = p
	return nil
}

func (n *memNotifier) RecordChanged(_ context.Context, change contactsync.PersonChange) error {
	n.events = append(n.events, change)
	return nil
}

func TestServiceCreateDerivesDisplayName(t *testing.T) {
	svc := NewService(newMemStore())
	p, verrs, err := svc.Create(context.Background(), CreateInput{
		FirstName:   "Scott",
		MiddleNames: []string{"A"},
		LastName:    "Fridlund",
	})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("unexpected: err=%v verrs=%v", err, verrs)
	}

	if p.DisplayName != "Scott Fridlund" {
		t.Errorf("DisplayName = %q, want derived", p.DisplayName)
	}

}

func TestServiceCreateAndUpdateUseNicknameForDisplayName(t *testing.T) {
	svc := NewService(newMemStore())
	nickname := "Bill"
	created, errs, err := svc.Create(context.Background(), CreateInput{
		FirstName: "William", MiddleNames: []string{"Middle"}, LastName: "Smith", Nickname: &nickname,
	})
	if err != nil || errs.HasErrors() || created.DisplayName != "Bill Smith" {
		t.Fatalf("create = %+v, %v, %v", created, errs, err)
	}
	updatedNickname := "Will"
	updated, errs, err := svc.Update(context.Background(), created.ID, UpdateInput{
		Nickname: &updatedNickname, NicknameSet: true,
	})
	if err != nil || errs.HasErrors() || updated.DisplayName != "Will Smith" {
		t.Fatalf("update = %+v, %v, %v", updated, errs, err)
	}
}

func TestServiceCreateValidationError(t *testing.T) {
	svc := NewService(newMemStore())
	_, verrs, err := svc.Create(context.Background(), CreateInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !verrs.HasErrors() {
		t.Fatal("expected validation errors")
	}
}

func TestServiceUpdatePartial(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})

	newLast := "Changed"
	updated, verrs, err := svc.Update(context.Background(), created.ID, UpdateInput{
		LastName:    &newLast,
		LastNameSet: true,
	})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("unexpected: err=%v verrs=%v", err, verrs)
	}
	if updated.LastName != "Changed" {
		t.Errorf("LastName = %q, want Changed", updated.LastName)
	}
	if updated.FirstName != "A" {
		t.Errorf("FirstName = %q, want unchanged A", updated.FirstName)
	}
}

func TestServiceUpdateNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	name := "X"
	_, _, err := svc.Update(context.Background(), uuid.New(), UpdateInput{FirstName: &name, FirstNameSet: true})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestServiceDelete(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})
	if err := svc.Delete(context.Background(), created.ID); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if _, err := svc.Get(context.Background(), created.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestServiceListAndPurge(t *testing.T) {
	svc := NewService(newMemStore())
	_, _, _ = svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})
	_, _, _ = svc.Create(context.Background(), CreateInput{FirstName: "C", LastName: "D"})

	items, total, err := svc.List(context.Background(), ListParams{Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Errorf("total=%d len=%d, want 2", total, len(items))
	}

	if _, err := svc.PurgeExpired(context.Background(), time.Hour); err != nil {
		t.Errorf("purge: %v", err)
	}
}

func TestServiceUpdateNewOptionalFields(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})

	nick := "Ace"
	pro := "they/them"
	bd := "1990-06-15"
	nums := []contactsync.LabeledValue{{Label: "mobile", Value: "+1-555-0100"}}
	updated, verrs, err := svc.Update(context.Background(), created.ID, UpdateInput{
		Nickname:        &nick,
		NicknameSet:     true,
		Pronouns:        &pro,
		PronounsSet:     true,
		Birthdate:       &bd,
		BirthdateSet:    true,
		PhoneNumbers:    &nums,
		PhoneNumbersSet: true,
	})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("unexpected: err=%v verrs=%v", err, verrs)
	}
	if updated.Nickname == nil || *updated.Nickname != "Ace" {
		t.Errorf("Nickname = %v", updated.Nickname)
	}
	if updated.Pronouns == nil || *updated.Pronouns != "they/them" {
		t.Errorf("Pronouns = %v", updated.Pronouns)
	}
	if updated.Birthdate == nil || *updated.Birthdate != "1990-06-15" {
		t.Errorf("Birthdate = %v", updated.Birthdate)
	}
	if len(updated.PhoneNumbers) != 1 || updated.PhoneNumbers[0].Value != "+1-555-0100" {
		t.Errorf("PhoneNumbers = %v", updated.PhoneNumbers)
	}

	// Clearing optional fields should work.
	updated, _, _ = svc.Update(context.Background(), created.ID, UpdateInput{
		Nickname:        nil,
		NicknameSet:     true,
		PhoneNumbers:    &[]contactsync.LabeledValue{},
		PhoneNumbersSet: true,
	})
	if updated.Nickname != nil {
		t.Errorf("expected Nickname cleared, got %v", updated.Nickname)
	}
	if len(updated.PhoneNumbers) != 0 {
		t.Errorf("expected PhoneNumbers cleared, got %v", updated.PhoneNumbers)
	}
}

// TestServiceUpdateOrganizationAndNotes covers applyUpdate's
// OrganizationSet/NotesSet branches, which TestServiceUpdateNewOptionalFields
// doesn't otherwise exercise.
func TestServiceUpdateOrganizationAndNotes(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})

	org := contactsync.Organization{Name: "Acme", Title: "Engineer"}
	notes := "Met at a conference."
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		Organization: &org, OrganizationSet: true,
		Notes: &notes, NotesSet: true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Organization == nil || updated.Organization.Name != "Acme" {
		t.Errorf("Organization = %v", updated.Organization)
	}
	if updated.Notes == nil || *updated.Notes != notes {
		t.Errorf("Notes = %v", updated.Notes)
	}
}

// TestServiceUpdateEmailsAndAddresses covers applyUpdate's EmailsSet/
// AddressesSet/CustomFieldsSet branches when a real (non-nil) value is
// provided, complementing TestServiceUpdateClearsSetFieldsWithNilValue
// (which only exercises the nil/clear case).
func TestServiceUpdateEmailsAndAddresses(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})

	emails := []contactsync.LabeledValue{{Label: "home", Value: "a@example.com"}}
	addresses := []contactsync.Address{{Label: "home", City: "Springfield"}}
	customFields := map[string]any{"k": "v"}
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		Emails: &emails, EmailsSet: true,
		Addresses: &addresses, AddressesSet: true,
		CustomFields: customFields, CustomFieldsSet: true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(updated.Emails) != 1 || updated.Emails[0].Value != "a@example.com" {
		t.Errorf("Emails = %v", updated.Emails)
	}
	if len(updated.Addresses) != 1 || updated.Addresses[0].City != "Springfield" {
		t.Errorf("Addresses = %v", updated.Addresses)
	}
	if updated.CustomFields["k"] != "v" {
		t.Errorf("CustomFields = %v", updated.CustomFields)
	}
}

func TestServiceUpdateDisplayNameRederived(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{
		FirstName: "A", LastName: "B",
	})
	if created.DisplayName != "A B" {
		t.Fatalf("DisplayName = %q, want derived", created.DisplayName)
	}

	newFirst := "Alpha"
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		FirstName: &newFirst, FirstNameSet: true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.DisplayName != "Alpha B" {
		t.Errorf("DisplayName = %q, want re-derived Alpha B", updated.DisplayName)
	}
}

func TestServiceUpdateMiddleNamesAndCustomFields(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{
		FirstName: "A", LastName: "B",
		CustomFields: map[string]any{"k_one": "v"},
	})

	middles := []string{"M"}
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		MiddleNames: &middles, MiddleNamesSet: true,
		CustomFields: map[string]any{"k_two": float64(2)}, CustomFieldsSet: true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(updated.MiddleNames) != 1 || updated.MiddleNames[0] != "M" {
		t.Errorf("MiddleNames = %v", updated.MiddleNames)
	}
	if _, ok := updated.CustomFields["k_two"]; !ok {
		t.Errorf("CustomFields = %v, want k_two", updated.CustomFields)
	}
}

// TestServiceUpdateClearsSetFieldsWithNilValue guards applyUpdate's
// "Set=true but pointer/slice is nil" branches, which clear a field to its
// zero value (used by callers that want to remove a field entirely, e.g.
// {"middle_names_set": true} with no middle_names key at all).
func TestServiceUpdateClearsSetFieldsWithNilValue(t *testing.T) {
	svc := NewService(newMemStore())
	middles := []string{"M"}
	created, _, _ := svc.Create(context.Background(), CreateInput{
		FirstName: "A", LastName: "B", MiddleNames: middles,
		CustomFields: map[string]any{"k": "v"},
	})

	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		MiddleNamesSet:  true,
		PhoneNumbersSet: true,
		EmailsSet:       true,
		AddressesSet:    true,
		CustomFieldsSet: true,
		IsFavoriteSet:   true,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(updated.MiddleNames) != 0 {
		t.Errorf("MiddleNames = %v, want empty", updated.MiddleNames)
	}
	if len(updated.PhoneNumbers) != 0 {
		t.Errorf("PhoneNumbers = %v, want empty", updated.PhoneNumbers)
	}
	if len(updated.Emails) != 0 {
		t.Errorf("Emails = %v, want empty", updated.Emails)
	}
	if len(updated.Addresses) != 0 {
		t.Errorf("Addresses = %v, want empty", updated.Addresses)
	}
	if len(updated.CustomFields) != 0 {
		t.Errorf("CustomFields = %v, want empty", updated.CustomFields)
	}
	if updated.IsFavorite {
		t.Errorf("IsFavoriteSet with nil IsFavorite should be a no-op, got true")
	}
}

// TestServiceUpdateSetsFavorite guards applyUpdate's IsFavoriteSet branch
// when an actual value is provided (as opposed to the nil/no-op case above).
func TestServiceUpdateSetsFavorite(t *testing.T) {
	svc := NewService(newMemStore())
	created, _, _ := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})

	fav := true
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{IsFavorite: &fav, IsFavoriteSet: true})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !updated.IsFavorite {
		t.Error("expected IsFavorite to be set to true")
	}
}

// TestServiceListRelationshipsNotFound guards the early-return branch: a
// nonexistent personID should surface the lookup error without ever
// reaching the relationships query.
func TestServiceListRelationshipsNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	if _, err := svc.ListRelationships(context.Background(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListRelationships for unknown person = %v, want ErrNotFound", err)
	}
}

func TestServiceRecycleBinOperations(t *testing.T) {
	store := newMemStore()
	svc := NewService(store)
	p, _, err := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	deleted, total, err := svc.ListDeleted(context.Background(), ListParams{Page: 1, PageSize: 25})
	if err != nil || total != 1 || len(deleted) != 1 {
		t.Fatalf("unexpected deleted list: total=%d len=%d err=%v", total, len(deleted), err)
	}
	if err := svc.Restore(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.HardDelete(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestServiceEmitsSyncNotifications(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)
	created, _, err := svc.Create(context.Background(), CreateInput{FirstName: "A", LastName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != contactsync.ChangeKindCreated {
		t.Fatalf("expected created event, got %#v", notifier.events)
	}

	newLast := "C"
	if _, _, err := svc.Update(context.Background(), created.ID, UpdateInput{LastName: &newLast, LastNameSet: true}); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 2 || notifier.events[1].Kind != contactsync.ChangeKindUpdated {
		t.Fatalf("expected updated event, got %#v", notifier.events)
	}

	if err := svc.Delete(context.Background(), created.ID); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 3 || notifier.events[2].Kind != contactsync.ChangeKindDeleted {
		t.Fatalf("expected deleted event, got %#v", notifier.events)
	}
}

// TestServiceUpdateNoOpSkipsNotifyAndTimestampBump guards against an
// infinite ping-pong loop between two linked/shared sync accounts: a merge
// that reapplies data already matching what's stored locally (e.g. one
// account's own earlier export bouncing back on another account's next
// pull, since Google bumps a contact's own updateTime on every write
// including ours) must not bump updated_at or raise a fresh sync job -
// otherwise each side's harmless re-application looks like a fresh edit to
// the other side, which re-exports it, which looks like a fresh edit back
// again, forever.
func TestServiceUpdateReturnsConflictForStaleTimestamp(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)

	created, _, err := svc.Create(context.Background(), CreateInput{FirstName: "Ada", LastName: "Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	notifier.events = nil

	stale := created.UpdatedAt
	latest := *store.items[created.ID]
	latest.FirstName = "Augusta"
	latest.UpdatedAt = time.Now().Add(time.Second)
	store.items[created.ID] = &latest

	newLast := "Byron"
	updated, _, err := svc.Update(context.Background(), created.ID, UpdateInput{
		LastName:             &newLast,
		LastNameSet:          true,
		ExpectedUpdatedAt:    &stale,
		ExpectedUpdatedAtSet: true,
	})
	if updated != nil {
		t.Fatalf("updated = %+v, want nil on conflict", updated)
	}
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %v, want ConflictError", err)
	}
	if conflict.Current == nil || conflict.Current.FirstName != "Augusta" {
		t.Fatalf("conflict current = %+v, want latest Augusta Lovelace", conflict.Current)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("conflict raised sync notifications: %#v", notifier.events)
	}
}

func TestServiceUpdateNoOpSkipsNotifyAndTimestampBump(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)

	created, _, err := svc.Create(context.Background(), CreateInput{FirstName: "Ada", LastName: "Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	notifier.events = nil
	before := created.UpdatedAt

	sameFirst := "Ada"
	updated, verrs, err := svc.Update(context.Background(), created.ID, UpdateInput{FirstName: &sameFirst, FirstNameSet: true})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("update: err=%v verrs=%v", err, verrs)
	}
	if !updated.UpdatedAt.Equal(before) {
		t.Fatalf("UpdatedAt = %v, want unchanged %v for a no-op update", updated.UpdatedAt, before)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("expected no sync notification for a no-op update, got %#v", notifier.events)
	}

	// A genuine change must still notify as usual.
	newFirst := "Augusta"
	if _, _, err := svc.Update(context.Background(), created.ID, UpdateInput{FirstName: &newFirst, FirstNameSet: true}); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != contactsync.ChangeKindUpdated {
		t.Fatalf("expected one updated event for a real change, got %#v", notifier.events)
	}
}

// TestServiceSyncOriginChangesStillNotifyButCarryOriginAccount guards the
// propagation fix: a change pulled in from one sync account (e.g. an edit
// made directly in Google) must still notify sync - so it can propagate
// onward to any OTHER linked/shared accounts - rather than being dropped
// entirely like it used to be. It must carry OriginAccountID so the
// resulting job can exclude just that one account from its own fan-out
// (Runner.runJob), which is what actually prevents the ping-pong loop that
// blanket-skipping notifications was originally meant to avoid.
func TestServiceSyncOriginChangesStillNotifyButCarryOriginAccount(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)

	originAccount := uuid.New()
	ctx := contactsync.WithSyncOrigin(context.Background(), originAccount)
	if _, _, err := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "B"}); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("expected one event for a sync-origin change, got %#v", notifier.events)
	}
	if notifier.events[0].OriginAccountID == nil || *notifier.events[0].OriginAccountID != originAccount {
		t.Fatalf("expected event to carry origin account id %v, got %#v", originAccount, notifier.events[0].OriginAccountID)
	}
}

// TestServiceNotifyIncludesOwnerID guards notify's owner-scoped branch: a
// notification raised from an authenticated request must carry the
// caller's owner id on the snapshot.
func TestServiceNotifyIncludesOwnerID(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)

	owner := uuid.New()
	ctx := authn.WithUserID(context.Background(), owner)
	if _, _, err := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "B"}); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 || notifier.events[0].Snapshot.OwnerID == nil || *notifier.events[0].Snapshot.OwnerID != owner {
		t.Fatalf("expected notification snapshot to carry owner id %v, got %#v", owner, notifier.events)
	}
}

// TestServicePurgeExpiredNotifiesSync guards a real production gap: the
// retention purge loop used to remove soft-deleted rows directly, without
// ever notifying sync - so a purged contact's remote copy (if linked) was
// never deleted, and its now-dangling local-ID metadata would make the next
// pull recreate it locally as if it were brand new. Purge must notify
// exactly like an explicit HardDelete. The purge loop also has no
// authenticated actor in ctx, so the notification must fall back to the
// Person's own owner id rather than dropping owner scoping entirely (which
// would otherwise fan the resulting job out to every connected account
// system-wide instead of just the owner's).
func TestServicePurgeExpiredNotifiesSync(t *testing.T) {
	store := newMemStore()
	notifier := &memNotifier{}
	svc := NewService(store, notifier)

	owner := uuid.New()
	ctx := authn.WithUserID(context.Background(), owner)
	created, _, err := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	store.items[created.ID].DeletedAt = &old
	notifier.events = nil

	// Purge runs from a background loop with no authenticated actor.
	count, err := svc.PurgeExpired(context.Background(), 24*time.Hour)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if count != 1 {
		t.Fatalf("purged count = %d, want 1", count)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != contactsync.ChangeKindHardDeleted {
		t.Fatalf("expected one hard-delete event, got %#v", notifier.events)
	}
	if notifier.events[0].Snapshot.OwnerID == nil || *notifier.events[0].Snapshot.OwnerID != owner {
		t.Fatalf("expected purge notification to fall back to the person's own owner %v, got %#v", owner, notifier.events[0].Snapshot.OwnerID)
	}
}

// TestServiceRelationshipDirectionality guards the core relationship design:
// a single stored link (A is Parent of B) must be visible as the inverse
// (B's list shows Child, pointing at A) without a second stored row.
func TestServiceRelationshipDirectionality(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, err := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "Parent"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Child"})
	if err != nil {
		t.Fatal(err)
	}

	view, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID})
	if err != nil || verrs.HasErrors() {
		t.Fatalf("CreateRelationship: view=%v verrs=%v err=%v", view, verrs, err)
	}
	if view.Type != RelationParent || view.RelatedPersonName != "B Child" {
		t.Fatalf("unexpected forward view: %+v", view)
	}

	aViews, err := svc.ListRelationships(ctx, a.ID)
	if err != nil || len(aViews) != 1 || aViews[0].Type != RelationParent || aViews[0].RelatedPersonName != "B Child" {
		t.Fatalf("A's relationships = %+v, err=%v", aViews, err)
	}

	bViews, err := svc.ListRelationships(ctx, b.ID)
	if err != nil || len(bViews) != 1 || bViews[0].Type != RelationChild || bViews[0].RelatedPersonName != "A Parent" {
		t.Fatalf("B's relationships = %+v, err=%v, want inverted Child pointing at A", bViews, err)
	}
	if bViews[0].RelatedPersonID == nil || *bViews[0].RelatedPersonID != a.ID {
		t.Fatalf("B's relationship related_person_id = %v, want %v", bViews[0].RelatedPersonID, a.ID)
	}

	if err := svc.DeleteRelationship(ctx, b.ID, bViews[0].ID); err != nil {
		t.Fatalf("DeleteRelationship from reverse side: %v", err)
	}
	if aViews, _ := svc.ListRelationships(ctx, a.ID); len(aViews) != 0 {
		t.Fatalf("expected relationship gone from both sides after delete, A still has %+v", aViews)
	}
}

func TestServiceRelationshipValidation(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})

	if _, verrs, _ := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: "friend"}); !verrs.HasErrors() {
		t.Error("expected error for invalid relationship type")
	}
	if _, verrs, _ := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse}); !verrs.HasErrors() {
		t.Error("expected error when neither related_person_id nor related_person_name is set")
	}
	if _, verrs, _ := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &a.ID}); !verrs.HasErrors() {
		t.Error("expected error for self-relationship")
	}
	missing := uuid.New()
	if _, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &missing}); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for missing related person, got verrs=%v err=%v", verrs, err)
	}

	name := "Unlinked Friend"
	if _, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSibling, RelatedPersonName: &name}); err != nil || verrs.HasErrors() {
		t.Fatalf("expected unlinked relationship to succeed, verrs=%v err=%v", verrs, err)
	}
}

// TestServiceCreateRelationshipNotFound guards the early-return branch: a
// nonexistent personID should surface the lookup error before validating or
// touching the relationship store at all.
func TestServiceCreateRelationshipNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	if _, _, err := svc.CreateRelationship(context.Background(), uuid.New(), RelationshipInput{Type: RelationSpouse}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateRelationship for unknown person = %v, want ErrNotFound", err)
	}
}

func TestServiceRelationshipSymmetricTypesInvertToSameType(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	b, _, _ := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Two"})

	if _, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &b.ID}); err != nil || verrs.HasErrors() {
		t.Fatalf("CreateRelationship: %v %v", verrs, err)
	}
	bViews, err := svc.ListRelationships(ctx, b.ID)
	if err != nil || len(bViews) != 1 || bViews[0].Type != RelationSpouse {
		t.Fatalf("expected symmetric Spouse relationship on B, got %+v, err=%v", bViews, err)
	}
}

func TestServiceReplaceRelationshipsAndFindByDisplayName(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	if err := svc.ReplaceRelationships(ctx, uuid.New(), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replacing relationships for a missing person: %v", err)
	}
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	b, _, _ := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Two"})

	name := "Unlinked"
	if err := svc.ReplaceRelationships(ctx, a.ID, []RelationshipInput{
		{Type: RelationSpouse, RelatedPersonID: &b.ID},
		{Type: RelationSibling, RelatedPersonName: &name},
	}); err != nil {
		t.Fatalf("ReplaceRelationships: %v", err)
	}
	views, err := svc.ListRelationships(ctx, a.ID)
	if err != nil || len(views) != 2 {
		t.Fatalf("ListRelationships after replace = %+v, err=%v", views, err)
	}

	matches, err := svc.FindByDisplayName(ctx, a.DisplayName)
	if err != nil || len(matches) != 1 || matches[0].ID != a.ID {
		t.Fatalf("FindByDisplayName = %+v, err=%v", matches, err)
	}
	if none, err := svc.FindByDisplayName(ctx, "Nobody Here"); err != nil || len(none) != 0 {
		t.Fatalf("FindByDisplayName for unknown name = %+v, err=%v", none, err)
	}
}

func TestServiceFindByExactName(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "Ada", LastName: "Lovelace"})

	matches, err := svc.FindByExactName(ctx, "Ada", "Lovelace")
	if err != nil || len(matches) != 1 || matches[0].ID != a.ID {
		t.Fatalf("FindByExactName = %+v, err=%v", matches, err)
	}
	if none, err := svc.FindByExactName(ctx, "Ada", "Nobody"); err != nil || len(none) != 0 {
		t.Fatalf("FindByExactName for unknown last name = %+v, err=%v", none, err)
	}
}

func TestServiceRelationshipInputBothIDAndNameRejected(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	b, _, _ := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Two"})
	name := "Also Named"
	if _, verrs, _ := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &b.ID, RelatedPersonName: &name}); !verrs.HasErrors() {
		t.Error("expected error when both related_person_id and related_person_name are set")
	}
}

func TestServiceCreateRelationshipMapsDuplicateError(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	b, _, _ := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Two"})
	if _, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &b.ID}); err != nil || verrs.HasErrors() {
		t.Fatalf("first create: verrs=%v err=%v", verrs, err)
	}
	_, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSpouse, RelatedPersonID: &b.ID})
	if err != nil || !verrs.HasErrors() {
		t.Fatalf("expected a validation error for the duplicate relationship, got verrs=%v err=%v", verrs, err)
	}
}

func TestServiceCreateRelationshipMapsTooManyError(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	name := "__too_many__"
	_, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationSibling, RelatedPersonName: &name})
	if err != nil || !verrs.HasErrors() {
		t.Fatalf("expected a validation error for too-many-relationships, got verrs=%v err=%v", verrs, err)
	}
}

func TestServiceListIncomingRelationships(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})
	b, _, _ := svc.Create(ctx, CreateInput{FirstName: "B", LastName: "Two"})
	if _, verrs, err := svc.CreateRelationship(ctx, a.ID, RelationshipInput{Type: RelationParent, RelatedPersonID: &b.ID}); err != nil || verrs.HasErrors() {
		t.Fatalf("CreateRelationship: verrs=%v err=%v", verrs, err)
	}

	incoming, err := svc.ListIncomingRelationships(ctx, b.ID)
	if err != nil || len(incoming) != 1 || incoming[0].Type != RelationChild || incoming[0].RelatedPersonID == nil || *incoming[0].RelatedPersonID != a.ID {
		t.Fatalf("ListIncomingRelationships(b) = %+v, err=%v", incoming, err)
	}

	if none, err := svc.ListIncomingRelationships(ctx, a.ID); err != nil || len(none) != 0 {
		t.Fatalf("ListIncomingRelationships(a) = %+v, err=%v, want none (a owns the row, doesn't receive it)", none, err)
	}
}

func TestServiceCreateShare(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})

	share, verrs, err := svc.CreateShare(ctx, a.ID, "Friend@Example.com")
	if err != nil || verrs.HasErrors() {
		t.Fatalf("CreateShare: verrs=%v err=%v", verrs, err)
	}
	if share.SharedWithEmail != "friend@example.com" {
		t.Errorf("expected email normalized to lowercase, got %q", share.SharedWithEmail)
	}

	shares, err := svc.ListShares(ctx, a.ID)
	if err != nil || len(shares) != 1 || shares[0].ID != share.ID {
		t.Fatalf("ListShares = %+v, err=%v", shares, err)
	}

	if err := svc.DeleteShare(ctx, a.ID, share.ID); err != nil {
		t.Fatalf("DeleteShare: %v", err)
	}
	if shares, err := svc.ListShares(ctx, a.ID); err != nil || len(shares) != 0 {
		t.Fatalf("ListShares after delete = %+v, err=%v", shares, err)
	}
}

func TestRepositoryCreateShareRejectsBlankRecipient(t *testing.T) {
	repo := NewRepository(nil)
	if _, err := repo.CreateShare(context.Background(), uuid.New(), "  "); !errors.Is(err, ErrShareUserNotFound) {
		t.Fatalf("blank recipient: got %v, want ErrShareUserNotFound", err)
	}
}

func TestServiceCreateShareValidationMapping(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	a, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "One"})

	if _, verrs, err := svc.CreateShare(ctx, a.ID, "  "); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for empty email, got verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "not-an-email"); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for malformed email, got verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "notfound@example.com"); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for unknown email, got verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "friend@example.com"); err != nil || verrs.HasErrors() {
		t.Fatalf("first share: verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "friend@example.com"); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for duplicate share, got verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "self@example.com"); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for self-share, got verrs=%v err=%v", verrs, err)
	}
	if _, verrs, err := svc.CreateShare(ctx, a.ID, "toomany@example.com"); err != nil || !verrs.HasErrors() {
		t.Errorf("expected validation error for too-many-shares, got verrs=%v err=%v", verrs, err)
	}
}

func TestServiceCreateShareNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	if _, _, err := svc.CreateShare(context.Background(), uuid.New(), "friend@example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateShare for unknown person = %v, want ErrNotFound", err)
	}
	if _, err := svc.ListShares(context.Background(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListShares for unknown person = %v, want ErrNotFound", err)
	}
	if err := svc.DeleteShare(context.Background(), uuid.New(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteShare for unknown person = %v, want ErrNotFound", err)
	}
}

// TestServiceLeaveShare guards the recipient-initiated self-unshare path: a
// recipient can remove their own access without the owner's involvement,
// but only their own share, not one belonging to someone else.
func TestServiceLeaveShare(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	owner := uuid.New()
	other := uuid.New()
	ownerCtx := authn.WithUserID(ctx, owner)
	a, _, _ := svc.Create(ownerCtx, CreateInput{FirstName: "A", LastName: "One"})

	share, verrs, err := svc.CreateShare(ownerCtx, a.ID, "friend@example.com")
	if err != nil || verrs.HasErrors() {
		t.Fatalf("CreateShare: verrs=%v err=%v", verrs, err)
	}
	recipientCtx := authn.WithUserID(ctx, share.SharedWithUserID)

	// A third party (not the recipient) must not be able to leave someone
	// else's share.
	otherCtx := authn.WithUserID(ctx, other)
	if err := svc.LeaveShare(otherCtx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LeaveShare by unrelated account = %v, want ErrNotFound", err)
	}

	if err := svc.LeaveShare(recipientCtx, a.ID); err != nil {
		t.Fatalf("LeaveShare: %v", err)
	}
	if shares, err := svc.ListShares(ownerCtx, a.ID); err != nil || len(shares) != 0 {
		t.Fatalf("ListShares after leave = %+v, err=%v", shares, err)
	}

	// Leaving again (no longer shared) is a no-op error, not a crash.
	if err := svc.LeaveShare(recipientCtx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LeaveShare when already left = %v, want ErrNotFound", err)
	}
}

func TestServiceLeaveShareNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	if err := svc.LeaveShare(context.Background(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LeaveShare for unknown person = %v, want ErrNotFound", err)
	}
}

// TestApplyUpdateIgnoresSetWithNilFirstOrLastName guards applyUpdate's
// defensive nil-guard for First/LastName (normally unreachable via
// Service.Update, since ValidateUpdate already rejects a *Set flag with a
// nil pointer for these required fields before applyUpdate ever runs).
func TestApplyUpdateIgnoresSetWithNilFirstOrLastName(t *testing.T) {
	p := &Person{FirstName: "A", LastName: "B", DisplayName: "A B"}
	applyUpdate(p, UpdateInput{FirstNameSet: true, LastNameSet: true})
	if p.FirstName != "A" || p.LastName != "B" {
		t.Fatalf("expected FirstName/LastName unchanged when Set but nil, got %q %q", p.FirstName, p.LastName)
	}
}

func TestServiceUpdateRejectsInvalidInput(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	created, _, _ := svc.Create(ctx, CreateInput{FirstName: "A", LastName: "B"})
	empty := ""
	_, verrs, err := svc.Update(ctx, created.ID, UpdateInput{FirstName: &empty, FirstNameSet: true})
	if err != nil || !verrs.HasErrors() {
		t.Fatalf("expected validation error, got verrs=%v err=%v", verrs, err)
	}
}

func TestServiceBusinessContact(t *testing.T) {
	ctx := context.Background()
	svc := NewService(newMemStore())
	org := &contactsync.Organization{Name: "Bob's Plumbing"}
	created, validation, err := svc.Create(ctx, CreateInput{Organization: org})
	if err != nil || validation.HasErrors() {
		t.Fatalf("create business: validation=%v err=%v", validation, err)
	}
	if created.FirstName != "" || created.LastName != "" || created.DisplayName != org.Name {
		t.Fatalf("created business: %+v", created)
	}

	renamed := &contactsync.Organization{Name: "Bob's Heating"}
	updated, validation, err := svc.Update(ctx, created.ID, UpdateInput{Organization: renamed, OrganizationSet: true})
	if err != nil || validation.HasErrors() || updated.DisplayName != renamed.Name {
		t.Fatalf("rename business: person=%+v validation=%v err=%v", updated, validation, err)
	}
	_, validation, err = svc.Update(ctx, created.ID, UpdateInput{OrganizationSet: true})
	if err != nil || !validation.HasErrors() {
		t.Fatalf("clearing only name: validation=%v err=%v", validation, err)
	}
	first := "Bob"
	updated, validation, err = svc.Update(ctx, created.ID, UpdateInput{FirstName: &first, FirstNameSet: true, OrganizationSet: true})
	if err != nil || validation.HasErrors() || updated.DisplayName != "Bob" || updated.Organization != nil {
		t.Fatalf("convert to person: person=%+v validation=%v err=%v", updated, validation, err)
	}
	empty := ""
	updated, validation, err = svc.Update(ctx, created.ID, UpdateInput{FirstName: &empty, FirstNameSet: true, Organization: org, OrganizationSet: true})
	if err != nil || validation.HasErrors() || updated.DisplayName != org.Name {
		t.Fatalf("convert to business: person=%+v validation=%v err=%v", updated, validation, err)
	}
}

// TestSnapshotClonesNonEmptyCustomFields guards the non-empty branch of
// cloneMap (the empty-map branch is already covered by other tests).
func TestServicePersonPhotoMethods(t *testing.T) {
	store := newMemStore()
	svc := NewService(store)
	ctx := context.Background()
	p, _, err := svc.Create(ctx, CreateInput{FirstName: "Ada", LastName: "Lovelace"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	updatedAt := time.Now().UTC()
	if err := svc.UpsertPhoto(ctx, p.ID, []byte("png"), "image/png", "hash", updatedAt); err != nil {
		t.Fatalf("UpsertPhoto: %v", err)
	}
	data, mime, hash, gotUpdatedAt, err := svc.GetPhoto(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetPhoto: %v", err)
	}
	if string(data) != "png" || mime != "image/png" || hash != "hash" || gotUpdatedAt == nil {
		t.Fatalf("GetPhoto returned data=%q mime=%q hash=%q updated=%v", data, mime, hash, gotUpdatedAt)
	}
	if err := svc.DeletePhoto(ctx, p.ID); err != nil {
		t.Fatalf("DeletePhoto: %v", err)
	}
	data, _, _, _, err = svc.GetPhoto(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetPhoto after delete: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("photo data after delete = %q, want empty", data)
	}
}

type conditionalPhotoStoreStub struct {
	*memStore
	replaceErr error
}

func (s *conditionalPhotoStoreStub) GetPhotoRevision(context.Context, uuid.UUID) (bool, string, int64, error) {
	return true, "hash", 4, nil
}

func (s *conditionalPhotoStoreStub) ReplacePhotoIfRevision(context.Context, uuid.UUID, int64, []byte, string, string, time.Time) error {
	return s.replaceErr
}

func TestServiceConditionalPhotoReplacement(t *testing.T) {
	ctx := context.Background()
	store := &conditionalPhotoStoreStub{memStore: newMemStore()}
	notifier := &memNotifier{}
	svc := NewService(store, notifier)
	p, _, err := svc.Create(ctx, CreateInput{FirstName: "Ada", LastName: "Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	notifier.events = nil
	has, hash, revision, err := svc.GetPhotoRevision(ctx, p.ID)
	if err != nil || !has || hash != "hash" || revision != 4 {
		t.Fatalf("photo state = %v %q %d, err=%v", has, hash, revision, err)
	}
	if err := svc.ReplacePhotoIfRevision(ctx, p.ID, revision, []byte("photo"), "image/png", "hash", time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(notifier.events) != 1 || notifier.events[0].Kind != contactsync.ChangeKindUpdated {
		t.Fatalf("expected updated notification, got %#v", notifier.events)
	}
	notifier.events = nil
	store.replaceErr = &ConflictError{}
	if err := svc.ReplacePhotoIfRevision(ctx, p.ID, revision, nil, "", "", time.Time{}); !errors.Is(err, store.replaceErr) || len(notifier.events) != 0 {
		t.Fatalf("conflict error=%v notifications=%v", err, notifier.events)
	}
	store.replaceErr = nil
	if err := svc.ReplacePhotoIfRevision(ctx, uuid.New(), revision, nil, "", "", time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing person error = %v", err)
	}

	unsupported := NewService(newMemStore())
	if _, _, _, err := unsupported.GetPhotoRevision(ctx, p.ID); err == nil {
		t.Fatal("revision read unexpectedly supported")
	}
	if err := unsupported.ReplacePhotoIfRevision(ctx, p.ID, revision, nil, "", "", time.Time{}); err == nil {
		t.Fatal("conditional replacement unexpectedly supported")
	}
}

func TestApplyUpdateCoversOptionalAndEmptyFields(t *testing.T) {
	nickname := "Ada"
	pronouns := "she/her"
	birthdate := "1815-12-10"
	favorite := true
	firstName := "Augusta"
	lastName := "King"
	p := &Person{FirstName: "Ada", LastName: "Lovelace", MiddleNames: []string{"Byron"}}
	applyUpdate(p, UpdateInput{
		FirstName: &firstName, FirstNameSet: true,
		LastName: &lastName, LastNameSet: true,
		MiddleNamesSet: true,
		Nickname:       &nickname, NicknameSet: true,
		Pronouns: &pronouns, PronounsSet: true,
		Birthdate: &birthdate, BirthdateSet: true,
		PhoneNumbersSet: true,
		EmailsSet:       true,
		AddressesSet:    true,
		OrganizationSet: true,
		NotesSet:        true,
		CustomFieldsSet: true,
		LabelsSet:       true,
		IsFavorite:      &favorite, IsFavoriteSet: true,
	})
	if p.DisplayName != "Ada King" || p.Nickname == nil || p.Pronouns == nil ||
		p.Birthdate == nil || p.IsFavorite != true || len(p.MiddleNames) != 0 ||
		p.CustomFields == nil || p.Labels == nil {
		t.Fatalf("unexpected updated person: %+v", p)
	}

	middle := []string{"Byron"}
	phones := []contactsync.LabeledValue{{Label: "mobile", Value: "+1555"}}
	emails := []contactsync.LabeledValue{{Label: "work", Value: "ada@example.com"}}
	addresses := []contactsync.Address{{Label: "home", City: "London"}}
	labels := []string{"Friends"}
	applyUpdate(p, UpdateInput{
		MiddleNames: &middle, MiddleNamesSet: true,
		PhoneNumbers: &phones, PhoneNumbersSet: true,
		Emails: &emails, EmailsSet: true,
		Addresses: &addresses, AddressesSet: true,
		CustomFields: map[string]any{"key": "value"}, CustomFieldsSet: true,
		Labels: &labels, LabelsSet: true,
	})
	if len(p.MiddleNames) != 1 || len(p.PhoneNumbers) != 1 || len(p.Emails) != 1 ||
		len(p.Addresses) != 1 || len(p.Labels) != 1 || p.CustomFields["key"] != "value" {
		t.Fatalf("unexpected filled update: %+v", p)
	}
}

func TestCreateValidationCoversLimits(t *testing.T) {
	middle := make([]string, MaxMiddleNames+1)
	phones := make([]contactsync.LabeledValue, MaxPhoneNumbers+1)
	emails := []contactsync.LabeledValue{{Label: "work", Value: "not-an-email"}}
	addresses := make([]contactsync.Address, MaxAddresses+1)
	labels := make([]string, MaxPersonLabels+1)
	for i := range labels {
		labels[i] = strings.Repeat("x", MaxPersonLabelLength+1)
	}
	custom := map[string]any{"": "bad"}
	in := CreateInput{
		FirstName:    strings.Repeat("x", MaxNameLength+1),
		LastName:     "",
		MiddleNames:  middle,
		Nickname:     stringPtrForTest(strings.Repeat("x", MaxNameLength+1)),
		Pronouns:     stringPtrForTest("ok"),
		Birthdate:    stringPtrForTest("not-a-date"),
		PhoneNumbers: phones,
		Emails:       emails,
		Addresses:    addresses,
		Organization: &contactsync.Organization{Name: strings.Repeat("x", MaxOrgFieldLength+1)},
		Notes:        stringPtrForTest(strings.Repeat("x", MaxNotesLength+1)),
		CustomFields: custom,
		Labels:       labels,
	}
	errs := ValidateCreate(in)
	if !errs.HasErrors() || len(errs) < 10 {
		t.Fatalf("ValidateCreate errors = %+v, want broad validation failures", errs)
	}
}

func TestPersonSnapshotAndUpdateHelpers(t *testing.T) {
	p := Person{
		ID:           uuid.New(),
		FirstName:    "Ada",
		MiddleNames:  []string{"Byron", "King"},
		LastName:     "Lovelace",
		CustomFields: map[string]any{"a": "b", "n": float64(42)},
	}
	if got := DeriveDisplayName(p.FirstName, p.LastName, p.Suffix, p.Nickname, p.Organization); got != "Ada Lovelace" {
		t.Fatalf("DeriveDisplayName = %q", got)
	}
	snapshot := p.Snapshot(nil)
	if snapshot.Photo != nil || snapshot.CustomFields["n"] != float64(42) {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	cloned := cloneMap(nil)
	if cloned == nil || len(cloned) != 0 {
		t.Fatalf("cloneMap(nil) = %#v", cloned)
	}
	if timePtr(time.Now()) == nil {
		t.Fatal("timePtr returned nil")
	}
}

func TestPersonPhotoSnapshotAndSliceNormalization(t *testing.T) {
	updatedAt := time.Now().UTC()
	p := Person{
		ID:             uuid.New(),
		FirstName:      "Ada",
		LastName:       "Lovelace",
		PhotoData:      []byte("png"),
		PhotoMIMEType:  "image/png",
		PhotoSHA256:    "hash",
		PhotoUpdatedAt: &updatedAt,
	}
	snapshot := p.Snapshot(nil)
	if snapshot.Photo == nil || snapshot.Photo.SHA256 != "hash" || snapshot.Photo.MIMEType != "image/png" {
		t.Fatalf("snapshot photo = %+v", snapshot.Photo)
	}

	normalizePersonSlices(&p)
	if p.MiddleNames == nil || p.Emails == nil || p.PhoneNumbers == nil || p.Addresses == nil || p.Labels == nil {
		t.Fatalf("normalizePersonSlices left nil slices: %+v", p)
	}

	ownerID := uuid.New()
	viewerID := uuid.New()
	p.OwnerID = &ownerID
	p.OwnerDisplayName = stringPtrForTest("Owner")
	applyOwnership(&p, ownerID, true)
	if !p.IsOwner || p.OwnerDisplayName != nil {
		t.Fatalf("owner applicability = isOwner:%v display:%v", p.IsOwner, p.OwnerDisplayName)
	}
	p.OwnerDisplayName = stringPtrForTest("Owner")
	applyOwnership(&p, viewerID, true)
	if p.IsOwner || p.OwnerDisplayName == nil {
		t.Fatalf("shared applicability = isOwner:%v display:%v", p.IsOwner, p.OwnerDisplayName)
	}
	applyOwnership(&p, viewerID, false)
	if !p.IsOwner || p.OwnerDisplayName != nil {
		t.Fatalf("legacy applicability = isOwner:%v display:%v", p.IsOwner, p.OwnerDisplayName)
	}
}

func stringPtrForTest(v string) *string {
	return &v
}

func TestServicePersonPhotoMissingPerson(t *testing.T) {
	svc := NewService(newMemStore())
	missing := uuid.New()
	if err := svc.UpsertPhoto(context.Background(), missing, []byte("png"), "image/png", "hash", time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpsertPhoto missing = %v, want ErrNotFound", err)
	}
	if err := svc.DeletePhoto(context.Background(), missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeletePhoto missing = %v, want ErrNotFound", err)
	}
	if _, _, _, _, err := svc.GetPhoto(context.Background(), missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPhoto missing = %v, want ErrNotFound", err)
	}
}

func TestSnapshotClonesNonEmptyCustomFields(t *testing.T) {
	p := Person{CustomFields: map[string]any{"a": "b"}}
	snap := p.Snapshot(nil)
	if snap.CustomFields["a"] != "b" {
		t.Fatalf("CustomFields = %v", snap.CustomFields)
	}
	snap.CustomFields["a"] = "mutated"
	if p.CustomFields["a"] != "b" {
		t.Fatal("Snapshot's custom_fields map must be a copy, not shared with the source Person")
	}
}

// TestServiceDeleteRestoreHardDeletePropagateNotFound guards the not-found
// error paths in Delete/Restore/HardDelete, which look up the record before
// mutating it.
func TestServiceDeleteRestoreHardDeletePropagateNotFound(t *testing.T) {
	svc := NewService(newMemStore())
	ctx := context.Background()
	missing := uuid.New()

	if err := svc.Delete(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete(missing) = %v, want ErrNotFound", err)
	}
	if err := svc.Restore(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("Restore(missing) = %v, want ErrNotFound", err)
	}
	if err := svc.HardDelete(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("HardDelete(missing) = %v, want ErrNotFound", err)
	}
}

// TestServiceDeleteRestoreHardDeletePropagateStoreError guards the second
// error path in each method: the underlying store call itself failing
// after a successful lookup (as opposed to the lookup failing).
func TestServiceDeleteRestoreHardDeletePropagateStoreError(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()

	store := newMemStore()
	created, _, _ := NewService(store).Create(ctx, CreateInput{FirstName: "A", LastName: "B"})
	store.forceDeleteErr = boom
	if err := NewService(store).Delete(ctx, created.ID); !errors.Is(err, boom) {
		t.Errorf("Delete() = %v, want %v", err, boom)
	}

	store = newMemStore()
	created, _, _ = NewService(store).Create(ctx, CreateInput{FirstName: "A", LastName: "B"})
	_ = store.SoftDelete(ctx, created.ID)
	store.forceDeleteErr = boom
	if err := NewService(store).Restore(ctx, created.ID); !errors.Is(err, boom) {
		t.Errorf("Restore() = %v, want %v", err, boom)
	}
	if err := NewService(store).HardDelete(ctx, created.ID); !errors.Is(err, boom) {
		t.Errorf("HardDelete() = %v, want %v", err, boom)
	}
}
