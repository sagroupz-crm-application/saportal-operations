package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestOrderCustomerFilter(t *testing.T) {
	t.Run("accepts a customer UUID", func(t *testing.T) {
		want := uuid.New()
		req := httptest.NewRequest("GET", "/api/v1/orders?customer_org_id="+want.String(), nil)
		got, err := orderCustomerFilter(req)
		if err != nil || got == nil || *got != want {
			t.Fatalf("got %v, %v; want %v", got, err, want)
		}
	})
	t.Run("allows an omitted filter", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/v1/orders", nil)
		got, err := orderCustomerFilter(req)
		if err != nil || got != nil {
			t.Fatalf("got %v, %v; want nil, nil", got, err)
		}
	})
	for _, raw := range []string{"not-a-uuid", uuid.Nil.String()} {
		t.Run("rejects "+raw, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/orders?customer_org_id="+raw, nil)
			if got, err := orderCustomerFilter(req); err == nil || got != nil {
				t.Fatalf("got %v, %v; want validation error", got, err)
			}
		})
	}
}
