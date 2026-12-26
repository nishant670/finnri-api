package http

import (
	"fmt"
	"net/http"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// BUG-4: add screens other than Splits listed a friend's EMI group and got a
// bare 409 when a bill went in it. The groups list now says which groups
// hold an EMI, by the same rule the 409 uses.
func TestSplitGroupsListSaysWhichHoldAnEMI(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	emiGroupID := created.Payer.GroupID

	ordinary := performJSONRequest[models.SplitGroup](t, f.router, http.MethodPost, "/v1/split/groups", f.ownerToken,
		map[string]any{"name": "Flat", "kind": "home", "friend_ids": []uint{f.friend.ID}}, http.StatusCreated)

	holds := func(token string) map[uint]bool {
		t.Helper()
		groups := performJSONRequest[[]map[string]any](t, f.router, http.MethodGet, "/v1/split/groups", token, nil, http.StatusOK)
		out := map[uint]bool{}
		for _, group := range groups {
			id := uint(group["id"].(float64))
			value, present := group["holds_emi"]
			out[id] = present && value == true
		}
		return out
	}
	assert := func(label string, got map[uint]bool, wantEMI bool) {
		t.Helper()
		if rule := splitGroupHoldsEMIOrFail(t, emiGroupID); rule != wantEMI {
			t.Fatalf("%s: the 409 rule says %v, want %v", label, rule, wantEMI)
		}
		if got[emiGroupID] != wantEMI || got[ordinary.ID] {
			t.Fatalf("%s: holds_emi = %v, want EMI group %d=%v and group %d=false", label, got, emiGroupID, wantEMI, ordinary.ID)
		}
	}

	// Asked, not yet answered: already the plan's group.
	assert("pending", holds(f.ownerToken), true)
	// Accepted: the member's own list says the same.
	f.accept(t, created.Payer.ID)
	assert("accepted", holds(f.ownerToken), true)
	if got := holds(f.rahulToken); !got[emiGroupID] {
		t.Fatalf("Rahul's list: holds_emi = %v, want group %d=true", got, emiGroupID)
	}

	// A payer that is over but still has months on record keeps the group.
	if err := database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", created.Payer.ID).
		Update("status", models.EMIPayerDeclined).Error; err != nil {
		t.Fatal(err)
	}
	var dues int64
	database.DB.Model(&models.EMIPayerDue{}).Where("payer_id = ?", created.Payer.ID).Count(&dues)
	if dues == 0 {
		noInstallment := uint(987654)
		if err := database.DB.Create(&models.EMIPayerDue{
			PayerID: created.Payer.ID, InstallmentID: &noInstallment, Seq: 1, PayBy: "2026-08-05", Amount: 50000,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	assert("declined, months on record", holds(f.ownerToken), true)

	// With no month on record either, it is an ordinary group again.
	if err := database.DB.Where("payer_id = ?", created.Payer.ID).Delete(&models.EMIPayerDue{}).Error; err != nil {
		t.Fatal(err)
	}
	assert("declined, no months", holds(f.ownerToken), false)

	// A save of the group answers with the flag too, so an app that keeps the
	// saved copy doesn't lose it.
	saved := performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", ordinary.ID), f.ownerToken,
		map[string]any{"name": "Flat 2", "kind": "home", "friend_ids": []uint{f.friend.ID}}, http.StatusOK)
	if _, present := saved["holds_emi"]; present {
		t.Fatalf("ordinary group saved with holds_emi: %v", saved["holds_emi"])
	}
}

func splitGroupHoldsEMIOrFail(t *testing.T, groupID uint) bool {
	t.Helper()
	holds, err := splitGroupHoldsEMI(database.DB, groupID)
	if err != nil {
		t.Fatal(err)
	}
	return holds
}
