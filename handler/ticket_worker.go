// Package handler — ticket_worker.go: SLA escalation for the ticket approval
// engine. Runs on a ticker; any pending approval past its due_at is either
// forwarded to the next chain level (the previous row is marked 'escalated'
// and the requester is told) or, at the final level, reminded once per SLA
// window until the approver acts.
package handler

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// TicketWorker escalates overdue approvals.
type TicketWorker struct {
	H *Handler
}

// Start runs the worker until the returned stop func is called; the first
// pass fires immediately so a restarted service catches overdue items.
func (w *TicketWorker) Start(ctx context.Context, interval time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		w.RunOnce(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.RunOnce(ctx)
			}
		}
	}()
	return cancel
}

type overdueApproval struct {
	ApprovalID  uuid.UUID
	TicketID    uuid.UUID
	Level       int
	OrgID       uuid.UUID
	ApproverID  uuid.UUID
	Chain       []chainStep
}

// RunOnce processes every pending approval whose SLA has passed.
func (w *TicketWorker) RunOnce(ctx context.Context) {
	rows, err := w.H.DB.Query(ctx, `
		SELECT a.id, a.ticket_id, a.level, t.org_id, a.approver_id, rt.chain
		FROM ticket_approvals a
		JOIN tickets t ON t.id = a.ticket_id AND t.status = 'submitted'
		JOIN request_types rt ON rt.id = t.request_type_id
		WHERE a.status = 'pending' AND a.due_at < now()`)
	if err != nil {
		slog.Error("ticket worker: overdue query failed", "err", err)
		return
	}
	defer rows.Close()
	overdue := []overdueApproval{}
	for rows.Next() {
		var o overdueApproval
		if err := rows.Scan(&o.ApprovalID, &o.TicketID, &o.Level, &o.OrgID, &o.ApproverID, &o.Chain); err == nil {
			overdue = append(overdue, o)
		}
	}
	for _, o := range overdue {
		if err := w.escalate(ctx, o); err != nil {
			slog.Error("ticket worker: escalation failed", "ticket", o.TicketID, "level", o.Level, "err", err)
		}
	}
}

func (w *TicketWorker) escalate(ctx context.Context, o overdueApproval) error {
	if o.Level < len(o.Chain) {
		// Forward to the next level.
		tag, err := w.H.DB.Exec(ctx, `
			UPDATE ticket_approvals SET status = 'escalated',
			  comment = 'Auto-escalated after ' || $2 || 'h without a decision',
			  acted_at = now()
			WHERE id = $1 AND status = 'pending'`, o.ApprovalID, strconv.Itoa(o.Chain[o.Level-1].SLAHours))
		if err != nil || tag.RowsAffected() == 0 {
			return err // already acted or error
		}
		if _, err := w.H.DB.Exec(ctx, `UPDATE tickets SET current_level = $2, updated_at = now() WHERE id = $1`, o.TicketID, o.Level+1); err != nil {
			return err
		}
		if err := w.H.createApproval(ctx, o.TicketID, o.Level+1, o.Chain[o.Level], o.OrgID); err != nil {
			return err
		}
		_, _ = w.H.DB.Exec(ctx, `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
			SELECT t.org_id, t.requester_id, 'approval',
			       'Your request moved to the next approver: ' || t.subject,
			       'Level ' || $2 || ' did not respond within the SLA, so the request was escalated to level ' || $3 || '.',
			       '/requests'
			FROM tickets t WHERE t.id = $1`, o.TicketID, strconv.Itoa(o.Level), strconv.Itoa(o.Level+1))
		return nil
	}

	// Final level: remind the assigned approver once per SLA window by
	// pushing the due_at forward; the row stays pending.
	if o.ApproverID == uuid.Nil {
		return nil // unassigned approval; the next pass retries
	}
	tag, err := w.H.DB.Exec(ctx, `
		UPDATE ticket_approvals SET due_at = now() + ($2 || ' hours')::interval, notified_at = now()
		WHERE id = $1 AND status = 'pending' AND due_at < now()`,
		o.ApprovalID, strconv.Itoa(o.Chain[o.Level-1].SLAHours))
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, _ = w.H.DB.Exec(ctx, `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT t.org_id, $2, 'approval',
		       'Reminder: approval SLA exceeded — ' || t.subject,
		       'This request is waiting on you as the final approver. Please decide so the employee is not blocked.',
		       '/requests'
		FROM tickets t WHERE t.id = $1`, o.TicketID, o.ApproverID)
	return nil
}
