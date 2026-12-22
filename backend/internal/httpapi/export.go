package httpapi

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/scottfridlund/contacts/backend/internal/person"
)

type exportColumn struct {
	name  string
	value func(person.ExportContact) string
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func reservedExportField(key string) bool {
	key = strings.TrimSpace(key)
	switch key {
	case "google_resource_name", "_google_updated_at", person.LegacyGoogleLocalIDKey,
		person.ReservedGoogleSyncMetadataKey, person.ReservedGooglePronounsKey, person.LegacyGooglePronounsKey:
		return true
	}
	return strings.HasPrefix(key, person.ReservedNamePresentationPrefix) ||
		strings.HasPrefix(key, person.ReservedGoogleNameFieldPrefix)
}

// Prefix formulas and numeric-looking text that spreadsheets would alter.
func spreadsheetCell(value string) string {
	if value == "" {
		return value
	}
	if strings.ContainsAny(value[:1], "\t\r\n") {
		return "'" + value
	}
	trimmed := strings.TrimLeftFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	if strings.HasPrefix(trimmed, "=") || strings.HasPrefix(trimmed, "+") ||
		strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "@") {
		return "'" + value
	}
	digitsOnly := true
	for _, r := range value {
		if r < '0' || r > '9' {
			digitsOnly = false
			break
		}
	}
	if digitsOnly && ((len(value) > 1 && value[0] == '0') || len(value) > 15) {
		return "'" + value
	}
	return value
}

func exportColumns(contacts []person.ExportContact) []exportColumn {
	columns := []exportColumn{
		{"ID", func(c person.ExportContact) string { return c.Person.ID.String() }},
		{"Display name", func(c person.ExportContact) string { return c.Person.DisplayName }},
		{"First name", func(c person.ExportContact) string { return c.Person.FirstName }},
		{"Last name", func(c person.ExportContact) string { return c.Person.LastName }},
		{"Suffix", func(c person.ExportContact) string { return optionalString(c.Person.Suffix) }},
		{"Display name override", func(c person.ExportContact) string { return optionalString(c.Person.DisplayNameOverride) }},
		{"Annotation", func(c person.ExportContact) string { return optionalString(c.Person.Annotation) }},
		{"Nickname", func(c person.ExportContact) string { return optionalString(c.Person.Nickname) }},
		{"Pronouns", func(c person.ExportContact) string { return optionalString(c.Person.Pronouns) }},
		{"Birthdate", func(c person.ExportContact) string { return optionalString(c.Person.Birthdate) }},
		{"Organization", func(c person.ExportContact) string {
			if c.Person.Organization != nil {
				return c.Person.Organization.Name
			}
			return ""
		}},
		{"Organization title", func(c person.ExportContact) string {
			if c.Person.Organization != nil {
				return c.Person.Organization.Title
			}
			return ""
		}},
		{"Organization department", func(c person.ExportContact) string {
			if c.Person.Organization != nil {
				return c.Person.Organization.Department
			}
			return ""
		}},
		{"Notes", func(c person.ExportContact) string { return optionalString(c.Person.Notes) }},
		{"Favorite", func(c person.ExportContact) string { return strconv.FormatBool(c.Person.IsFavorite) }},
		{"Is owner", func(c person.ExportContact) string { return strconv.FormatBool(c.Person.IsOwner) }},
		{"Shared by", func(c person.ExportContact) string { return optionalString(c.Person.OwnerDisplayName) }},
		{"Created at", func(c person.ExportContact) string { return c.Person.CreatedAt.Format(time.RFC3339Nano) }},
		{"Updated at", func(c person.ExportContact) string { return c.Person.UpdatedAt.Format(time.RFC3339Nano) }},
	}
	var middleCount, emailCount, phoneCount, addressCount, labelCount, relationshipCount int
	customKeys := make(map[string]bool)
	for _, c := range contacts {
		middleCount = max(middleCount, len(c.Person.MiddleNames))
		emailCount = max(emailCount, len(c.Person.Emails))
		phoneCount = max(phoneCount, len(c.Person.PhoneNumbers))
		addressCount = max(addressCount, len(c.Person.Addresses))
		labelCount = max(labelCount, len(c.Person.Labels))
		relationshipCount = max(relationshipCount, len(c.Relationships))
		for key := range c.Person.CustomFields {
			if !reservedExportField(key) {
				customKeys[key] = true
			}
		}
	}
	for i := 0; i < middleCount; i++ {
		columns = append(columns, exportColumn{fmt.Sprintf("Middle name %d", i+1), func(c person.ExportContact) string {
			if i < len(c.Person.MiddleNames) {
				return c.Person.MiddleNames[i]
			}
			return ""
		}})
	}
	for i := 0; i < emailCount; i++ {
		columns = append(columns,
			exportColumn{fmt.Sprintf("Email %d label", i+1), func(c person.ExportContact) string {
				if i < len(c.Person.Emails) {
					return c.Person.Emails[i].Label
				}
				return ""
			}},
			exportColumn{fmt.Sprintf("Email %d value", i+1), func(c person.ExportContact) string {
				if i < len(c.Person.Emails) {
					return c.Person.Emails[i].Value
				}
				return ""
			}})
	}
	for i := 0; i < phoneCount; i++ {
		columns = append(columns,
			exportColumn{fmt.Sprintf("Phone %d label", i+1), func(c person.ExportContact) string {
				if i < len(c.Person.PhoneNumbers) {
					return c.Person.PhoneNumbers[i].Label
				}
				return ""
			}},
			exportColumn{fmt.Sprintf("Phone %d value", i+1), func(c person.ExportContact) string {
				if i < len(c.Person.PhoneNumbers) {
					return c.Person.PhoneNumbers[i].Value
				}
				return ""
			}})
	}
	for i := 0; i < addressCount; i++ {
		for _, field := range []string{"label", "street", "city", "region", "postal code", "country"} {
			columns = append(columns, exportColumn{fmt.Sprintf("Address %d %s", i+1, field), func(c person.ExportContact) string {
				if i >= len(c.Person.Addresses) {
					return ""
				}
				a := c.Person.Addresses[i]
				switch field {
				case "label":
					return a.Label
				case "street":
					return a.Street
				case "city":
					return a.City
				case "region":
					return a.Region
				case "postal code":
					return a.PostalCode
				case "country":
					return a.Country
				}
				return ""
			}})
		}
	}
	for i := 0; i < labelCount; i++ {
		columns = append(columns, exportColumn{fmt.Sprintf("Label %d", i+1), func(c person.ExportContact) string {
			if i < len(c.Person.Labels) {
				return c.Person.Labels[i]
			}
			return ""
		}})
	}
	for i := 0; i < relationshipCount; i++ {
		columns = append(columns,
			exportColumn{fmt.Sprintf("Relationship %d type", i+1), func(c person.ExportContact) string {
				if i < len(c.Relationships) {
					return string(c.Relationships[i].Type)
				}
				return ""
			}},
			exportColumn{fmt.Sprintf("Relationship %d name", i+1), func(c person.ExportContact) string {
				if i < len(c.Relationships) {
					return c.Relationships[i].RelatedPersonName
				}
				return ""
			}},
			exportColumn{fmt.Sprintf("Relationship %d contact ID", i+1), func(c person.ExportContact) string {
				if i < len(c.Relationships) && c.Relationships[i].RelatedPersonID != nil {
					return c.Relationships[i].RelatedPersonID.String()
				}
				return ""
			}})
	}
	keys := make([]string, 0, len(customKeys))
	for key := range customKeys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		columns = append(columns, exportColumn{"Custom: " + key, func(c person.ExportContact) string {
			value, ok := c.Person.CustomFields[key]
			if !ok || value == nil {
				return ""
			}
			return fmt.Sprint(value)
		}})
	}
	return columns
}

func (h *personHandler) exportCSV(w http.ResponseWriter, r *http.Request) {
	contacts, err := h.svc.ExportContacts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to export contacts", nil)
		return
	}
	var buf bytes.Buffer
	buf.WriteString("\xef\xbb\xbf")
	writer := csv.NewWriter(&buf)
	columns := exportColumns(contacts)
	row := make([]string, len(columns))
	for i, col := range columns {
		row[i] = spreadsheetCell(col.name)
	}
	if err := writer.Write(row); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to export contacts", nil)
		return
	}
	for _, contact := range contacts {
		for i, col := range columns {
			row[i] = spreadsheetCell(col.value(contact))
		}
		if err := writer.Write(row); err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to export contacts", nil)
			return
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to export contacts", nil)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="contacts.csv"`)
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(buf.Bytes())
}
