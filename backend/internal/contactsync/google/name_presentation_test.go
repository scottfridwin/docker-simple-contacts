package google

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

func mustGooglePerson(t *testing.T, record contactsync.Record, etag string) googlePerson {
	t.Helper()
	p, err := toGooglePerson(record, etag)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNamePresentationGoogleRoundTripAndEdit(t *testing.T) {
	suffix, override, annotation := "Jr.", "Johnny Q Doe", "Neighbor"
	original := person.Person{
		ID: uuid.New(), FirstName: "John", MiddleNames: []string{"Anne Marie", "Quincy"},
		LastName: "Doe", Suffix: &suffix, DisplayNameOverride: &override, Annotation: &annotation,
	}
	out := mustGooglePerson(t, personToRecord(original, ""), "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Johnny" || out.Names[0].MiddleName != "Q" ||
		out.Names[0].FamilyName != "Doe" || out.Names[0].HonorificSuffix != "Jr. (Neighbor)" {
		t.Fatalf("Google name = %+v", out.Names)
	}
	remote := toProviderRecord(out, nil)
	created, _ := remoteToLocal(remote)
	if created.FirstName != original.FirstName || created.LastName != original.LastName ||
		!reflect.DeepEqual(created.MiddleNames, original.MiddleNames) ||
		created.Suffix == nil || *created.Suffix != suffix ||
		created.DisplayNameOverride == nil || *created.DisplayNameOverride != override ||
		created.Annotation == nil || *created.Annotation != annotation {
		t.Fatalf("round-tripped person = %+v", created)
	}
	if len(created.CustomFields) != 0 {
		t.Fatalf("metadata exposed as custom fields: %+v", created.CustomFields)
	}
	out.Names[0].GivenName = "Jonathan"
	remote = toProviderRecord(out, nil)
	created, _ = remoteToLocal(remote)
	if created.FirstName != "John" || created.DisplayNameOverride == nil || *created.DisplayNameOverride != "Jonathan Q Doe" {
		t.Fatalf("Google edit did not preserve real name: %+v", created)
	}
	update := fieldAwareUpdate(remote.Record.Fields, created)
	if !update.DisplayNameOverrideSet || update.DisplayNameOverride == nil || *update.DisplayNameOverride != "Jonathan Q Doe" {
		t.Fatalf("Google edit was not applied: %+v", update)
	}
}

func TestNamePresentationChunksAndInvalidMetadata(t *testing.T) {
	override := "John Smith"
	middle := []string{strings.Repeat("a", 250), strings.Repeat("b", 250), strings.Repeat("c", 250)}
	out := mustGooglePerson(t, personToRecord(person.Person{FirstName: "John", LastName: "Smith", MiddleNames: middle, DisplayNameOverride: &override}, ""), "")
	if len(out.UserDefined) < 2 {
		t.Fatalf("metadata was not split: %+v", out.UserDefined)
	}
	for _, field := range out.UserDefined {
		if len(field.Value) > 1024 {
			t.Fatalf("Google field exceeds limit: %d", len(field.Value))
		}
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if !reflect.DeepEqual(restored.MiddleNames, middle) {
		t.Fatalf("middle names = %#v", restored.MiddleNames)
	}
	out.UserDefined = out.UserDefined[:len(out.UserDefined)-1]
	fields := toProviderRecord(out, nil).Record.Fields
	if !fieldBool(fields, "invalid_name_presentation") {
		t.Fatal("missing chunk was not rejected")
	}
	out.UserDefined = append(out.UserDefined, out.UserDefined[len(out.UserDefined)-1])
	if !fieldBool(toProviderRecord(out, nil).Record.Fields, "invalid_name_presentation") {
		t.Fatal("duplicate chunk was not rejected")
	}
}

func TestNamePresentationAnnotationOnlyAndClearing(t *testing.T) {
	annotation, suffix := "Neighbor", "Jr."
	p := person.Person{FirstName: "John", LastName: "Doe", Suffix: &suffix, Annotation: &annotation}
	out := mustGooglePerson(t, personToRecord(p, ""), "")
	if out.Names[0].GivenName != "John" || out.Names[0].FamilyName != "Doe" || out.Names[0].HonorificSuffix != "Jr. (Neighbor)" {
		t.Fatalf("annotation-only name = %+v", out.Names)
	}
	in, _ := remoteToLocal(toProviderRecord(out, nil))
	if in.Suffix == nil || *in.Suffix != suffix || in.Annotation == nil || *in.Annotation != annotation {
		t.Fatalf("annotation-only import = %+v", in)
	}
	out.Names[0].HonorificSuffix = "III"
	fields := toProviderRecord(out, nil).Record.Fields
	if fieldIsSet(fields, "suffix") || !fieldBool(fields, "name_presentation_suffix_conflict") {
		t.Fatal("ambiguous Google suffix edit must not overwrite the real suffix")
	}
	p.Annotation = nil
	out = mustGooglePerson(t, personToRecord(p, ""), "")
	if out.Names[0].HonorificSuffix != "Jr." || len(out.UserDefined) != 1 {
		t.Fatalf("cleared annotation = %+v", out)
	}
}

func TestFirstNameOnlyAnnotationDoesNotInventLastName(t *testing.T) {
	annotation := "Neighbor"
	original := person.Person{FirstName: "Bob", Annotation: &annotation}
	out := mustGooglePerson(t, personToRecord(original, ""), "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Bob" || out.Names[0].FamilyName != "" || out.Names[0].HonorificSuffix != "(Neighbor)" {
		t.Fatalf("Google name = %+v", out.Names)
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if restored.FirstName != "Bob" || restored.LastName != "" || restored.Annotation == nil || *restored.Annotation != annotation {
		t.Fatalf("restored contact = %+v", restored)
	}
}

type capturingNameService struct {
	stubPersonService
	update person.UpdateInput
}

func (s *capturingNameService) Update(_ context.Context, _ uuid.UUID, update person.UpdateInput) (*person.Person, person.ValidationErrors, error) {
	s.update = update
	return &person.Person{}, nil, nil
}

func TestMissingNameMetadataPreservesLinkedLocalName(t *testing.T) {
	override, annotation := "Johnny Doe", "Neighbor"
	now := time.Now().UTC()
	local := &person.Person{ID: uuid.New(), FirstName: "John", LastName: "Doe", DisplayNameOverride: &override, Annotation: &annotation, UpdatedAt: now.Add(-time.Hour)}
	service := &capturingNameService{stubPersonService: stubPersonService{t: t}}
	adapter := &Adapter{people: service, links: noopLinkStore{}, logger: slog.Default()}
	remote := toProviderRecord(googlePerson{
		ResourceName: "people/1", Names: []googleName{{GivenName: "Johnny", FamilyName: "Doe", HonorificSuffix: "(Neighbor)"}},
		Metadata: googleMetadata{Sources: []googleSource{{UpdateTime: now.Format(time.RFC3339Nano)}}},
	}, nil)
	model, _ := remoteToLocal(remote)
	var pending []pendingRelationship
	if err := adapter.reconcileExisting(context.Background(), uuid.New(), contactsync.AuthSession{}, local, model, remote, &pending); err != nil {
		t.Fatal(err)
	}
	got := service.update
	if got.FirstNameSet || got.MiddleNamesSet || got.LastNameSet || got.SuffixSet || got.AnnotationSet || got.DisplayNameOverrideSet {
		t.Fatalf("missing metadata would change name: %+v", got)
	}
}

func TestReservedNameMetadataCollisionFailsExport(t *testing.T) {
	for _, key := range []string{"contacts_name_presentation_1", " contacts_name_presentation"} {
		record := personToRecord(person.Person{FirstName: "Ada", CustomFields: map[string]any{key: "user data"}}, "")
		if _, err := toGooglePerson(record, ""); err == nil {
			t.Fatalf("expected collision error for %q", key)
		}
	}
}
