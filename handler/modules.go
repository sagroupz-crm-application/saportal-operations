package handler

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"operations/services"
)

type FieldDefinition struct {
	Name      string   `json:"name"`
	Label     string   `json:"label"`
	Type      string   `json:"type"`
	Required  bool     `json:"required"`
	Options   []string `json:"options,omitempty"`
	SortOrder int      `json:"sort_order"`
}

type Module struct {
	ID            uuid.UUID       `json:"id"`
	Slug          string          `json:"slug"`
	SingularLabel string          `json:"singular_label"`
	PluralLabel   string          `json:"plural_label"`
	Icon          string          `json:"icon"`
	Description   string          `json:"description"`
	Fields        json.RawMessage `json:"fields"`
	IsActive      bool            `json:"is_active"`
	RecordCount   int             `json:"record_count"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,62}$`)
var fieldNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

func validateFields(fields []FieldDefinition) ([]FieldDefinition, error) {
	if len(fields) == 0 || len(fields) > 100 {
		return nil, services.BadRequest("a module must have between 1 and 100 fields")
	}
	seen := map[string]bool{}
	for i := range fields {
		f := &fields[i]
		f.Name = strings.TrimSpace(f.Name)
		f.Label = strings.TrimSpace(f.Label)
		if !fieldNamePattern.MatchString(f.Name) || seen[f.Name] {
			return nil, services.BadRequest("field names must be unique snake_case identifiers")
		}
		seen[f.Name] = true
		if f.Label == "" {
			return nil, services.BadRequest("every field needs a label")
		}
		if !validStatus(f.Type, "text", "textarea", "number", "date", "select", "boolean", "url", "user") {
			return nil, services.BadRequest("unsupported field type: " + f.Type)
		}
		if f.Type == "select" {
			clean := []string{}
			opts := map[string]bool{}
			for _, o := range f.Options {
				o = strings.TrimSpace(o)
				if o != "" && !opts[o] {
					clean = append(clean, o)
					opts[o] = true
				}
			}
			if len(clean) == 0 {
				return nil, services.BadRequest("select field " + f.Name + " needs options")
			}
			f.Options = clean
		} else {
			f.Options = nil
		}
	}
	sort.SliceStable(fields, func(i, j int) bool { return fields[i].SortOrder < fields[j].SortOrder })
	return fields, nil
}

func (h *Handler) ListModules(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	rows, err := h.DB.Query(r.Context(), `
        SELECT m.id,m.slug,m.singular_label,m.plural_label,m.icon,m.description,m.fields,
               m.is_active,(SELECT count(*) FROM custom_records cr WHERE cr.module_id=m.id),m.created_at,m.updated_at
        FROM custom_modules m WHERE org_in_subtree(m.org_id,$1)
        ORDER BY m.plural_label`, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []Module{}
	for rows.Next() {
		var m Module
		if err := rows.Scan(&m.ID, &m.Slug, &m.SingularLabel, &m.PluralLabel, &m.Icon, &m.Description, &m.Fields,
			&m.IsActive, &m.RecordCount, &m.CreatedAt, &m.UpdatedAt); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, m)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

type moduleRequest struct {
	Slug          string          `json:"slug"`
	SingularLabel string          `json:"singular_label"`
	PluralLabel   string          `json:"plural_label"`
	Icon          string          `json:"icon"`
	Description   string          `json:"description"`
	Fields        json.RawMessage `json:"fields"`
	IsActive      *bool           `json:"is_active"`
}

func parseModuleFields(raw json.RawMessage) ([]FieldDefinition, string, error) {
	var fields []FieldDefinition
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, "", services.BadRequest("fields must be an array")
	}
	clean, err := validateFields(fields)
	if err != nil {
		return nil, "", err
	}
	b, _ := json.Marshal(clean)
	return clean, string(b), nil
}

func (h *Handler) CreateModule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var req moduleRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Slug = strings.TrimSpace(req.Slug)
	req.SingularLabel = strings.TrimSpace(req.SingularLabel)
	req.PluralLabel = strings.TrimSpace(req.PluralLabel)
	if !slugPattern.MatchString(req.Slug) || req.SingularLabel == "" || req.PluralLabel == "" {
		services.Error(w, r, services.BadRequest("slug and singular/plural labels are required"))
		return
	}
	_, fields, err := parseModuleFields(req.Fields)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Icon == "" {
		req.Icon = "layers"
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `
        INSERT INTO custom_modules(org_id,slug,singular_label,plural_label,icon,description,fields,created_by)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
		p.OrgID, req.Slug, req.SingularLabel, req.PluralLabel, req.Icon, strings.TrimSpace(req.Description), fields, p.UserID).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id, "slug": req.Slug}})
}

func (h *Handler) UpdateModule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid module id"))
		return
	}
	var req moduleRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var slug, singular, plural, icon, description *string
	if req.Slug != "" {
		req.Slug = strings.TrimSpace(req.Slug)
		if !slugPattern.MatchString(req.Slug) {
			services.Error(w, r, services.BadRequest("invalid slug"))
			return
		}
		slug = &req.Slug
	}
	if req.SingularLabel != "" {
		singular = &req.SingularLabel
	}
	if req.PluralLabel != "" {
		plural = &req.PluralLabel
	}
	if req.Icon != "" {
		icon = &req.Icon
	}
	if req.Description != "" {
		description = &req.Description
	}
	var fieldParam any
	if req.Fields != nil {
		_, s, e := parseModuleFields(req.Fields)
		if e != nil {
			services.Error(w, r, e)
			return
		}
		fieldParam = s
	}
	tag, err := h.DB.Exec(r.Context(), `
        UPDATE custom_modules SET slug=COALESCE($3,slug),singular_label=COALESCE($4,singular_label),
          plural_label=COALESCE($5,plural_label),icon=COALESCE($6,icon),description=COALESCE($7,description),
          fields=COALESCE($8::jsonb,fields),is_active=COALESCE($9,is_active),updated_at=now()
        WHERE id=$1 AND org_in_subtree(org_id,$2)`,
		id, p.OrgID, slug, singular, plural, icon, description, fieldParam, req.IsActive)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("module not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) DeleteModule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid module id"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `DELETE FROM custom_modules WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("module not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (h *Handler) moduleBySlug(r *http.Request, slug string) (Module, []FieldDefinition, error) {
	p := principal(r)
	var m Module
	err := h.DB.QueryRow(r.Context(), `
        SELECT id,slug,singular_label,plural_label,icon,description,fields,is_active,0,created_at,updated_at
        FROM custom_modules WHERE slug=$1 AND org_in_subtree(org_id,$2)`, slug, p.OrgID).
		Scan(&m.ID, &m.Slug, &m.SingularLabel, &m.PluralLabel, &m.Icon, &m.Description, &m.Fields, &m.IsActive, &m.RecordCount, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return m, nil, services.NotFound("module not found")
	}
	var fields []FieldDefinition
	if err := json.Unmarshal(m.Fields, &fields); err != nil {
		return m, nil, err
	}
	return m, fields, nil
}
