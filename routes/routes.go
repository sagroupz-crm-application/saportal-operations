package routes

import (
	"net/http"
	"operations/handler"
	"operations/services"
)

func New(h *handler.Handler, jwtm *services.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Health("operations"))
	mux.HandleFunc("GET /openapi.yaml", OpenAPI)
	operationsAuth := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "operations")(next))
	}
	moduleBuilderAuth := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "module_builder")(next))
	}
	admin := RequireRole(services.RoleSuperAdmin, services.RoleHRAdmin)
	managers := RequireRole(services.RoleSuperAdmin, services.RoleHRAdmin, services.RoleMD, services.RoleManager, services.RoleLead)
	secure := func(method, path string, fn http.HandlerFunc) { mux.Handle(method+" "+path, operationsAuth(fn)) }
	privileged := func(method, path string, fn http.HandlerFunc) {
		mux.Handle(method+" "+path, operationsAuth(managers(fn)))
	}
	moduleSecure := func(method, path string, fn http.HandlerFunc) { mux.Handle(method+" "+path, moduleBuilderAuth(fn)) }

	moduleSecure("GET", "/api/v1/modules", h.ListModules)
	mux.Handle("POST /api/v1/modules", moduleBuilderAuth(admin(http.HandlerFunc(h.CreateModule))))
	mux.Handle("PATCH /api/v1/modules/{id}", moduleBuilderAuth(admin(http.HandlerFunc(h.UpdateModule))))
	mux.Handle("DELETE /api/v1/modules/{id}", moduleBuilderAuth(admin(http.HandlerFunc(h.DeleteModule))))
	moduleSecure("GET", "/api/v1/modules/{slug}/records", h.ListRecords)
	moduleSecure("POST", "/api/v1/modules/{slug}/records", h.CreateRecord)
	moduleSecure("GET", "/api/v1/modules/{slug}/export", h.ExportRecords)
	moduleSecure("GET", "/api/v1/records/{id}", h.GetRecord)
	moduleSecure("PATCH", "/api/v1/records/{id}", h.UpdateRecord)
	moduleSecure("DELETE", "/api/v1/records/{id}", h.DeleteRecord)

	moduleSecure("GET", "/api/v1/automation-rules", h.ListAutomationRules)
	mux.Handle("POST /api/v1/automation-rules", moduleBuilderAuth(admin(http.HandlerFunc(h.CreateAutomationRule))))
	mux.Handle("PATCH /api/v1/automation-rules/{id}", moduleBuilderAuth(admin(http.HandlerFunc(h.UpdateAutomationRule))))
	mux.Handle("DELETE /api/v1/automation-rules/{id}", moduleBuilderAuth(admin(http.HandlerFunc(h.DeleteAutomationRule))))
	moduleSecure("GET", "/api/v1/automation-logs", h.ListAutomationLogs)

	secure("GET", "/api/v1/orders", h.ListOrders)
	secure("POST", "/api/v1/orders", h.CreateOrder)
	secure("GET", "/api/v1/orders/export", h.ExportOrders)
	secure("GET", "/api/v1/orders/{id}", h.GetOrder)
	privileged("PATCH", "/api/v1/orders/{id}", h.UpdateOrderStatus)
	secure("POST", "/api/v1/orders/{id}/payments", h.CollectPayment)
	secure("GET", "/api/v1/payments", h.ListPayments)

	secure("GET", "/api/v1/service-orders", h.ListServiceOrders)
	privileged("POST", "/api/v1/service-orders", h.CreateServiceOrder)
	secure("GET", "/api/v1/service-orders/{id}", h.GetServiceOrder)
	secure("PATCH", "/api/v1/service-orders/{id}", h.UpdateServiceOrder)
	privileged("POST", "/api/v1/service-orders/{id}/assign", h.AssignServiceOrder)
	privileged("POST", "/api/v1/service-orders/{id}/auto-assign", h.AutoAssignServiceOrder)
	privileged("GET", "/api/v1/technicians", h.RecommendTechnicians)
	privileged("POST", "/api/v1/user-skills", h.AddUserSkill)
	privileged("DELETE", "/api/v1/user-skills/{id}", h.DeleteUserSkill)
	secure("GET", "/api/v1/user-skills", h.ListUserSkills)

	// Report & Bug tracker — any authenticated user can report and follow up;
	// deliberately no feature gate so bug reporting works on every workspace.
	bugsAuth := func(next http.Handler) http.Handler { return Authn(jwtm)(next) }
	mux.Handle("GET /api/v1/bug-reports", bugsAuth(http.HandlerFunc(h.ListBugReports)))
	mux.Handle("POST /api/v1/bug-reports", bugsAuth(http.HandlerFunc(h.CreateBugReport)))
	mux.Handle("GET /api/v1/bug-reports/{id}", bugsAuth(http.HandlerFunc(h.GetBugReport)))
	mux.Handle("PATCH /api/v1/bug-reports/{id}", bugsAuth(http.HandlerFunc(h.UpdateBugReport)))
	mux.Handle("DELETE /api/v1/bug-reports/{id}", bugsAuth(http.HandlerFunc(h.DeleteBugReport)))
	mux.Handle("GET /api/v1/bug-reports/{id}/comments", bugsAuth(http.HandlerFunc(h.ListBugComments)))
	mux.Handle("POST /api/v1/bug-reports/{id}/comments", bugsAuth(http.HandlerFunc(h.AddBugComment)))

	// Request tickets — any authenticated user can raise and track requests;
	// request-type configuration is admin-only.
	ticketAuth := func(next http.Handler) http.Handler { return Authn(jwtm)(next) }
	ticketAdmin := RequireRole(services.RoleSuperAdmin, services.RoleHRAdmin)
	mux.Handle("GET /api/v1/request-types", ticketAuth(http.HandlerFunc(h.ListRequestTypes)))
	mux.Handle("POST /api/v1/request-types", ticketAuth(ticketAdmin(http.HandlerFunc(h.CreateRequestType))))
	mux.Handle("PATCH /api/v1/request-types/{id}", ticketAuth(ticketAdmin(http.HandlerFunc(h.UpdateRequestType))))
	mux.Handle("GET /api/v1/tickets", ticketAuth(http.HandlerFunc(h.ListTickets)))
	mux.Handle("POST /api/v1/tickets", ticketAuth(http.HandlerFunc(h.CreateTicket)))
	mux.Handle("GET /api/v1/tickets/{id}", ticketAuth(http.HandlerFunc(h.GetTicket)))
	mux.Handle("POST /api/v1/tickets/{id}/decision", ticketAuth(http.HandlerFunc(h.DecideTicket)))
	mux.Handle("POST /api/v1/tickets/{id}/cancel", ticketAuth(http.HandlerFunc(h.CancelTicket)))
	mux.Handle("POST /api/v1/tickets/{id}/close", ticketAuth(http.HandlerFunc(h.CloseTicket)))
	return Chain(mux, Logger, CORS)
}
