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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

func TestModifyGroupMembersRejectsPartialSuccess(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"success", `{}`, false},
		{"missing person", `{"notFoundResourceNames":["people/1"]}`, true},
		{"last group", `{"canNotRemoveLastContactGroupResourceNames":["people/1"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: server.Client()}
			err := adapter.modifyGroupMembers(context.Background(), "token", "contactGroups/test", []string{"people/1"}, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("modifyGroupMembers error = %v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestExpiredSyncTokenError(t *testing.T) {
	const expired = `{"error":{"code":400,"status":"FAILED_PRECONDITION","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"EXPIRED_SYNC_TOKEN","domain":"people.googleapis.com"}]}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"Google expired token", http.StatusBadRequest, expired, true},
		{"legacy gone", http.StatusGone, "", true},
		{"other bad request", http.StatusBadRequest, `{"error":{"message":"bad request"}}`, false},
		{"wrong domain", http.StatusBadRequest, strings.ReplaceAll(expired, "people.googleapis.com", "other.googleapis.com"), false},
		{"wrong error type", http.StatusBadRequest, strings.ReplaceAll(expired, "google.rpc.ErrorInfo", "google.rpc.Other"), false},
		{"malformed response", http.StatusBadRequest, `EXPIRED_SYNC_TOKEN`, false},
		{"server error", http.StatusInternalServerError, expired, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (&apiError{Status: tc.status, Body: tc.body}).expiredSyncToken(); got != tc.want {
				t.Fatalf("expiredSyncToken() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRefreshAuthorizationDistinguishesTransientFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		refresh    string
		wantReauth bool
	}{
		{"transient outage", http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`, "refresh-token", false},
		{"revoked refresh token", http.StatusBadRequest, `{"error":"invalid_grant"}`, "refresh-token", true},
		{"missing refresh token", http.StatusOK, `{}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			adapter := &Adapter{cfg: Config{TokenURL: server.URL, ClientID: "test", ClientSecret: "test"}}
			_, err := adapter.RefreshAuthorization(context.Background(), contactsync.AuthSession{RefreshToken: tc.refresh})
			if err == nil {
				t.Fatal("expected refresh failure")
			}
			var reauth *reauthRequiredError
			if got := errors.As(err, &reauth); got != tc.wantReauth {
				t.Fatalf("reauth required = %v, want %v: %v", got, tc.wantReauth, err)
			}
		})
	}
}

// TestPersonToRecordUsesProvidedExternalID guards the multi-account collision
// fix: the remote resource id must come from the caller (looked up per sync
// account) instead of a single shared Person.custom_fields value, since one
// Person can be linked to different remote records on different accounts.
// TestResolveMembershipsMapsUserGroupsToLabelsAndStarredToFavorite guards the
// mapping decision: a Google contact's memberships in user-created groups
// become labels, membership in the "starred" system group becomes
// is_favorite, and every other system group (myContacts, etc.) is ignored
// entirely - a plain Google account has nearly every contact in myContacts,
// which must never leak into Person.Labels.
func TestResolveMembershipsMapsUserGroupsToLabelsAndStarredToFavorite(t *testing.T) {
	resolver := &groupResolver{
		byResourceName: map[string]contactGroup{
			"contactGroups/g1":         {ResourceName: "contactGroups/g1", Name: "Family"},
			"contactGroups/g2":         {ResourceName: "contactGroups/g2", Name: "Book Club"},
			"contactGroups/myContacts": {ResourceName: "contactGroups/myContacts", Name: "myContacts", System: true},
			"contactGroups/starred":    {ResourceName: "contactGroups/starred", Name: "starred", System: true},
		},
		byName:    map[string]contactGroup{"Family": {ResourceName: "contactGroups/g1", Name: "Family"}, "Book Club": {ResourceName: "contactGroups/g2", Name: "Book Club"}},
		starredID: "contactGroups/starred",
	}
	memberships := []googleMembership{
		{ContactGroupMembership: &googleContactGroupMembership{ContactGroupResourceName: "contactGroups/g1"}},
		{ContactGroupMembership: &googleContactGroupMembership{ContactGroupResourceName: "contactGroups/myContacts"}},
		{ContactGroupMembership: &googleContactGroupMembership{ContactGroupResourceName: "contactGroups/starred"}},
	}

	labels, isFavorite := resolveMemberships(memberships, resolver)

	if len(labels) != 1 || labels[0] != "Family" {
		t.Fatalf("labels = %+v, want [Family]", labels)
	}
	if !isFavorite {
		t.Fatal("isFavorite = false, want true (starred membership present)")
	}
}

// TestResolveMembershipsNilResolver guards a pure-function unit test caller
// that doesn't have a live Google account to list groups from - it must not
// panic, and should behave as if the contact has no labels/favorite.
func TestResolveMembershipsNilResolver(t *testing.T) {
	labels, isFavorite := resolveMemberships([]googleMembership{
		{ContactGroupMembership: &googleContactGroupMembership{ContactGroupResourceName: "contactGroups/g1"}},
	}, nil)
	if len(labels) != 0 || isFavorite {
		t.Fatalf("labels=%+v isFavorite=%v, want empty/false for a nil resolver", labels, isFavorite)
	}
}

// TestReconcileMembershipsClearsAllLabelsWithoutTouchingUpdateContact guards
// the core API constraint driving this whole design: Google rejects an
// updateContact call whose updatePersonFields mask includes memberships but
// whose payload has zero memberships (e.g. clearing every label), so
// membership changes must always go through contactGroups.members.modify
// instead - never through the person payload itself.
func TestReconcileMembershipsClearsAllLabelsViaModifyNotUpdateContact(t *testing.T) {
	var modifyPaths []string
	var modifyBodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/members:modify") {
			modifyPaths = append(modifyPaths, r.URL.Path)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			modifyBodies = append(modifyBodies, body)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		t.Fatalf("unexpected request to %s", r.URL.Path)
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	resolver := &groupResolver{
		byResourceName: map[string]contactGroup{"contactGroups/g1": {ResourceName: "contactGroups/g1", Name: "Family"}},
		byName:         map[string]contactGroup{"Family": {ResourceName: "contactGroups/g1", Name: "Family"}},
	}
	current := googlePerson{
		ResourceName: "people/1",
		Memberships: []googleMembership{
			{ContactGroupMembership: &googleContactGroupMembership{ContactGroupResourceName: "contactGroups/g1"}},
		},
	}
	record := contactsync.Record{Fields: map[string]contactsync.FieldState{
		"labels": {IsSet: true, Value: []string{}},
	}}

	if err := adapter.reconcileMemberships(context.Background(), "token", resolver, "people/1", current, record); err != nil {
		t.Fatalf("reconcileMemberships: %v", err)
	}
	if len(modifyPaths) != 1 || modifyPaths[0] != "/contactGroups/g1/members:modify" {
		t.Fatalf("modifyPaths = %+v, want exactly one call to remove from contactGroups/g1", modifyPaths)
	}
	if toRemove, ok := modifyBodies[0]["resourceNamesToRemove"].([]any); !ok || len(toRemove) != 1 || toRemove[0] != "people/1" {
		t.Fatalf("modify body = %+v, want resourceNamesToRemove=[people/1]", modifyBodies[0])
	}
}

func TestToProviderRecordMapsGooglePhoto(t *testing.T) {
	updatedAt := time.Now().UTC()
	record := toProviderRecord(googlePerson{
		ResourceName: "people/photo",
		Metadata:     googleMetadata{Sources: []googleSource{{UpdateTime: updatedAt.Format(time.RFC3339Nano)}}},
		Photos:       []googlePhoto{{URL: "https://photos.example/contact.jpg", Default: true}},
	}, nil)
	field, ok := record.Record.Fields["photo"]
	if !ok || !field.IsSet {
		t.Fatal("photo field missing or not set")
	}
	if field.Value != "https://photos.example/contact.jpg" {
		t.Fatalf("photo value = %#v", field.Value)
	}
}

func TestToProviderRecordMapsMissingGooglePhoto(t *testing.T) {
	record := toProviderRecord(googlePerson{ResourceName: "people/no-photo"}, nil)
	field, ok := record.Record.Fields["photo"]
	if !ok || !field.IsSet {
		t.Fatal("photo field missing or not set")
	}
	if field.Value != nil {
		t.Fatalf("photo value = %#v, want nil", field.Value)
	}
}

func TestReconcilePhotoPayloadUpdateAndDelete(t *testing.T) {
	var updateCalls, deleteCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, ":updateContactPhoto"):
			updateCalls++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode photo body: %v", err)
			}
			if body["photoBytes"] == "" {
				t.Fatal("photoBytes missing")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"resourceName": "people/1"})
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, ":deleteContactPhoto"):
			deleteCalls++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected photo request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL, PhotoSyncEnabled: true}, http: http.DefaultClient, logger: slog.Default()}
	session := contactsync.AuthSession{AccessToken: "token"}
	err := adapter.reconcilePhotoPayload(context.Background(), session, "people/1", contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"photo": {IsSet: true, Value: &contactsync.Photo{Data: []byte("png"), MIMEType: "image/png"}},
		},
	})
	if err != nil {
		t.Fatalf("photo update: %v", err)
	}
	err = adapter.reconcilePhotoPayload(context.Background(), session, "people/1", contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"photo": {IsSet: true, Value: nil},
		},
	})
	if err != nil {
		t.Fatalf("photo delete: %v", err)
	}
	if updateCalls != 1 || deleteCalls != 1 {
		t.Fatalf("update/delete calls = %d/%d, want 1/1", updateCalls, deleteCalls)
	}
}

func TestPhotoSyncDisabledSkipsImportAndExport(t *testing.T) {
	adapter := &Adapter{}
	record := contactsync.Record{Fields: map[string]contactsync.FieldState{
		"first_name": {IsSet: true, Value: "Ada"},
		"photo":      {IsSet: true, Value: &contactsync.Photo{Data: []byte("photo")}},
	}}
	for _, photo := range []any{"https://example.invalid/photo", nil} {
		remote := contactsync.ProviderRecord{Record: contactsync.Record{Fields: map[string]contactsync.FieldState{
			"photo": {IsSet: true, Value: photo},
		}}}
		if err := adapter.reconcileRemotePhoto(context.Background(), contactsync.AuthSession{}, uuid.New(), remote); err != nil {
			t.Fatalf("disabled photo import: %v", err)
		}
	}
	for _, photo := range []any{&contactsync.Photo{Data: []byte("photo")}, nil} {
		record.Fields["photo"] = contactsync.FieldState{IsSet: true, Value: photo}
		if err := adapter.reconcilePhotoPayload(context.Background(), contactsync.AuthSession{}, "people/1", record); err != nil {
			t.Fatalf("disabled photo export: %v", err)
		}
	}
	withoutPhoto := contactsync.Record{Fields: map[string]contactsync.FieldState{
		"first_name": {IsSet: true, Value: "Ada"},
	}}
	result := adapter.attachPhotoForExport(context.Background(), uuid.New(), withoutPhoto)
	if _, ok := result.Fields["photo"]; ok || result.Fields["first_name"].Value != "Ada" {
		t.Fatalf("disabled photo attachment changed record: %+v", result)
	}
}

func TestPersonToRecordUsesProvidedExternalID(t *testing.T) {
	p := person.Person{
		ID:        uuid.New(),
		FirstName: "Ada",
		LastName:  "Lovelace",
		UpdatedAt: time.Now(),
	}

	forAccountA := personToRecord(p, "people/account-a-contact")
	forAccountB := personToRecord(p, "people/account-b-contact")

	if forAccountA.ExternalID != "people/account-a-contact" {
		t.Fatalf("account A external id = %q", forAccountA.ExternalID)
	}
	if forAccountB.ExternalID != "people/account-b-contact" {
		t.Fatalf("account B external id = %q", forAccountB.ExternalID)
	}
	if forAccountA.ExternalID == forAccountB.ExternalID {
		t.Fatal("expected different accounts to resolve different external ids for the same person")
	}
}

// TestRemoteToLocalDoesNotWriteCustomFields ensures newly imported contacts no
// longer stash the remote resource name in Person.custom_fields, since that
// single shared field can't hold a separate id per connected account.
func TestRemoteToLocalDoesNotWriteCustomFields(t *testing.T) {
	record := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: "people/abc123",
			Fields: map[string]contactsync.FieldState{
				"first_name": {IsSet: true, Value: "Grace"},
				"last_name":  {IsSet: true, Value: "Hopper"},
			},
		},
	}

	create, localID := remoteToLocal(record)

	if localID != nil {
		t.Fatalf("expected no local id mapping, got %v", *localID)
	}
	if len(create.CustomFields) != 0 {
		t.Fatalf("expected no custom fields written, got %+v", create.CustomFields)
	}
}

// TestFieldStringsNeverReturnsNilForEmptyValue guards a real bug: a Google
// contact with no middle name/phone numbers has an IsSet=true but empty
// []string field. append([]string(nil), values...) stays nil for an empty
// slice, and that nil later flows into person.UpdateInput.MiddleNames /
// PhoneNumbers, which hit a NOT NULL Postgres column and fail the update
// ("null value in column \"middle_names\" ... violates not-null constraint").
func TestFieldStringsNeverReturnsNilForEmptyValue(t *testing.T) {
	fields := map[string]contactsync.FieldState{
		"middle_names": {IsSet: true, Value: []string{}},
	}
	got := fieldStrings(fields, "middle_names")
	if got == nil {
		t.Fatal("fieldStrings returned nil for an empty-but-set field, want non-nil []string{}")
	}
	if len(got) != 0 {
		t.Fatalf("expected empty slice, got %+v", got)
	}
}

// TestRemoteToLocalProducesUpdatableMiddleNames exercises the same bug at the
// remoteToLocal boundary used directly by mergeRemoteRecord's local update.
func TestRemoteToLocalProducesUpdatableMiddleNames(t *testing.T) {
	record := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: "people/abc123",
			Fields: map[string]contactsync.FieldState{
				"first_name":    {IsSet: true, Value: "Grace"},
				"last_name":     {IsSet: true, Value: "Hopper"},
				"middle_names":  {IsSet: true, Value: []string{}},
				"phone_numbers": {IsSet: true, Value: []string{}},
			},
		},
	}

	create, _ := remoteToLocal(record)

	if create.MiddleNames == nil {
		t.Fatal("MiddleNames is nil, would violate the persons.middle_names NOT NULL constraint")
	}
	if create.PhoneNumbers == nil {
		t.Fatal("PhoneNumbers is nil, would violate the persons.phone_numbers NOT NULL constraint")
	}
}

// TestMultipleMiddleNamesRoundTripThroughGoogle ensures canonical middle
// names survive even though the Google display projection does not expose
// them as visible name components.
func TestMultipleMiddleNamesRoundTripThroughGoogle(t *testing.T) {
	record := contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"first_name":   {IsSet: true, Value: "Grace"},
			"last_name":    {IsSet: true, Value: "Hopper"},
			"middle_names": {IsSet: true, Value: []string{"Brewster", "Murray"}},
		},
	}

	out := mustGooglePerson(t, record, "etag")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Grace Hopper" || out.Names[0].MiddleName != "" {
		t.Fatalf("exported Google name = %+v", out.Names)
	}

	imported := toProviderRecord(out, nil)
	create, _ := remoteToLocal(imported)
	if len(create.MiddleNames) != 2 || create.MiddleNames[0] != "Brewster" || create.MiddleNames[1] != "Murray" {
		t.Fatalf("re-imported MiddleNames = %+v, want [Brewster Murray]", create.MiddleNames)
	}
}

func TestFirstNameOnlyGoogleRoundTripPreservesEmptyLastName(t *testing.T) {
	record := personToRecord(person.Person{
		FirstName:   "Mononym",
		MiddleNames: []string{},
	}, "")

	out := mustGooglePerson(t, record, "")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Mononym" || out.Names[0].FamilyName != "" {
		t.Fatalf("exported names = %+v, want given name with an empty family name", out.Names)
	}
	encodedName, err := json.Marshal(out.Names[0])
	if err != nil {
		t.Fatalf("marshal Google name: %v", err)
	}
	if !strings.Contains(string(encodedName), `"familyName":""`) {
		t.Fatalf("marshaled Google name = %s, want empty familyName", encodedName)
	}

	imported := toProviderRecord(out, nil)
	lastName, ok := imported.Record.Fields["last_name"]
	if !ok || !lastName.IsSet || lastName.Value != "" {
		t.Fatalf("imported last_name field = %+v, want explicitly set empty string", lastName)
	}
	create, _ := remoteToLocal(imported)
	if create.FirstName != "Mononym" || create.LastName != "" {
		t.Fatalf("re-imported name = %q %q, want %q and an empty last name", create.FirstName, create.LastName, "Mononym")
	}
	update := fieldAwareUpdate(imported.Record.Fields, create)
	if !update.LastNameSet || update.LastName == nil || *update.LastName != "" {
		t.Fatalf("remote update last_name = %+v (set=%v), want explicitly set empty string", update.LastName, update.LastNameSet)
	}
	if errs := person.ValidateCreate(create); errs.HasErrors() {
		t.Fatalf("imported first-name-only contact is invalid: %v", errs)
	}
}

func TestBusinessContactGoogleRoundTrip(t *testing.T) {
	org := &contactsync.Organization{Name: "Bob's Plumbing"}
	record := personToRecord(person.Person{Organization: org}, "")
	out := mustGooglePerson(t, record, "")
	if len(out.Names) != 1 || out.Names[0].GivenName != org.Name ||
		len(out.Organizations) != 1 || out.Organizations[0].Name != org.Name {
		t.Fatalf("Google business = %+v", out)
	}
	imported := toProviderRecord(out, nil)
	create, _ := remoteToLocal(imported)
	if create.FirstName != "" || create.LastName != "" || create.Organization == nil || create.Organization.Name != org.Name {
		t.Fatalf("imported business = %+v", create)
	}
	if errs := person.ValidateCreate(create); errs.HasErrors() {
		t.Fatalf("imported business invalid: %v", errs)
	}
	adapter := &Adapter{people: &stubPersonService{t: t}}
	if match, ok, err := adapter.findUnlinkedMatch(context.Background(), uuid.New(), create); ok || match != nil || err != nil {
		t.Fatalf("business unexpectedly matched: %+v", match)
	}
}

// TestFieldAwareUpdateIncludesNicknameAndBirthdate guards a real sync gap:
// nickname and birthdate were mapped on contact creation but never on a
// later reconcileExisting "remote wins" merge, so editing either field
// directly in Google after the initial sync silently never reached the
// local copy.
func TestFieldAwareUpdateIncludesNicknameAndBirthdate(t *testing.T) {
	nickname := "Ace"
	birthdate := "1989-04-19"
	fields := map[string]contactsync.FieldState{
		"nickname":  {IsSet: true, Value: nickname},
		"birthdate": {IsSet: true, Value: birthdate},
	}
	remoteModel := person.CreateInput{Nickname: &nickname, Birthdate: &birthdate}

	update := fieldAwareUpdate(fields, remoteModel)

	if !update.NicknameSet || update.Nickname == nil || *update.Nickname != nickname {
		t.Fatalf("Nickname = %v (set=%v), want %q", update.Nickname, update.NicknameSet, nickname)
	}
	if !update.BirthdateSet || update.Birthdate == nil || *update.Birthdate != birthdate {
		t.Fatalf("Birthdate = %v (set=%v), want %q", update.Birthdate, update.BirthdateSet, birthdate)
	}
}

func TestSuffixRoundTripsThroughGoogleAndClearsOnRemoteUpdate(t *testing.T) {
	suffix := "Jr."
	record := contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"first_name": {IsSet: true, Value: "Ada"},
			"last_name":  {IsSet: true, Value: "Lovelace"},
			"suffix":     {IsSet: true, Value: suffix},
		},
	}

	out := mustGooglePerson(t, record, "etag")
	if len(out.Names) != 1 || out.Names[0].GivenName != "Ada Lovelace Jr." || out.Names[0].HonorificSuffix != "" {
		t.Fatalf("exported Google name = %+v", out.Names)
	}

	imported := toProviderRecord(googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Ada", FamilyName: "Lovelace", HonorificSuffix: suffix}},
	}, nil)
	create, _ := remoteToLocal(imported)
	if create.Suffix == nil || *create.Suffix != suffix {
		t.Fatalf("remoteToLocal Suffix = %v, want %q", create.Suffix, suffix)
	}

	update := fieldAwareUpdate(map[string]contactsync.FieldState{
		"suffix": {IsSet: true, Value: ""},
	}, person.CreateInput{})
	if !update.SuffixSet || update.Suffix != nil {
		t.Fatalf("fieldAwareUpdate Suffix = %v (set=%v), want nil and set", update.Suffix, update.SuffixSet)
	}
}

// TestPronounsRoundTripsViaReservedCustomField guards the pronouns sync
// feature: since the People API has no native pronouns concept, pronouns
// round-trip through a reserved userDefined entry (Pronouns)
// instead - it must not leak into the user's own custom_fields, and it must
// be included in fieldAwareUpdate so an edit made directly in Google reaches
// the local copy on a later sync too.
func TestPronounsRoundTripsViaReservedCustomField(t *testing.T) {
	pronouns := "she/her"
	record := contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"first_name": {IsSet: true, Value: "Ada"},
			"last_name":  {IsSet: true, Value: "Lovelace"},
			"pronouns":   {IsSet: true, Value: pronouns},
		},
	}

	out := mustGooglePerson(t, record, "etag")
	var got string
	for _, item := range out.UserDefined {
		if item.Key == pronounsUserDefinedKey {
			got = item.Value
		}
		if item.Key == legacyPronounsUserDefinedKey || item.Key == "pronouns" {
			t.Fatalf("new exports must use the readable key %q, not %q", pronounsUserDefinedKey, item.Key)
		}
	}
	if got != pronouns {
		t.Fatalf("exported pronouns = %q, want %q", got, pronouns)
	}

	in := googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Ada", FamilyName: "Lovelace"}},
		UserDefined:  out.UserDefined,
	}
	imported := toProviderRecord(in, nil)
	if v := fieldString(imported.Record.Fields, "pronouns"); v != pronouns {
		t.Fatalf("imported pronouns = %q, want %q", v, pronouns)
	}
	if custom := fieldCustomFields(imported.Record.Fields, "custom_fields"); len(custom) != 0 {
		t.Fatalf("pronouns leaked into custom_fields: %+v", custom)
	}

	create, _ := remoteToLocal(imported)
	if create.Pronouns == nil || *create.Pronouns != pronouns {
		t.Fatalf("remoteToLocal Pronouns = %v, want %q", create.Pronouns, pronouns)
	}

	update := fieldAwareUpdate(imported.Record.Fields, create)
	if !update.PronounsSet || update.Pronouns == nil || *update.Pronouns != pronouns {
		t.Fatalf("fieldAwareUpdate Pronouns = %v (set=%v), want %q", update.Pronouns, update.PronounsSet, pronouns)
	}
}

func TestLegacyPronounsUserDefinedKeyRemainsReadable(t *testing.T) {
	imported := toProviderRecord(googlePerson{
		UserDefined: []googleUserDefined{{Key: legacyPronounsUserDefinedKey, Value: "they/them"}},
	}, nil)
	if got := fieldString(imported.Record.Fields, "pronouns"); got != "they/them" {
		t.Fatalf("legacy pronouns = %q, want %q", got, "they/them")
	}
}

// TestToGooglePersonMapsNewContactFields ensures emails, addresses,
// organization, notes, nickname, and birthdate all round-trip into the
// Google People API payload shape.
func TestToGooglePersonMapsNewContactFields(t *testing.T) {
	notes := "Met at a conference."
	nickname := "Ace"
	birthdate := "1989-04-19"
	record := contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"first_name": {IsSet: true, Value: "Scott"},
			"last_name":  {IsSet: true, Value: "Fridlund"},
			"emails": {IsSet: true, Value: []contactsync.LabeledValue{
				{Label: "work", Value: "scott@example.com"},
			}},
			"phone_numbers": {IsSet: true, Value: []contactsync.LabeledValue{
				{Label: "mobile", Value: "+1-555-0100"},
			}},
			"addresses": {IsSet: true, Value: []contactsync.Address{
				{Label: "home", Street: "1 Main St", City: "Springfield", Region: "IL", PostalCode: "62701", Country: "US"},
			}},
			"organization": {IsSet: true, Value: &contactsync.Organization{Name: "Acme", Title: "Engineer"}},
			"notes":        {IsSet: true, Value: notes},
			"nickname":     {IsSet: true, Value: nickname},
			"birthdate":    {IsSet: true, Value: birthdate},
		},
	}

	out := mustGooglePerson(t, record, "etag")
	if len(out.EmailAddresses) != 1 || out.EmailAddresses[0].Value != "scott@example.com" || out.EmailAddresses[0].Type != "work" {
		t.Fatalf("EmailAddresses = %+v", out.EmailAddresses)
	}
	if len(out.PhoneNumbers) != 1 || out.PhoneNumbers[0].Value != "+1-555-0100" || out.PhoneNumbers[0].Type != "mobile" {
		t.Fatalf("PhoneNumbers = %+v", out.PhoneNumbers)
	}
	if len(out.Addresses) != 1 || out.Addresses[0].City != "Springfield" {
		t.Fatalf("Addresses = %+v", out.Addresses)
	}
	if len(out.Organizations) != 1 || out.Organizations[0].Name != "Acme" {
		t.Fatalf("Organizations = %+v", out.Organizations)
	}
	if len(out.Biographies) != 1 || out.Biographies[0].Value != notes {
		t.Fatalf("Biographies = %+v", out.Biographies)
	}
	if len(out.Nicknames) != 1 || out.Nicknames[0].Value != nickname {
		t.Fatalf("Nicknames = %+v", out.Nicknames)
	}
	if len(out.Birthdays) != 1 || out.Birthdays[0].Date == nil || out.Birthdays[0].Date.Year != 1989 || out.Birthdays[0].Date.Month != 4 || out.Birthdays[0].Date.Day != 19 {
		t.Fatalf("Birthdays = %+v", out.Birthdays)
	}
}

// TestToProviderRecordMapsNewContactFields is the inverse of the above: it
// verifies a Google API response is parsed back into the expected field
// values.
func TestToProviderRecordMapsNewContactFields(t *testing.T) {
	in := googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Scott", FamilyName: "Fridlund"}},
		Nicknames:    []googleNickname{{Value: "Ace"}},
		EmailAddresses: []googleEmailAddress{
			{Value: "scott@example.com", Type: "work"},
		},
		PhoneNumbers: []googlePhoneNumber{
			{Value: "+1-555-0100", Type: "mobile"},
		},
		Addresses: []googleAddress{
			{StreetAddress: "1 Main St", City: "Springfield", Region: "IL", PostalCode: "62701", Country: "US", Type: "home"},
		},
		Organizations: []googleOrganization{{Name: "Acme", Title: "Engineer"}},
		Biographies:   []googleBiography{{Value: "Met at a conference."}},
		Birthdays:     []googleBirthday{{Date: &googleDate{Year: 1989, Month: 4, Day: 19}}},
	}

	got := toProviderRecord(in, nil)
	fields := got.Record.Fields

	if v := fieldLabeledValues(fields, "emails"); len(v) != 1 || v[0].Value != "scott@example.com" || v[0].Label != "work" {
		t.Fatalf("emails = %+v", v)
	}
	if v := fieldLabeledValues(fields, "phone_numbers"); len(v) != 1 || v[0].Value != "+1-555-0100" || v[0].Label != "mobile" {
		t.Fatalf("phone_numbers = %+v", v)
	}
	if v := fieldAddresses(fields, "addresses"); len(v) != 1 || v[0].City != "Springfield" {
		t.Fatalf("addresses = %+v", v)
	}
	if org := fieldOrganization(fields, "organization"); org == nil || org.Name != "Acme" {
		t.Fatalf("organization = %+v", org)
	}
	if v := fieldString(fields, "notes"); v != "Met at a conference." {
		t.Fatalf("notes = %q", v)
	}
	if v := fieldString(fields, "nickname"); v != "Ace" {
		t.Fatalf("nickname = %q", v)
	}
	if v := fieldString(fields, "birthdate"); v != "1989-04-19" {
		t.Fatalf("birthdate = %q", v)
	}
}

// TestToProviderRecordTreatsAmbiguousLocalIDAsUntagged guards against a
// Google contact that somehow carries more than one userDefined entry
// labeled "contacts_local_id" (Google enforces no uniqueness on userDefined
// labels, so this is possible via manual edits in the Google Contacts UI).
// Picking either value arbitrarily risks merging into an unrelated existing
// Person, so the ambiguous tag must be dropped entirely rather than trusted.
func TestToProviderRecordTreatsAmbiguousLocalIDAsUntagged(t *testing.T) {
	in := googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Mike", FamilyName: "Abel"}},
		UserDefined: []googleUserDefined{
			{Key: "contacts_local_id", Value: uuid.New().String()},
			{Key: "contacts_local_id", Value: uuid.New().String()},
		},
	}

	fields := toProviderRecord(in, nil).Record.Fields
	if v := fieldString(fields, "local_id"); v != "" {
		t.Fatalf("local_id = %q, want empty (ambiguous tag should be dropped)", v)
	}
}

// TestToProviderRecordDedupesExactDuplicates guards a real production
// finding: a Google contact can carry genuine duplicate entries within a
// single source (observed live: the same mobile number, home email, and home
// address each listed twice on one contact). Google is the source of truth
// for that duplication, but we don't want to keep re-importing exact
// duplicates verbatim on every sync.
func TestToProviderRecordDedupesExactDuplicates(t *testing.T) {
	in := googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Scott", FamilyName: "Fridlund"}},
		EmailAddresses: []googleEmailAddress{
			{Value: "scott@example.com", Type: "home"},
			{Value: "work@example.com", Type: "work"},
			{Value: "scott@example.com", Type: "home"},
		},
		PhoneNumbers: []googlePhoneNumber{
			{Value: "+1-555-0100", Type: "mobile"},
			{Value: "+1-555-0100", Type: "mobile"},
		},
		Addresses: []googleAddress{
			{StreetAddress: "1 Main St", City: "Springfield", Type: "home"},
			{StreetAddress: "1 Main St", City: "Springfield", Type: "home"},
		},
	}

	fields := toProviderRecord(in, nil).Record.Fields

	if v := fieldLabeledValues(fields, "emails"); len(v) != 2 {
		t.Fatalf("emails = %+v, want 2 (1 deduped home + 1 work)", v)
	}
	if v := fieldLabeledValues(fields, "phone_numbers"); len(v) != 1 {
		t.Fatalf("phone_numbers = %+v, want 1 deduped entry", v)
	}
	if v := fieldAddresses(fields, "addresses"); len(v) != 1 {
		t.Fatalf("addresses = %+v, want 1 deduped entry", v)
	}
}

// stubPersonService fails the test if any mutating method is called, so it
// can assert a code path is a pure no-op.
type stubPersonService struct {
	t *testing.T
}

func (s *stubPersonService) Get(context.Context, uuid.UUID) (*person.Person, error) {
	s.t.Fatal("unexpected Get call")
	return nil, nil
}

func (s *stubPersonService) Create(context.Context, person.CreateInput) (*person.Person, person.ValidationErrors, error) {
	s.t.Fatal("unexpected Create call")
	return nil, nil, nil
}

func (s *stubPersonService) Update(context.Context, uuid.UUID, person.UpdateInput) (*person.Person, person.ValidationErrors, error) {
	s.t.Fatal("unexpected Update call")
	return nil, nil, nil
}

func (s *stubPersonService) Delete(context.Context, uuid.UUID) error {
	s.t.Fatal("unexpected Delete call")
	return nil
}

func (s *stubPersonService) LeaveShare(context.Context, uuid.UUID) error {
	s.t.Fatal("unexpected LeaveShare call")
	return nil
}

func (s *stubPersonService) List(context.Context, person.ListParams) ([]person.Person, int, error) {
	s.t.Fatal("unexpected List call")
	return nil, 0, nil
}

func (s *stubPersonService) ListRelationships(context.Context, uuid.UUID) ([]person.RelationshipView, error) {
	s.t.Fatal("unexpected ListRelationships call")
	return nil, nil
}

func (s *stubPersonService) ListIncomingRelationships(context.Context, uuid.UUID) ([]person.RelationshipView, error) {
	s.t.Fatal("unexpected ListIncomingRelationships call")
	return nil, nil
}

func (s *stubPersonService) ReplaceRelationships(context.Context, uuid.UUID, []person.RelationshipInput) error {
	s.t.Fatal("unexpected ReplaceRelationships call")
	return nil
}

func (s *stubPersonService) FindByDisplayName(context.Context, string) ([]person.Person, error) {
	s.t.Fatal("unexpected FindByDisplayName call")
	return nil, nil
}

func (s *stubPersonService) FindByExactName(context.Context, string, string) ([]person.Person, error) {
	s.t.Fatal("unexpected FindByExactName call")
	return nil, nil
}

// TestMergeRemoteRecordSkipsUnknownTombstone guards a real production
// incident: a Google contact deleted before we ever linked it arrives as a
// tombstone (Metadata.Deleted=true) with no local_id field, so remoteToLocal
// returns a nil local id. The old code treated "no local id" as "brand new
// contact" unconditionally, creating a local Person from the empty tombstone
// and then pushing it back to Google using the already-deleted resourceName,
// which 404s ("Requested entity was not found") and aborts the entire sync
// run for the account (observed live: account flipped to
// status=reconnect_required after every periodic sync).
func TestMergeRemoteRecordSkipsUnknownTombstone(t *testing.T) {
	adapter := &Adapter{people: &stubPersonService{t: t}, links: noopLinkStore{}, logger: slog.Default()}
	remote := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: "people/c6126766398320782690",
			Tombstone:  contactsync.Tombstone{Deleted: true},
			Fields:     map[string]contactsync.FieldState{},
		},
	}

	var pending []pendingRelationship
	if err := adapter.mergeRemoteRecord(context.Background(), uuid.New(), contactsync.AuthSession{}, remote, &pending); err != nil {
		t.Fatalf("mergeRemoteRecord: %v", err)
	}
}

// TestMergeRemoteRecordDefersRelationshipReconciliation guards the two-pass
// sync fix: relationship reconciliation for an updated contact must not run
// inline inside mergeRemoteRecord (which processes one remote record at a
// time and so may not have created a referenced contact yet) - it must be
// queued in pending and only run after every record in the pull has been
// created/updated, so relationships can resolve to contacts synced later in
// the same run.
// noopLinkStore is a no-op recordLinkStore fake for tests that exercise
// mergeRemoteRecord's update path, which opportunistically self-heals the
// remote-record link on every merge.
type noopMembershipStore struct{}

func (noopMembershipStore) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}
func (noopMembershipStore) MarkTagged(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (noopMembershipStore) SavePullFailure(context.Context, uuid.UUID, string, bool, string) error {
	return nil
}
func (noopMembershipStore) ResolvePullFailure(context.Context, uuid.UUID, string) error {
	return nil
}
func (noopMembershipStore) ListPullFailures(context.Context, uuid.UUID, int) ([]contactsync.PullFailure, error) {
	return nil, nil
}
func (noopMembershipStore) CountPullFailures(context.Context, uuid.UUID) (int, error) {
	return 0, nil
}
func (noopMembershipStore) HasPullFailure(context.Context, uuid.UUID, string) (bool, error) {
	return false, nil
}
func (noopMembershipStore) HasUnlinkedPullFailures(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}
func (noopMembershipStore) MarkMembershipPending(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}
func (noopMembershipStore) ClearMembershipPending(context.Context, uuid.UUID, uuid.UUID, time.Time) error {
	return nil
}
func (noopMembershipStore) MarkContactSynced(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (noopMembershipStore) RemoveMembershipPending(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}
func (noopMembershipStore) ListPendingMemberships(context.Context, uuid.UUID) ([]contactsync.PendingMembership, error) {
	return nil, nil
}
func (noopMembershipStore) PendingMemberships(context.Context, uuid.UUID, uuid.UUID) (bool, bool, error) {
	return false, false, nil
}

type noopLinkStore struct{ noopMembershipStore }

func (noopLinkStore) Get(context.Context, uuid.UUID, uuid.UUID) (*contactsync.RecordLink, error) {
	return nil, contactsync.ErrLinkNotFound
}

func (noopLinkStore) GetByRemoteID(context.Context, uuid.UUID, string) (*contactsync.RecordLink, error) {
	return nil, contactsync.ErrLinkNotFound
}

func (noopLinkStore) Upsert(context.Context, *contactsync.RecordLink) error {
	return nil
}

func (noopLinkStore) Delete(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func TestMergeRemoteRecordDefersRelationshipReconciliation(t *testing.T) {
	localID := uuid.New()
	local := &person.Person{ID: localID, FirstName: "Ada", LastName: "Lovelace", UpdatedAt: time.Now().Add(-time.Hour)}
	svc := &relPersonService{stubPersonService: stubPersonService{t: t}, getResult: local}
	adapter := &Adapter{people: svc, links: noopLinkStore{}, logger: slog.Default()}

	remote := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: "people/c1",
			Fields: map[string]contactsync.FieldState{
				"first_name":         {IsSet: true, Value: "Ada", UpdatedAt: time.Now()},
				"last_name":          {IsSet: true, Value: "Lovelace", UpdatedAt: time.Now()},
				"local_id":           {IsSet: true, Value: localID.String()},
				"_google_updated_at": {IsSet: true, Value: time.Now().UTC().Format(time.RFC3339Nano)},
				"relations": {IsSet: true, Value: []contactsync.LabeledValue{
					{Label: string(person.RelationSpouse), Value: "Not Yet Synced"},
				}},
			},
		},
	}

	var pending []pendingRelationship
	if err := adapter.mergeRemoteRecord(context.Background(), uuid.New(), contactsync.AuthSession{}, remote, &pending); err != nil {
		t.Fatalf("mergeRemoteRecord: %v", err)
	}

	if svc.replacedInputs != nil {
		t.Fatalf("ReplaceRelationships called eagerly during merge, want deferred: %+v", svc.replacedInputs)
	}
	if len(pending) != 1 || pending[0].PersonID != localID {
		t.Fatalf("pending = %+v, want one entry for %v", pending, localID)
	}

	adapter.reconcileRelationships(context.Background(), pending[0].PersonID, pending[0].Fields)
	if svc.replacedPersonID != localID || len(svc.replacedInputs) != 1 {
		t.Fatalf("expected reconciliation to run once triggered, got personID=%v inputs=%+v", svc.replacedPersonID, svc.replacedInputs)
	}
}

// fakeLinkStore is a minimal recordLinkStore fake backed by a plain map,
// keyed by remote id, for tests that need GetByRemoteID to return a real
// link.
type fakeLinkStore struct {
	noopMembershipStore
	byRemoteID map[string]*contactsync.RecordLink
}

func (s *fakeLinkStore) Get(_ context.Context, accountID, personID uuid.UUID) (*contactsync.RecordLink, error) {
	for _, link := range s.byRemoteID {
		if link.SyncAccountID == accountID && link.PersonID == personID {
			return link, nil
		}
	}
	return nil, contactsync.ErrLinkNotFound
}

func (s *fakeLinkStore) GetByRemoteID(_ context.Context, accountID uuid.UUID, remoteID string) (*contactsync.RecordLink, error) {
	link, ok := s.byRemoteID[remoteID]
	if !ok || link.SyncAccountID != accountID {
		return nil, contactsync.ErrLinkNotFound
	}
	return link, nil
}

func (s *fakeLinkStore) Upsert(_ context.Context, link *contactsync.RecordLink) error {
	if s.byRemoteID == nil {
		s.byRemoteID = map[string]*contactsync.RecordLink{}
	}
	s.byRemoteID[link.RemoteID] = link
	return nil
}

func (s *fakeLinkStore) Delete(_ context.Context, accountID, personID uuid.UUID) error {
	for key, link := range s.byRemoteID {
		if link.SyncAccountID == accountID && link.PersonID == personID {
			delete(s.byRemoteID, key)
		}
	}
	return nil
}

// TestMergeRemoteRecordReusesExistingLinkWhenTagIsStale guards a real
// production incident: a Google contact's own contacts_local_id tag pointed
// at a Person that no longer existed, even though this exact remote record
// was already correctly linked in our own link table (e.g. via an earlier
// exact-name match). Trusting the stale tag instead of the link table
// recreated a duplicate Person on every sync, since the doomed recreate's
// own link write always lost to the existing (account, remote_id) row.
func TestMergeRemoteRecordReusesExistingLinkWhenTagIsStale(t *testing.T) {
	accountID := uuid.New()
	existingID := uuid.New()
	now := time.Now().UTC()
	existing := &person.Person{ID: existingID, FirstName: "Mike", LastName: "Abel", UpdatedAt: now}

	links := &fakeLinkStore{byRemoteID: map[string]*contactsync.RecordLink{
		"people/c1": {SyncAccountID: accountID, PersonID: existingID, RemoteID: "people/c1"},
	}}
	svc := &relPersonService{stubPersonService: stubPersonService{t: t}, getResult: existing}
	adapter := &Adapter{people: svc, links: links, logger: slog.Default()}

	staleLocalID := uuid.New() // does not correspond to any existing person
	remote := contactsync.ProviderRecord{
		Record: contactsync.Record{
			ExternalID: "people/c1",
			Fields: map[string]contactsync.FieldState{
				"first_name":         {IsSet: true, Value: "Mike", UpdatedAt: now},
				"last_name":          {IsSet: true, Value: "Abel", UpdatedAt: now},
				"local_id":           {IsSet: true, Value: staleLocalID.String()},
				"_google_updated_at": {IsSet: true, Value: now.Format(time.RFC3339Nano)},
			},
		},
	}

	var pending []pendingRelationship
	if err := adapter.mergeRemoteRecord(context.Background(), accountID, contactsync.AuthSession{}, remote, &pending); err != nil {
		t.Fatalf("mergeRemoteRecord: %v", err)
	}

	// A regression would call people.Create (stubPersonService.Create fails
	// the test) instead of reusing existingID via the link table.
	link, err := links.GetByRemoteID(context.Background(), accountID, "people/c1")
	if err != nil {
		t.Fatalf("GetByRemoteID: %v", err)
	}
	if link.PersonID != existingID {
		t.Fatalf("link.PersonID = %v, want %v (a new duplicate person was linked instead)", link.PersonID, existingID)
	}
}

type fakeAccountStore struct{}

func (f *fakeAccountStore) UpdateSyncState(_ context.Context, a *contactsync.Account) (*contactsync.Account, error) {
	return a, nil
}

type failingAccountStore struct{ err error }

func (f *failingAccountStore) UpdateSyncState(context.Context, *contactsync.Account) (*contactsync.Account, error) {
	return nil, f.err
}

func TestMarkAccountFailedReportsStatePersistenceError(t *testing.T) {
	syncErr := errors.New("sync failed")
	storeErr := errors.New("database unavailable")
	adapter := &Adapter{accounts: &failingAccountStore{err: storeErr}, logger: slog.Default()}
	err := adapter.markAccountFailed(context.Background(), &contactsync.Account{ID: uuid.New()}, syncErr)
	if !errors.Is(err, syncErr) || !errors.Is(err, storeErr) {
		t.Fatalf("error = %v, want both sync and state persistence errors", err)
	}
}

// TestSyncJobScopedCallReturnsRetryableErrorWhenAlreadySyncing guards
// against a job's edit being silently dropped: unlike a plain periodic/full
// sync (job.PersonID == uuid.Nil), a job-scoped call that finds another sync
// already in flight for the account must not return nil - the caller
// (Runner.runJob) would otherwise mark the job "done" even though
// syncLocalJob never got a chance to push this specific edit. Uses
// stubPersonService (fails the test on any call) to also confirm the guard
// short-circuits before touching people/links at all.
func TestSyncJobScopedCallReturnsRetryableErrorWhenAlreadySyncing(t *testing.T) {
	accountID := uuid.New()
	adapter := &Adapter{
		accounts: &fakeAccountStore{},
		people:   &stubPersonService{t: t},
		links:    noopLinkStore{},
		logger:   slog.Default(),
	}
	adapter.syncing.Store(accountID, struct{}{})

	err := adapter.Sync(context.Background(), contactsync.Account{ID: accountID}, contactsync.Job{PersonID: uuid.New()})
	if !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("Sync() = %v, want ErrSyncInProgress", err)
	}
}

// TestSyncPlainCallSkipsSilentlyWhenAlreadySyncing guards the complementary,
// unchanged case: a plain periodic/full sync (no job) has nowhere to retry
// via - the in-flight sync already covers the same work - so it should keep
// returning nil rather than being treated as a failure.
func TestSyncPlainCallSkipsSilentlyWhenAlreadySyncing(t *testing.T) {
	accountID := uuid.New()
	adapter := &Adapter{
		accounts: &fakeAccountStore{},
		people:   &stubPersonService{t: t},
		links:    noopLinkStore{},
		logger:   slog.Default(),
	}
	adapter.syncing.Store(accountID, struct{}{})

	if err := adapter.Sync(context.Background(), contactsync.Account{ID: accountID}, contactsync.Job{}); err != nil {
		t.Fatalf("Sync() = %v, want nil", err)
	}
}

// TestMarkAccountFailedOnlyReconnectsOnAuthFailures guards against forcing
// users to re-authenticate for transient or record-specific sync failures
// (rate limits, a single bad record, Google 5xx, network blips): only
// genuinely missing/invalid/revoked OAuth credentials should ever set
// status=reconnect_required.
func TestMarkAccountFailedOnlyReconnectsOnAuthFailures(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus string
	}{
		{"generic error", errors.New("boom"), "error"},
		{"not found", &apiError{Status: 404, Body: "not found"}, "error"},
		{"server error", &apiError{Status: 500, Body: "oops"}, "error"},
		{"unauthorized", &apiError{Status: 401, Body: "invalid credentials"}, "reconnect_required"},
		{"missing token", &reauthRequiredError{errors.New("sync account is missing google access token")}, "reconnect_required"},
		{"refresh failed", &reauthRequiredError{errors.New("google oauth refresh failed: invalid_grant")}, "reconnect_required"},
		{"unshare failure is retried", fmt.Errorf("%w: database unavailable", errLeaveShare), "connected"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &Adapter{accounts: &fakeAccountStore{}, logger: slog.Default()}
			account := &contactsync.Account{ID: uuid.New()}

			if err := adapter.markAccountFailed(context.Background(), account, tc.err); !errors.Is(err, tc.err) {
				t.Fatalf("markAccountFailed returned %v, want %v", err, tc.err)
			}
			if account.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", account.Status, tc.wantStatus)
			}
			if account.LastError == nil || *account.LastError != tc.err.Error() {
				t.Errorf("LastError = %v, want %q", account.LastError, tc.err.Error())
			}
		})
	}
}

func TestMapGoogleRelationType(t *testing.T) {
	cases := map[string]person.RelationType{
		"parent": person.RelationParent, "Mother": person.RelationParent, "FATHER": person.RelationParent,
		"child": person.RelationChild, "son": person.RelationChild, "daughter": person.RelationChild,
		"spouse":  person.RelationSpouse,
		"sibling": person.RelationSibling, "brother": person.RelationSibling, "sister": person.RelationSibling,
		"partner": person.RelationPartner, "domesticPartner": person.RelationPartner,
	}
	for input, want := range cases {
		got, ok := mapGoogleRelationType(input)
		if !ok || got != want {
			t.Errorf("mapGoogleRelationType(%q) = (%q, %v), want (%q, true)", input, got, ok, want)
		}
	}
	for _, unsupported := range []string{"friend", "relative", "manager", "assistant", "referredBy", "colleague", ""} {
		if _, ok := mapGoogleRelationType(unsupported); ok {
			t.Errorf("mapGoogleRelationType(%q) unexpectedly matched", unsupported)
		}
	}
}

// TestToProviderRecordMapsRelations guards the import mapping: supported
// Google relation types are carried through as our fixed enum, and
// unsupported types (no custom-type support) are silently skipped.
func TestToProviderRecordMapsRelations(t *testing.T) {
	in := googlePerson{
		ResourceName: "people/c1",
		Names:        []googleName{{GivenName: "Scott", FamilyName: "Fridlund"}},
		Relations: []googleRelation{
			{Person: "Jane Doe", Type: "spouse"},
			{Person: "Some Friend", Type: "friend"},
			{Person: "", Type: "sibling"},
		},
	}
	fields := toProviderRecord(in, nil).Record.Fields
	got := fieldLabeledValues(fields, "relations")
	if len(got) != 1 || got[0].Label != string(person.RelationSpouse) || got[0].Value != "Jane Doe" {
		t.Fatalf("relations = %+v, want just the spouse relation", got)
	}
}

// TestToGooglePersonMapsRelations guards the export mapping: our stored
// (type, resolved name) pairs become Google's {person, type} relation shape.
func TestToGooglePersonMapsRelations(t *testing.T) {
	record := contactsync.Record{
		Fields: map[string]contactsync.FieldState{
			"first_name": {IsSet: true, Value: "Scott"},
			"last_name":  {IsSet: true, Value: "Fridlund"},
			"relations": {IsSet: true, Value: []contactsync.LabeledValue{
				{Label: string(person.RelationSpouse), Value: "Jane Doe"},
			}},
		},
	}
	out := mustGooglePerson(t, record, "etag")
	if len(out.Relations) != 1 || out.Relations[0].Person != "Jane Doe" || out.Relations[0].Type != "spouse" {
		t.Fatalf("Relations = %+v", out.Relations)
	}
}

// relPersonService is a minimal personService fake for testing
// reconcileRelationships/attachRelationsForExport in isolation.
type relPersonService struct {
	stubPersonService
	byName           map[string][]person.Person
	relationships    []person.RelationshipView
	incoming         []person.RelationshipView
	getResult        *person.Person
	replacedPersonID uuid.UUID
	replacedInputs   []person.RelationshipInput
	findErr          error
	incomingErr      error
}

func (s *relPersonService) Get(_ context.Context, id uuid.UUID) (*person.Person, error) {
	if s.getResult != nil && s.getResult.ID == id {
		return s.getResult, nil
	}
	return &person.Person{ID: id}, nil
}

func (s *relPersonService) Update(_ context.Context, id uuid.UUID, _ person.UpdateInput) (*person.Person, person.ValidationErrors, error) {
	updated := *s.getResult
	updated.UpdatedAt = time.Now()
	return &updated, nil, nil
}

func (s *relPersonService) FindByDisplayName(_ context.Context, name string) ([]person.Person, error) {
	return s.byName[name], s.findErr
}

func (s *relPersonService) ReplaceRelationships(_ context.Context, personID uuid.UUID, desired []person.RelationshipInput) error {
	s.replacedPersonID = personID
	s.replacedInputs = desired
	return nil
}

func (s *relPersonService) ListRelationships(context.Context, uuid.UUID) ([]person.RelationshipView, error) {
	return s.relationships, nil
}

func (s *relPersonService) ListIncomingRelationships(context.Context, uuid.UUID) ([]person.RelationshipView, error) {
	return s.incoming, s.incomingErr
}

func TestReconcileRelationshipsStopsOnLookupFailure(t *testing.T) {
	for _, step := range []string{"incoming", "name"} {
		t.Run(step, func(t *testing.T) {
			svc := &relPersonService{stubPersonService: stubPersonService{t: t}}
			if step == "incoming" {
				svc.incomingErr = errors.New("incoming lookup failed")
			} else {
				svc.findErr = errors.New("name lookup failed")
			}
			adapter := &Adapter{people: svc, logger: slog.Default()}
			adapter.reconcileRelationships(context.Background(), uuid.New(), map[string]contactsync.FieldState{
				"relations": {IsSet: true, Value: []contactsync.LabeledValue{{Label: "spouse", Value: "Tom Eckhardt"}}},
			})
			if svc.replacedPersonID != uuid.Nil {
				t.Fatal("relationship replacement must not run after a lookup failure")
			}
		})
	}
}

// TestReconcileRelationshipsLinksUniqueNameMatch guards the agreed matching
// policy: link to an existing contact only when its display name matches
// exactly and unambiguously; otherwise keep the relationship name-only so
// the information from Google isn't lost.
func TestReconcileRelationshipsLinksUniqueNameMatch(t *testing.T) {
	janeID := uuid.New()
	personID := uuid.New()
	svc := &relPersonService{stubPersonService: stubPersonService{t: t}, byName: map[string][]person.Person{
		"Jane Doe":    {{ID: janeID, DisplayName: "Jane Doe"}},
		"Common Name": {{ID: uuid.New()}, {ID: uuid.New()}}, // ambiguous
	}}
	adapter := &Adapter{people: svc, logger: slog.Default()}

	fields := map[string]contactsync.FieldState{
		"relations": {IsSet: true, Value: []contactsync.LabeledValue{
			{Label: string(person.RelationSpouse), Value: "Jane Doe"},
			{Label: string(person.RelationSibling), Value: "Common Name"},
			{Label: string(person.RelationPartner), Value: "Nobody Matches"},
		}},
	}
	adapter.reconcileRelationships(context.Background(), personID, fields)

	if svc.replacedPersonID != personID {
		t.Fatalf("ReplaceRelationships called for %v, want %v", svc.replacedPersonID, personID)
	}
	if len(svc.replacedInputs) != 3 {
		t.Fatalf("replacedInputs = %+v, want 3 entries", svc.replacedInputs)
	}
	if svc.replacedInputs[0].RelatedPersonID == nil || *svc.replacedInputs[0].RelatedPersonID != janeID {
		t.Errorf("expected unique match to be linked, got %+v", svc.replacedInputs[0])
	}
	if svc.replacedInputs[1].RelatedPersonID != nil {
		t.Errorf("expected ambiguous match to stay unlinked, got %+v", svc.replacedInputs[1])
	}
	if svc.replacedInputs[2].RelatedPersonID != nil || svc.replacedInputs[2].RelatedPersonName == nil {
		t.Errorf("expected no-match relation to stay unlinked with a name, got %+v", svc.replacedInputs[2])
	}
}

func TestReconcileRelationshipsDedupesRepeatedRemoteEntries(t *testing.T) {
	personID := uuid.New()
	janeID := uuid.New()
	svc := &relPersonService{
		stubPersonService: stubPersonService{t: t},
		byName:            map[string][]person.Person{"Jane Doe": {{ID: janeID, DisplayName: "Jane Doe"}}},
	}
	adapter := &Adapter{people: svc, logger: slog.Default()}
	fields := map[string]contactsync.FieldState{
		"relations": {IsSet: true, Value: []contactsync.LabeledValue{
			{Label: string(person.RelationSpouse), Value: "Jane Doe"},
			{Label: string(person.RelationSpouse), Value: "Jane Doe"},
			{Label: string(person.RelationSibling), Value: " Unknown "},
			{Label: string(person.RelationSibling), Value: "Unknown"},
			{Label: string(person.RelationParent), Value: "Unknown"},
			{Label: string(person.RelationSibling), Value: "Another Name"},
		}},
	}

	adapter.reconcileRelationships(context.Background(), personID, fields)

	if len(svc.replacedInputs) != 4 {
		t.Fatalf("replacedInputs = %+v, want 4 distinct type/name pairs", svc.replacedInputs)
	}
	if svc.replacedInputs[0].Type != person.RelationSpouse ||
		svc.replacedInputs[0].RelatedPersonID == nil ||
		*svc.replacedInputs[0].RelatedPersonID != janeID {
		t.Errorf("first input = %+v, want one linked spouse relationship", svc.replacedInputs[0])
	}
	if svc.replacedInputs[1].Type != person.RelationSibling ||
		svc.replacedInputs[1].RelatedPersonName == nil ||
		*svc.replacedInputs[1].RelatedPersonName != "Unknown" {
		t.Errorf("second input = %+v, want one trimmed name-only sibling", svc.replacedInputs[1])
	}
	if svc.replacedInputs[2].Type != person.RelationParent ||
		svc.replacedInputs[2].RelatedPersonName == nil ||
		*svc.replacedInputs[2].RelatedPersonName != "Unknown" {
		t.Errorf("third input = %+v, want a distinct parent relationship", svc.replacedInputs[2])
	}
	if svc.replacedInputs[3].Type != person.RelationSibling ||
		svc.replacedInputs[3].RelatedPersonName == nil ||
		*svc.replacedInputs[3].RelatedPersonName != "Another Name" {
		t.Errorf("fourth input = %+v, want a distinct name-only sibling", svc.replacedInputs[3])
	}
}

func TestAttachRelationsForExport(t *testing.T) {
	relatedID := uuid.New()
	svc := &relPersonService{stubPersonService: stubPersonService{t: t}, relationships: []person.RelationshipView{
		{Type: person.RelationChild, RelatedPersonID: &relatedID, RelatedPersonName: "Kid Name"},
	}}
	adapter := &Adapter{people: svc, logger: slog.Default()}

	record := contactsync.Record{Fields: map[string]contactsync.FieldState{}}
	record, err := adapter.attachRelationsForExport(context.Background(), uuid.New(), time.Now(), record)
	if err != nil {
		t.Fatal(err)
	}

	got := fieldLabeledValues(record.Fields, "relations")
	if len(got) != 1 || got[0].Label != string(person.RelationChild) || got[0].Value != "Kid Name" {
		t.Fatalf("relations = %+v", got)
	}
}

func TestAttachRelationsForExportDedupesNameOnlyDuplicates(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	svc := &relPersonService{stubPersonService: stubPersonService{t: t}, relationships: []person.RelationshipView{
		{Type: person.RelationSibling, RelatedPersonName: "Jane Doe"},
		{Type: person.RelationSibling, RelatedPersonName: "Jane Doe"},
		{Type: person.RelationParent, RelatedPersonName: "Jane Doe"},
		{Type: person.RelationSpouse, RelatedPersonID: &firstID, RelatedPersonName: "Same Name"},
		{Type: person.RelationSpouse, RelatedPersonID: &secondID, RelatedPersonName: "Same Name"},
	}}
	adapter := &Adapter{people: svc, logger: slog.Default()}

	record := contactsync.Record{Fields: map[string]contactsync.FieldState{}}
	record, err := adapter.attachRelationsForExport(context.Background(), uuid.New(), time.Now(), record)
	if err != nil {
		t.Fatal(err)
	}

	got := fieldLabeledValues(record.Fields, "relations")
	if len(got) != 4 {
		t.Fatalf("relations = %+v, want 4 entries (dedupe identical name-only rows, keep distinct links)", got)
	}
	if got[0].Label != string(person.RelationSibling) || got[0].Value != "Jane Doe" ||
		got[1].Label != string(person.RelationParent) || got[1].Value != "Jane Doe" ||
		got[2].Label != string(person.RelationSpouse) || got[2].Value != "Same Name" ||
		got[3].Label != string(person.RelationSpouse) || got[3].Value != "Same Name" {
		t.Fatalf("relations = %+v, want deduped name-only entries and both distinct linked contacts", got)
	}
}

func TestReconcileRelationshipsKeepsCrossOwnerLink(t *testing.T) {
	relatedID := uuid.New()
	svc := &relPersonService{
		stubPersonService: stubPersonService{t: t},
		relationships: []person.RelationshipView{{
			Type: person.RelationSpouse, RelatedPersonID: &relatedID,
			RelatedPersonName: "Shared Person", CrossOwner: true,
		}},
	}
	adapter := &Adapter{people: svc, logger: slog.Default()}
	fields := map[string]contactsync.FieldState{
		"relations": {IsSet: true, Value: []contactsync.LabeledValue{
			{Label: string(person.RelationSpouse), Value: "Shared Person"},
		}},
	}
	adapter.reconcileRelationships(context.Background(), uuid.New(), fields)
	if len(svc.replacedInputs) != 0 {
		t.Fatalf("provider created a duplicate: %+v", svc.replacedInputs)
	}
}

func TestUpsertRecordPreservesUnspecifiedRelations(t *testing.T) {
	var masks []string
	var payloads []googlePerson
	var payloadBodies []map[string]json.RawMessage
	source := googleSource{ID: "contact-source", Type: "CONTACT", ETag: "source-etag", UpdateTime: "2026-01-02T03:04:05Z"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/contactGroups":
			_, _ = w.Write([]byte(`{"contactGroups":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/people/1":
			_ = json.NewEncoder(w).Encode(googlePerson{
				ResourceName: "people/1",
				ETag:         "etag",
				Metadata:     googleMetadata{Sources: []googleSource{source}},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/people/1:updateContact":
			masks = append(masks, r.URL.Query().Get("updatePersonFields"))
			var body json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			var payload googlePerson
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Error(err)
				return
			}
			payloads = append(payloads, payload)
			var payloadBody map[string]json.RawMessage
			if err := json.Unmarshal(body, &payloadBody); err != nil {
				t.Error(err)
				return
			}
			payloadBodies = append(payloadBodies, payloadBody)
			_, _ = w.Write([]byte(`{"resourceName":"people/1","etag":"etag"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	record := contactsync.Record{ExternalID: "people/1", Fields: map[string]contactsync.FieldState{
		"first_name": {IsSet: true, Value: "Ada"},
	}}
	session := contactsync.AuthSession{AccessToken: "token"}
	if _, err := adapter.UpsertRecord(context.Background(), session, record); err != nil {
		t.Fatal(err)
	}
	record.Fields["relations"] = contactsync.FieldState{IsSet: true, Value: []contactsync.LabeledValue{}}
	if _, err := adapter.UpsertRecord(context.Background(), session, record); err != nil {
		t.Fatal(err)
	}
	if len(masks) != 2 || strings.Contains(masks[0], "relations") || !strings.Contains(masks[1], "relations") {
		t.Fatalf("update masks = %v", masks)
	}
	if len(payloads) != 2 {
		t.Fatalf("got %d update payloads, want 2", len(payloads))
	}
	for _, payload := range payloads {
		if len(payload.Metadata.Sources) != 1 ||
			payload.Metadata.Sources[0] != (googleSource{ID: source.ID, Type: source.Type, ETag: source.ETag}) {
			t.Fatalf("update metadata sources = %+v, want the current contact source", payload.Metadata.Sources)
		}
	}
	for _, body := range payloadBodies {
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(body["metadata"], &metadata); err != nil {
			t.Fatalf("decode metadata: %v", err)
		}
		if _, ok := metadata["deleted"]; ok {
			t.Fatal("update payload includes output-only metadata.deleted")
		}
		var sources []map[string]json.RawMessage
		if err := json.Unmarshal(metadata["sources"], &sources); err != nil {
			t.Fatalf("decode metadata.sources: %v", err)
		}
		if len(sources) != 1 {
			t.Fatalf("metadata.sources = %d entries, want 1", len(sources))
		}
		if _, ok := sources[0]["updateTime"]; ok {
			t.Fatal("update payload includes output-only source.updateTime")
		}
		var names []map[string]json.RawMessage
		if err := json.Unmarshal(body["names"], &names); err != nil {
			t.Fatalf("decode names: %v", err)
		}
		if len(names) != 1 {
			t.Fatalf("names = %d entries, want 1", len(names))
		}
		if _, ok := names[0]["displayName"]; ok {
			t.Fatal("update payload includes output-only name.displayName")
		}
		if _, ok := names[0]["metadata"]; ok {
			t.Fatal("update payload includes output-only name.metadata")
		}
	}
}

// TestReconcileRelationshipsDedupesSymmetricGoogleRelations guards the
// dedup fix: Google can report the same relationship on both contacts (A
// says "child: B", B says "parent: A"), but that must collapse to exactly
// one row in our schema. Whichever side is reconciled second sees the first
// side's row as an incoming (other-owned) relationship and must skip
// re-adding its own copy.
func TestReconcileRelationshipsDedupesSymmetricGoogleRelations(t *testing.T) {
	personID := uuid.New()
	bID := uuid.New()
	svc := &relPersonService{
		stubPersonService: stubPersonService{t: t},
		byName:            map[string][]person.Person{"Person B": {{ID: bID, DisplayName: "Person B"}}},
		incoming: []person.RelationshipView{
			{Type: person.RelationChild, RelatedPersonID: &bID, RelatedPersonName: "Person B"},
		},
	}
	adapter := &Adapter{people: svc, logger: slog.Default()}

	fields := map[string]contactsync.FieldState{
		"relations": {IsSet: true, Value: []contactsync.LabeledValue{
			{Label: string(person.RelationChild), Value: "Person B"},
		}},
	}
	adapter.reconcileRelationships(context.Background(), personID, fields)

	if len(svc.replacedInputs) != 0 {
		t.Fatalf("replacedInputs = %+v, want none (already represented from the other side)", svc.replacedInputs)
	}
}

// TestDoRetriesOn429ThenSucceeds guards the sync-abort-on-quota-error bug:
// a single "Quota exceeded ... RESOURCE_EXHAUSTED" response from Google must
// not fail the whole sync run - it should be retried (honoring Retry-After
// when Google sends one, so the test doesn't have to sleep out a full
// backoff window).
func TestDoRetriesOn429ThenSucceeds(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(googlePerson{ResourceName: "people/1", ETag: "etag-ok"})
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	got, err := adapter.getContact(context.Background(), "token", "people/1")
	if err != nil {
		t.Fatalf("getContact after one 429 retry: %v", err)
	}
	if got.ETag != "etag-ok" {
		t.Fatalf("got = %+v", got)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (one 429 then one success)", attempts)
	}
}

// TestDoGivesUpAfterMaxAttemptsOn429 guards against retrying forever: a
// persistently rate-limited request must eventually return the 429 error
// rather than looping indefinitely.
func TestDoGivesUpAfterMaxAttemptsOn429(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	_, err := adapter.getContact(context.Background(), "token", "people/1")
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected a final 429 apiError, got %v", err)
	}
	if attempts != 6 {
		t.Fatalf("attempts = %d, want 6 (maxAttempts)", attempts)
	}
}

func TestGoogleAPIOperationDoesNotExposeResourceNames(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/v1/contactGroups", "contactGroups.list"},
		{http.MethodGet, "/v1/people/private-person-id", "people.get"},
		{http.MethodPatch, "/v1/people/private-person-id:updateContact", "people.updateContact"},
		{http.MethodPost, "/v1/contactGroups/private-group-id/members:modify", "contactGroups.members.modify"},
		{http.MethodPost, "/v1/people:createContact", "people.createContact"},
		{http.MethodGet, "/v1/unrecognized", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			got := googleAPIOperation(tt.method, tt.path)
			if got != tt.want {
				t.Fatalf("googleAPIOperation(%q, %q) = %q, want %q", tt.method, tt.path, got, tt.want)
			}
			if strings.Contains(got, "private-") {
				t.Fatalf("operation %q contains a resource name", got)
			}
		})
	}
}

func TestUpdateContactFailureLogsOnlyPayloadShape(t *testing.T) {
	const resourceName = "people/1"
	source := googleSource{ID: "private-source-id", Type: "CONTACT", ETag: "private-source-etag"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/contactGroups":
			_, _ = w.Write([]byte(`{"contactGroups":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/"+resourceName:
			_ = json.NewEncoder(w).Encode(googlePerson{
				ResourceName: resourceName,
				ETag:         "private-person-etag",
				Metadata:     googleMetadata{Sources: []googleSource{source}},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/"+resourceName+":updateContact":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"invalid"}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var logOutput bytes.Buffer
	adapter := &Adapter{
		cfg:    Config{PeopleBaseURL: server.URL},
		http:   http.DefaultClient,
		logger: slog.New(slog.NewTextHandler(&logOutput, nil)),
	}
	record := contactsync.Record{
		ExternalID: resourceName,
		Fields: map[string]contactsync.FieldState{
			"first_name": {IsSet: true, Value: "Private Given"},
			"local_id":   {IsSet: true, Value: "private-local-id"},
			"custom_fields": {
				IsSet: true, Value: map[string]any{"PrivateKey": "PrivateValue"},
			},
			"relations": {IsSet: true, Value: []contactsync.LabeledValue{}},
		},
	}
	if _, err := adapter.UpsertRecord(context.Background(), contactsync.AuthSession{AccessToken: "token"}, record); err == nil {
		t.Fatal("expected updateContact failure")
	}

	logs := logOutput.String()
	for _, expected := range []string{
		"google contact update payload rejected",
		"field_mask=names,nicknames,emailAddresses,phoneNumbers,addresses,organizations,biographies,birthdays,relations,userDefined",
		"null_repeated_fields=[]",
		"names_count=1",
		"contact_source_count=1",
		"contact_source_id_present=true",
		"contact_source_etag_present=true",
		"user_defined_empty_values=0",
	} {
		if !strings.Contains(logs, expected) {
			t.Errorf("logs do not contain %q: %s", expected, logs)
		}
	}
	for _, privateValue := range []string{
		"Private Given", "PrivateKey", "PrivateValue", "private-local-id",
		"private-source-id", "private-source-etag", "private-person-etag",
	} {
		if strings.Contains(logs, privateValue) {
			t.Errorf("logs contain private payload value %q: %s", privateValue, logs)
		}
	}
}

// TestQuotaWindowResetWait guards a real production incident: Google's
// per-minute "Critical read requests" quota error carries no Retry-After
// header, only a window_start_time the quota is measured from - our own
// exponential backoff alone (capped well under a minute) could retry right
// back into the same still-exhausted window. quotaWindowResetWait must wait
// until that 60s window actually resets instead.
func TestQuotaWindowResetWait(t *testing.T) {
	windowStart := time.Now().Add(-30 * time.Second)
	body := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[` +
		`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"window_start_time":"` +
		strconv.FormatInt(windowStart.Unix(), 10) + `"}}]}}`)

	wait, ok := quotaWindowResetWait(body)
	if !ok {
		t.Fatal("expected quotaWindowResetWait to find window_start_time")
	}
	// The window resets 60s after it started (~30s from now), plus 2s slack.
	if wait < 28*time.Second || wait > 34*time.Second {
		t.Fatalf("wait = %v, want approximately 32s", wait)
	}
}

// TestQuotaWindowResetWaitNoMetadata guards the fallback: an error body
// without window_start_time (any other 429/error shape) must not be treated
// as having a quota window to wait out.
func TestQuotaWindowResetWaitNoMetadata(t *testing.T) {
	if _, ok := quotaWindowResetWait([]byte(`{"error":{"code":500}}`)); ok {
		t.Fatal("expected no window wait for a body without window_start_time")
	}
	if _, ok := quotaWindowResetWait([]byte(`not json`)); ok {
		t.Fatal("expected no window wait for an unparseable body")
	}
}

// TestRetryDelayPrefersRetryAfterOverQuotaWindow guards the precedence: an
// explicit Retry-After header from Google is more specific than our own
// window_start_time-derived estimate and should always win when present.
func TestRetryDelayPrefersRetryAfterOverQuotaWindow(t *testing.T) {
	body := []byte(`{"error":{"details":[{"metadata":{"window_start_time":"` +
		strconv.FormatInt(time.Now().Unix(), 10) + `"}}]}}`)
	got := retryDelay("5", body, time.Second)
	if got != 5*time.Second {
		t.Fatalf("retryDelay = %v, want 5s (Retry-After should win)", got)
	}
}

func TestUpsertRecordDoesNotOverwriteAfterETagConflict(t *testing.T) {
	getCalls, patchCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/contactGroups") {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(googleContactGroupsResponse{})
			return
		}
		switch r.Method {
		case http.MethodGet:
			getCalls++
			etag := fmt.Sprintf("etag-%d", getCalls)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(googlePerson{
				ResourceName: "people/1",
				ETag:         etag,
				Metadata: googleMetadata{Sources: []googleSource{{
					ID: "contact-source", Type: "CONTACT", ETag: etag, UpdateTime: "2026-01-02T03:04:05Z",
				}}},
			})
		case http.MethodPatch:
			patchCalls++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"Request person.etag is different than the current person.etag. Clear local cache and get the latest person."}}`))
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	session := contactsync.AuthSession{AccessToken: "token"}
	record := contactsync.Record{ExternalID: "people/1", Fields: map[string]contactsync.FieldState{
		"first_name": {IsSet: true, Value: "Ada"},
	}}

	if _, err := adapter.UpsertRecord(context.Background(), session, record); err == nil {
		t.Fatal("expected the ETag conflict to be surfaced")
	}
	if getCalls != 1 {
		t.Fatalf("getCalls = %d, want 1", getCalls)
	}
	if patchCalls != 1 {
		t.Fatalf("patchCalls = %d, want 1 (no stale retry)", patchCalls)
	}
}

func TestTagImportedContactDoesNotRetryStaleFieldsOnConflict(t *testing.T) {
	personID := uuid.New()
	getCalls, patchCalls := 0, 0
	source := googleSource{ID: "contact-source", Type: "CONTACT", ETag: "current-etag", UpdateTime: "2026-01-02T03:04:05Z"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCalls++
			_ = json.NewEncoder(w).Encode(googlePerson{
				ETag:     "current-etag",
				Metadata: googleMetadata{Sources: []googleSource{source}},
				Names:    []googleName{{GivenName: "Jane Doe"}},
				UserDefined: []googleUserDefined{
					{Key: "new-field", Value: "keep"},
					{Key: localIDUserDefinedKey, Value: uuid.NewString()},
					{Key: realFirstNameUserDefinedKey, Value: "Jane"},
					{Key: realMiddleNamesUserDefinedKey, Value: `[]`},
					{Key: realLastNameUserDefinedKey, Value: "Doe"},
					{Key: realSuffixUserDefinedKey, Value: ""},
					{Key: realDisplayNameOverrideUserDefinedKey, Value: ""},
					{Key: realAnnotationUserDefinedKey, Value: ""},
					{Key: realExportedDisplayNameUserDefinedKey, Value: "Jane Doe"},
				},
			})
		case http.MethodPatch:
			patchCalls++
			if r.URL.Query().Get("updatePersonFields") != "userDefined" {
				t.Errorf("update mask = %q", r.URL.RawQuery)
			}
			var payload googlePerson
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				return
			}
			if payload.ETag != "current-etag" || len(payload.Metadata.Sources) != 1 ||
				payload.Metadata.Sources[0] != (googleSource{ID: source.ID, Type: source.Type, ETag: source.ETag}) ||
				len(payload.UserDefined) != 5 ||
				payload.UserDefined[0] != (googleUserDefined{Key: "new-field", Value: "keep"}) ||
				payload.UserDefined[4].Key != syncMetadataUserDefinedKey {
				t.Errorf("tag payload = %+v", payload)
			} else {
				metadata, present, valid := parseGoogleSyncMetadata(payload.UserDefined)
				if !present || !valid || metadata.LocalID != personID.String() ||
					metadata.ExportedDisplayName == nil || *metadata.ExportedDisplayName != "Jane Doe" ||
					len(metadata.EmptyFields) != 3 || metadata.EmptyFields[0] != "Suffix" ||
					metadata.EmptyFields[1] != "DisplayNameOverride" || metadata.EmptyFields[2] != "Annotation" {
					t.Errorf("tag sync metadata = %+v", metadata)
				}
				for _, field := range payload.UserDefined {
					if field.Key == localIDUserDefinedKey || field.Key == realEmptyFieldsUserDefinedKey ||
						field.Key == realExportedDisplayNameUserDefinedKey || field.Value == "" {
						t.Errorf("non-normalized imported metadata field: %+v", field)
					}
				}
			}
			http.Error(w, `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"Request person.etag is different than the current person.etag."}}`, http.StatusBadRequest)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()
	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL}, http: http.DefaultClient, logger: slog.Default()}
	if err := adapter.tagImportedContact(context.Background(), contactsync.AuthSession{AccessToken: "token"}, "people/1", personID); err == nil {
		t.Fatal("expected etag conflict")
	}
	if getCalls != 1 || patchCalls != 1 {
		t.Fatalf("GET calls = %d, PATCH calls = %d, want one each", getCalls, patchCalls)
	}
}

// TestUpsertRecordDryRunNeverCallsGoogle guards the dry-run flag: with it
// enabled, neither a create (empty ExternalID) nor an update (existing
// ExternalID) may make any HTTP request to Google at all - the server fails
// the test if it receives any request.
func TestUpsertRecordDryRunNeverCallsGoogle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected request to %s in dry-run mode", r.URL.Path)
	}))
	defer server.Close()

	adapter := &Adapter{cfg: Config{PeopleBaseURL: server.URL, DryRun: true}, http: http.DefaultClient, logger: slog.Default()}
	session := contactsync.AuthSession{AccessToken: "token"}

	create := contactsync.Record{Fields: map[string]contactsync.FieldState{"first_name": {IsSet: true, Value: "Ada"}}}
	out, err := adapter.UpsertRecord(context.Background(), session, create)
	if err != nil {
		t.Fatalf("UpsertRecord (create): %v", err)
	}
	if out.Record.ExternalID != "" {
		t.Fatalf("dry-run create returned an external id %q, want empty (never actually created)", out.Record.ExternalID)
	}

	update := contactsync.Record{ExternalID: "people/1", Fields: map[string]contactsync.FieldState{"first_name": {IsSet: true, Value: "Ada"}}}
	out, err = adapter.UpsertRecord(context.Background(), session, update)
	if err != nil {
		t.Fatalf("UpsertRecord (update): %v", err)
	}
	if out.Record.ExternalID != "people/1" {
		t.Fatalf("dry-run update changed external id to %q, want unchanged people/1", out.Record.ExternalID)
	}

	if err := adapter.DeleteRecord(context.Background(), session, "people/1"); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
}
