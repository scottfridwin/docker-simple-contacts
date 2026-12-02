package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/scottfridlund/contacts/backend/internal/contactsync"
	"github.com/scottfridlund/contacts/backend/internal/person"
)

// List behavior defaults (from implementation decisions).
const (
	defaultPageSize = 25
	maxPageSize     = 100
	maxRequestBytes = 1 << 20 // 1 MiB
)

type personHandler struct {
	svc *person.Service
}

// listResponse is the paginated envelope for list results.
type listResponse struct {
	Data       []person.Person `json:"data"`
	Page       int             `json:"page"`
	PageSize   int             `json:"page_size"`
	Total      int             `json:"total"`
	TotalPages int             `json:"total_pages"`
}

func (h *personHandler) create(w http.ResponseWriter, r *http.Request) {
	var in person.CreateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		return
	}

	created, validationErrs, err := h.svc.Create(r.Context(), in)
	if validationErrs.HasErrors() {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "request validation failed", validationErrs)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create person", nil)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (h *personHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	p, err := h.svc.Get(r.Context(), id)
	if errors.Is(err, person.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "person not found", nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to fetch person", nil)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *personHandler) photo(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	data, mimeType, _, _, err := h.svc.GetPhoto(r.Context(), id)
	if errors.Is(err, person.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "person not found", nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to fetch person photo", nil)
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusNotFound, "photo_not_found", "person photo not found", nil)
		return
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- photo bytes are served only with an allow-listed image MIME type.
	_, _ = w.Write(data)
}

func (h *personHandler) list(w http.ResponseWriter, r *http.Request) {
	params := parseListParams(r)
	persons, total, err := h.svc.List(r.Context(), params)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list persons", nil)
		return
	}

	totalPages := (total + params.PageSize - 1) / params.PageSize
	writeJSON(w, http.StatusOK, listResponse{
		Data:       persons,
		Page:       params.Page,
		PageSize:   params.PageSize,
		Total:      total,
		TotalPages: totalPages,
	})
}

func (h *personHandler) listDeleted(w http.ResponseWriter, r *http.Request) {
	params := parseListParams(r)
	persons, total, err := h.svc.ListDeleted(r.Context(), params)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list deleted persons", nil)
		return
	}
	writeJSON(w, http.StatusOK, listResponse{
		Data: persons, Page: params.Page, PageSize: params.PageSize,
		Total: total, TotalPages: (total + params.PageSize - 1) / params.PageSize,
	})
}

func (h *personHandler) update(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}

	in, err := decodeUpdate(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		return
	}

	updated, validationErrs, err := h.svc.Update(r.Context(), id, in)
	if validationErrs.HasErrors() {
		writeError(w, http.StatusUnprocessableEntity, "validation_error", "request validation failed", validationErrs)
		return
	}
	if errors.Is(err, person.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "person not found", nil)
		return
	}
	var conflict *person.ConflictError
	if errors.As(err, &conflict) {
		writeError(w, http.StatusConflict, "conflict", "person changed since it was loaded", map[string]interface{}{
			"person": conflict.Current,
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update person", nil)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *personHandler) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}

	err := h.svc.Delete(r.Context(), id)
	if errors.Is(err, person.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "person not found", nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete person", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *personHandler) restore(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.svc.Restore(r.Context(), id); err != nil {
		if errors.Is(err, person.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "deleted person not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to restore person", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *personHandler) permanentDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.svc.HardDelete(r.Context(), id); err != nil {
		if errors.Is(err, person.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "deleted person not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to permanently delete person", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "id must be a valid UUID", nil)
		return uuid.Nil, false
	}
	return id, true
}

func parseListParams(r *http.Request) person.ListParams {
	q := r.URL.Query()

	page := 1
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}

	pageSize := defaultPageSize
	if v, err := strconv.Atoi(q.Get("page_size")); err == nil && v > 0 {
		pageSize = v
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	// Default sort: last name, first name ascending.
	sortField := "last_name"
	if s := q.Get("sort"); s != "" {
		sortField = s
	}
	sortDesc := false
	switch q.Get("order") {
	case "asc":
		sortDesc = false
	case "desc":
		sortDesc = true
	}

	var favorite *bool
	if v := q.Get("favorite"); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			favorite = &parsed
		}
	}

	return person.ListParams{
		Page:      page,
		PageSize:  pageSize,
		SortField: sortField,
		SortDesc:  sortDesc,
		Search:    q.Get("search"),
		FirstName: q.Get("first_name"),
		LastName:  q.Get("last_name"),
		Favorite:  favorite,
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

// decodeUpdate parses a PATCH body while tracking which fields were supplied so
// that omitted fields are left unchanged.
func decodeUpdate(w http.ResponseWriter, r *http.Request) (person.UpdateInput, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return person.UpdateInput{}, err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return person.UpdateInput{}, errors.New("request body must be a JSON object")
	}

	allowed := map[string]struct{}{
		"first_name": {}, "middle_names": {}, "last_name": {}, "suffix": {}, "display_name_override": {}, "annotation": {},
		"nickname": {}, "pronouns": {}, "birthdate": {},
		"emails": {}, "phone_numbers": {}, "addresses": {},
		"organization": {}, "notes": {}, "custom_fields": {}, "labels": {}, "is_favorite": {},
		"updated_at": {},
	}
	for key := range fields {
		if _, ok := allowed[key]; !ok {
			return person.UpdateInput{}, errors.New("unknown field: " + key)
		}
	}

	var in person.UpdateInput
	if raw, ok := fields["first_name"]; ok {
		if err := json.Unmarshal(raw, &in.FirstName); err != nil {
			return person.UpdateInput{}, errors.New("first_name must be a string")
		}
		in.FirstNameSet = true
	}
	if raw, ok := fields["last_name"]; ok {
		if err := json.Unmarshal(raw, &in.LastName); err != nil {
			return person.UpdateInput{}, errors.New("last_name must be a string")
		}
		in.LastNameSet = true
	}
	if raw, ok := fields["suffix"]; ok {
		if err := json.Unmarshal(raw, &in.Suffix); err != nil {
			return person.UpdateInput{}, errors.New("suffix must be a string")
		}
		in.SuffixSet = true
	}
	if raw, ok := fields["display_name_override"]; ok {
		if err := json.Unmarshal(raw, &in.DisplayNameOverride); err != nil {
			return person.UpdateInput{}, errors.New("display_name_override must be a string or null")
		}
		in.DisplayNameOverrideSet = true
	}
	if raw, ok := fields["annotation"]; ok {
		if err := json.Unmarshal(raw, &in.Annotation); err != nil {
			return person.UpdateInput{}, errors.New("annotation must be a string or null")
		}
		in.AnnotationSet = true
	}
	if raw, ok := fields["middle_names"]; ok {
		var names []string
		if err := json.Unmarshal(raw, &names); err != nil {
			return person.UpdateInput{}, errors.New("middle_names must be an array of strings")
		}
		in.MiddleNames = &names
		in.MiddleNamesSet = true
	}
	if raw, ok := fields["nickname"]; ok {
		if err := json.Unmarshal(raw, &in.Nickname); err != nil {
			return person.UpdateInput{}, errors.New("nickname must be a string")
		}
		in.NicknameSet = true
	}
	if raw, ok := fields["pronouns"]; ok {
		if err := json.Unmarshal(raw, &in.Pronouns); err != nil {
			return person.UpdateInput{}, errors.New("pronouns must be a string")
		}
		in.PronounsSet = true
	}
	if raw, ok := fields["birthdate"]; ok {
		if err := json.Unmarshal(raw, &in.Birthdate); err != nil {
			return person.UpdateInput{}, errors.New("birthdate must be a string")
		}
		in.BirthdateSet = true
	}
	if raw, ok := fields["phone_numbers"]; ok {
		var nums []contactsync.LabeledValue
		if err := json.Unmarshal(raw, &nums); err != nil {
			return person.UpdateInput{}, errors.New("phone_numbers must be an array of {label, value} objects")
		}
		in.PhoneNumbers = &nums
		in.PhoneNumbersSet = true
	}
	if raw, ok := fields["emails"]; ok {
		var emails []contactsync.LabeledValue
		if err := json.Unmarshal(raw, &emails); err != nil {
			return person.UpdateInput{}, errors.New("emails must be an array of {label, value} objects")
		}
		in.Emails = &emails
		in.EmailsSet = true
	}
	if raw, ok := fields["addresses"]; ok {
		var addresses []contactsync.Address
		if err := json.Unmarshal(raw, &addresses); err != nil {
			return person.UpdateInput{}, errors.New("addresses must be an array of address objects")
		}
		in.Addresses = &addresses
		in.AddressesSet = true
	}
	if raw, ok := fields["organization"]; ok {
		if string(raw) == "null" {
			in.Organization = nil
		} else {
			var org contactsync.Organization
			if err := json.Unmarshal(raw, &org); err != nil {
				return person.UpdateInput{}, errors.New("organization must be an object")
			}
			in.Organization = &org
		}
		in.OrganizationSet = true
	}
	if raw, ok := fields["notes"]; ok {
		if err := json.Unmarshal(raw, &in.Notes); err != nil {
			return person.UpdateInput{}, errors.New("notes must be a string")
		}
		in.NotesSet = true
	}
	if raw, ok := fields["custom_fields"]; ok {
		var cf map[string]any
		if err := json.Unmarshal(raw, &cf); err != nil {
			return person.UpdateInput{}, errors.New("custom_fields must be an object")
		}
		in.CustomFields = cf
		in.CustomFieldsSet = true
	}
	if raw, ok := fields["labels"]; ok {
		var labels []string
		if err := json.Unmarshal(raw, &labels); err != nil {
			return person.UpdateInput{}, errors.New("labels must be an array of strings")
		}
		in.Labels = &labels
		in.LabelsSet = true
	}
	if raw, ok := fields["is_favorite"]; ok {
		if err := json.Unmarshal(raw, &in.IsFavorite); err != nil {
			return person.UpdateInput{}, errors.New("is_favorite must be a boolean")
		}
		in.IsFavoriteSet = true
	}
	if raw, ok := fields["updated_at"]; ok {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return person.UpdateInput{}, errors.New("updated_at must be a timestamp string")
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return person.UpdateInput{}, errors.New("updated_at must be a valid RFC3339 timestamp")
		}
		parsed = parsed.UTC()
		in.ExpectedUpdatedAt = &parsed
		in.ExpectedUpdatedAtSet = true
	}
	return in, nil
}
