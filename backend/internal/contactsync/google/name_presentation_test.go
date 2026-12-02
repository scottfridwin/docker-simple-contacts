package google

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"reflect"
	"strconv"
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

func TestNamePresentationUsesReadableFieldsAndRejectsIncompleteData(t *testing.T) {
	override := "John Smith"
	middle := []string{"Anne Marie", "Quincy"}
	out := mustGooglePerson(t, personToRecord(person.Person{FirstName: "John", LastName: "Smith", MiddleNames: middle, DisplayNameOverride: &override}, ""), "")
	expected := map[string]string{
		realFirstNameUserDefinedKey:           "John",
		realMiddleNamesUserDefinedKey:         `["Anne Marie","Quincy"]`,
		realLastNameUserDefinedKey:            "Smith",
		realDisplayNameOverrideUserDefinedKey: override,
	}
	syncMetadataFound := false
	for _, field := range out.UserDefined {
		if field.Value == "" {
			t.Errorf("%s has an empty value", field.Key)
		}
		if field.Key == syncMetadataUserDefinedKey {
			var metadata googleSyncMetadata
			if err := json.Unmarshal([]byte(field.Value), &metadata); err != nil {
				t.Fatalf("decode sync metadata: %v", err)
			}
			if metadata.Version != 1 || metadata.ExportedDisplayName == nil ||
				*metadata.ExportedDisplayName != override ||
				!reflect.DeepEqual(metadata.EmptyFields, []string{"Suffix", "Annotation"}) {
				t.Fatalf("sync metadata = %+v", metadata)
			}
			syncMetadataFound = true
			continue
		}
		if want, ok := expected[field.Key]; ok {
			if field.Value != want {
				t.Errorf("%s = %q, want %q", field.Key, field.Value, want)
			}
			delete(expected, field.Key)
		} else if strings.HasPrefix(field.Key, realNameUserDefinedPrefix) ||
			strings.HasPrefix(field.Key, namePresentationUserDefinedKey) {
			t.Errorf("unexpected reserved name field %q", field.Key)
		}
	}
	if len(expected) != 0 {
		t.Fatalf("missing readable name fields: %+v", expected)
	}
	if !syncMetadataFound {
		t.Fatal("missing combined Google sync metadata")
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if !reflect.DeepEqual(restored.MiddleNames, middle) {
		t.Fatalf("middle names = %#v", restored.MiddleNames)
	}
	out.UserDefined = removeGoogleUserDefinedKey(out.UserDefined, realMiddleNamesUserDefinedKey)
	fields := toProviderRecord(out, nil).Record.Fields
	if !fieldBool(fields, "invalid_name_presentation") {
		t.Fatal("missing readable name field was not rejected")
	}
	out.UserDefined = append(out.UserDefined, googleUserDefined{Key: realFirstNameUserDefinedKey, Value: "Other"})
	if !fieldBool(toProviderRecord(out, nil).Record.Fields, "invalid_name_presentation") {
		t.Fatal("duplicate readable name field was not rejected")
	}
}

func TestCombinedSyncMetadataCarriesLocalIDAndOpaqueNameState(t *testing.T) {
	localID := uuid.New()
	out := mustGooglePerson(t, personToRecord(person.Person{
		ID: localID, FirstName: "Jane", LastName: "Doe",
	}, ""), "")

	metadataCount := 0
	for _, field := range out.UserDefined {
		switch field.Key {
		case syncMetadataUserDefinedKey:
			metadataCount++
		case realEmptyFieldsUserDefinedKey, realExportedDisplayNameUserDefinedKey, localIDUserDefinedKey:
			t.Fatalf("opaque metadata emitted as a separate userDefined field: %+v", field)
		}
	}
	if metadataCount != 1 {
		t.Fatalf("combined metadata entries = %d, want one", metadataCount)
	}

	fields := toProviderRecord(out, nil).Record.Fields
	if got := fieldString(fields, "local_id"); got != localID.String() {
		t.Fatalf("local ID = %q, want %q", got, localID)
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if restored.FirstName != "Jane" || restored.LastName != "Doe" {
		t.Fatalf("canonical name fields were not restored: %+v", restored)
	}
}

func TestInvalidCombinedSyncMetadataRejectsReadableNameFields(t *testing.T) {
	out := mustGooglePerson(t, personToRecord(person.Person{FirstName: "Jane"}, ""), "")
	out.UserDefined = append(out.UserDefined,
		googleUserDefined{Key: syncMetadataUserDefinedKey, Value: `{"version":1}`},
	)
	fields := toProviderRecord(out, nil).Record.Fields
	if !fieldBool(fields, "invalid_name_presentation") {
		t.Fatal("incomplete sync metadata was not rejected")
	}
	if fieldString(fields, "local_id") != "" {
		t.Fatal("invalid sync metadata supplied a local ID")
	}
}

func TestPreviousReadableNameFieldsWithEmptyValuesRemainReadable(t *testing.T) {
	out := googlePerson{
		Names: []googleName{{GivenName: "John Smith"}},
		UserDefined: []googleUserDefined{
			{Key: realFirstNameUserDefinedKey, Value: "John"},
			{Key: realMiddleNamesUserDefinedKey, Value: `[]`},
			{Key: realLastNameUserDefinedKey, Value: "Smith"},
			{Key: realSuffixUserDefinedKey, Value: ""},
			{Key: realDisplayNameOverrideUserDefinedKey, Value: ""},
			{Key: realAnnotationUserDefinedKey, Value: ""},
			{Key: realExportedDisplayNameUserDefinedKey, Value: "John Smith"},
		},
	}
	fields := toProviderRecord(out, nil).Record.Fields
	if fieldBool(fields, "invalid_name_presentation") {
		t.Fatal("previous readable name fields with empty values were rejected")
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if restored.FirstName != "John" || restored.LastName != "Smith" ||
		restored.Suffix != nil || restored.DisplayNameOverride != nil || restored.Annotation != nil {
		t.Fatalf("previous readable fields restored incorrectly: %+v", restored)
	}
}

func TestLongMiddleNamesUseReadableJSONChunks(t *testing.T) {
	middleNames := make([]string, person.MaxMiddleNames)
	for i := range middleNames {
		middleNames[i] = strings.Repeat(string(rune('A'+i)), person.MaxNameLength)
	}
	out := mustGooglePerson(t, personToRecord(person.Person{
		FirstName: "Ada", MiddleNames: middleNames,
	}, ""), "")
	var fields []googleUserDefined
	for _, field := range out.UserDefined {
		if field.Key == realMiddleNamesUserDefinedKey || strings.HasPrefix(field.Key, realMiddleNamesUserDefinedKey+"_") {
			fields = append(fields, field)
		}
	}
	if len(fields) < 2 {
		t.Fatal("expected long middle names to use multiple readable fields")
	}
	var restoredNames []string
	for i, field := range fields {
		expectedKey := realMiddleNamesUserDefinedKey
		if i > 0 {
			expectedKey += "_" + strconv.Itoa(i)
		}
		if field.Key != expectedKey {
			t.Fatalf("middle-name field %d = %q, want %q", i, field.Key, expectedKey)
		}
		if len(field.Value) > person.MaxStringValueLength {
			t.Fatalf("middle-name field %q exceeds limit: %d", field.Key, len(field.Value))
		}
		var chunk []string
		if err := json.Unmarshal([]byte(field.Value), &chunk); err != nil {
			t.Fatalf("decode middle-name field %q: %v", field.Key, err)
		}
		restoredNames = append(restoredNames, chunk...)
	}
	if !reflect.DeepEqual(restoredNames, middleNames) {
		t.Fatalf("middle-name chunks = %#v, want %#v", restoredNames, middleNames)
	}
	restored, _ := remoteToLocal(toProviderRecord(out, nil))
	if !reflect.DeepEqual(restored.MiddleNames, middleNames) {
		t.Fatalf("round-tripped middle names = %#v", restored.MiddleNames)
	}
}

func removeGoogleUserDefinedKey(fields []googleUserDefined, key string) []googleUserDefined {
	filtered := fields[:0]
	for _, field := range fields {
		if field.Key != key {
			filtered = append(filtered, field)
		}
	}
	return filtered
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
		if isNamePresentationKey(field.Key) {
			metadataCount++
		}
	}
	syncMetadataCount := 0
	for _, field := range out.UserDefined {
		if field.Key == syncMetadataUserDefinedKey {
			syncMetadataCount++
		}
	}
	if out.Names[0].GivenName != "John Doe Jr." || out.Names[0].HonorificSuffix != "" ||
		metadataCount != 4 || syncMetadataCount != 1 {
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
	for _, key := range []string{
		"contacts_name_presentation_1", " contacts_name_presentation",
		"real_Custom", "Pronouns", "contacts_pronouns",
	} {
		record := personToRecord(person.Person{FirstName: "Ada", CustomFields: map[string]any{key: "user data"}}, "")
		if _, err := toGooglePerson(record, ""); err == nil {
			t.Fatalf("expected collision error for %q", key)
		}
	}
}
