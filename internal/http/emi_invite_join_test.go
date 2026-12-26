package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// newNicknamedEMI is an EMI for somebody the owner saved as "Tester" with no
// phone or email, and the link the owner sends them.
func newNicknamedEMI(t *testing.T) (emiPayerFixture, cardEMIPlanResponse, string) {
	t.Helper()
	f := newEMIPayerFixture(t)
	f.friend = performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken,
		map[string]any{"name": "Tester"}, http.StatusCreated,
	)
	created := f.addPayer(t, nil)
	link := performJSONRequest[splitGroupInviteResponse](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", created.Payer.GroupID),
		f.ownerToken, nil, http.StatusOK,
	)
	return f, created, link.Token
}

func joinByLink(t *testing.T, router *gin.Engine, invite, token string) splitGroupInviteAcceptResponse {
	t.Helper()
	return performJSONRequest[splitGroupInviteAcceptResponse](
		t, router, http.MethodPost, fmt.Sprintf("/v1/split/invites/%s/accept", invite), token, nil, http.StatusOK,
	)
}

func TestWhoeverOpensAnEMILinkIsTheFriendItWasSentTo(t *testing.T) {
	f, created, invite := newNicknamedEMI(t)

	joiner, joinerToken := createPaidBillingTestUserSession(t)
	joined := joinByLink(t, f.router, invite, joinerToken)
	if joined.Friend.ID != f.friend.ID || joined.Friend.Name != "Tester" {
		t.Fatalf("joined as row %d %q, want the owner's Tester (%d)", joined.Friend.ID, joined.Friend.Name, f.friend.ID)
	}
	if got := len(emiNotifications(t, joiner.ID, emiNotificationRequest)); got != 1 {
		t.Fatalf("the request to accept the EMI should be sent once, got %d", got)
	}
	performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/accept", created.Payer.ID),
		joinerToken, nil, http.StatusOK,
	)

	// The link stays live. The next person to open it is not Tester as well.
	_, otherToken := createPaidBillingTestUserSession(t)
	if other := joinByLink(t, f.router, invite, otherToken); other.Friend.ID == f.friend.ID {
		t.Fatal("a second person took the friend's place")
	}
}

func TestAnEMILinkDoesNotOpenBillsFromOutsideIt(t *testing.T) {
	f, _, invite := newNicknamedEMI(t)
	performJSONRequest[models.SplitBill](
		t, f.router, http.MethodPost, "/v1/split/bills", f.ownerToken,
		map[string]any{
			"title": "Private dinner", "total_amount": "900.00", "currency": "INR", "date": "2026-08-01",
			"participants": []map[string]any{
				{"friend_id": f.friend.ID, "share_amount": "450.00", "direction": splitDirectionFriendOwesUser},
			},
		}, http.StatusCreated,
	)
	_, joinerToken := createPaidBillingTestUserSession(t)
	if joined := joinByLink(t, f.router, invite, joinerToken); joined.Friend.ID == f.friend.ID {
		t.Fatal("a link that can be passed on must not open the friend's other bills")
	}
}

// Once the friend has said no, a link still lying around must not make its
// next reader the person who said it.
func TestAnEMILinkGivesNobodyAPlaceOnceDeclined(t *testing.T) {
	f, created, invite := newNicknamedEMI(t)
	if err := database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", created.Payer.ID).
		Update("status", models.EMIPayerDeclined).Error; err != nil {
		t.Fatal(err)
	}
	_, joinerToken := createPaidBillingTestUserSession(t)
	if joined := joinByLink(t, f.router, invite, joinerToken); joined.Friend.ID == f.friend.ID {
		t.Fatal("a declined EMI is not waiting for anybody")
	}
}
