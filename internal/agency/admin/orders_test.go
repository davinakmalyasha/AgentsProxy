package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseOptionalStringDistinguishesAbsentFromNull(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantSet   bool
		wantValue *string
	}{
		{name: "absent", body: `{"status":"PROCESSING"}`},
		{name: "explicit null", body: `{"status":"PROCESSING","handoffUrl":null}`, wantSet: true},
		{name: "value", body: `{"status":"PROCESSING","handoffUrl":"https://handoff.example/x"}`, wantSet: true, wantValue: strPtr("https://handoff.example/x")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body struct {
				Status     string          `json:"status"`
				HandoffURL json.RawMessage `json:"handoffUrl"`
			}
			if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
				t.Fatal(err)
			}
			value, set, err := parseOptionalString(body.HandoffURL)
			if err != nil {
				t.Fatal(err)
			}
			if set != tc.wantSet {
				t.Fatalf("set = %v, want %v", set, tc.wantSet)
			}
			if tc.wantValue == nil {
				if value != nil {
					t.Fatalf("value = %q, want nil", *value)
				}
				return
			}
			if value == nil || *value != *tc.wantValue {
				t.Fatalf("value = %v, want %q", value, *tc.wantValue)
			}
		})
	}
}

func TestAdminOrderDetailJSONKeepsProjectSlugAndFullShape(t *testing.T) {
	detail := &AdminOrderDetail{
		AdminOrder: AdminOrder{
			ID:          "order-1",
			Status:      "PROCESSING",
			CurrentStep: 2,
			Package:     OrderPackage{ID: 3, Name: "Growth"},
			Project:     &OrderProject{ID: 4, Title: "Acme", Slug: "acme"},
		},
		Payments: []OrderPayment{{ID: "pay-1", PaymentMethod: "MANUAL", PaymentStatus: "UNPAID"}},
	}
	detail.LeadFull.ID = 9
	detail.LeadFull.Name = "Davin"
	detail.LeadFull.Whatsapp = "+6281234567890"
	detail.LeadFull.BusinessName = strPtr("Acme")
	detail.Lead = OrderLead{ID: 9, Name: "Davin", Whatsapp: "+6281234567890", BusinessName: detail.LeadFull.BusinessName}

	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	project, ok := out["Project"].(map[string]any)
	if !ok {
		t.Fatalf("Project missing from detail: %s", raw)
	}
	if project["slug"] != "acme" {
		t.Fatalf("Project.slug = %v, want acme", project["slug"])
	}
	lead, ok := out["Lead"].(map[string]any)
	if !ok {
		t.Fatalf("Lead missing from detail: %s", raw)
	}
	if lead["whatsapp"] != "+6281234567890" || lead["businessName"] != "Acme" {
		t.Fatalf("Lead shape = %v", lead)
	}
	if _, ok := out["Payments"].([]any); !ok {
		t.Fatalf("Payments missing from detail: %s", raw)
	}
	if _, ok := out["Package"].(map[string]any); !ok {
		t.Fatalf("Package missing from detail: %s", raw)
	}
}

func TestUpdateOrderStatusRejectsInvalidStatusBeforeStore(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil, "")
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/orders/order-1/status",
		strings.NewReader(`{"status":"PROPOSAL_SENT"}`))
	req.SetPathValue("id", "order-1")
	rec := httptest.NewRecorder()

	h.updateOrderStatus(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
}

func strPtr(value string) *string { return &value }

func TestUpdateOrderStatusPreservesHandoffAndReturnsFullDetail(t *testing.T) {
	pool, ctx := adminTestDB(t)
	store := NewStore(pool)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	var leadID, packageID int64
	if err := pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name)
		VALUES ('Order Detail Test', $1, 'Acme') RETURNING id`,
		"+62811"+suffix).Scan(&leadID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO packages (name, slug, price)
		VALUES ('Order Detail Package', $1, 1500000) RETURNING id`,
		"order-detail-"+suffix).Scan(&packageID); err != nil {
		t.Fatal(err)
	}
	var orderID string
	if err := pool.QueryRow(ctx, `INSERT INTO orders
		(lead_id, package_id, total_amount, brief_data, agreed_to_terms_at, status, current_step, handoff_url)
		VALUES ($1, $2, 1500000, '{}', now(), 'PENDING_PAYMENT', 1, 'https://handoff.example/original')
		RETURNING id::text`, leadID, packageID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projects
		(order_id, title, slug, client_name, category, description, duration)
		VALUES ($1, 'Acme', $2, 'Acme', 'SERVICES', 'desc', 'TBD')`,
		orderID, "acme-"+suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO payments (order_id, payment_method, payment_status)
		VALUES ($1, 'MANUAL', 'UNPAID')`, orderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM payments WHERE order_id = $1`, orderID)
		_, _ = pool.Exec(bg, `DELETE FROM projects WHERE order_id = $1`, orderID)
		_, _ = pool.Exec(bg, `DELETE FROM orders WHERE id = $1`, orderID)
		_, _ = pool.Exec(bg, `DELETE FROM leads WHERE id = $1`, leadID)
		_, _ = pool.Exec(bg, `DELETE FROM packages WHERE id = $1`, packageID)
	})

	detail, err := store.UpdateOrderStatus(ctx, orderID, OrderStatusUpdate{Status: "PROCESSING"})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Status != "PROCESSING" || detail.CurrentStep != 2 {
		t.Fatalf("status/step = %s/%d", detail.Status, detail.CurrentStep)
	}
	if detail.HandoffURL == nil || *detail.HandoffURL != "https://handoff.example/original" {
		t.Fatalf("handoff URL was wiped by a status-only update: %v", detail.HandoffURL)
	}
	if detail.Lead.ID != leadID || detail.Lead.Whatsapp == "" {
		t.Fatalf("lead shape = %+v", detail.Lead)
	}
	if detail.Package.ID != packageID || detail.Project == nil || detail.Project.Slug != "acme-"+suffix {
		t.Fatalf("package/project shape = %+v / %+v", detail.Package, detail.Project)
	}
	if len(detail.Payments) != 1 {
		t.Fatalf("payments = %d, want 1", len(detail.Payments))
	}

	newURL := "https://handoff.example/updated"
	detail, err = store.UpdateOrderStatus(ctx, orderID, OrderStatusUpdate{
		Status: "PROCESSING", HandoffURL: &newURL, SetHandoffURL: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.HandoffURL == nil || *detail.HandoffURL != newURL {
		t.Fatalf("explicit handoff update = %v", detail.HandoffURL)
	}

	detail, err = store.UpdateOrderStatus(ctx, orderID, OrderStatusUpdate{
		Status: "PROCESSING", SetHandoffURL: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.HandoffURL != nil {
		t.Fatalf("explicit null should clear handoff, got %q", *detail.HandoffURL)
	}
}
