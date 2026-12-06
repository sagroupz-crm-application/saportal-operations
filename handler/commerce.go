package handler

import (
	"encoding/csv"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"operations/services"
)

type OrderItemInput struct {
	ProductID *uuid.UUID `json:"product_id"`
	ItemName  string     `json:"item_name"`
	ItemCode  string     `json:"item_code"`
	Quantity  float64    `json:"quantity"`
	UnitPrice float64    `json:"unit_price"`
}

type Order struct {
	ID            uuid.UUID        `json:"id"`
	OrderNumber   string           `json:"order_number"`
	CustomerOrgID *uuid.UUID       `json:"customer_org_id"`
	CustomerName  *string          `json:"customer_name"`
	ProjectID     *uuid.UUID       `json:"project_id"`
	ProjectName   *string          `json:"project_name"`
	OwnerID       *uuid.UUID       `json:"owner_id"`
	OwnerName     *string          `json:"owner_name"`
	Status        string           `json:"status"`
	Subtotal      float64          `json:"subtotal"`
	Discount      float64          `json:"discount"`
	Tax           float64          `json:"tax"`
	Total         float64          `json:"total"`
	PaidAmount    float64          `json:"paid_amount"`
	PaymentStatus string           `json:"payment_status"`
	Notes         string           `json:"notes"`
	CustomFields  map[string]any   `json:"custom_fields"`
	CreatedAt     time.Time        `json:"created_at"`
	UpdatedAt     time.Time        `json:"updated_at"`
	Items         []OrderItemInput `json:"items,omitempty"`
}

const orderSelect = `SELECT so.id,so.order_number,so.customer_org_id,c.name,so.project_id,pr.name,
    so.owner_id,u.name,so.status,so.subtotal,so.discount,so.tax,so.total,so.paid_amount,so.payment_status,
    so.notes,so.custom_fields,so.created_at,so.updated_at FROM sales_orders so
    LEFT JOIN organizations c ON c.id=so.customer_org_id LEFT JOIN projects pr ON pr.id=so.project_id
    LEFT JOIN users u ON u.id=so.owner_id `

func scanOrder(rows services.Rows) (Order, error) {
	var o Order
	err := rows.Scan(&o.ID, &o.OrderNumber, &o.CustomerOrgID, &o.CustomerName, &o.ProjectID, &o.ProjectName, &o.OwnerID, &o.OwnerName, &o.Status, &o.Subtotal, &o.Discount, &o.Tax, &o.Total, &o.PaidAmount, &o.PaymentStatus, &o.Notes, &o.CustomFields, &o.CreatedAt, &o.UpdatedAt)
	return o, err
}

type orderRequest struct {
	CustomerOrgID  *uuid.UUID       `json:"customer_org_id"`
	ProjectID      *uuid.UUID       `json:"project_id"`
	OwnerID        *uuid.UUID       `json:"owner_id"`
	Notes          string           `json:"notes"`
	CustomFields   map[string]any   `json:"custom_fields"`
	Discount       float64          `json:"discount"`
	Tax            float64          `json:"tax"`
	Items          []OrderItemInput `json:"items"`
	IdempotencyKey string           `json:"idempotency_key"`
}

func money(v float64) float64 { return math.Round(v*100) / 100 }

// validateCustomerOrganization prevents internal user divisions from being
// used as external Sales/Operations customers.
func (h *Handler) validateCustomerOrganization(r *http.Request, customerID *uuid.UUID, orgID uuid.UUID) error {
	if customerID == nil {
		return nil
	}
	var valid bool
	if err := h.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM organizations
		WHERE id=$1 AND workspace_id=client_workspace_id($2) AND kind='customer')`, *customerID, orgID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return services.BadRequest("customer_org_id must reference an external customer organization")
	}
	return nil
}

func orderCustomerFilter(r *http.Request) (*uuid.UUID, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("customer_org_id"))
	if raw == "" {
		return nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return nil, services.BadRequest("customer_org_id must be a valid non-zero UUID")
	}
	return &id, nil
}

func (h *Handler) ListOrders(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	page := services.ParsePage(r)
	customerID, err := orderCustomerFilter(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	args := []any{p.OrgID, ownScope(p), p.UserID}
	filter := " WHERE org_in_subtree(so.org_id,$1) AND (NOT $2 OR so.owner_id=$3)"
	if customerID != nil {
		args = append(args, *customerID)
		filter += fmt.Sprintf(" AND so.customer_org_id=$%d", len(args))
	}
	if s := r.URL.Query().Get("status"); s != "" {
		args = append(args, s)
		filter += fmt.Sprintf(" AND so.status=$%d", len(args))
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		args = append(args, "%"+strings.ToLower(q)+"%")
		filter += fmt.Sprintf(" AND (lower(so.order_number) LIKE $%d OR lower(COALESCE(c.name,'')) LIKE $%d)", len(args), len(args))
	}
	args = append(args, page.Limit, page.Offset)
	filter += fmt.Sprintf(" ORDER BY so.created_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	rows, err := h.DB.Query(r.Context(), orderSelect+filter, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, o)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) CreateOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var req orderRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if len(req.Items) == 0 || len(req.Items) > 200 {
		services.Error(w, r, services.BadRequest("an order needs 1 to 200 items"))
		return
	}
	if err := h.validateCustomerOrganization(r, req.CustomerOrgID, p.OrgID); err != nil {
		services.Error(w, r, err)
		return
	}
	subtotal := 0.0
	for i := range req.Items {
		item := &req.Items[i]
		item.ItemName = strings.TrimSpace(item.ItemName)
		item.ItemCode = strings.TrimSpace(item.ItemCode)
		if item.ItemName == "" || item.Quantity <= 0 || item.UnitPrice < 0 {
			services.Error(w, r, services.BadRequest("every item needs a name, positive quantity and valid price"))
			return
		}
		if item.Quantity > 1000000 || item.UnitPrice > 1000000000 {
			services.Error(w, r, services.BadRequest("item quantity or price exceeds the allowed limit"))
			return
		}
		subtotal += item.Quantity * item.UnitPrice
	}
	subtotal = money(subtotal)
	req.Discount = money(req.Discount)
	req.Tax = money(req.Tax)
	if req.Discount < 0 || req.Tax < 0 || req.Discount > subtotal+req.Tax {
		services.Error(w, r, services.BadRequest("discount/tax values are invalid"))
		return
	}
	total := money(subtotal - req.Discount + req.Tax)
	owner := p.UserID
	if req.OwnerID != nil && !ownScope(p) {
		owner = *req.OwnerID
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key != "" {
		var existing uuid.UUID
		var number string
		if err := h.DB.QueryRow(r.Context(), `SELECT id,order_number FROM sales_orders WHERE org_id=$1 AND idempotency_key=$2`, p.OrgID, key).Scan(&existing, &number); err == nil {
			services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": existing, "order_number": number, "duplicate": true}})
			return
		}
	}
	var id uuid.UUID
	var number string
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		var configured *string
		if err := q.QueryRow(r.Context(), `SELECT allocate_number_series($1,'order','{}'::jsonb)`, p.OrgID).Scan(&configured); err != nil {
			return err
		}
		if configured != nil {
			number = *configured
		} else {
			if _, err := q.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtext($1))`, p.OrgID.String()); err != nil {
				return err
			}
			if err := q.QueryRow(r.Context(), `SELECT 'SO-'||to_char(now(),'YYYY')||'-'||lpad((COALESCE(max(substring(order_number from 9)::integer),0)+1)::text,6,'0')
	            FROM sales_orders WHERE org_id=$1 AND order_number ~ ('^SO-'||to_char(now(),'YYYY')||'-[0-9]{6}$')`, p.OrgID).Scan(&number); err != nil {
				return err
			}
		}
		if err := q.QueryRow(r.Context(), `INSERT INTO sales_orders(org_id,order_number,customer_org_id,project_id,owner_id,subtotal,discount,tax,total,notes,custom_fields,idempotency_key,created_by)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,COALESCE($13,'{}'::jsonb),NULLIF($11,''),$12) RETURNING id`, p.OrgID, number, req.CustomerOrgID, req.ProjectID, owner, subtotal, req.Discount, req.Tax, total, strings.TrimSpace(req.Notes), key, p.UserID, req.CustomFields).Scan(&id); err != nil {
			return err
		}
		for _, item := range req.Items {
			line := money(item.Quantity * item.UnitPrice)
			if _, err := q.Exec(r.Context(), `INSERT INTO sales_order_items(org_id,order_id,product_id,item_name,item_code,quantity,unit_price,line_total)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, p.OrgID, id, item.ProductID, item.ItemName, item.ItemCode, item.Quantity, money(item.UnitPrice), line); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id, "order_number": number, "total": total, "duplicate": false}})
}

func (h *Handler) GetOrder(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid order id"))
		return
	}
	rows, err := h.DB.Query(r.Context(), orderSelect+`WHERE so.id=$1 AND org_in_subtree(so.org_id,$2) AND (NOT $3 OR so.owner_id=$4)`, id, p.OrgID, ownScope(p), p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !rows.Next() {
		rows.Close()
		services.Error(w, r, services.NotFound("order not found"))
		return
	}
	o, err := scanOrder(rows)
	rows.Close()
	if err != nil {
		services.Error(w, r, err)
		return
	}
	ir, err := h.DB.Query(r.Context(), `SELECT product_id,item_name,item_code,quantity,unit_price FROM sales_order_items WHERE order_id=$1 ORDER BY created_at,id`, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer ir.Close()
	o.Items = []OrderItemInput{}
	for ir.Next() {
		var item OrderItemInput
		if err := ir.Scan(&item.ProductID, &item.ItemName, &item.ItemCode, &item.Quantity, &item.UnitPrice); err != nil {
			services.Error(w, r, err)
			return
		}
		o.Items = append(o.Items, item)
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": o})
}

func (h *Handler) UpdateOrderStatus(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid order id"))
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if !validStatus(req.Status, "draft", "confirmed", "dispatched", "completed", "cancelled") {
		services.Error(w, r, services.BadRequest("invalid order status"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE sales_orders SET status=$3,updated_at=now() WHERE id=$1 AND org_in_subtree(org_id,$2) AND (status<>'cancelled' OR $3='cancelled')`, id, p.OrgID, req.Status)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("order not found or already cancelled"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handler) CollectPayment(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	orderID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid order id"))
		return
	}
	var req struct {
		Amount         float64 `json:"amount"`
		Method         string  `json:"method"`
		Reference      string  `json:"reference"`
		Notes          string  `json:"notes"`
		IdempotencyKey string  `json:"idempotency_key"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Amount = money(req.Amount)
	if req.Amount <= 0 {
		services.Error(w, r, services.BadRequest("payment amount must be positive"))
		return
	}
	if !validStatus(req.Method, "cash", "bank_transfer", "upi", "card", "cheque", "other") {
		services.Error(w, r, services.BadRequest("invalid payment method"))
		return
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key != "" {
		var existing uuid.UUID
		if err := h.DB.QueryRow(r.Context(), `SELECT id FROM payments WHERE org_id=$1 AND idempotency_key=$2`, p.OrgID, key).Scan(&existing); err == nil {
			services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": existing, "duplicate": true}})
			return
		}
	}
	var paymentID uuid.UUID
	paid := 0.0
	status := ""
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		var total float64
		var orderStatus string
		if err := q.QueryRow(r.Context(), `SELECT total,paid_amount,status FROM sales_orders WHERE id=$1 AND org_in_subtree(org_id,$2) AND (NOT $3 OR owner_id=$4) FOR UPDATE`, orderID, p.OrgID, ownScope(p), p.UserID).Scan(&total, &paid, &orderStatus); err != nil {
			return services.NotFound("order not found")
		}
		if orderStatus == "cancelled" {
			return services.Conflict("cannot collect payment for a cancelled order")
		}
		if req.Amount > money(total-paid) {
			return services.BadRequest(fmt.Sprintf("payment exceeds the remaining balance %.2f", money(total-paid)))
		}
		if err := q.QueryRow(r.Context(), `INSERT INTO payments(org_id,order_id,amount,method,reference,collected_by,idempotency_key,notes)
            VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8) RETURNING id`, p.OrgID, orderID, req.Amount, req.Method, strings.TrimSpace(req.Reference), p.UserID, key, strings.TrimSpace(req.Notes)).Scan(&paymentID); err != nil {
			return err
		}
		paid = money(paid + req.Amount)
		status = "partially_paid"
		if paid >= total {
			status = "paid"
			paid = total
		}
		_, err := q.Exec(r.Context(), `UPDATE sales_orders SET paid_amount=$2,payment_status=$3,updated_at=now() WHERE id=$1`, orderID, paid, status)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": paymentID, "paid_amount": paid, "payment_status": status, "duplicate": false}})
}

func (h *Handler) ListPayments(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	page := services.ParsePage(r)
	args := []any{p.OrgID, ownScope(p), p.UserID}
	filter := ""
	if s := r.URL.Query().Get("order_id"); s != "" {
		id, e := uuid.Parse(s)
		if e != nil {
			services.Error(w, r, services.BadRequest("invalid order_id"))
			return
		}
		args = append(args, id)
		filter = fmt.Sprintf(" AND pm.order_id=$%d", len(args))
	}
	args = append(args, page.Limit, page.Offset)
	rows, err := h.DB.Query(r.Context(), `SELECT pm.id,so.order_number,so.id,pm.amount,pm.method,pm.reference,u.name,pm.collected_at,pm.notes
        FROM payments pm JOIN sales_orders so ON so.id=pm.order_id LEFT JOIN users u ON u.id=pm.collected_by
        WHERE org_in_subtree(pm.org_id,$1) AND (NOT $2 OR so.owner_id=$3)`+filter+fmt.Sprintf(" ORDER BY pm.collected_at DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, orderID uuid.UUID
		var number, method, reference, notes string
		var collector *string
		var amount float64
		var at time.Time
		if err := rows.Scan(&id, &number, &orderID, &amount, &method, &reference, &collector, &at, &notes); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "order_number": number, "order_id": orderID, "amount": amount, "method": method, "reference": reference, "collected_by": collector, "collected_at": at, "notes": notes})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) ExportOrders(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	rows, err := h.DB.Query(r.Context(), orderSelect+`WHERE org_in_subtree(so.org_id,$1) AND (NOT $2 OR so.owner_id=$3) ORDER BY so.created_at DESC LIMIT 200`, p.OrgID, ownScope(p), p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sales-orders.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"Order", "Customer", "Opportunity", "Owner", "Status", "Subtotal", "Discount", "Tax", "Total", "Paid", "Payment Status", "Created"})
	for rows.Next() {
		o, e := scanOrder(rows)
		if e != nil {
			services.Error(w, r, e)
			return
		}
		_ = cw.Write([]string{o.OrderNumber, derefString(o.CustomerName), derefString(o.ProjectName), derefString(o.OwnerName), o.Status, fmt.Sprintf("%.2f", o.Subtotal), fmt.Sprintf("%.2f", o.Discount), fmt.Sprintf("%.2f", o.Tax), fmt.Sprintf("%.2f", o.Total), fmt.Sprintf("%.2f", o.PaidAmount), o.PaymentStatus, o.CreatedAt.Format(time.RFC3339)})
	}
	cw.Flush()
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
