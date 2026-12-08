// Package handler — tickets.go: employee ticket & request system with the
// configurable multi-level approval engine. Request types (Administration)
// define the form fields and the approval chain per request; each chain step
// resolves to a concrete approver (the requester's manager, a base role, or
// a named user) with its own SLA hours. The escalation worker
// (services/ticket_worker.go) forwards requests whose approver has not acted
// within the SLA and notifies the next level.
package handler

import (
	"context"
	"errors"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"operations/services"
)

// ---- request type configuration (admin) -----------------------------------

type chainStep struct {
	Name     string    `json:"name"`
	SLAHours int       `json:"sla_hours"`
	Manager  bool      `json:"manager"`
	Role     string    `json:"role"`
	UserID   uuid.UUID `json:"user_id"`
}

type formField struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // text | number | date | select
	Options  []string `json:"options"`
	Required bool     `json:"required"`
}

// ListRequestTypes returns active request types; ?all=1 (admin) includes
// inactive ones with their full configuration.
func (h *Handler) ListRequestTypes(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	includeInactive := r.URL.Query().Get("all") == "1" && (p.Role == services.RoleSuperAdmin || p.Role == services.RoleHRAdmin)
	rows, err := h.DB.Query(r.Context(), `
		SELECT id, key, name, department, description, form_schema, chain, is_active
		FROM request_types
		WHERE workspace_id = client_workspace_id($1) AND ($2 OR is_active)
		ORDER BY name`, p.OrgID, includeInactive)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var key, name, department, description string
		var schema, chain json.RawMessage
		var active bool
		if err := rows.Scan(&id, &key, &name, &department, &description, &schema, &chain, &active); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{
			"id": id, "key": key, "name": name, "department": department,
			"description": description, "form_schema": schema, "chain": chain, "is_active": active,
		})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

type upsertRequestTypeRequest struct {
	Key         string          `json:"key"`
	Name        string          `json:"name"`
	Department  string          `json:"department"`
	Description string          `json:"description"`
	FormSchema  json.RawMessage `json:"form_schema"`
	Chain       json.RawMessage `json:"chain"`
	IsActive    *bool           `json:"is_active"`
}

func validateChain(raw json.RawMessage) ([]chainStep, error) {
	var steps []chainStep
	if len(raw) == 0 {
		return nil, fmt.Errorf("approval chain is required")
	}
	if err := json.Unmarshal(raw, &steps); err != nil {
		return nil, fmt.Errorf("invalid approval chain: %v", err)
	}
	if len(steps) == 0 || len(steps) > 6 {
		return nil, fmt.Errorf("chain must have 1–6 steps")
	}
	for i, s := range steps {
		if strings.TrimSpace(s.Name) == "" {
			return nil, fmt.Errorf("step %d needs a name", i+1)
		}
		if s.SLAHours < 1 {
			s.SLAHours = 3
			steps[i].SLAHours = 3
		}
		if s.SLAHours > 24*30 {
			return nil, fmt.Errorf("step %d SLA must be under 720 hours", i+1)
		}
		if s.UserID == uuid.Nil && !s.Manager && s.Role == "" {
			return nil, fmt.Errorf("step %d must name an approver (manager, role or user)", i+1)
		}
	}
	return steps, nil
}

func validateFormSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`[]`), nil
	}
	var fields []formField
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("invalid form schema: %v", err)
	}
	seen := map[string]bool{}
	for i, f := range fields {
		if f.Key == "" || f.Label == "" {
			return nil, fmt.Errorf("form field %d needs a key and label", i+1)
		}
		if seen[f.Key] {
			return nil, fmt.Errorf("duplicate form field key %q", f.Key)
		}
		seen[f.Key] = true
		switch f.Type {
		case "", "text":
		case "number", "date":
		case "select":
			if len(f.Options) == 0 {
				return nil, fmt.Errorf("select field %q needs options", f.Key)
			}
		default:
			return nil, fmt.Errorf("form field %q has unsupported type %q", f.Key, f.Type)
		}
	}
	return raw, nil
}

// CreateRequestType adds a configurable request category.
func (h *Handler) CreateRequestType(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req upsertRequestTypeRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	key := strings.ToLower(strings.TrimSpace(req.Key))
	key = strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			return c
		}
		return '_'
	}, key)
	if key == "" || strings.TrimSpace(req.Name) == "" {
		services.Error(w, r, services.BadRequest("key and name are required"))
		return
	}
	steps, err := validateChain(req.Chain)
	if err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	chainJSON, _ := json.Marshal(steps)
	schema, err := validateFormSchema(req.FormSchema)
	if err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `
		INSERT INTO request_types (workspace_id, org_id, key, name, department, description, form_schema, chain)
		VALUES (client_workspace_id($1), $1, $2, $3, $4, $5, $6::jsonb, $7::jsonb)
		RETURNING id`,
		p.OrgID, key, strings.TrimSpace(req.Name), strings.TrimSpace(req.Department),
		strings.TrimSpace(req.Description), string(schema), string(chainJSON)).Scan(&id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			services.Error(w, r, services.Conflict("a request type with this key already exists"))
			return
		}
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id}})
}

// UpdateRequestType edits or (de)activates a request category.
func (h *Handler) UpdateRequestType(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var req upsertRequestTypeRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var chainJSON json.RawMessage
	if len(req.Chain) > 0 {
		steps, err := validateChain(req.Chain)
		if err != nil {
			services.Error(w, r, services.BadRequest(err.Error()))
			return
		}
		chainJSON, _ = json.Marshal(steps)
	}
	var schema json.RawMessage
	if len(req.FormSchema) > 0 {
		var err error
		schema, err = validateFormSchema(req.FormSchema)
		if err != nil {
			services.Error(w, r, services.BadRequest(err.Error()))
			return
		}
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE request_types SET
		  name = COALESCE(NULLIF($2,''), name),
		  department = COALESCE(NULLIF($3,''), department),
		  description = COALESCE($4, description),
		  form_schema = COALESCE($5::jsonb, form_schema),
		  chain = COALESCE($6::jsonb, chain),
		  is_active = COALESCE($7, is_active),
		  updated_at = now()
		WHERE id = $1 AND workspace_id = client_workspace_id($8)`,
		id, strings.TrimSpace(req.Name), strings.TrimSpace(req.Department),
		nullableTrim(req.Description), nullableRaw(schema), nullableRaw(chainJSON), req.IsActive, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("request type not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true})
}

// ---- tickets ---------------------------------------------------------------

type ticketRow struct {
	ID             uuid.UUID       `json:"id"`
	RequestTypeID  uuid.UUID       `json:"request_type_id"`
	RequestTypeKey string          `json:"request_type_key"`
	RequestType    string          `json:"request_type_name"`
	Department     string          `json:"department"`
	RequesterID    uuid.UUID       `json:"requester_id"`
	Requester      string          `json:"requester_name"`
	Subject        string          `json:"subject"`
	Description    string          `json:"description"`
	Payload        json.RawMessage `json:"payload"`
	Status         string          `json:"status"`
	CurrentLevel   int             `json:"current_level"`
	Chain          json.RawMessage `json:"chain"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

const ticketSelect = `
	SELECT t.id, t.request_type_id, rt.key, rt.name, rt.department,
	       t.requester_id, ru.name, t.subject, t.description, t.payload,
	       t.status::text, t.current_level, rt.chain, t.created_at, t.updated_at
	FROM tickets t
	JOIN request_types rt ON rt.id = t.request_type_id
	JOIN users ru ON ru.id = t.requester_id`

// scanner abstracts *pgx Row and Rows so one scan helper serves both.
type scanner interface {
	Scan(dest ...any) error
}

func scanTicket(s scanner) (ticketRow, error) {
	var t ticketRow
	err := s.Scan(&t.ID, &t.RequestTypeID, &t.RequestTypeKey, &t.RequestType, &t.Department,
		&t.RequesterID, &t.Requester, &t.Subject, &t.Description, &t.Payload,
		&t.Status, &t.CurrentLevel, &t.Chain, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

// ListTickets supports three views:
//   ?mine=1            — the caller's own requests (default)
//   ?approvals=mine    — requests waiting on the caller's approval
//   ?all=1 (manager+)  — every request in the workspace
func (h *Handler) ListTickets(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	status := r.URL.Query().Get("status")

	var sql string
	var args []any
	switch {
	case r.URL.Query().Get("approvals") == "mine":
		sql = ticketSelect + `
			JOIN ticket_approvals ta ON ta.ticket_id = t.id AND ta.status = 'pending' AND ta.approver_id = $2
			WHERE t.workspace_id = client_workspace_id($1)
			  AND ($3::text = '' OR t.status::text = $3)
			ORDER BY ta.due_at NULLS LAST, t.created_at DESC LIMIT $4 OFFSET $5`
		args = []any{p.OrgID, p.UserID, status, pg.Limit, pg.Offset}
	case r.URL.Query().Get("all") == "1" && (p.Role == services.RoleSuperAdmin || p.Role == services.RoleHRAdmin || p.Role == services.RoleMD || p.Role == services.RoleManager):
		sql = ticketSelect + `
			WHERE t.workspace_id = client_workspace_id($1)
			  AND ($2::text = '' OR t.status::text = $2)
			ORDER BY t.created_at DESC LIMIT $3 OFFSET $4`
		args = []any{p.OrgID, status, pg.Limit, pg.Offset}
	default:
		sql = ticketSelect + `
			WHERE t.workspace_id = client_workspace_id($1) AND t.requester_id = $2
			  AND ($3::text = '' OR t.status::text = $3)
			ORDER BY t.created_at DESC LIMIT $4 OFFSET $5`
		args = []any{p.OrgID, p.UserID, status, pg.Limit, pg.Offset}
	}

	rows, err := h.DB.Query(r.Context(), sql, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []ticketRow{}
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, t)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// resolveApproverCtx finds the concrete approver for a chain step. Priority:
// named user → requester's manager → first active user holding the role
// (same internal division first, then anywhere in the workspace).
func (h *Handler) resolveApproverCtx(ctx context.Context, step chainStep, requesterID, orgID uuid.UUID) (uuid.UUID, error) {
	if step.UserID != uuid.Nil {
		var name string
		err := h.DB.QueryRow(ctx, `SELECT name FROM users
			WHERE id = $1 AND is_active AND workspace_id = client_workspace_id($2)`, step.UserID, orgID).Scan(&name)
		if err != nil {
			return uuid.Nil, fmt.Errorf("named approver is not an active user in this workspace")
		}
		return step.UserID, nil
	}
	if step.Manager {
		var managerID *uuid.UUID
		err := h.DB.QueryRow(ctx, `SELECT m.id FROM users u
			JOIN users m ON m.id = u.manager_id AND m.is_active
			WHERE u.id = $1`, requesterID).Scan(&managerID)
		if err == nil && managerID != nil {
			return *managerID, nil
		}
		// Requester has no active manager: fall back to any manager in the division.
		err = h.DB.QueryRow(ctx, `SELECT u.id FROM users u
			WHERE u.is_active AND u.role::text = 'manager' AND u.workspace_id = client_workspace_id($1)
			ORDER BY (u.org_id = $1) DESC LIMIT 1`, orgID).Scan(&managerID)
		if err == nil && managerID != nil {
			return *managerID, nil
		}
		return uuid.Nil, fmt.Errorf("no active manager is available to approve this step — ask HR to set reporting managers")
	}
	if step.Role != "" {
		var id uuid.UUID
		err := h.DB.QueryRow(ctx, `SELECT u.id FROM users u
			WHERE u.is_active AND u.role::text = $2 AND u.workspace_id = client_workspace_id($1)
			ORDER BY (u.org_id = $1) DESC LIMIT 1`, orgID, step.Role).Scan(&id)
		if err != nil {
			return uuid.Nil, fmt.Errorf("no active user holds the role %q — ask HR to assign it", step.Role)
		}
		return id, nil
	}
	return uuid.Nil, fmt.Errorf("chain step %q has no approver configured", step.Name)
}

// resolveApprover is the request-scoped wrapper used by HTTP handlers.
func (h *Handler) resolveApprover(r *http.Request, step chainStep, requesterID, orgID uuid.UUID) (uuid.UUID, error) {
	return h.resolveApproverCtx(r.Context(), step, requesterID, orgID)
}

// createApproval inserts the pending approval row for one chain level and
// notifies the approver. It is also used by the escalation worker.
func (h *Handler) createApproval(ctx context.Context, ticketID uuid.UUID, level int, step chainStep, orgID uuid.UUID) error {
	var requesterID uuid.UUID
	if err := h.DB.QueryRow(ctx, `SELECT requester_id FROM tickets WHERE id = $1`, ticketID).Scan(&requesterID); err != nil {
		return err
	}
	approverID, err := h.resolveApproverCtx(ctx, step, requesterID, orgID)
	if err != nil {
		return err
	}
	due := time.Now().Add(time.Duration(step.SLAHours) * time.Hour)
	_, err = h.DB.Exec(ctx, `
		INSERT INTO ticket_approvals (ticket_id, level, step_name, approver_id, due_at)
		VALUES ($1, $2, $3, $4, $5)`, ticketID, level, step.Name, approverID, due)
	if err != nil {
		return err
	}
	h.notifyTicketApprover(ctx, ticketID, approverID, level, step.Name)
	return nil
}

type createTicketRequest struct {
	RequestTypeID uuid.UUID       `json:"request_type_id"`
	Subject       string          `json:"subject"`
	Description   string          `json:"description"`
	Payload       json.RawMessage `json:"payload"`
}

// CreateTicket raises a request and starts the approval chain at level 1.
func (h *Handler) CreateTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req createTicketRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if strings.TrimSpace(req.Subject) == "" {
		services.Error(w, r, services.BadRequest("subject is required"))
		return
	}
	var steps []chainStep
	var formSchema json.RawMessage
	var ticketOrg uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		SELECT chain, form_schema,
		       (SELECT org_id FROM users WHERE id = $2)
		FROM request_types
		WHERE id = $1 AND is_active AND workspace_id = client_workspace_id($3)`,
		req.RequestTypeID, p.UserID, p.OrgID).Scan(&steps, &formSchema, &ticketOrg)
	if err != nil {
		services.Error(w, r, services.NotFound("request type not found"))
		return
	}
	if len(steps) == 0 {
		services.Error(w, r, services.BadRequest("this request type has no approval chain configured"))
		return
	}
	payload := string(req.Payload)
	if payload == "" {
		payload = "{}"
	}
	if !json.Valid([]byte(payload)) {
		services.Error(w, r, services.BadRequest("invalid payload"))
		return
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `
		INSERT INTO tickets (workspace_id, org_id, request_type_id, requester_id, subject, description, payload)
		VALUES (client_workspace_id($1), $2, $3, $4, $5, $6, $7)
		RETURNING id`,
		p.OrgID, ticketOrg, req.RequestTypeID, p.UserID,
		strings.TrimSpace(req.Subject), strings.TrimSpace(req.Description), payload).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if err := h.createApproval(r.Context(), id, 1, steps[0], p.OrgID); err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id}})
}

type approvalRow struct {
	ID          uuid.UUID  `json:"id"`
	Level       int        `json:"level"`
	StepName    string     `json:"step_name"`
	ApproverID  *uuid.UUID `json:"approver_id"`
	Approver    *string    `json:"approver_name"`
	Status      string     `json:"status"`
	DueAt       *time.Time `json:"due_at"`
	ActedAt     *time.Time `json:"acted_at"`
	Comment     string     `json:"comment"`
}

// GetTicket returns one ticket with its full approval trail.
func (h *Handler) GetTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	row := h.DB.QueryRow(r.Context(), ticketSelect+`
		WHERE t.id = $1 AND t.workspace_id = client_workspace_id($2)`, id, p.OrgID)
	t, err := scanTicket(row)
	if err != nil {
		services.Error(w, r, services.NotFound("ticket not found"))
		return
	}
	rows, err := h.DB.Query(r.Context(), `
		SELECT a.id, a.level, a.step_name, a.approver_id, u.name, a.status::text, a.due_at, a.acted_at, a.comment
		FROM ticket_approvals a
		LEFT JOIN users u ON u.id = a.approver_id
		WHERE a.ticket_id = $1 ORDER BY a.level`, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	approvals := []approvalRow{}
	for rows.Next() {
		var a approvalRow
		if err := rows.Scan(&a.ID, &a.Level, &a.StepName, &a.ApproverID, &a.Approver,
			&a.Status, &a.DueAt, &a.ActedAt, &a.Comment); err != nil {
			services.Error(w, r, err)
			return
		}
		approvals = append(approvals, a)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": t, "approvals": approvals})
}

type decisionRequest struct {
	Decision string `json:"decision"` // approve | reject
	Comment  string `json:"comment"`
}

// DecideTicket lets the pending approver approve or reject. Approval at the
// final level marks the ticket approved; earlier levels start the next one.
func (h *Handler) DecideTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var req decisionRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Decision != "approve" && req.Decision != "reject" {
		services.Error(w, r, services.BadRequest("decision must be approve or reject"))
		return
	}

	var ticketStatus, ticketOrgID string
	var currentLevel int
	var steps []chainStep
	err := h.DB.QueryRow(r.Context(), `
		SELECT t.status::text, t.org_id::text, t.current_level, rt.chain
		FROM tickets t JOIN request_types rt ON rt.id = t.request_type_id
		WHERE t.id = $1 AND t.workspace_id = client_workspace_id($2)`, id, p.OrgID).
		Scan(&ticketStatus, &ticketOrgID, &currentLevel, &steps)
	if err != nil || ticketStatus != "submitted" {
		services.Error(w, r, services.NotFound("ticket not found or already decided"))
		return
	}

	// Load the pending approval at the current level and check authority.
	var approvalID uuid.UUID
	var approverID uuid.UUID
	var level int
	err = h.DB.QueryRow(r.Context(), `
		SELECT id, approver_id, level FROM ticket_approvals
		WHERE ticket_id = $1 AND level = $2 AND status = 'pending'`,
		id, currentLevel).Scan(&approvalID, &approverID, &level)
	if err != nil {
		services.Error(w, r, services.NotFound("no pending approval for this ticket"))
		return
	}
	if approverID != p.UserID && p.Role != services.RoleSuperAdmin {
		services.Error(w, r, services.Forbidden("only the assigned approver can decide this request"))
		return
	}

	orgID, _ := uuid.Parse(ticketOrgID)
	ticketID, err := uuid.Parse(id)
	if err != nil {
		services.Error(w, r, services.NotFound("ticket not found"))
		return
	}
	decision := map[string]string{"approve": "approved", "reject": "rejected"}[req.Decision]
	if _, err := h.DB.Exec(r.Context(), `
		UPDATE ticket_approvals SET status = $2, acted_at = now(), comment = $3 WHERE id = $1 AND status = 'pending'`,
		approvalID, decision, req.Comment); err != nil {
		services.Error(w, r, err)
		return
	}

	if req.Decision == "reject" {
		_, _ = h.DB.Exec(r.Context(), `UPDATE tickets SET status = 'rejected', updated_at = now() WHERE id = $1`, ticketID)
		h.notifyTicketRequester(r.Context(), ticketID, "rejected", req.Comment)
		services.JSON(w, http.StatusOK, map[string]any{"updated": true, "status": "rejected"})
		return
	}

	if currentLevel < len(steps) {
		if err := h.createApproval(r.Context(), ticketID, currentLevel+1, steps[currentLevel], orgID); err != nil {
			services.Error(w, r, services.BadRequest(err.Error()))
			return
		}
		if _, err := h.DB.Exec(r.Context(), `UPDATE tickets SET current_level = current_level + 1, updated_at = now() WHERE id = $1`, ticketID); err != nil {
			services.Error(w, r, err)
			return
		}
		services.JSON(w, http.StatusOK, map[string]any{"updated": true, "status": "submitted", "current_level": currentLevel + 1})
		return
	}

	_, _ = h.DB.Exec(r.Context(), `UPDATE tickets SET status = 'approved', updated_at = now() WHERE id = $1`, ticketID)
	h.notifyTicketRequester(r.Context(), ticketID, "approved", req.Comment)
	services.JSON(w, http.StatusOK, map[string]any{"updated": true, "status": "approved"})
}

// CancelTicket lets the requester withdraw a request that is still submitted.
func (h *Handler) CancelTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE tickets SET status = 'cancelled', updated_at = now()
		WHERE id = $1 AND requester_id = $2 AND status = 'submitted'
		  AND workspace_id = client_workspace_id($3)`, id, p.UserID, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("ticket not found or no longer cancellable"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true, "status": "cancelled"})
}

// CloseTicket lets the requester close an approved request once fulfilled.
func (h *Handler) CloseTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE tickets SET status = 'closed', updated_at = now()
		WHERE id = $1 AND requester_id = $2 AND status = 'approved'
		  AND workspace_id = client_workspace_id($3)`, id, p.UserID, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("ticket not found or not approved yet"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true, "status": "closed"})
}

// ---- notifications ---------------------------------------------------------

func (h *Handler) notifyTicketApprover(ctx context.Context, ticketID, approverID uuid.UUID, level int, stepName string) {
	_, _ = h.DB.Exec(ctx, `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT t.org_id, $2, 'approval',
		       'Approval needed: ' || t.subject,
		       'Level ' || $3 || ' (' || $4 || ') is waiting on you. Please approve or reject within the SLA.',
		       '/requests'
		FROM tickets t WHERE t.id = $1`, ticketID, approverID, level, stepName)
	_, _ = h.DB.Exec(ctx, `UPDATE ticket_approvals SET notified_at = now()
		WHERE ticket_id = $1 AND level = $2 AND status = 'pending'`, ticketID, level)
}

func (h *Handler) notifyTicketRequester(ctx context.Context, ticketID uuid.UUID, outcome, comment string) {
	_, _ = h.DB.Exec(ctx, `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT t.org_id, t.requester_id, 'approval',
		       'Your request was ' || $2 || ': ' || t.subject,
		       $3, '/requests'
		FROM tickets t WHERE t.id = $1`, ticketID, outcome, strings.TrimSpace(comment))
}

// ---- small helpers ---------------------------------------------------------

func nullableTrim(s string) *string {
	v := strings.TrimSpace(s)
	if v == "" {
		return nil
	}
	return &v
}

func nullableRaw(b json.RawMessage) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}
