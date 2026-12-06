package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"operations/services"
)

type ServiceOrder struct {
	ID             uuid.UUID       `json:"id"`
	ServiceNumber  string          `json:"service_number"`
	CustomerOrgID  *uuid.UUID      `json:"customer_org_id"`
	CustomerName   *string         `json:"customer_name"`
	ProjectID      *uuid.UUID      `json:"project_id"`
	ProjectName    *string         `json:"project_name"`
	Title          string          `json:"title"`
	Description    string          `json:"description"`
	Priority       string          `json:"priority"`
	Status         string          `json:"status"`
	RequiredSkills json.RawMessage `json:"required_skills"`
	ScheduledStart *time.Time      `json:"scheduled_start"`
	ScheduledEnd   *time.Time      `json:"scheduled_end"`
	AssigneeID     *uuid.UUID      `json:"assignee_id"`
	AssigneeName   *string         `json:"assignee_name"`
	LocationText   string          `json:"location_text"`
	Latitude       *float64        `json:"latitude"`
	Longitude      *float64        `json:"longitude"`
	Resolution     string          `json:"resolution"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

const serviceSelect = `SELECT sv.id,sv.service_number,sv.customer_org_id,c.name,sv.project_id,pr.name,
    sv.title,sv.description,sv.priority,sv.status,sv.required_skills,sv.scheduled_start,sv.scheduled_end,
    sv.assignee_id,u.name,sv.location_text,sv.latitude,sv.longitude,sv.resolution,sv.created_at,sv.updated_at
    FROM service_orders sv LEFT JOIN organizations c ON c.id=sv.customer_org_id
    LEFT JOIN projects pr ON pr.id=sv.project_id LEFT JOIN users u ON u.id=sv.assignee_id `

func scanService(rows services.Rows) (ServiceOrder, error) {
	var s ServiceOrder
	err := rows.Scan(&s.ID, &s.ServiceNumber, &s.CustomerOrgID, &s.CustomerName, &s.ProjectID, &s.ProjectName, &s.Title, &s.Description, &s.Priority, &s.Status, &s.RequiredSkills, &s.ScheduledStart, &s.ScheduledEnd, &s.AssigneeID, &s.AssigneeName, &s.LocationText, &s.Latitude, &s.Longitude, &s.Resolution, &s.CreatedAt, &s.UpdatedAt)
	return s, err
}

func cleanSkills(skills []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range skills {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if len(s) > 80 {
			return nil, services.BadRequest("skill names must be 80 characters or fewer")
		}
		if !seen[s] {
			out = append(out, s)
			seen[s] = true
		}
	}
	sort.Strings(out)
	return out, nil
}

type serviceRequest struct {
	CustomerOrgID  *uuid.UUID `json:"customer_org_id"`
	ProjectID      *uuid.UUID `json:"project_id"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	Priority       string     `json:"priority"`
	Status         string     `json:"status"`
	RequiredSkills []string   `json:"required_skills"`
	ScheduledStart *time.Time `json:"scheduled_start"`
	ScheduledEnd   *time.Time `json:"scheduled_end"`
	AssigneeID     *uuid.UUID `json:"assignee_id"`
	LocationText   string     `json:"location_text"`
	Latitude       *float64   `json:"latitude"`
	Longitude      *float64   `json:"longitude"`
	Resolution     string     `json:"resolution"`
}

func (h *Handler) ListServiceOrders(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	page := services.ParsePage(r)
	args := []any{p.OrgID, ownScope(p), p.UserID}
	filter := " WHERE org_in_subtree(sv.org_id,$1) AND (NOT $2 OR sv.assignee_id=$3 OR sv.created_by=$3)"
	if s := r.URL.Query().Get("status"); s != "" {
		args = append(args, s)
		filter += fmt.Sprintf(" AND sv.status=$%d", len(args))
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		args = append(args, "%"+strings.ToLower(q)+"%")
		filter += fmt.Sprintf(" AND (lower(sv.service_number) LIKE $%d OR lower(sv.title) LIKE $%d OR lower(COALESCE(c.name,'')) LIKE $%d)", len(args), len(args), len(args))
	}
	args = append(args, page.Limit, page.Offset)
	filter += fmt.Sprintf(" ORDER BY CASE sv.priority WHEN 'urgent' THEN 1 WHEN 'high' THEN 2 WHEN 'normal' THEN 3 ELSE 4 END,sv.scheduled_start NULLS LAST,sv.created_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	rows, err := h.DB.Query(r.Context(), serviceSelect+filter, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []ServiceOrder{}
	for rows.Next() {
		s, e := scanService(rows)
		if e != nil {
			services.Error(w, r, e)
			return
		}
		out = append(out, s)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) CreateServiceOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var req serviceRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		services.Error(w, r, services.BadRequest("service title is required"))
		return
	}
	if err := h.validateCustomerOrganization(r, req.CustomerOrgID, p.OrgID); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Priority == "" {
		req.Priority = "normal"
	}
	if !validStatus(req.Priority, "low", "normal", "high", "urgent") {
		services.Error(w, r, services.BadRequest("invalid priority"))
		return
	}
	skills, err := cleanSkills(req.RequiredSkills)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	skillJSON, _ := json.Marshal(skills)
	if req.ScheduledStart != nil && req.ScheduledEnd != nil && !req.ScheduledEnd.After(*req.ScheduledStart) {
		services.Error(w, r, services.BadRequest("scheduled end must be after start"))
		return
	}
	if (req.Latitude == nil) != (req.Longitude == nil) {
		services.Error(w, r, services.BadRequest("latitude and longitude must be provided together"))
		return
	}
	var id uuid.UUID
	var number string
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		if _, err := q.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtext($1))`, p.OrgID.String()+"-service"); err != nil {
			return err
		}
		if err := q.QueryRow(r.Context(), `SELECT 'SV-'||to_char(now(),'YYYY')||'-'||lpad((COALESCE(max(substring(service_number from 9)::integer),0)+1)::text,6,'0')
            FROM service_orders WHERE org_id=$1 AND service_number ~ ('^SV-'||to_char(now(),'YYYY')||'-[0-9]{6}$')`, p.OrgID).Scan(&number); err != nil {
			return err
		}
		status := "unassigned"
		if req.AssigneeID != nil {
			status = "scheduled"
		}
		return q.QueryRow(r.Context(), `INSERT INTO service_orders(org_id,service_number,customer_org_id,project_id,title,description,priority,status,required_skills,
            scheduled_start,scheduled_end,assignee_id,location_text,latitude,longitude,created_by)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`, p.OrgID, number, req.CustomerOrgID, req.ProjectID, req.Title, strings.TrimSpace(req.Description), req.Priority, status, string(skillJSON), req.ScheduledStart, req.ScheduledEnd, req.AssigneeID, strings.TrimSpace(req.LocationText), req.Latitude, req.Longitude, p.UserID).Scan(&id)
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id, "service_number": number}})
}

func (h *Handler) GetServiceOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid service order id"))
		return
	}
	rows, err := h.DB.Query(r.Context(), serviceSelect+`WHERE sv.id=$1 AND org_in_subtree(sv.org_id,$2) AND (NOT $3 OR sv.assignee_id=$4 OR sv.created_by=$4)`, id, p.OrgID, ownScope(p), p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	if !rows.Next() {
		services.Error(w, r, services.NotFound("service order not found"))
		return
	}
	s, err := scanService(rows)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": s})
}

func (h *Handler) UpdateServiceOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid service order id"))
		return
	}
	var req serviceRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Status != "" && !validStatus(req.Status, "unassigned", "scheduled", "in_progress", "on_hold", "completed", "cancelled") {
		services.Error(w, r, services.BadRequest("invalid service status"))
		return
	}
	if req.Status == "completed" && strings.TrimSpace(req.Resolution) == "" {
		services.Error(w, r, services.BadRequest("resolution is required when completing a service order"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE service_orders SET status=COALESCE(NULLIF($5,''),status),resolution=COALESCE(NULLIF($6,''),resolution),
        description=COALESCE(NULLIF($7,''),description),scheduled_start=COALESCE($8,scheduled_start),scheduled_end=COALESCE($9,scheduled_end),updated_at=now()
        WHERE id=$1 AND org_in_subtree(org_id,$2) AND (NOT $3 OR assignee_id=$4)`, id, p.OrgID, ownScope(p), p.UserID, req.Status, strings.TrimSpace(req.Resolution), strings.TrimSpace(req.Description), req.ScheduledStart, req.ScheduledEnd)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("service order not found or not assigned to you"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) technicianHasSkills(r *http.Request, userID uuid.UUID, skills json.RawMessage) (bool, error) {
	var count int
	err := h.DB.QueryRow(r.Context(), `SELECT count(DISTINCT lower(skill_text)) FROM jsonb_array_elements_text($2::jsonb) AS required(skill_text)
    JOIN user_skills us ON us.user_id=$1 AND lower(us.skill)=lower(required.skill_text)`, userID, string(skills)).Scan(&count)
	if err != nil {
		return false, err
	}
	var list []string
	if err := json.Unmarshal(skills, &list); err != nil {
		return false, err
	}
	return count == len(list), nil
}

func (h *Handler) AssignServiceOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid service order id"))
		return
	}
	var req struct {
		AssigneeID     uuid.UUID  `json:"assignee_id"`
		ScheduledStart *time.Time `json:"scheduled_start"`
		ScheduledEnd   *time.Time `json:"scheduled_end"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var skills json.RawMessage
	if err := h.DB.QueryRow(r.Context(), `SELECT required_skills FROM service_orders WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID).Scan(&skills); err != nil {
		services.Error(w, r, services.NotFound("service order not found"))
		return
	}
	ok, err := h.technicianHasSkills(r, req.AssigneeID, skills)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !ok {
		services.Error(w, r, services.Conflict("technician does not have every required skill"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE service_orders SET assignee_id=$3,status='scheduled',scheduled_start=COALESCE($4,scheduled_start),scheduled_end=COALESCE($5,scheduled_end),updated_at=now()
        WHERE id=$1 AND org_in_subtree(org_id,$2) AND status NOT IN ('completed','cancelled')`, id, p.OrgID, req.AssigneeID, req.ScheduledStart, req.ScheduledEnd)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("open service order not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "assigned"})
}

type Technician struct {
	UserID        uuid.UUID `json:"user_id"`
	Name          string    `json:"name"`
	EmployeeCode  string    `json:"employee_code"`
	Skills        []string  `json:"skills"`
	MatchedSkills int       `json:"matched_skills"`
	Proficiency   float64   `json:"proficiency"`
	OpenJobs      int       `json:"open_jobs"`
	Score         float64   `json:"score"`
}

func (h *Handler) recommendations(r *http.Request, required []string) ([]Technician, error) {
	p := principal(r)
	rows, err := h.DB.Query(r.Context(), `SELECT u.id,u.name,COALESCE(u.employee_code,''),COALESCE(jsonb_agg(jsonb_build_object('skill',us.skill,'proficiency',us.proficiency)) FILTER(WHERE us.id IS NOT NULL),'[]'),
        (SELECT count(*) FROM service_orders active WHERE active.assignee_id=u.id AND active.status IN ('scheduled','in_progress','on_hold'))
        FROM users u LEFT JOIN user_skills us ON us.user_id=u.id WHERE org_in_subtree(u.org_id,$1)
        GROUP BY u.id,u.name,u.employee_code ORDER BY u.name`, p.OrgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Technician{}
	req := map[string]bool{}
	for _, s := range required {
		req[strings.ToLower(s)] = true
	}
	for rows.Next() {
		var t Technician
		var raw json.RawMessage
		if err := rows.Scan(&t.UserID, &t.Name, &t.EmployeeCode, &raw, &t.OpenJobs); err != nil {
			return nil, err
		}
		var defs []struct {
			Skill       string  `json:"skill"`
			Proficiency float64 `json:"proficiency"`
		}
		_ = json.Unmarshal(raw, &defs)
		if len(defs) == 0 {
			continue
		}
		total := 0.0
		matched := map[string]bool{}
		for _, d := range defs {
			skill := strings.ToLower(d.Skill)
			t.Skills = append(t.Skills, d.Skill)
			total += d.Proficiency
			if req[skill] && !matched[skill] {
				t.MatchedSkills++
				matched[skill] = true
			}
		}
		t.Proficiency = total / float64(len(defs))
		coverage := 1.0
		if len(required) > 0 {
			coverage = float64(t.MatchedSkills) / float64(len(required))
		}
		availability := 1.0 / (1.0 + float64(t.OpenJobs))
		t.Score = mathRound(coverage*70 + (t.Proficiency/5)*20 + availability*10)
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].MatchedSkills != out[j].MatchedSkills {
			return out[i].MatchedSkills > out[j].MatchedSkills
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out, nil
}

func mathRound(v float64) float64 { return float64(int(v*100+0.5)) / 100 }

func (h *Handler) RecommendTechnicians(w http.ResponseWriter, r *http.Request) {
	required, err := cleanSkills(strings.Split(r.URL.Query().Get("skills"), ","))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if s := r.URL.Query().Get("service_id"); s != "" {
		id, e := uuid.Parse(s)
		if e != nil {
			services.Error(w, r, services.BadRequest("invalid service_id"))
			return
		}
		var raw json.RawMessage
		if e = h.DB.QueryRow(r.Context(), `SELECT required_skills FROM service_orders WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, principal(r).OrgID).Scan(&raw); e != nil {
			services.Error(w, r, services.NotFound("service order not found"))
			return
		}
		_ = json.Unmarshal(raw, &required)
	}
	out, err := h.recommendations(r, required)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "required_skills": required})
}

func (h *Handler) AutoAssignServiceOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid service order id"))
		return
	}
	var raw json.RawMessage
	if err := h.DB.QueryRow(r.Context(), `SELECT required_skills FROM service_orders WHERE id=$1 AND org_in_subtree(org_id,$2) AND status IN ('unassigned','scheduled')`, id, p.OrgID).Scan(&raw); err != nil {
		services.Error(w, r, services.NotFound("assignable service order not found"))
		return
	}
	var required []string
	_ = json.Unmarshal(raw, &required)
	candidates, err := h.recommendations(r, required)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var chosen *Technician
	for i := range candidates {
		if candidates[i].MatchedSkills == len(required) {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		services.Error(w, r, services.Conflict("no technician currently has every required skill"))
		return
	}
	_, err = h.DB.Exec(r.Context(), `UPDATE service_orders SET assignee_id=$3,status='scheduled',updated_at=now() WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID, chosen.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"assignee_id": chosen.UserID, "assignee_name": chosen.Name, "score": chosen.Score}})
}

func (h *Handler) ListUserSkills(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	args := []any{p.OrgID}
	filter := ""
	if ownScope(p) {
		args = append(args, p.UserID)
		filter = " AND us.user_id=$2"
	} else if s := r.URL.Query().Get("user_id"); s != "" {
		id, e := uuid.Parse(s)
		if e != nil {
			services.Error(w, r, services.BadRequest("invalid user_id"))
			return
		}
		args = append(args, id)
		filter = " AND us.user_id=$2"
	}
	rows, err := h.DB.Query(r.Context(), `SELECT us.id,us.user_id,u.name,COALESCE(u.employee_code,''),us.skill,us.proficiency,us.created_at FROM user_skills us JOIN users u ON u.id=us.user_id WHERE org_in_subtree(us.org_id,$1)`+filter+` ORDER BY u.name,us.skill`, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, userID uuid.UUID
		var name, code, skill string
		var proficiency int
		var created time.Time
		if err := rows.Scan(&id, &userID, &name, &code, &skill, &proficiency, &created); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "user_id": userID, "user_name": name, "employee_code": code, "skill": skill, "proficiency": proficiency, "created_at": created})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) AddUserSkill(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var req struct {
		UserID      uuid.UUID `json:"user_id"`
		Skill       string    `json:"skill"`
		Proficiency int       `json:"proficiency"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	skills, err := cleanSkills([]string{req.Skill})
	if err != nil || len(skills) == 0 {
		services.Error(w, r, services.BadRequest("skill is required"))
		return
	}
	if req.Proficiency < 1 || req.Proficiency > 5 {
		services.Error(w, r, services.BadRequest("proficiency must be between 1 and 5"))
		return
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `INSERT INTO user_skills(org_id,user_id,skill,proficiency) SELECT $1,u.id,$3,$4 FROM users u WHERE u.id=$2 AND org_in_subtree(u.org_id,$1)
        ON CONFLICT(user_id,skill) DO UPDATE SET proficiency=EXCLUDED.proficiency RETURNING id`, p.OrgID, req.UserID, skills[0], req.Proficiency).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id}})
}

func (h *Handler) DeleteUserSkill(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid skill id"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `DELETE FROM user_skills WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("skill not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
