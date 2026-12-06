package handler

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"operations/services"
)

type Record struct {
	ID        uuid.UUID       `json:"id"`
	ModuleID  uuid.UUID       `json:"module_id"`
	OwnerID   *uuid.UUID      `json:"owner_id"`
	OwnerName *string         `json:"owner_name"`
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type recordRequest struct {
	Data           json.RawMessage `json:"data"`
	Status         string          `json:"status"`
	OwnerID        *uuid.UUID      `json:"owner_id"`
	IdempotencyKey string          `json:"idempotency_key"`
}

func decodeObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil || data == nil {
		return nil, services.BadRequest("data must be a JSON object")
	}
	return data, nil
}

func normalizeRecordData(fields []FieldDefinition, data map[string]any) (map[string]any, error) {
	known := map[string]FieldDefinition{}
	for _, f := range fields {
		known[f.Name] = f
	}
	for name := range data {
		if _, ok := known[name]; !ok {
			return nil, services.BadRequest("unknown field: " + name)
		}
	}
	out := map[string]any{}
	for _, f := range fields {
		value, present := data[f.Name]
		if value == nil {
			present = false
		}
		if !present {
			if f.Required {
				return nil, services.BadRequest(f.Label + " is required")
			}
			continue
		}
		switch f.Type {
		case "number":
			switch v := value.(type) {
			case json.Number:
				if _, err := v.Float64(); err != nil {
					return nil, services.BadRequest(f.Label + " must be a number")
				}
			case float64:
			default:
				return nil, services.BadRequest(f.Label + " must be a number")
			}
			out[f.Name] = value
		case "boolean":
			if _, ok := value.(bool); !ok {
				return nil, services.BadRequest(f.Label + " must be true or false")
			}
			out[f.Name] = value
		default:
			s, ok := value.(string)
			if !ok {
				return nil, services.BadRequest(f.Label + " must be text")
			}
			s = strings.TrimSpace(s)
			if s == "" {
				if f.Required {
					return nil, services.BadRequest(f.Label + " is required")
				}
				continue
			}
			if len(s) > 10000 {
				return nil, services.BadRequest(f.Label + " is too long")
			}
			switch f.Type {
			case "select":
				found := false
				for _, o := range f.Options {
					if s == o {
						found = true
						break
					}
				}
				if !found {
					return nil, services.BadRequest(f.Label + " has an invalid option")
				}
			case "date":
				if _, err := time.Parse("2006-01-02", s); err != nil {
					return nil, services.BadRequest(f.Label + " must be YYYY-MM-DD")
				}
			case "url":
				u, err := url.ParseRequestURI(s)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
					return nil, services.BadRequest(f.Label + " must be a valid HTTP(S) URL")
				}
			case "user":
				if _, err := uuid.Parse(s); err != nil {
					return nil, services.BadRequest(f.Label + " must be a user id")
				}
			}
			out[f.Name] = s
		}
	}
	return out, nil
}

func scanRecord(rows services.Rows) (Record, error) {
	var x Record
	err := rows.Scan(&x.ID, &x.ModuleID, &x.OwnerID, &x.OwnerName, &x.Status, &x.Data, &x.CreatedAt, &x.UpdatedAt)
	return x, err
}

const recordSelect = `SELECT cr.id,cr.module_id,cr.owner_id,u.name,cr.status,cr.data,cr.created_at,cr.updated_at
    FROM custom_records cr LEFT JOIN users u ON u.id=cr.owner_id `

func (h *Handler) fetchRecords(ctx context.Context, p services.Principal, m Module, q, status string, page services.Page) ([]Record, error) {
	args := []any{p.OrgID, m.ID, ownScope(p), p.UserID}
	filter := " WHERE org_in_subtree(cr.org_id,$1) AND cr.module_id=$2 AND (NOT $3 OR cr.owner_id=$4)"
	if status != "" {
		args = append(args, status)
		filter += fmt.Sprintf(" AND cr.status=$%d", len(args))
	}
	if q != "" {
		args = append(args, "%"+strings.ToLower(q)+"%")
		filter += fmt.Sprintf(" AND (lower(cr.data::text) LIKE $%d OR lower(cr.status) LIKE $%d)", len(args), len(args))
	}
	args = append(args, page.Limit, page.Offset)
	filter += fmt.Sprintf(" ORDER BY cr.created_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	rows, err := h.DB.Query(ctx, recordSelect+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	for rows.Next() {
		x, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

func (h *Handler) ListRecords(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	m, _, err := h.moduleBySlug(r, r.PathValue("slug"))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	out, err := h.fetchRecords(r.Context(), p, m, r.URL.Query().Get("q"), r.URL.Query().Get("status"), services.ParsePage(r))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "module": m})
}

func (h *Handler) GetRecord(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid record id"))
		return
	}
	rows, err := h.DB.Query(r.Context(), recordSelect+`WHERE cr.id=$1 AND org_in_subtree(cr.org_id,$2) AND (NOT $3 OR cr.owner_id=$4)`, id, p.OrgID, ownScope(p), p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	if !rows.Next() {
		services.Error(w, r, services.NotFound("record not found"))
		return
	}
	x, err := scanRecord(rows)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": x})
}

func (h *Handler) CreateRecord(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	m, fields, err := h.moduleBySlug(r, r.PathValue("slug"))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !m.IsActive {
		services.Error(w, r, services.Conflict("module is inactive"))
		return
	}
	var req recordRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	data, err := decodeObject(req.Data)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	clean, err := normalizeRecordData(fields, data)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	payload, _ := json.Marshal(clean)
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}
	if len(status) > 60 {
		services.Error(w, r, services.BadRequest("status is too long"))
		return
	}
	owner := p.UserID
	if req.OwnerID != nil && !ownScope(p) {
		owner = *req.OwnerID
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key != "" {
		var existing uuid.UUID
		err := h.DB.QueryRow(r.Context(), `SELECT id FROM custom_records WHERE org_id=$1 AND idempotency_key=$2`, p.OrgID, key).Scan(&existing)
		if err == nil {
			services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": existing, "duplicate": true}})
			return
		}
	}
	var id uuid.UUID
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		if err := q.QueryRow(r.Context(), `INSERT INTO custom_records(org_id,module_id,owner_id,status,data,idempotency_key,created_by,updated_by)
            VALUES($1,$2,$3,$4,$5,NULLIF($6,''),$7,$7) RETURNING id`, p.OrgID, m.ID, owner, status, string(payload), key, p.UserID).Scan(&id); err != nil {
			return err
		}
		var err error
		status, err = h.runAutomation(r.Context(), q, p, m, id, "create", clean, status)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id, "status": status, "duplicate": false}})
}

func (h *Handler) UpdateRecord(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid record id"))
		return
	}
	var req recordRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var moduleID uuid.UUID
	var oldRaw json.RawMessage
	var oldStatus string
	err = h.DB.QueryRow(r.Context(), `SELECT module_id,data,status FROM custom_records WHERE id=$1 AND org_in_subtree(org_id,$2) AND (NOT $3 OR owner_id=$4)`, id, p.OrgID, ownScope(p), p.UserID).Scan(&moduleID, &oldRaw, &oldStatus)
	if err != nil {
		services.Error(w, r, services.NotFound("record not found"))
		return
	}
	var m Module
	var fieldsRaw json.RawMessage
	err = h.DB.QueryRow(r.Context(), `SELECT id,slug,singular_label,plural_label,icon,description,fields,is_active,0,created_at,updated_at FROM custom_modules WHERE id=$1`, moduleID).Scan(&m.ID, &m.Slug, &m.SingularLabel, &m.PluralLabel, &m.Icon, &m.Description, &fieldsRaw, &m.IsActive, &m.RecordCount, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	m.Fields = fieldsRaw
	var fields []FieldDefinition
	_ = json.Unmarshal(fieldsRaw, &fields)
	existing, _ := decodeObject(oldRaw)
	incoming, err := decodeObject(req.Data)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	for k, v := range incoming {
		existing[k] = v
	}
	clean, err := normalizeRecordData(fields, existing)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	payload, _ := json.Marshal(clean)
	status := oldStatus
	if strings.TrimSpace(req.Status) != "" {
		status = strings.TrimSpace(req.Status)
	}
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		ownerSQL := ""
		args := []any{id, string(payload), status, p.UserID}
		if req.OwnerID != nil && !ownScope(p) {
			ownerSQL = ",owner_id=$5"
			args = append(args, *req.OwnerID)
		}
		if _, err := q.Exec(r.Context(), `UPDATE custom_records SET data=$2,status=$3,updated_by=$4,updated_at=now()`+ownerSQL+` WHERE id=$1`, args...); err != nil {
			return err
		}
		var err error
		status, err = h.runAutomation(r.Context(), q, p, m, id, "update", clean, status)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": id, "status": status}})
}

func (h *Handler) DeleteRecord(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid record id"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `DELETE FROM custom_records WHERE id=$1 AND org_in_subtree(org_id,$2) AND (NOT $3 OR owner_id=$4)`, id, p.OrgID, ownScope(p), p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("record not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (h *Handler) ExportRecords(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	m, fields, err := h.moduleBySlug(r, r.PathValue("slug"))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	records, err := h.fetchRecords(r.Context(), p, m, r.URL.Query().Get("q"), r.URL.Query().Get("status"), services.Page{Limit: 200, Offset: 0})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-records.csv"`, m.Slug))
	cw := csv.NewWriter(w)
	headers := []string{"Record ID", "Status", "Owner", "Created"}
	for _, f := range fields {
		headers = append(headers, f.Label)
	}
	_ = cw.Write(headers)
	for _, rec := range records {
		var data map[string]any
		_ = json.Unmarshal(rec.Data, &data)
		owner := ""
		if rec.OwnerName != nil {
			owner = *rec.OwnerName
		}
		row := []string{rec.ID.String(), rec.Status, owner, rec.CreatedAt.Format(time.RFC3339)}
		for _, f := range fields {
			v := ""
			if data[f.Name] != nil {
				v = fmt.Sprint(data[f.Name])
			}
			row = append(row, v)
		}
		_ = cw.Write(row)
	}
	cw.Flush()
}

func queryInt(r *http.Request, name string, def int) int {
	v, _ := strconv.Atoi(r.URL.Query().Get(name))
	if v <= 0 {
		return def
	}
	return v
}
