package google

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	nickname := "Johnny"
	original := person.Person{
		ID: uuid.New(), FirstName: "John", MiddleNames: []string{"Anne Marie", "Quincy"},
		LastName: "Doe", Suffix: &suffix, Nickname: &nickname, DisplayNameOverride: &override, Annotation: &annotation,
	}
	out := mustGooglePerson(t, personToRecord(original, ""), "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Johnny Q Doe (Neighbor)" || out.Names[0].MiddleName != "" ||
		out.Names[0].FamilyName != "" || out.Names[0].HonorificSuffix != "" {
		t.Fatalf("Google name = %+v", out.Names)
	}
	remote := toProviderRecord(out, nil)
	created, _ := remoteToLocal(remote)
	if created.FirstName != original.FirstName || created.LastName != original.LastName ||
		!reflect.DeepEqual(created.MiddleNames, original.MiddleNames) ||
		created.Suffix == nil || *created.Suffix != suffix ||
		created.Nickname == nil || *created.Nickname != nickname ||
		created.DisplayNameOverride == nil || *created.DisplayNameOverride != override ||
		created.Annotation == nil || *created.Annotation != annotation {
		t.Fatalf("round-tripped person = %+v", created)
	}
	if len(created.CustomFields) != 0 {
		t.Fatalf("metadata exposed as custom fields: %+v", created.CustomFields)
	}
	out.Names[0].GivenName = "Jonathan Doe (Neighbor)"
	remote = toProviderRecord(out, nil)
	created, _ = remoteToLocal(remote)
	if created.FirstName != "John" || created.DisplayNameOverride == nil || *created.DisplayNameOverride != "Jonathan Doe" {
		t.Fatalf("Google edit did not preserve real name: %+v, fields=%+v", created, remote.Record.Fields)
	}
	update := fieldAwareUpdate(remote.Record.Fields, created)
	if !update.DisplayNameOverrideSet || update.DisplayNameOverride == nil || *update.DisplayNameOverride != "Jonathan Doe" {
		t.Fatalf("Google edit was not applied: %+v", update)
	}
}

func TestNamePresentationUsesOneGoogleNameComponent(t *testing.T) {
	nickname, suffix, annotation := "Bill", "Jr.", "Neighbor"
	p := person.Person{
		FirstName: "William", MiddleNames: []string{"Middle"}, LastName: "Smith",
		Nickname: &nickname, Suffix: &suffix, Annotation: &annotation,
	}
	out := mustGooglePerson(t, personToRecord(p, ""), "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Bill Smith (Neighbor)" ||
		out.Names[0].MiddleName != "" || out.Names[0].FamilyName != "" || out.Names[0].HonorificSuffix != "" {
		t.Fatalf("Google name projection = %+v", out.Names)
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if restored.FirstName != "William" || restored.LastName != "Smith" ||
		!reflect.DeepEqual(restored.MiddleNames, []string{"Middle"}) ||
		restored.Nickname == nil || *restored.Nickname != nickname ||
		restored.Suffix == nil || *restored.Suffix != suffix ||
		restored.Annotation == nil || *restored.Annotation != annotation {
		t.Fatalf("canonical name fields were not restored: %+v", restored)
	}
}

func TestGoogleDisplayNameEditCreatesOverrideWithoutExistingOverride(t *testing.T) {
	p := person.Person{FirstName: "William", MiddleNames: []string{"Middle"}, LastName: "Smith"}
	out := mustGooglePerson(t, personToRecord(p, ""), "")
	out.Names[0].GivenName = "Bill Smith"
	remote := toProviderRecord(out, nil)
	created, _ := remoteToLocal(remote)
	update := fieldAwareUpdate(remote.Record.Fields, created)
	if created.FirstName != "William" || created.DisplayNameOverride == nil ||
		*created.DisplayNameOverride != "Bill Smith" || !update.DisplayNameOverrideSet ||
		update.DisplayNameOverride == nil || *update.DisplayNameOverride != "Bill Smith" {
		t.Fatalf("Google display-name edit = %+v, update %+v", created, update)
	}
}

func TestLegacyNamePresentationMetadataRemainsReadable(t *testing.T) {
	metadata := namePresentation{
		Version: 1, First: "John", Middle: []string{"Anne"}, Last: "Doe", Suffix: "Jr.",
		Override: "Johnny Doe", Annotation: "Neighbor", Given: "Johnny", Family: "Doe",
		GoogleSuffix: "Jr. (Neighbor)",
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	value := "1:1:" + base64.RawStdEncoding.EncodeToString(encoded)
	remote := toProviderRecord(googlePerson{
		Names:       []googleName{{GivenName: "Johnny", FamilyName: "Doe", HonorificSuffix: "Jr. (Neighbor)"}},
		UserDefined: []googleUserDefined{{Key: namePresentationUserDefinedKey, Value: value}},
	}, nil)
	if fieldBool(remote.Record.Fields, "invalid_name_presentation") {
		t.Fatal("legacy metadata was rejected")
	}
	created, _ := remoteToLocal(remote)
	if created.FirstName != "John" || !reflect.DeepEqual(created.MiddleNames, []string{"Anne"}) ||
		created.DisplayNameOverride == nil || *created.DisplayNameOverride != "Johnny Doe" ||
		created.Suffix == nil || *created.Suffix != "Jr." {
		t.Fatalf("legacy metadata did not restore canonical fields: %+v", created)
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
	if out.Names[0].GivenName != "John Doe Jr. (Neighbor)" || out.Names[0].FamilyName != "" ||
		out.Names[0].MiddleName != "" || out.Names[0].HonorificSuffix != "" {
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
	metadataCount := 0
	for _, field := range out.UserDefined {
		if field.Key == namePresentationUserDefinedKey {
			metadataCount++
		}
	}
	if out.Names[0].GivenName != "John Doe Jr." || out.Names[0].HonorificSuffix != "" || metadataCount != 1 {
		t.Fatalf("cleared annotation = %+v", out)
	}
}

func TestNamePresentationAnnotationEditDoesNotDuplicateAnnotation(t *testing.T) {
	annotation := "Neighbor"
	out := mustGooglePerson(t, personToRecord(person.Person{
		FirstName: "John", LastName: "Doe", Annotation: &annotation,
	}, ""), "")
	out.Names[0].GivenName = "Jonathan Doe (Work)"
	fields := toProviderRecord(out, nil).Record.Fields
	if got := fieldString(fields, "display_name_override"); got != "Jonathan Doe" {
		t.Fatalf("override = %q, fields=%+v", got, fields)
	}
	if !fieldBool(fields, "name_presentation_annotation_conflict") ||
		fieldString(fields, "annotation") != annotation {
		t.Fatal("edited annotation was not preserved as a local annotation conflict")
	}
}

func TestFirstNameOnlyAnnotationDoesNotInventLastName(t *testing.T) {
	annotation := "Neighbor"
	original := person.Person{FirstName: "Bob", Annotation: &annotation}
	out := mustGooglePerson(t, personToRecord(original, ""), "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Bob (Neighbor)" || out.Names[0].FamilyName != "" ||
		out.Names[0].MiddleName != "" || out.Names[0].HonorificSuffix != "" {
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
