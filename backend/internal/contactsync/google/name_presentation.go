package google

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

const (
	realNameUserDefinedPrefix             = person.ReservedGoogleNameFieldPrefix
	syncMetadataUserDefinedKey            = person.ReservedGoogleSyncMetadataKey
	realFirstNameUserDefinedKey           = realNameUserDefinedPrefix + "FirstName"
	realMiddleNamesUserDefinedKey         = realNameUserDefinedPrefix + "MiddleNames"
	realLastNameUserDefinedKey            = realNameUserDefinedPrefix + "LastName"
	realSuffixUserDefinedKey              = realNameUserDefinedPrefix + "Suffix"
	realDisplayNameOverrideUserDefinedKey = realNameUserDefinedPrefix + "DisplayNameOverride"
	realAnnotationUserDefinedKey          = realNameUserDefinedPrefix + "Annotation"
	realExportedDisplayNameUserDefinedKey = realNameUserDefinedPrefix + "ExportedDisplayName"
	realEmptyFieldsUserDefinedKey         = realNameUserDefinedPrefix + "EmptyFields"
)

type googleSyncMetadata struct {
	Version             int      `json:"version"`
	LocalID             string   `json:"local_id,omitempty"`
	ExportedDisplayName *string  `json:"exported_display_name"`
	EmptyFields         []string `json:"empty_fields"`
}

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
	key = strings.TrimSpace(key)
	return strings.HasPrefix(key, namePresentationUserDefinedKey) ||
		strings.HasPrefix(key, realNameUserDefinedPrefix)
}

func isNameSyncMetadataKey(key string) bool {
	key = strings.TrimSpace(key)
	return isNamePresentationKey(key) || key == syncMetadataUserDefinedKey ||
		key == person.LegacyGoogleLocalIDKey
}

func isLegacyNamePresentationKey(key string) bool {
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
	metadata, err := encodeNamePresentation(fields, name.GivenName)
	return name, metadata, err
}

func encodeNamePresentation(fields map[string]contactsync.FieldState, exportedDisplayName string) ([]googleUserDefined, error) {
	middleNames, err := encodeMiddleNames(fieldStrings(fields, "middle_names"))
	if err != nil {
		return nil, err
	}
	values := []googleUserDefined{
		{Key: realFirstNameUserDefinedKey, Value: fieldRawString(fields, "first_name")},
	}
	values = append(values, middleNames...)
	values = append(values,
		googleUserDefined{Key: realLastNameUserDefinedKey, Value: fieldRawString(fields, "last_name")},
		googleUserDefined{Key: realSuffixUserDefinedKey, Value: fieldRawString(fields, "suffix")},
		googleUserDefined{Key: realDisplayNameOverrideUserDefinedKey, Value: fieldRawString(fields, "display_name_override")},
		googleUserDefined{Key: realAnnotationUserDefinedKey, Value: fieldRawString(fields, "annotation")},
	)
	result := make([]googleUserDefined, 0, len(values)+1)
	emptyFields := make([]string, 0)
	for _, field := range values {
		if !strings.HasPrefix(field.Key, realMiddleNamesUserDefinedKey) && field.Value == "" {
			emptyFields = append(emptyFields, strings.TrimPrefix(field.Key, realNameUserDefinedPrefix))
			continue
		}
		result = append(result, field)
	}
	if exportedDisplayName == "" {
		emptyFields = append(emptyFields, "ExportedDisplayName")
	}
	metadata := googleSyncMetadata{
		Version:             1,
		LocalID:             fieldRawString(fields, "local_id"),
		ExportedDisplayName: &exportedDisplayName,
		EmptyFields:         emptyFields,
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encoding Google sync metadata: %w", err)
	}
	if len(encodedMetadata) > person.MaxStringValueLength {
		return nil, fmt.Errorf("google sync metadata exceeds %d characters", person.MaxStringValueLength)
	}
	result = append(result, googleUserDefined{Key: syncMetadataUserDefinedKey, Value: string(encodedMetadata)})
	return result, nil
}

func parseGoogleSyncMetadata(userDefined []googleUserDefined) (googleSyncMetadata, bool, bool) {
	var metadata googleSyncMetadata
	present := false
	for _, field := range userDefined {
		if strings.TrimSpace(field.Key) != syncMetadataUserDefinedKey {
			continue
		}
		if present || len(field.Value) > person.MaxStringValueLength {
			return googleSyncMetadata{}, true, false
		}
		present = true
		if err := json.Unmarshal([]byte(field.Value), &metadata); err != nil {
			return googleSyncMetadata{}, true, false
		}
	}
	if !present {
		return googleSyncMetadata{}, false, true
	}
	if metadata.Version != 1 || metadata.ExportedDisplayName == nil || metadata.EmptyFields == nil {
		return googleSyncMetadata{}, true, false
	}
	seen := make(map[string]struct{}, len(metadata.EmptyFields))
	for _, field := range metadata.EmptyFields {
		if !validEmptyNameField(field) {
			return googleSyncMetadata{}, true, false
		}
		if _, exists := seen[field]; exists {
			return googleSyncMetadata{}, true, false
		}
		seen[field] = struct{}{}
	}
	_, exportedNameIsEmpty := seen["ExportedDisplayName"]
	if (*metadata.ExportedDisplayName == "") != exportedNameIsEmpty {
		return googleSyncMetadata{}, true, false
	}
	return metadata, true, true
}

func validEmptyNameField(field string) bool {
	switch field {
	case "FirstName", "LastName", "Suffix", "DisplayNameOverride", "Annotation", "ExportedDisplayName":
		return true
	default:
		return false
	}
}

func syncMetadataForImportedContact(userDefined []googleUserDefined, localID, currentDisplayName string) (googleUserDefined, error) {
	metadata, present, valid := parseGoogleSyncMetadata(userDefined)
	if present && !valid {
		return googleUserDefined{}, fmt.Errorf("invalid Google sync metadata")
	}
	if !present {
		exportedName := currentDisplayName
		metadata = googleSyncMetadata{
			Version:             1,
			ExportedDisplayName: &exportedName,
			EmptyFields:         make([]string, 0),
		}
		var legacyExportedName *string
		var legacyEmptyFields []string
		for _, field := range userDefined {
			switch strings.TrimSpace(field.Key) {
			case realExportedDisplayNameUserDefinedKey:
				if legacyExportedName != nil {
					return googleUserDefined{}, fmt.Errorf("duplicate legacy exported-name metadata")
				}
				value := field.Value
				legacyExportedName = &value
			case realEmptyFieldsUserDefinedKey:
				if legacyEmptyFields != nil {
					return googleUserDefined{}, fmt.Errorf("duplicate legacy empty-name metadata")
				}
				if err := json.Unmarshal([]byte(field.Value), &legacyEmptyFields); err != nil || legacyEmptyFields == nil {
					return googleUserDefined{}, fmt.Errorf("invalid legacy empty-name metadata")
				}
			}
		}
		if legacyExportedName != nil {
			metadata.ExportedDisplayName = legacyExportedName
		}
		if legacyEmptyFields != nil {
			metadata.EmptyFields = legacyEmptyFields
		}
	}
	for _, field := range userDefined {
		key := strings.TrimSpace(field.Key)
		if !strings.HasPrefix(key, realNameUserDefinedPrefix) ||
			key == realMiddleNamesUserDefinedKey ||
			key == realExportedDisplayNameUserDefinedKey ||
			key == realEmptyFieldsUserDefinedKey || field.Value != "" {
			continue
		}
		name := strings.TrimPrefix(key, realNameUserDefinedPrefix)
		if validEmptyNameField(name) && !slices.Contains(metadata.EmptyFields, name) {
			metadata.EmptyFields = append(metadata.EmptyFields, name)
		}
	}
	if *metadata.ExportedDisplayName == "" && !slices.Contains(metadata.EmptyFields, "ExportedDisplayName") {
		metadata.EmptyFields = append(metadata.EmptyFields, "ExportedDisplayName")
	}
	metadata.Version = 1
	metadata.LocalID = localID
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return googleUserDefined{}, fmt.Errorf("encoding Google sync metadata: %w", err)
	}
	if len(encoded) > person.MaxStringValueLength {
		return googleUserDefined{}, fmt.Errorf("google sync metadata exceeds %d characters", person.MaxStringValueLength)
	}
	result := googleUserDefined{Key: syncMetadataUserDefinedKey, Value: string(encoded)}
	if _, present, valid := parseGoogleSyncMetadata([]googleUserDefined{result}); !present || !valid {
		return googleUserDefined{}, fmt.Errorf("invalid Google sync metadata for imported contact")
	}
	return result, nil
}

func encodeMiddleNames(middleNames []string) ([]googleUserDefined, error) {
	if middleNames == nil {
		middleNames = []string{}
	}
	chunks := [][]string{{}}
	for _, middleName := range middleNames {
		chunk := chunks[len(chunks)-1]
		candidate := append(append([]string(nil), chunk...), middleName)
		encoded, err := json.Marshal(candidate)
		if err != nil {
			return nil, fmt.Errorf("encoding Google middle names: %w", err)
		}
		if len(encoded) > person.MaxStringValueLength && len(chunk) > 0 {
			chunk = []string{middleName}
			encoded, err = json.Marshal(chunk)
			if err != nil {
				return nil, fmt.Errorf("encoding Google middle names: %w", err)
			}
			if len(encoded) > person.MaxStringValueLength {
				return nil, fmt.Errorf("google middle-name field exceeds %d characters", person.MaxStringValueLength)
			}
			chunks = append(chunks, chunk)
			continue
		}
		if len(encoded) > person.MaxStringValueLength {
			return nil, fmt.Errorf("google middle-name field exceeds %d characters", person.MaxStringValueLength)
		}
		chunks[len(chunks)-1] = candidate
	}
	result := make([]googleUserDefined, 0, len(chunks))
	for i, chunk := range chunks {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return nil, fmt.Errorf("encoding Google middle names: %w", err)
		}
		key := realMiddleNamesUserDefinedKey
		if i > 0 {
			key += "_" + strconv.Itoa(i)
		}
		result = append(result, googleUserDefined{Key: key, Value: string(encoded)})
	}
	return result, nil
}

func applyNamePresentation(in googlePerson, name googleName, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	for _, entry := range in.UserDefined {
		if strings.HasPrefix(strings.TrimSpace(entry.Key), realNameUserDefinedPrefix) {
			applyReadableNamePresentation(in, name, fields, updatedAt)
			return
		}
	}
	applyLegacyNamePresentation(in, name, fields, updatedAt)
}

func applyReadableNamePresentation(in googlePerson, name googleName, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	values := make(map[string]string, 7)
	middleChunks := make(map[int][]string)
	syncMetadata, syncMetadataPresent, syncMetadataValid := parseGoogleSyncMetadata(in.UserDefined)
	invalid := syncMetadataPresent && !syncMetadataValid
	emptyFields := make(map[string]struct{})
	emptyFieldsMarkerSeen := syncMetadataPresent && syncMetadataValid
	if syncMetadataPresent && syncMetadataValid {
		if *syncMetadata.ExportedDisplayName != "" {
			values[realExportedDisplayNameUserDefinedKey] = *syncMetadata.ExportedDisplayName
		}
		for _, field := range syncMetadata.EmptyFields {
			emptyFields[realNameUserDefinedPrefix+field] = struct{}{}
		}
	}
	for _, entry := range in.UserDefined {
		key := strings.TrimSpace(entry.Key)
		if !strings.HasPrefix(key, realNameUserDefinedPrefix) {
			continue
		}
		if key == realEmptyFieldsUserDefinedKey {
			if syncMetadataPresent {
				invalid = true
				continue
			}
			if emptyFieldsMarkerSeen || len(entry.Value) > person.MaxStringValueLength {
				invalid = true
				continue
			}
			emptyFieldsMarkerSeen = true
			var names []string
			if err := json.Unmarshal([]byte(entry.Value), &names); err != nil || names == nil {
				invalid = true
				continue
			}
			for _, name := range names {
				fieldKey := realNameUserDefinedPrefix + name
				switch fieldKey {
				case realFirstNameUserDefinedKey, realLastNameUserDefinedKey,
					realSuffixUserDefinedKey, realDisplayNameOverrideUserDefinedKey,
					realAnnotationUserDefinedKey, realExportedDisplayNameUserDefinedKey:
				default:
					invalid = true
					continue
				}
				if _, exists := emptyFields[fieldKey]; exists {
					invalid = true
				}
				emptyFields[fieldKey] = struct{}{}
			}
			continue
		}
		if key == realExportedDisplayNameUserDefinedKey && syncMetadataPresent {
			invalid = true
			continue
		}
		if key == realMiddleNamesUserDefinedKey || strings.HasPrefix(key, realMiddleNamesUserDefinedKey+"_") {
			index := 0
			if key != realMiddleNamesUserDefinedKey {
				suffix := strings.TrimPrefix(key, realMiddleNamesUserDefinedKey+"_")
				parsed, err := strconv.Atoi(suffix)
				if err != nil || parsed < 1 || strconv.Itoa(parsed) != suffix {
					invalid = true
					continue
				}
				index = parsed
			}
			if _, exists := middleChunks[index]; exists || len(entry.Value) > person.MaxStringValueLength {
				invalid = true
				continue
			}
			var chunk []string
			if err := json.Unmarshal([]byte(entry.Value), &chunk); err != nil || chunk == nil {
				invalid = true
				continue
			}
			middleChunks[index] = chunk
			continue
		}
		if _, exists := values[key]; exists {
			invalid = true
		}
		values[key] = entry.Value
	}
	requiredKeys := []string{
		realFirstNameUserDefinedKey, realLastNameUserDefinedKey,
		realSuffixUserDefinedKey, realDisplayNameOverrideUserDefinedKey,
		realAnnotationUserDefinedKey, realExportedDisplayNameUserDefinedKey,
	}
	if len(middleChunks) == 0 {
		invalid = true
	}
	allowedKeys := make(map[string]struct{}, len(requiredKeys))
	for _, key := range requiredKeys {
		allowedKeys[key] = struct{}{}
		_, valuePresent := values[key]
		_, declaredEmpty := emptyFields[key]
		if emptyFieldsMarkerSeen && valuePresent == declaredEmpty {
			invalid = true
		} else if !emptyFieldsMarkerSeen && !valuePresent {
			invalid = true
		}
		if emptyFieldsMarkerSeen && valuePresent && values[key] == "" {
			invalid = true
		}
		if declaredEmpty {
			values[key] = ""
		}
	}
	for key := range values {
		if _, ok := allowedKeys[key]; !ok {
			invalid = true
		}
	}
	var middleNames []string
	for i := 0; i < len(middleChunks); i++ {
		chunk, ok := middleChunks[i]
		if !ok || (i > 0 && len(chunk) == 0) {
			invalid = true
			continue
		}
		middleNames = append(middleNames, chunk...)
	}
	if len(middleNames) > person.MaxMiddleNames || (len(middleChunks) > 1 && len(middleChunks[0]) == 0) {
		invalid = true
	}
	for _, value := range []string{
		values[realFirstNameUserDefinedKey], values[realLastNameUserDefinedKey],
		values[realSuffixUserDefinedKey], values[realDisplayNameOverrideUserDefinedKey],
		values[realAnnotationUserDefinedKey],
	} {
		if len(value) > person.MaxNameLength {
			invalid = true
		}
	}
	for _, middleName := range middleNames {
		if strings.TrimSpace(middleName) == "" || len(middleName) > person.MaxNameLength {
			invalid = true
		}
	}
	if invalid {
		fields["invalid_name_presentation"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		return
	}
	fields["name_presentation"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	fields["first_name"] = contactsync.FieldState{IsSet: true, Value: values[realFirstNameUserDefinedKey], UpdatedAt: updatedAt}
	fields["middle_names"] = contactsync.FieldState{IsSet: true, Value: middleNames, UpdatedAt: updatedAt}
	fields["last_name"] = contactsync.FieldState{IsSet: true, Value: values[realLastNameUserDefinedKey], UpdatedAt: updatedAt}
	fields["nickname"] = contactsync.FieldState{IsSet: true, Value: fieldRawString(fields, "nickname"), UpdatedAt: updatedAt}
	fields["suffix"] = contactsync.FieldState{
		IsSet: name.HonorificSuffix == "", Value: values[realSuffixUserDefinedKey], UpdatedAt: updatedAt,
	}
	fields["annotation"] = contactsync.FieldState{IsSet: true, Value: values[realAnnotationUserDefinedKey], UpdatedAt: updatedAt}
	if name.HonorificSuffix != "" {
		fields["name_presentation_suffix_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
	}
	override := values[realDisplayNameOverrideUserDefinedKey]
	changed := strings.TrimSpace(name.GivenName) != strings.TrimSpace(values[realExportedDisplayNameUserDefinedKey]) ||
		strings.TrimSpace(name.MiddleName) != "" || strings.TrimSpace(name.FamilyName) != ""
	if changed {
		fields["name_presentation_override_changed"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		fields["name_presentation_observed_name"] = contactsync.FieldState{IsSet: true, Value: name, UpdatedAt: updatedAt}
		override = strings.Join(strings.Fields(strings.Join([]string{name.GivenName, name.MiddleName, name.FamilyName}, " ")), " ")
		var annotationConflict bool
		override, annotationConflict = withoutAnnotation(override, values[realAnnotationUserDefinedKey])
		if annotationConflict {
			fields["name_presentation_annotation_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
		}
		if override == "" {
			fields["name_presentation_override_conflict"] = contactsync.FieldState{IsSet: true, Value: true, UpdatedAt: updatedAt}
			override = values[realDisplayNameOverrideUserDefinedKey]
		}
	}
	fields["display_name_override"] = contactsync.FieldState{IsSet: true, Value: override, UpdatedAt: updatedAt}
}

func applyLegacyNamePresentation(in googlePerson, name googleName, fields map[string]contactsync.FieldState, updatedAt time.Time) {
	chunks := map[string]string{}
	invalid := false
	for _, entry := range in.UserDefined {
		if !isLegacyNamePresentationKey(entry.Key) {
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
		if isNameSyncMetadataKey(field.Key) {
			metadata = append(metadata, field)
		}
	}
	userDefined := make([]googleUserDefined, 0, len(current.UserDefined)+len(metadata))
	for _, field := range current.UserDefined {
		if !isNameSyncMetadataKey(field.Key) {
			userDefined = append(userDefined, field)
		}
	}
	userDefined = append(userDefined, metadata...)
	contactMetadata, err := contactUpdateMetadata(current.Metadata)
	if err != nil {
		return err
	}
	updateFields := []string{"userDefined"}
	payload := googlePerson{ETag: current.ETag, Metadata: contactMetadata, UserDefined: userDefined}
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
