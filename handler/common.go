package handler

import (
	"net/http"
	"operations/services"
)

type Handler struct{ DB *services.Pool }

func principal(r *http.Request) services.Principal {
	p, _ := services.FromContext(r.Context())
	return p
}

func ownScope(p services.Principal) bool { return p.Role.IsFieldStaff() }

func validStatus(s string, allowed ...string) bool {
	for _, a := range allowed {
		if s == a {
			return true
		}
	}
	return false
}
