package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLeadStatusesMatchDatabaseConstraint(t *testing.T) {
	// Migration 068: leads.status CHECK (NEW, CONTACTED, CLOSED_WON, CLOSED_LOST).
	for _, status := range []string{"NEW", "CONTACTED", "CLOSED_WON", "CLOSED_LOST"} {
		if !validLeadStatus(status) {
			t.Errorf("validLeadStatus(%q) = false, want true", status)
		}
	}
	for _, status := range []string{"PROPOSAL_SENT", "PROPOSAL", "LOST", ""} {
		if validLeadStatus(status) {
			t.Errorf("validLeadStatus(%q) = true, want false", status)
		}
	}
}

func TestUpdateLeadStatusRejectsProposalSent(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil, "")
	req := httptest.NewRequest(http.MethodPut, "/api/v1/leads/1/status",
		strings.NewReader(`{"status":"PROPOSAL_SENT"}`))
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()

	h.updateLeadStatus(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}

	// The store must also fail closed, not rely on the database check
	// constraint surfacing as a 500.
	if _, err := NewStore(nil).UpdateLeadStatus(context.Background(), 1, "PROPOSAL_SENT"); err == nil {
		t.Fatal("store accepted PROPOSAL_SENT")
	}
}

func TestAdminLeadJSONUsesBackendFieldNames(t *testing.T) {
	biz := "Acme"
	raw, err := json.Marshal(AdminLead{
		ID:           7,
		Name:         "Davin",
		Whatsapp:     "+6281234567890",
		BusinessName: &biz,
		Status:       "CONTACTED",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["whatsapp"] != "+6281234567890" {
		t.Errorf("whatsapp = %v", out["whatsapp"])
	}
	if out["businessName"] != "Acme" {
		t.Errorf("businessName = %v", out["businessName"])
	}
	if out["status"] != "CONTACTED" {
		t.Errorf("status = %v", out["status"])
	}
	// The UI contract is whatsapp/businessName/status. Do not silently
	// fabricate email/phone/serviceOfInterest fields the DB does not store.
	for _, invented := range []string{"email", "phone", "serviceOfInterest"} {
		if _, ok := out[invented]; ok {
			t.Errorf("unexpected invented field %q in lead response", invented)
		}
	}
}
