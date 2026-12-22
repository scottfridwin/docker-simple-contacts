package httpapi

import (
	"encoding/csv"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

func TestExportCSV(t *testing.T) {
	handler, store := testRouter()
	notes := "Line 1,\r\n\"Line 2\""
	p, err := store.Create(t.Context(), &person.Person{
		FirstName: "Zoë", DisplayName: "Zoë", MiddleNames: []string{"One", "Two"},
		Notes:        &notes,
		PhoneNumbers: []contactsync.LabeledValue{{Label: "mobile", Value: "+012345"}},
		Addresses:    []contactsync.Address{{City: "Paris", PostalCode: "01234"}},
		Labels:       []string{"Friends", "Family"},
		CustomFields: map[string]any{"Note": " \t=1+1", "google_resource_name": "secret", "real_FirstName": "secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	relatedName := "@someone"
	if _, err := store.CreateRelationship(t.Context(), p.ID, person.RelationshipInput{Type: person.RelationParent, RelatedPersonName: &relatedName}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 105; i++ {
		if _, err := store.Create(t.Context(), &person.Person{FirstName: "Other", DisplayName: "Other"}); err != nil {
			t.Fatal(err)
		}
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/persons/export.csv?search=not-applied", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("status %d: %s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Fatalf("content type %q", got)
	}
	if !strings.HasPrefix(resp.Body.String(), "\xef\xbb\xbf") {
		t.Fatal("missing UTF-8 BOM")
	}
	if !strings.Contains(resp.Header().Get("Content-Disposition"), "contacts.csv") || resp.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("missing download or privacy headers")
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(resp.Body.String(), "\xef\xbb\xbf"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 107 {
		t.Fatalf("got %d rows, want header and 106 contacts", len(rows))
	}
	var contact map[string]string
	for _, row := range rows[1:] {
		candidate := make(map[string]string)
		for i, header := range rows[0] {
			candidate[header] = row[i]
		}
		if candidate["ID"] == p.ID.String() {
			contact = candidate
		}
	}
	if contact == nil {
		t.Fatal("contact not exported")
	}
	if !strings.Contains(resp.Body.String(), "Line 1,\r\n") {
		t.Fatal("embedded carriage return was lost")
	}
	for key, want := range map[string]string{
		"First name": "Zoë", "Notes": strings.ReplaceAll(notes, "\r\n", "\n"), "Middle name 2": "Two",
		"Phone 1 value": "'+012345", "Address 1 city": "Paris", "Address 1 postal code": "'01234",
		"Label 2": "Family", "Custom: Note": "' \t=1+1",
		"Relationship 1 type": "parent", "Relationship 1 name": "'@someone",
	} {
		if contact[key] != want {
			t.Errorf("%s = %q, want %q", key, contact[key], want)
		}
	}
	if strings.Contains(resp.Body.String(), "secret") {
		t.Fatal("reserved sync metadata leaked")
	}
}

func TestExportCSVEmptyAndFailure(t *testing.T) {
	handler, _ := testRouter()
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/persons/export.csv", nil))
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(resp.Body.String(), "\xef\xbb\xbf"))).ReadAll()
	if err != nil || len(rows) != 1 {
		t.Fatalf("empty export rows=%v err=%v", rows, err)
	}

	store := &errorStore{fakeStore: newFakeStore(), err: errors.New("database failure")}
	handler = NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), person.NewService(store), store, nil, nil, nil)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/v1/persons/export.csv", nil))
	if resp.Code != http.StatusInternalServerError || strings.Contains(resp.Body.String(), "database failure") {
		t.Fatalf("unexpected failure response: %d %s", resp.Code, resp.Body.String())
	}
}

func TestSpreadsheetCell(t *testing.T) {
	for input, want := range map[string]string{
		"=1+1": "'=1+1", " +123": "' +123", "\ttext": "'\ttext",
		"\rtext": "'\rtext", " \n@cmd": "' \n@cmd", "-2": "'-2", "normal": "normal", "": "",
		"01234": "'01234", "1234567890123456": "'1234567890123456", "123": "123", "0": "0",
	} {
		if got := spreadsheetCell(input); got != want {
			t.Errorf("cell %q = %q, want %q", input, got, want)
		}
	}
}
