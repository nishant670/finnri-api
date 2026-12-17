package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

type guestJoinScene struct {
	t          *testing.T
	router     *gin.Engine
	ownerToken string
	group      models.SplitGroup
	invite     string
}

func newGuestJoinScene(t *testing.T, friendIDs func(scene guestJoinScene) []uint) guestJoinScene {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	scene := guestJoinScene{t: t, router: smokeRouter(t)}
	_, scene.ownerToken = createPaidBillingTestUserSession(t)
	ids := []uint{}
	if friendIDs != nil {
		ids = friendIDs(scene)
	}
	scene.group = performJSONRequest[models.SplitGroup](
		t, scene.router, http.MethodPost, "/v1/split/groups", scene.ownerToken,
		map[string]any{"name": "Goa trip", "kind": "trip", "friend_ids": ids}, http.StatusCreated,
	)
	link := performJSONRequest[splitGroupInviteResponse](
		t, scene.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", scene.group.ID),
		scene.ownerToken, nil, http.StatusOK,
	)
	scene.invite = link.Token
	return scene
}

func (scene guestJoinScene) friend(name string) models.SplitFriend {
	scene.t.Helper()
	return performJSONRequest[models.SplitFriend](
		scene.t, scene.router, http.MethodPost, "/v1/split/friends", scene.ownerToken,
		map[string]any{"name": name}, http.StatusCreated,
	)
}

// guest is a signed-in guest still carrying the name the server made up.
func (scene guestJoinScene) guest(suffix string) (models.User, string) {
	scene.t.Helper()
	user, token := createPaidBillingTestUserSession(scene.t)
	if err := database.DB.Model(&user).Updates(map[string]any{
		"username": "Guest_" + suffix, "is_guest": true, "email": nil, "device_id": "web_" + generateUUID(),
	}).Error; err != nil {
		scene.t.Fatalf("make guest: %v", err)
	}
	return user, token
}

func (scene guestJoinScene) join(token string, body any) splitGroupInviteAcceptResponse {
	scene.t.Helper()
	return performJSONRequest[splitGroupInviteAcceptResponse](
		scene.t, scene.router, http.MethodPost, fmt.Sprintf("/v1/split/invites/%s/accept", scene.invite),
		token, body, http.StatusOK,
	)
}

func (scene guestJoinScene) groupFor(token string) *models.SplitGroup {
	scene.t.Helper()
	groups := performJSONRequest[[]models.SplitGroup](
		scene.t, scene.router, http.MethodGet, "/v1/split/groups", token, nil, http.StatusOK,
	)
	for index := range groups {
		if groups[index].ID == scene.group.ID {
			return &groups[index]
		}
	}
	return nil
}

func (scene guestJoinScene) names(token string) string {
	scene.t.Helper()
	group := scene.groupFor(token)
	if group == nil {
		scene.t.Fatal("the group should be readable")
	}
	names := []string{}
	for _, member := range group.ViewerMembers {
		if !member.IsViewer {
			names = append(names, member.Name)
		}
	}
	return strings.Join(names, ", ")
}

func TestGuestJoinsUnderTheNameTheyGive(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	first, firstToken := scene.guest("59d8f84f")
	joined := scene.join(firstToken, map[string]any{"display_name": "  Rahul   Verma "})
	if joined.Friend.Name != "Rahul Verma" || joined.User == nil || joined.User.Username != "Rahul Verma" {
		t.Fatalf("a guest joins as the name they typed, got friend %q user %#v", joined.Friend.Name, joined.User)
	}
	if got := scene.names(scene.ownerToken); got != "Rahul Verma" {
		t.Fatalf("owner sees %q", got)
	}

	// Usernames are unique across all of Finnri. Somebody else's Rahul must
	// not stop this one joining, and two in one group must read differently.
	_, secondToken := scene.guest("1a2b3c4d")
	second := scene.join(secondToken, map[string]any{"display_name": "rahul verma"})
	if second.Friend.ID == joined.Friend.ID {
		t.Fatal("a second Rahul must not take over the first one's row")
	}
	if second.Friend.Name != "rahul verma 2" {
		t.Fatalf("two people of one name need telling apart, got %q", second.Friend.Name)
	}
	var row models.SplitFriend
	if err := database.DB.First(&row, joined.Friend.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.LinkedUserID == nil || *row.LinkedUserID != first.ID {
		t.Fatalf("the first row still stands for the first guest, got %v", row.LinkedUserID)
	}
	if scene.groupFor(firstToken) == nil {
		t.Fatal("the first guest is still in the group")
	}
}

func TestJoiningWithoutANameStillWorks(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	_, token := scene.guest("59d8f84f")
	for _, body := range []any{nil, map[string]any{}, map[string]any{"display_name": "   "}} {
		if joined := scene.join(token, body); joined.Friend.Name != "Guest_59d8f84f" || joined.User != nil {
			t.Fatalf("an older client joins as before, got %q %#v", joined.Friend.Name, joined.User)
		}
	}
	// Naming yourself afterwards reaches the people you joined.
	performJSONRequest[map[string]any](
		t, scene.router, http.MethodPut, "/v1/user", token, map[string]any{"username": "Meera"}, http.StatusOK,
	)
	if got := scene.names(scene.ownerToken); got != "Meera" {
		t.Fatalf("the owner should read the name they chose, got %q", got)
	}
}

func TestAChosenNameIsNotReplacedByAJoin(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	user, token := createPaidBillingTestUserSession(t)
	if err := database.DB.Model(&user).Update("username", "Asha Rao").Error; err != nil {
		t.Fatal(err)
	}
	joined := scene.join(token, map[string]any{"display_name": "Somebody Else"})
	if joined.Friend.Name != "Asha Rao" || joined.User != nil {
		t.Fatalf("an account's own name stands, got %q", joined.Friend.Name)
	}
}

func TestGuestTakesTheRowTheOwnerMadeForThem(t *testing.T) {
	var saved models.SplitFriend
	scene := newGuestJoinScene(t, func(scene guestJoinScene) []uint {
		saved = scene.friend("Rahul")
		return []uint{saved.ID}
	})
	_, token := scene.guest("59d8f84f")
	if joined := scene.join(token, map[string]any{"display_name": "rahul"}); joined.Friend.ID != saved.ID || joined.Friend.Name != "Rahul" {
		t.Fatalf("the guest is the Rahul the owner added, got row %d %q", joined.Friend.ID, joined.Friend.Name)
	}
}

// A guest's name is only what they typed. It must not open the money the owner
// shares one-on-one with the person of that name.
func TestGuestNameDoesNotOpenAnotherPersonsHistory(t *testing.T) {
	var saved models.SplitFriend
	scene := newGuestJoinScene(t, func(scene guestJoinScene) []uint {
		saved = scene.friend("Rahul")
		return []uint{saved.ID}
	})
	performJSONRequest[models.SplitBill](
		t, scene.router, http.MethodPost, "/v1/split/bills", scene.ownerToken,
		map[string]any{
			"title": "Private dinner", "total_amount": "900.00", "currency": "INR", "date": "2026-12-01",
			"participants": []map[string]any{
				{"friend_id": saved.ID, "share_amount": "450.00", "direction": splitDirectionFriendOwesUser},
			},
		}, http.StatusCreated,
	)
	_, token := scene.guest("59d8f84f")
	if joined := scene.join(token, map[string]any{"display_name": "Rahul"}); joined.Friend.ID == saved.ID {
		t.Fatal("typing a name must not link a guest to somebody's private ledger")
	}
	if bills := performJSONRequest[[]models.SplitBill](
		t, scene.router, http.MethodGet, "/v1/split/bills", token, nil, http.StatusOK,
	); len(bills) != 0 {
		t.Fatalf("the guest should see no bill from outside the group, got %#v", bills)
	}
}

func TestRemovingAMemberEndsTheirAccess(t *testing.T) {
	remove := map[string]func(scene guestJoinScene, friendID uint){
		"taken off the group": func(scene guestJoinScene, friendID uint) {
			performJSONRequest[models.SplitGroup](
				scene.t, scene.router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", scene.group.ID), scene.ownerToken,
				map[string]any{"name": "Goa trip", "kind": "trip", "friend_ids": []uint{}, "removed_friend_ids": []uint{friendID}}, http.StatusOK,
			)
		},
		"friend archived": func(scene guestJoinScene, friendID uint) {
			performJSONRequest[map[string]any](
				scene.t, scene.router, http.MethodDelete, fmt.Sprintf("/v1/split/friends/%d", friendID), scene.ownerToken, nil, http.StatusOK,
			)
		},
	}
	for name, removeMember := range remove {
		t.Run(name, func(t *testing.T) {
			scene := newGuestJoinScene(t, nil)
			_, token := scene.guest("59d8f84f")
			joined := scene.join(token, map[string]any{"display_name": "Rahul"})
			removeMember(scene, joined.Friend.ID)
			if scene.groupFor(token) != nil {
				t.Fatal("somebody the owner removed must not go on reading the group")
			}
			// The link still works for them: removal is not a ban.
			scene.join(token, nil)
			if scene.groupFor(token) == nil {
				t.Fatal("joining again should bring the group back")
			}
		})
	}
}

func TestRemovingADuplicateRowKeepsTheMember(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	user, token := scene.guest("59d8f84f")
	joined := scene.join(token, map[string]any{"display_name": "Rahul"})
	twin := scene.friend("Rahul (office)")
	if err := database.DB.Model(&models.SplitFriend{}).Where("id = ?", twin.ID).Update("linked_user_id", user.ID).Error; err != nil {
		t.Fatal(err)
	}
	for _, save := range []struct{ ids, removed []uint }{
		{ids: []uint{joined.Friend.ID, twin.ID}, removed: []uint{}},
		{ids: []uint{joined.Friend.ID}, removed: []uint{twin.ID}},
	} {
		performJSONRequest[models.SplitGroup](
			t, scene.router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", scene.group.ID), scene.ownerToken,
			map[string]any{"name": "Goa trip", "kind": "trip", "friend_ids": save.ids, "removed_friend_ids": save.removed}, http.StatusOK,
		)
	}
	if scene.groupFor(token) == nil {
		t.Fatal("taking off a duplicate must not shut the person out")
	}
}

func TestLongHindiNamesAreCutBetweenLetters(t *testing.T) {
	name := normalizeGoogleDisplayName(strings.Repeat("क", 80))
	if len([]rune(name)) != 60 || strings.ContainsRune(name, '\uFFFD') {
		t.Fatalf("got %d characters: %q", len([]rune(name)), name)
	}
}
