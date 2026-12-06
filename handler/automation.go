package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"operations/services"
)

type AutomationRule struct {
	ID                uuid.UUID `json:"id"`
	ModuleID          uuid.UUID `json:"module_id"`
	ModuleName        string    `json:"module_name,omitempty"`
	Name              string    `json:"name"`
	Event             string    `json:"event"`
	ConditionField    string    `json:"condition_field"`
	ConditionOperator string    `json:"condition_operator"`
	ConditionValue    string    `json:"condition_value"`
	Action            string    `json:"action"`
	ActionValue       string    `json:"action_value"`
	Priority          int       `json:"priority"`
	IsActive          bool      `json:"is_active"`
	CreatedAt         time.Time `json:"created_at"`
}

type automationRequest struct {
	ModuleID          uuid.UUID `json:"module_id"`
	Name              string    `json:"name"`
	Event             string    `json:"event"`
	ConditionField    string    `json:"condition_field"`
	ConditionOperator string    `json:"condition_operator"`
	ConditionValue    string    `json:"condition_value"`
	Action            string    `json:"action"`
	ActionValue       string    `json:"action_value"`
	Priority          int       `json:"priority"`
	IsActive          *bool     `json:"is_active"`
}

func validateAutomation(req *automationRequest) error {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return services.BadRequest("rule name is required")
	}
	if !validStatus(req.Event, "create", "update") {
		return services.BadRequest("event must be create or update")
	}
	if req.ConditionOperator == "" {
		req.ConditionOperator = "always"
	}
	if !validStatus(req.ConditionOperator, "always", "eq", "neq", "gt", "gte", "lt", "lte", "contains") {
		return services.BadRequest("invalid condition operator")
	}
	if req.ConditionOperator != "always" && strings.TrimSpace(req.ConditionField) == "" {
		return services.BadRequest("condition field is required")
	}
	if !validStatus(req.Action, "set_status", "notify_owner") {
		return services.BadRequest("action must be set_status or notify_owner")
	}
	if req.Action == "set_status" && strings.TrimSpace(req.ActionValue) == "" {
		return services.BadRequest("new status is required")
	}
	return nil
}

func (h *Handler) ListAutomationRules(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	args := []any{p.OrgID}
	filter := ""
	if s := r.URL.Query().Get("module_id"); s != "" {
		id, e := uuid.Parse(s)
		if e != nil {
			services.Error(w, r, services.BadRequest("invalid module_id"))
			return
		}
		filter = " AND ar.module_id=$2"
		args = append(args, id)
	}
	rows, err := h.DB.Query(r.Context(), `SELECT ar.id,ar.module_id,m.plural_label,ar.name,ar.event,ar.condition_field,
        ar.condition_operator,ar.condition_value,ar.action,ar.action_value,ar.priority,ar.is_active,ar.created_at
        FROM automation_rules ar JOIN custom_modules m ON m.id=ar.module_id
        WHERE org_in_subtree(ar.org_id,$1)`+filter+` ORDER BY m.plural_label,ar.priority,ar.created_at`, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []AutomationRule{}
	for rows.Next() {
		var a AutomationRule
		if err := rows.Scan(&a.ID, &a.ModuleID, &a.ModuleName, &a.Name, &a.Event, &a.ConditionField, &a.ConditionOperator, &a.ConditionValue, &a.Action, &a.ActionValue, &a.Priority, &a.IsActive, &a.CreatedAt); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, a)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) CreateAutomationRule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var req automationRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if err := validateAutomation(&req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Priority == 0 {
		req.Priority = 100
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `INSERT INTO automation_rules(org_id,module_id,name,event,condition_field,condition_operator,
        condition_value,action,action_value,priority,created_by)
        SELECT $1,m.id,$3,$4,$5,$6,$7,$8,$9,$10,$11 FROM custom_modules m WHERE m.id=$2 AND org_in_subtree(m.org_id,$1)
        RETURNING id`, p.OrgID, req.ModuleID, req.Name, req.Event, req.ConditionField, req.ConditionOperator, req.ConditionValue, req.Action, req.ActionValue, req.Priority, p.UserID).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id}})
}

func (h *Handler) UpdateAutomationRule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid rule id"))
		return
	}
	var req automationRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	// Updates intentionally limit changes to activation and priority; replacing
	// rule logic requires a new version, preserving a trustworthy audit trail.
	if req.IsActive == nil && req.Priority == 0 {
		services.Error(w, r, services.BadRequest("provide is_active or priority"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE automation_rules SET is_active=COALESCE($3,is_active),
        priority=CASE WHEN $4=0 THEN priority ELSE $4 END,updated_at=now()
        WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID, req.IsActive, req.Priority)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("rule not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) DeleteAutomationRule(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid rule id"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `DELETE FROM automation_rules WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("rule not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func compareCondition(actual any, operator, expected string) bool {
	if operator == "always" {
		return true
	}
	text := ""
	if actual != nil {
		text = fmt.Sprint(actual)
	}
	a, aerr := strconv.ParseFloat(text, 64)
	b, berr := strconv.ParseFloat(expected, 64)
	numeric := aerr == nil && berr == nil
	cmp := strings.Compare(strings.ToLower(text), strings.ToLower(expected))
	if numeric {
		cmp = 0
		if a < b {
			cmp = -1
		} else if a > b {
			cmp = 1
		}
	}
	switch operator {
	case "eq":
		if numeric {
			return a == b
		}
		return strings.EqualFold(text, expected)
	case "neq":
		if numeric {
			return a != b
		}
		return !strings.EqualFold(text, expected)
	case "gt":
		return cmp > 0
	case "gte":
		return cmp >= 0
	case "lt":
		return cmp < 0
	case "lte":
		return cmp <= 0
	case "contains":
		return strings.Contains(strings.ToLower(text), strings.ToLower(expected))
	}
	return false
}

func (h *Handler) runAutomation(ctx context.Context, q services.Querier, p services.Principal, m Module, recordID uuid.UUID, event string, data map[string]any, status string) (string, error) {
	rows, err := q.Query(ctx, `SELECT id,name,condition_field,condition_operator,condition_value,action,action_value
        FROM automation_rules WHERE module_id=$1 AND event=$2 AND is_active=true ORDER BY priority,created_at`, m.ID, event)
	if err != nil {
		return status, err
	}
	defer rows.Close()
	type rule struct {
		id                                          uuid.UUID
		name, field, op, value, action, actionValue string
	}
	rules := []rule{}
	for rows.Next() {
		var x rule
		if err := rows.Scan(&x.id, &x.name, &x.field, &x.op, &x.value, &x.action, &x.actionValue); err != nil {
			return status, err
		}
		rules = append(rules, x)
	}
	for _, x := range rules {
		actual := any(status)
		if x.field != "status" {
			actual = data[x.field]
		}
		result := "applied"
		message := x.name
		if !compareCondition(actual, x.op, x.value) {
			result = "skipped"
			message += ": condition not met"
		} else if x.action == "set_status" {
			status = x.actionValue
			if _, err := q.Exec(ctx, `UPDATE custom_records SET status=$2,updated_at=now() WHERE id=$1`, recordID, status); err != nil {
				return status, err
			}
			message += ": status set to " + status
		} else if x.action == "notify_owner" {
			var owner *uuid.UUID
			_ = q.QueryRow(ctx, `SELECT owner_id FROM custom_records WHERE id=$1`, recordID).Scan(&owner)
			if owner != nil {
				title := x.name
				if x.actionValue != "" {
					title = x.actionValue
				}
				if _, err := q.Exec(ctx, `INSERT INTO notifications(org_id,user_id,kind,title,body,link) VALUES($1,$2,'reminder',$3,$4,$5)`, p.OrgID, *owner, title, m.SingularLabel+" record "+recordID.String()+" was "+event+"d", "/modules/"+m.Slug); err != nil {
					return status, err
				}
				message += ": owner notified"
			} else {
				result = "skipped"
				message += ": no owner"
			}
		}
		if _, err := q.Exec(ctx, `INSERT INTO automation_logs(org_id,rule_id,record_id,event,result,message) VALUES($1,$2,$3,$4,$5,$6)`, p.OrgID, x.id, recordID, event, result, message); err != nil {
			return status, err
		}
	}
	return status, nil
}

func (h *Handler) ListAutomationLogs(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	page := services.ParsePage(r)
	rows, err := h.DB.Query(r.Context(), `SELECT al.id,al.rule_id,ar.name,al.record_id,m.slug,al.event,al.result,al.message,al.created_at
        FROM automation_logs al LEFT JOIN automation_rules ar ON ar.id=al.rule_id
        LEFT JOIN custom_records cr ON cr.id=al.record_id LEFT JOIN custom_modules m ON m.id=cr.module_id
        WHERE org_in_subtree(al.org_id,$1) AND (NOT $2 OR cr.owner_id=$3)
        ORDER BY al.created_at DESC LIMIT $4 OFFSET $5`, p.OrgID, ownScope(p), p.UserID, page.Limit, page.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, recordID uuid.UUID
		var ruleID *uuid.UUID
		var rule, slug, event, result, message *string
		var created time.Time
		if err := rows.Scan(&id, &ruleID, &rule, &recordID, &slug, &event, &result, &message, &created); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "rule_id": ruleID, "rule_name": rule, "record_id": recordID, "module": slug, "event": event, "result": result, "message": message, "created_at": created})
	}
	b, _ := json.Marshal(out)
	var payload any
	_ = json.Unmarshal(b, &payload)
	services.JSON(w, http.StatusOK, map[string]any{"data": payload})
}
