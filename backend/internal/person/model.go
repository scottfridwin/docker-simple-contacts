// Package person contains the Person domain model, validation, and storage.
package person

import (
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
)

// Person is the single domain entity supported in v1.
type Person struct {
	ID                  uuid.UUID                  `json:"id"`
	FirstName           string                     `json:"first_name"`
	MiddleNames         []string                   `json:"middle_names"`
	LastName            string                     `json:"last_name"`
	Suffix              *string                    `json:"suffix,omitempty"`
	DisplayName         string                     `json:"display_name"`
	DisplayNameOverride *string                    `json:"display_name_override,omitempty"`
	Annotation          *string                    `json:"annotation,omitempty"`
	Nickname            *string                    `json:"nickname,omitempty"`
	Pronouns            *string                    `json:"pronouns,omitempty"`
	Birthdate           *string                    `json:"birthdate,omitempty"`
	Emails              []contactsync.LabeledValue `json:"emails"`
	PhoneNumbers        []contactsync.LabeledValue `json:"phone_numbers"`
	Addresses           []contactsync.Address      `json:"addresses"`
	Organization        *contactsync.Organization  `json:"organization,omitempty"`
	Notes               *string                    `json:"notes,omitempty"`
	CustomFields        map[string]any             `json:"custom_fields"`
	Labels              []string                   `json:"labels"`
	IsFavorite          bool                       `json:"is_favorite"`
	CreatedAt           time.Time                  `json:"created_at"`
	UpdatedAt           time.Time                  `json:"updated_at"`
	DeletedAt           *time.Time                 `json:"deleted_at,omitempty"`
	ExpectedUpdatedAt   *time.Time                 `json:"-"`
	FavoriteSet         bool                       `json:"-"`
	PhotoData           []byte                     `json:"-"`
	PhotoMIMEType       string                     `json:"-"`
	PhotoSHA256         string                     `json:"-"`
	PhotoUpdatedAt      *time.Time                 `json:"-"`

	// OwnerID is never serialized; it's only used internally to compute
	// IsOwner/OwnerDisplayName for the current viewer.
	OwnerID *uuid.UUID `json:"-"`
	// IsOwner is false when this Person was returned because it's shared
	// with (not owned by) the current account.
	IsOwner bool `json:"is_owner"`
	// OwnerDisplayName is set only when IsOwner is false, so the UI can
	// show "Shared by <name>".
	OwnerDisplayName *string `json:"owner_display_name,omitempty"`
}

// CreateInput is the payload accepted when creating a Person.
type CreateInput struct {
	FirstName           string                     `json:"first_name"`
	MiddleNames         []string                   `json:"middle_names"`
	LastName            string                     `json:"last_name"`
	Suffix              *string                    `json:"suffix"`
	DisplayNameOverride *string                    `json:"display_name_override"`
	Annotation          *string                    `json:"annotation"`
	Nickname            *string                    `json:"nickname"`
	Pronouns            *string                    `json:"pronouns"`
	Birthdate           *string                    `json:"birthdate"`
	Emails              []contactsync.LabeledValue `json:"emails"`
	PhoneNumbers        []contactsync.LabeledValue `json:"phone_numbers"`
	Addresses           []contactsync.Address      `json:"addresses"`
	Organization        *contactsync.Organization  `json:"organization"`
	Notes               *string                    `json:"notes"`
	CustomFields        map[string]any             `json:"custom_fields"`
	Labels              []string                   `json:"labels"`
	IsFavorite          bool                       `json:"is_favorite"`
}

// UpdateInput is the payload accepted when patching a Person. Pointer fields and
// the presence flags distinguish "field omitted" from "field explicitly set".
type UpdateInput struct {
	FirstName           *string
	MiddleNames         *[]string
	LastName            *string
	Suffix              *string
	DisplayNameOverride *string
	Annotation          *string
	Nickname            *string
	Pronouns            *string
	Birthdate           *string
	Emails              *[]contactsync.LabeledValue
	PhoneNumbers        *[]contactsync.LabeledValue
	Addresses           *[]contactsync.Address
	Organization        *contactsync.Organization
	Notes               *string
	CustomFields        map[string]any
	Labels              *[]string
	IsFavorite          *bool
	ExpectedUpdatedAt   *time.Time

	FirstNameSet           bool
	MiddleNamesSet         bool
	LastNameSet            bool
	SuffixSet              bool
	DisplayNameOverrideSet bool
	AnnotationSet          bool
	NicknameSet            bool
	PronounsSet            bool
	BirthdateSet           bool
	EmailsSet              bool
	PhoneNumbersSet        bool
	AddressesSet           bool
	OrganizationSet        bool
	NotesSet               bool
	CustomFieldsSet        bool
	LabelsSet              bool
	IsFavoriteSet          bool
	ExpectedUpdatedAtSet   bool
}

// ListParams controls list filtering, sorting, and pagination.
type ListParams struct {
	Page      int
	PageSize  int
	SortField string
	SortDesc  bool
	Search    string
	FirstName string
	LastName  string
	Favorite  *bool
}

// DeriveDisplayName builds a display name from the primary name parts,
// preferring a nickname when one is present. Middle names are intentionally
// excluded from the default presentation.
func DeriveDisplayName(firstName, lastName string, suffix, nickname *string, org *contactsync.Organization) string {
	firstName = strings.TrimSpace(firstName)
	lastName = strings.TrimSpace(lastName)
	if nickname != nil && strings.TrimSpace(*nickname) != "" && (firstName != "" || lastName != "") {
		return strings.TrimSpace(strings.Join([]string{strings.TrimSpace(*nickname), lastName}, " "))
	}
	if firstName != "" || lastName != "" {
		parts := []string{firstName, lastName}
		if suffix != nil && strings.TrimSpace(*suffix) != "" {
			parts = append(parts, strings.TrimSpace(*suffix))
		}
		return strings.Join(nonEmptyStrings(parts), " ")
	}
	if org != nil {
		return strings.TrimSpace(org.Name)
	}
	return ""
}

// PresentationName applies the explicit display-name override and annotation
// to the default name presentation.
func PresentationName(firstName, lastName string, suffix, nickname *string, org *contactsync.Organization, override, annotation *string) string {
	name := DeriveDisplayName(firstName, lastName, suffix, nickname, org)
	if override != nil && strings.TrimSpace(*override) != "" {
		name = strings.TrimSpace(*override)
	}
	if annotation != nil && strings.TrimSpace(*annotation) != "" {
		name += " (" + strings.TrimSpace(*annotation) + ")"
	}
	return name
}

func nonEmptyStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}

// Snapshot converts a Person into a provider-neutral sync snapshot.
func (p Person) Snapshot(ownerID *uuid.UUID) contactsync.PersonSnapshot {
	snapshot := contactsync.PersonSnapshot{
		ID:                  p.ID,
		OwnerID:             ownerID,
		FirstName:           p.FirstName,
		MiddleNames:         append([]string(nil), p.MiddleNames...),
		LastName:            p.LastName,
		Suffix:              p.Suffix,
		DisplayName:         p.DisplayName,
		DisplayNameOverride: p.DisplayNameOverride,
		Annotation:          p.Annotation,
		Nickname:            p.Nickname,
		Pronouns:            p.Pronouns,
		Birthdate:           p.Birthdate,
		Emails:              append([]contactsync.LabeledValue(nil), p.Emails...),
		PhoneNumbers:        append([]contactsync.LabeledValue(nil), p.PhoneNumbers...),
		Addresses:           append([]contactsync.Address(nil), p.Addresses...),
		Organization:        p.Organization,
		Notes:               p.Notes,
		CustomFields:        cloneMap(p.CustomFields),
		Labels:              append([]string(nil), p.Labels...),
		IsFavorite:          p.IsFavorite,
		DeletedAt:           p.DeletedAt,
		CreatedAt:           p.CreatedAt,
		UpdatedAt:           p.UpdatedAt,
	}
	if len(p.PhotoData) > 0 {
		snapshot.Photo = &contactsync.Photo{
			Data:      append([]byte(nil), p.PhotoData...),
			MIMEType:  p.PhotoMIMEType,
			SHA256:    p.PhotoSHA256,
			UpdatedAt: time.Time{},
		}
		if p.PhotoUpdatedAt != nil {
			snapshot.Photo.UpdatedAt = *p.PhotoUpdatedAt
		}
	}
	return snapshot
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
