package google

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

const namePresentationChunkSize = 800

type namePresentation struct {
	Version          int      `json:"version"`
	First            string   `json:"first"`
	Middle           []string `json:"middle"`
	Last             string   `json:"last"`
	Suffix           string   `json:"suffix"`
	Nickname         string   `json:"nickname"`
	OrganizationName string   `json:"organization_name"`
	Override         string   `json:"override"`
	Annotation       string   `json:"annotation"`
	Given            string   `json:"given"`
	GoogleMiddle     string   `json:"google_middle"`
	Family           string   `json:"family"`
	GoogleSuffix     string   `json:"google_suffix"`
}

func isNamePresentationKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), namePresentationUserDefinedKey)
}

func exportNamePresentation(fields map[string]contactsync.FieldState, name googleName) (googleName, []googleUserDefined, error) {
	org := fieldOrganization(fields, "organization")
	displayName := person.PresentationName(
		fieldRawString(fields, "first_name"),
		fieldRawString(fields, "last_name"),
		optionalString(fieldRawString(fields, "suffix")),
		optionalString(fieldRawString(fields, "nickname")),
		org,
		optionalString(fieldRawString(fields, "display_name_override")),
		optionalString(fieldRawString(fields, "annotation")),
	)
	if displayName != "" {
		name.GivenName = displayName
	}
	name.MiddleName = ""
	name.FamilyName = ""
	name.HonorificSuffix = ""
	metadata, err := encodeNamePresentation(fields, name)
	return name, metadata, err
}

func encodeNamePresentation(fields map[string]contactsync.FieldState, name googleName) ([]googleUserDefined, error) {
	middleNames := fieldStrings(fields, "middle_names")
	if middleNames == nil {
		middleNames = []string{}
	}
	org := fieldOrganization(fields, "organization")
	organizationName := ""
	if org != nil {
		organizationName = org.Name
	}
	metadata := namePresentation{
		Version: 2, First: fieldRawString(fields, "first_name"), Middle: middleNames,
		Last: fieldRawString(fields, "last_name"), Suffix: fieldRawString(fields, "suffix"),
		Nickname: fieldRawString(fields, "nickname"), OrganizationName: organizationName,
		Override: fieldRawString(fields, "display_name_override"), Annotation: fieldRawString(fields, "annotation"),
		Given: name.GivenName, GoogleMiddle: name.MiddleName, Family: name.FamilyName, GoogleSuffix: name.HonorificSuffix,
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encoding google name presentation metadata: %w", err)
	}
	value := base64.RawStdEncoding.EncodeToString(encoded)
	count := (len(value) + namePresentationChunkSize - 1) / namePresentationChunkSize
	result := make([]googleUserDefined, 0, count)
	for i := 0; i < count; i++ {
		end := min((i+1)*namePresentationChunkSize, len(value))
		key := namePresentationUserDefinedKey
		if i > 0 {
			key += "_" + strconv.Itoa(i)
		}
		chunk := value[i*namePresentationChunkSize : end]
		if i == 0 {
			chunk = "1:" + strconv.Itoa(count) + ":" + chunk
		}
		result = append(result, googleUserDefined{Key: key, Value: chunk})
	}
	return result, nil
}

func applyNamePresentation(in googlePerson, name googleName, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	chunks := map[string]string{}
	invalid := false
	for _, entry := range in.UserDefined {
		if !isNamePresentationKey(entry.Key) {
			continue
		}
		if _, exists := chunks[entry.Key]; exists {
			invalid = true
		}
		chunks[entry.Key] = entry.Value
	}
	if len(chunks) == 0 {
		return
	}
	header := strings.SplitN(chunks[namePresentationUserDefinedKey], ":", 3)
	var count int
	if len(header) != 3 || header[0] != "1" {
		invalid = true
	} else {
		var err error
		count, err = strconv.Atoi(header[1])
		if err != nil || count < 1 || count > 128 || len(chunks) != count {
			invalid = true
		}
	}
	var value strings.Builder
	if !invalid {
		value.WriteString(header[2])
		for i := 1; i < count; i++ {
			part, ok := chunks[namePresentationUserDefinedKey+"_"+strconv.Itoa(i)]
			if !ok {
				invalid = true
				break
			}
			value.WriteString(part)
		}
	}
	var metadata namePresentation
	if !invalid {
		decoded, err := base64.RawStdEncoding.DecodeString(value.String())
		var keys map[string]json.RawMessage
		if err != nil || json.Unmarshal(decoded, &metadata) != nil || json.Unmarshal(decoded, &keys) != nil || !validNamePresentation(metadata) {
			invalid = true
		} else {
			requiredKeys := []string{"version", "first", "middle", "last", "suffix", "override", "annotation", "given", "google_middle", "family", "google_suffix"}
			if metadata.Version == 2 {
				requiredKeys = append(requiredKeys, "nickname", "organization_name")
			}
			for _, key := range requiredKeys {
				raw, ok := keys[key]
				if !ok || strings.TrimSpace(string(raw)) == "null" {
					invalid = true
				}
			}
		}
	}
	if invalid {
		fields["invalid_name_presentation"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		return
	}
	if metadata.Version == 2 {
		applyNamePresentationV2(in, name, metadata, fields, updatedAt)
		return
	}
	applyNamePresentationV1(name, metadata, fields, updatedAt)
}

func applyNamePresentationV1(name googleName, metadata namePresentation, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	fields["name_presentation"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	fields["suffix"] = contactsync.FieldState{IsSet: name.HonorificSuffix == metadata.GoogleSuffix, Value: metadata.Suffix, UpdatedAt: updatedAt}
	fields["annotation"] = contactsync.FieldState{IsSet: true, Value: metadata.Annotation, UpdatedAt: updatedAt}
	if name.HonorificSuffix != metadata.GoogleSuffix {
		fields["name_presentation_suffix_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	}
	if metadata.Override == "" {
		return
	}
	fields["first_name"] = contactsync.FieldState{IsSet: true, Value: metadata.First, UpdatedAt: updatedAt}
	fields["middle_names"] = contactsync.FieldState{IsSet: true, Value: metadata.Middle, UpdatedAt: updatedAt}
	fields["last_name"] = contactsync.FieldState{IsSet: true, Value: metadata.Last, UpdatedAt: updatedAt}
	override := metadata.Override
	if strings.TrimSpace(name.GivenName) != strings.TrimSpace(metadata.Given) ||
		strings.Join(strings.Fields(name.MiddleName), " ") != strings.Join(strings.Fields(metadata.GoogleMiddle), " ") ||
		strings.TrimSpace(name.FamilyName) != strings.TrimSpace(metadata.Family) {
		fields["name_presentation_override_changed"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		fields["name_presentation_observed_name"] = contactsync.FieldState{IsSet: true, Value: name, UpdatedAt: updatedAt}
		override = strings.Join(strings.Fields(strings.Join([]string{name.GivenName, name.MiddleName, name.FamilyName}, " ")), " ")
	}
	if override != "" {
		fields["display_name_override"] = contactsync.FieldState{IsSet: true, Value: override, UpdatedAt: updatedAt}
	} else {
		fields["name_presentation_override_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	}
}

func applyNamePresentationV2(in googlePerson, name googleName, metadata namePresentation, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	fields["name_presentation"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	fields["first_name"] = contactsync.FieldState{IsSet: true, Value: metadata.First, UpdatedAt: updatedAt}
	fields["middle_names"] = contactsync.FieldState{IsSet: true, Value: metadata.Middle, UpdatedAt: updatedAt}
	fields["last_name"] = contactsync.FieldState{IsSet: true, Value: metadata.Last, UpdatedAt: updatedAt}
	fields["suffix"] = contactsync.FieldState{IsSet: name.HonorificSuffix == metadata.GoogleSuffix, Value: metadata.Suffix, UpdatedAt: updatedAt}
	fields["annotation"] = contactsync.FieldState{IsSet: true, Value: metadata.Annotation, UpdatedAt: updatedAt}
	fields["nickname"] = contactsync.FieldState{IsSet: true, Value: fieldRawString(fields, "nickname"), UpdatedAt: updatedAt}
	if name.HonorificSuffix != metadata.GoogleSuffix {
		fields["name_presentation_suffix_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	}
	override := metadata.Override
	changed := strings.TrimSpace(name.GivenName) != strings.TrimSpace(metadata.Given) ||
		strings.Join(strings.Fields(name.MiddleName), " ") != strings.Join(strings.Fields(metadata.GoogleMiddle), " ") ||
		strings.TrimSpace(name.FamilyName) != strings.TrimSpace(metadata.Family)
	if changed {
		fields["name_presentation_override_changed"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		fields["name_presentation_observed_name"] = contactsync.FieldState{IsSet: true, Value: name, UpdatedAt: updatedAt}
		override = strings.Join(strings.Fields(strings.Join([]string{name.GivenName, name.MiddleName, name.FamilyName}, " ")), " ")
		var annotationConflict bool
		override, annotationConflict = withoutAnnotation(override, metadata.Annotation)
		if annotationConflict {
			fields["name_presentation_annotation_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		}
		if override == "" {
			fields["name_presentation_override_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
			override = metadata.Override
		}
	}
	fields["display_name_override"] = contactsync.FieldState{IsSet: true, Value: override, UpdatedAt: updatedAt}
}

func withoutAnnotation(name, annotation string) (string, bool) {
	annotation = strings.TrimSpace(annotation)
	if annotation == "" {
		return strings.TrimSpace(name), false
	}
	name = strings.TrimSpace(name)
	if !strings.HasSuffix(name, ")") {
		return name, false
	}
	opening := strings.LastIndex(name, " (")
	if opening < 0 {
		return name, false
	}
	remoteAnnotation := strings.TrimSpace(name[opening+2 : len(name)-1])
	if remoteAnnotation == "" {
		return name, false
	}
	return strings.TrimSpace(name[:opening]), remoteAnnotation != annotation
}

func (a *Adapter) acknowledgeNamePresentation(ctx context.Context, session contactsync.AuthSession, remote contactsync.ProviderRecord, updated *person.Person) error {
	if a.cfg.DryRun {
		a.logger.Info("dry run: skipping google name presentation acknowledgement", "external_id", remote.Record.ExternalID)
		return nil
	}
	if updated == nil || updated.DisplayNameOverride == nil {
		return fmt.Errorf("updated display name override is missing")
	}
	observed, ok := remote.Record.Fields["name_presentation_observed_name"].Value.(googleName)
	if !ok {
		return fmt.Errorf("observed google name is missing")
	}
	current, err := a.getContact(ctx, session.AccessToken, remote.Record.ExternalID)
	if err != nil {
		return err
	}
	name := selectName(current.Names)
	if name.GivenName != observed.GivenName || name.MiddleName != observed.MiddleName ||
		name.FamilyName != observed.FamilyName || name.HonorificSuffix != observed.HonorificSuffix {
		return fmt.Errorf("google name changed while acknowledging the edit")
	}
	parsed := toProviderRecord(current, nil)
	if fieldBool(parsed.Record.Fields, "invalid_name_presentation") ||
		fieldBool(parsed.Record.Fields, "name_presentation_suffix_conflict") ||
		fieldString(parsed.Record.Fields, "display_name_override") != strings.TrimSpace(*updated.DisplayNameOverride) {
		return fmt.Errorf("google name presentation metadata changed or conflicts with the local name")
	}
	desired, err := toGooglePerson(personToRecord(*updated, remote.Record.ExternalID), current.ETag)
	if err != nil {
		return err
	}
	metadata := make([]googleUserDefined, 0, len(desired.UserDefined))
	for _, field := range desired.UserDefined {
		if isNamePresentationKey(field.Key) {
			metadata = append(metadata, field)
		}
	}
	userDefined := make([]googleUserDefined, 0, len(current.UserDefined)+len(metadata))
	for _, field := range current.UserDefined {
		if !isNamePresentationKey(field.Key) {
			userDefined = append(userDefined, field)
		}
	}
	userDefined = append(userDefined, metadata...)
	updateFields := []string{"userDefined"}
	payload := googlePerson{ETag: current.ETag, Metadata: current.Metadata, UserDefined: userDefined}
	if !sameGoogleName(name, selectName(desired.Names)) {
		updateFields = append(updateFields, "names")
		payload.Names = desired.Names
	}
	params := url.Values{"updatePersonFields": {strings.Join(updateFields, ",")}}
	var result googlePerson
	return a.patchJSON(ctx, session.AccessToken, "/"+remote.Record.ExternalID+":updateContact?"+params.Encode(), payload, &result)
}

func validNamePresentation(m namePresentation) bool {
	if m.Middle == nil || len(m.Middle) > person.MaxMiddleNames {
		return false
	}
	switch m.Version {
	case 1:
		return validNamePresentationV1(m)
	case 2:
		return validNamePresentationV2(m)
	default:
		return false
	}
}

func validNamePresentationV1(m namePresentation) bool {
	if strings.TrimSpace(m.Override) == "" && strings.TrimSpace(m.Annotation) == "" {
		return false
	}
	for _, value := range append([]string{m.First, m.Last, m.Suffix, m.Override, m.Annotation}, m.Middle...) {
		if len(value) > person.MaxNameLength {
			return false
		}
	}
	for _, middle := range m.Middle {
		if strings.TrimSpace(middle) == "" {
			return false
		}
	}
	if strings.TrimSpace(m.Override) != "" {
		projection := strings.Join(strings.Fields(strings.Join([]string{m.Given, m.GoogleMiddle, m.Family}, " ")), " ")
		if projection != strings.Join(strings.Fields(m.Override), " ") {
			return false
		}
	}
	expectedSuffix := strings.TrimSpace(m.Suffix)
	if strings.TrimSpace(m.Annotation) != "" {
		if expectedSuffix != "" {
			expectedSuffix += " "
		}
		expectedSuffix += "(" + strings.TrimSpace(m.Annotation) + ")"
	}
	return m.GoogleSuffix == expectedSuffix
}

func validNamePresentationV2(m namePresentation) bool {
	for _, value := range append([]string{m.First, m.Last, m.Suffix, m.Nickname, m.Override, m.Annotation}, m.Middle...) {
		if len(value) > person.MaxNameLength {
			return false
		}
	}
	if len(m.OrganizationName) > person.MaxOrgFieldLength {
		return false
	}
	for _, middle := range m.Middle {
		if strings.TrimSpace(middle) == "" {
			return false
		}
	}
	var org *contactsync.Organization
	if m.OrganizationName != "" {
		org = &contactsync.Organization{Name: m.OrganizationName}
	}
	expected := person.PresentationName(
		m.First, m.Last, optionalString(m.Suffix), optionalString(m.Nickname), org,
		optionalString(m.Override), optionalString(m.Annotation),
	)
	if expected == "" {
		expected = "Unknown"
	}
	return m.Given == expected && m.GoogleMiddle == "" && m.Family == "" && m.GoogleSuffix == ""
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func sameGoogleName(a, b googleName) bool {
	return a.GivenName == b.GivenName && a.MiddleName == b.MiddleName &&
		a.FamilyName == b.FamilyName && a.HonorificSuffix == b.HonorificSuffix
}
