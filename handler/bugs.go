// Bug reporting & tracking endpoints (Report & Bug menu).
package handler

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"operations/services"
)

var bugSeverities = map[string]bool{"low": true, "medium": true, "high": true, "critical": true}
var bugStatuses = map[string]bool{"open": true, "in_progress": true, "resolved": true, "closed": true}

type bugRow struct {
	ID             uuid.UUID  `json:"id"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	Module         string     `json:"module"`
	Severity       string     `json:"severity"`
	Status         string     `json:"status"`
	PageURL        string     `json:"page_url"`
	ReporterID     uuid.UUID  `json:"reporter_id"`
	ReporterName   string     `json:"reporter_name"`
	AssigneeID     *uuid.UUID `json:"assignee_id"`
	AssigneeName   string     `json:"assignee_name"`
	ResolutionNote string     `json:"resolution_note"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

const bugSelect = `SELECT b.id, b.title, b.description, b.module, b.severity, b.status, b.page_url,
	b.reporter_id, COALESCE(ru.name, ru.email, ''), b.assignee_id, COALESCE(au.name, au.email, ''),
	b.resolution_note, b.created_at, b.updated_at
FROM bug_reports b
JOIN users ru ON ru.id = b.reporter_id
LEFT JOIN users au ON au.id = b.assignee_id`

func (h *Handler) CreateBugReport(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Module      string `json:"module"`
		Severity    string `json:"severity"`
		PageURL     string `json:"page_url"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Description = strings.TrimSpace(req.Description)
	req.Module = strings.TrimSpace(req.Module)
	if req.Module == "" {
		req.Module = "general"
	}
	if req.Severity == "" {
		req.Severity = "medium"
	}
	if !bugSeverities[req.Severity] {
		services.Error(w, r, services.BadRequest("severity must be low, medium, high or critical"))
		return
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `INSERT INTO bug_reports
		(workspace_id, title, description, module, severity, page_url, reporter_id)
		VALUES (client_workspace_id($1), $2, $3, $4, $5, $6, $7) RETURNING id`,
		p.OrgID, req.Title, req.Description, req.Module, req.Severity, req.PageURL, p.UserID).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	h.notifyBugTriagers(r, p.OrgID, p.UserID, id, req.Title, req.Severity, req.Module)
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (h *Handler) ListBugReports(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	q := r.URL.Query()
	where := `b.is_active AND b.workspace_id = client_workspace_id($1)`
	args := []any{p.OrgID}
	n := 1
	if v := q.Get("status"); v != "" {
		if !bugStatuses[v] {
			services.Error(w, r, services.BadRequest("unknown status"))
			return
		}
		n++
		where += " AND b.status = $" + itoa(n)
		args = append(args, v)
	}
	if v := q.Get("severity"); v != "" {
		if !bugSeverities[v] {
			services.Error(w, r, services.BadRequest("unknown severity"))
			return
		}
		n++
		where += " AND b.severity = $" + itoa(n)
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("module")); v != "" {
		n++
		where += " AND b.module = $" + itoa(n)
		args = append(args, v)
	}
	if q.Get("mine") == "1" {
		n++
		where += " AND b.reporter_id = $" + itoa(n)
		args = append(args, p.UserID)
	}
	rows, err := h.DB.Query(r.Context(), bugSelect+" WHERE "+where+" ORDER BY b.created_at DESC LIMIT 200", args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	items := []bugRow{}
	for rows.Next() {
		var b bugRow
		if err := rows.Scan(&b.ID, &b.Title, &b.Description, &b.Module, &b.Severity, &b.Status, &b.PageURL,
			&b.ReporterID, &b.ReporterName, &b.AssigneeID, &b.AssigneeName, &b.ResolutionNote, &b.CreatedAt, &b.UpdatedAt); err != nil {
			services.Error(w, r, err)
			return
		}
		items = append(items, b)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) GetBugReport(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid id"))
		return
	}
	var b bugRow
	err = h.DB.QueryRow(r.Context(), bugSelect+` WHERE b.id = $1 AND b.is_active AND b.workspace_id = client_workspace_id($2)`,
		id, p.OrgID).Scan(&b.ID, &b.Title, &b.Description, &b.Module, &b.Severity, &b.Status, &b.PageURL,
		&b.ReporterID, &b.ReporterName, &b.AssigneeID, &b.AssigneeName, &b.ResolutionNote, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	comments, err := h.bugComments(r.Context(), id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": b, "comments": comments})
}

func (h *Handler) UpdateBugReport(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid id"))
		return
	}
	var existing struct {
		ReporterID uuid.UUID `json:"reporter_id"`
		Status     string    `json:"status"`
	}
	err = h.DB.QueryRow(r.Context(), `SELECT reporter_id, status FROM bug_reports
		WHERE id = $1 AND is_active AND workspace_id = client_workspace_id($2)`, id, p.OrgID).Scan(&existing.ReporterID, &existing.Status)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	triager := p.Role == services.RoleSuperAdmin || p.Role == services.RoleManager || p.Role == services.RoleHRAdmin || p.Role == services.RoleMD
	owner := existing.ReporterID == p.UserID
	if !triager && !owner {
		services.Error(w, r, services.Forbidden("only the reporter or a manager can update this report"))
		return
	}
	var req struct {
		Title          *string    `json:"title"`
		Description    *string    `json:"description"`
		Module         *string    `json:"module"`
		Severity       *string    `json:"severity"`
		Status         *string    `json:"status"`
		AssigneeID     *uuid.UUID `json:"assignee_id"`
		ResolutionNote *string    `json:"resolution_note"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if !triager {
		// Reporters may only close or reopen their own reports.
		if req.AssigneeID != nil || req.Severity != nil || req.Module != nil || req.Title != nil || req.Description != nil || req.ResolutionNote != nil {
			services.Error(w, r, services.Forbidden("reporters can only change the status of their own report"))
			return
		}
		if req.Status == nil || (*req.Status != "closed" && *req.Status != "open") {
			services.Error(w, r, services.BadRequest("reporters can close or reopen a report"))
			return
		}
		if existing.Status != "resolved" && *req.Status == "open" {
			services.Error(w, r, services.BadRequest("only a resolved report can be reopened"))
			return
		}
	}
	if req.Severity != nil && !bugSeverities[*req.Severity] {
		services.Error(w, r, services.BadRequest("severity must be low, medium, high or critical"))
		return
	}
	if req.Status != nil && !bugStatuses[*req.Status] {
		services.Error(w, r, services.BadRequest("unknown status"))
		return
	}
	if req.AssigneeID != nil {
		var valid bool
		if err := h.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND workspace_id=client_workspace_id($2))`, *req.AssigneeID, p.OrgID).Scan(&valid); err != nil || !valid {
			services.Error(w, r, services.BadRequest("assignee is not a user of this workspace"))
			return
		}
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE bug_reports SET
		title = COALESCE($3, title), description = COALESCE($4, description), module = COALESCE($5, module),
		severity = COALESCE($6, severity), status = COALESCE($7, status), assignee_id = COALESCE($8, assignee_id),
		resolution_note = COALESCE($9, resolution_note)
		WHERE id = $1 AND is_active AND workspace_id = client_workspace_id($2)`,
		id, p.OrgID, req.Title, req.Description, req.Module, req.Severity, req.Status, req.AssigneeID, req.ResolutionNote)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("bug report not found"))
		return
	}
	if req.Status != nil && (*req.Status == "resolved" || *req.Status == "closed") && existing.ReporterID != p.UserID {
		var title string
		_ = h.DB.QueryRow(r.Context(), `SELECT title FROM bug_reports WHERE id=$1`, id).Scan(&title)
		h.notifyBugReporter(r, p.OrgID, existing.ReporterID, title, *req.Status)
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true})
}

func (h *Handler) DeleteBugReport(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid id"))
		return
	}
	if p.Role != services.RoleSuperAdmin && p.Role != services.RoleManager && p.Role != services.RoleHRAdmin && p.Role != services.RoleMD {
		services.Error(w, r, services.Forbidden("only managers can delete bug reports"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE bug_reports
		SET is_active = false, deleted_at = now(), deleted_by = $3
		WHERE id = $1 AND is_active AND workspace_id = client_workspace_id($2)`, id, p.OrgID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("bug report not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// notifyBugTriagers alerts super admins and managers so new reports are
// triaged quickly. The notification service dispatcher turns these rows into
// emails automatically once a provider is enabled for the workspace.
func (h *Handler) notifyBugTriagers(r *http.Request, orgID, reporterID, bugID uuid.UUID, title, severity, module string) {
	body := fmt.Sprintf("%s severity report in module \"%s\". Open the Report & Bug tracker to review, assign and prioritise.", severity, module)
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT $1,u.id,'bug_report',$4,$5,$6 FROM users u
		WHERE u.is_active AND org_in_subtree(u.org_id,$1) AND u.id<>$2 AND u.role::text=ANY($3)`,
		orgID, reporterID, []string{"super_admin", "hr_admin", "md", "manager"},
		fmt.Sprintf("[%s] New bug report: %s", strings.ToUpper(severity), title), body, "/bugs")
}

// notifyBugReporter tells the reporter when a triager resolves or closes
// their report, so they can verify the fix without polling the tracker.
func (h *Handler) notifyBugReporter(r *http.Request, orgID, reporterID uuid.UUID, title, status string) {
	if reporterID == uuid.Nil {
		return
	}
	verb := map[string]string{"resolved": "resolved", "closed": "closed"}[status]
	if verb == "" {
		return
	}
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		VALUES ($1,$2,'bug_report',$3,$4,'/bugs')`,
		orgID, reporterID,
		fmt.Sprintf("Your bug report was %s: %s", verb, title),
		fmt.Sprintf("A manager marked your report as %s. Open the Report & Bug tracker for details.", verb))
}

type bugCommentRow struct {
	ID        uuid.UUID `json:"id"`
	AuthorID  uuid.UUID `json:"author_id"`
	Author    string    `json:"author_name"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *Handler) bugComments(ctx context.Context, bugID uuid.UUID) ([]bugCommentRow, error) {
	rows, err := h.DB.Query(ctx, `SELECT c.id, c.author_id, COALESCE(u.name, u.email, ''), c.comment, c.created_at
		FROM bug_comments c JOIN users u ON u.id = c.author_id
		WHERE c.bug_id = $1 AND c.is_active ORDER BY c.created_at`, bugID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []bugCommentRow{}
	for rows.Next() {
		var c bugCommentRow
		if err := rows.Scan(&c.ID, &c.AuthorID, &c.Author, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, c)
	}
	return items, nil
}

func (h *Handler) ListBugComments(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid id"))
		return
	}
	comments, err := h.bugComments(r.Context(), id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": comments})
}

func (h *Handler) AddBugComment(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid id"))
		return
	}
	var req struct {
		Body string `json:"body"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Body = strings.TrimSpace(req.Body)
	var exists bool
	if err := h.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM bug_reports WHERE id=$1 AND is_active AND workspace_id=client_workspace_id($2))`, id, p.OrgID).Scan(&exists); err != nil {
		services.Error(w, r, err)
		return
	}
	if !exists {
		services.Error(w, r, services.NotFound("bug report not found"))
		return
	}
	var cid uuid.UUID
	if err := h.DB.QueryRow(r.Context(), `INSERT INTO bug_comments (bug_id, author_id, comment) VALUES ($1, $2, $3) RETURNING id`,
		id, p.UserID, req.Body).Scan(&cid); err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": cid})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
