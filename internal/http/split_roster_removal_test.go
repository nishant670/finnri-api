package http

import (
	"fmt"
	"net/http"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// rosterScene is a group the owner made with one saved friend, which somebody
// else then joined by invite link after the owner's screen had loaded.
type rosterScene struct {
	guestJoinScene
	saved       models.SplitFriend
	joiner      models.SplitFriend
	joinerToken string
}

func newRosterScene(t *testing.T) rosterScene {
	t.Helper()
	var saved models.SplitFriend
	scene := newGuestJoinScene(t, func(scene guestJoinScene) []uint {
		saved = scene.friend("Asha")
		return []uint{saved.ID}
	})
	_, token := scene.guest("59d8f84f")
	joined := scene.join(token, map[string]any{"display_name": "Rahul"})
	return rosterScene{guestJoinScene: scene, saved: saved, joiner: joined.Friend, joinerToken: token}
}

// save is the owner's group editor, sent from a screen loaded before Rahul
// joined: friend_ids still lists only Asha.
func (scene rosterScene) save(body map[string]any) models.SplitGroup {
	scene.t.Helper()
	payload := map[string]any{"name": "Goa trip", "kind": "trip"}
	for key, value := range body {
		payload[key] = value
	}
	return performJSONRequest[models.SplitGroup](
		scene.t, scene.router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", scene.group.ID),
		scene.ownerToken, payload, http.StatusOK,
	)
}

func (scene rosterScene) onRoster(friendID uint) bool {
	scene.t.Helper()
	var count int64
	if err := database.DB.Model(&models.SplitGroupMember{}).
		Where("group_id = ? AND friend_id = ?", scene.group.ID, friendID).
		Count(&count).Error; err != nil {
		scene.t.Fatal(err)
	}
	return count > 0
}

func TestStaleGroupSaveKeepsSomebodyWhoJoinedSince(t *testing.T) {
	scene := newRosterScene(t)
	scene.save(map[string]any{"name": "Goa trip 2026", "friend_ids": []uint{scene.saved.ID}, "removed_friend_ids": []uint{}})
	if !scene.onRoster(scene.joiner.ID) {
		t.Fatal("somebody who joined after the owner's screen loaded must stay on the roster")
	}
	if !scene.onRoster(scene.saved.ID) {
		t.Fatal("the listed friend stays")
	}
	if scene.groupFor(scene.joinerToken) == nil {
		t.Fatal("the late joiner must keep reading the group")
	}
	if got := scene.names(scene.ownerToken); got != "Asha, Rahul" {
		t.Fatalf("the owner should still see both members, got %q", got)
	}
}

func TestStaleGroupSaveStillAddsNewFriends(t *testing.T) {
	scene := newRosterScene(t)
	newcomer := scene.friend("Meera")
	scene.save(map[string]any{"friend_ids": []uint{scene.saved.ID, newcomer.ID}, "removed_friend_ids": []uint{}})
	for _, friendID := range []uint{scene.saved.ID, scene.joiner.ID, newcomer.ID} {
		if !scene.onRoster(friendID) {
			t.Fatalf("friend %d should be on the roster", friendID)
		}
	}
}

func TestExplicitRemovalEndsAccess(t *testing.T) {
	scene := newRosterScene(t)
	scene.save(map[string]any{"friend_ids": []uint{scene.saved.ID}, "removed_friend_ids": []uint{scene.joiner.ID}})
	if scene.onRoster(scene.joiner.ID) {
		t.Fatal("a member the owner unticked leaves the roster")
	}
	if !scene.onRoster(scene.saved.ID) {
		t.Fatal("the listed friend stays")
	}
	if scene.groupFor(scene.joinerToken) != nil {
		t.Fatal("somebody the owner removed must not go on reading the group")
	}
}

func TestRemovalListedAndKeptStays(t *testing.T) {
	scene := newRosterScene(t)
	// A friend in both lists is kept, and an id that is not on the roster at
	// all is ignored rather than failing the save.
	scene.save(map[string]any{
		"friend_ids":         []uint{scene.saved.ID, scene.joiner.ID},
		"removed_friend_ids": []uint{scene.joiner.ID, 987654},
	})
	if !scene.onRoster(scene.joiner.ID) || scene.groupFor(scene.joinerToken) == nil {
		t.Fatal("a friend still listed stays in the group")
	}
}

// Builds 18–20 send only friend_ids. Their list may be stale, so the roster is
// rewritten from it as it always was, but nobody's own access is ended.
func TestOldClientGroupSaveRewritesRosterButKeepsAccess(t *testing.T) {
	scene := newRosterScene(t)
	scene.save(map[string]any{"friend_ids": []uint{scene.saved.ID}})
	if scene.onRoster(scene.joiner.ID) {
		t.Fatal("an old client's list is still the roster")
	}
	if scene.groupFor(scene.joinerToken) == nil {
		t.Fatal("an old client's stale list must not end the late joiner's access")
	}
	// Accepting the link again puts them back on the roster.
	scene.join(scene.joinerToken, nil)
	if !scene.onRoster(scene.joiner.ID) {
		t.Fatal("joining again should restore the roster row")
	}
}

// A signed-in account still on a generated `User_xxxxxxxx` joins under a name
// it types, exactly like a guest. That name must not claim the owner's row for
// somebody with private one-to-one money.
func TestGeneratedNameAccountCannotClaimAnotherPersonsHistory(t *testing.T) {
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
	user, token := createPaidBillingTestUserSession(t)
	if err := database.DB.Model(&user).Updates(map[string]any{"username": "User_1a2b3c4d", "is_guest": false}).Error; err != nil {
		t.Fatal(err)
	}
	joined := scene.join(token, map[string]any{"display_name": "Rahul"})
	if joined.Friend.ID == saved.ID {
		t.Fatal("a typed name must not link a generated-name account to somebody's private ledger")
	}
	if joined.User == nil || joined.User.Username != "Rahul" {
		t.Fatalf("the account still takes the name it typed, got %#v", joined.User)
	}
	if bills := performJSONRequest[[]models.SplitBill](
		t, scene.router, http.MethodGet, "/v1/split/bills", token, nil, http.StatusOK,
	); len(bills) != 0 {
		t.Fatalf("they should see no bill from outside the group, got %#v", bills)
	}
}

// The row the owner made for this group only, with no money outside it, is
// still theirs to claim by name.
func TestGeneratedNameAccountTakesTheRowMadeForTheGroup(t *testing.T) {
	var saved models.SplitFriend
	scene := newGuestJoinScene(t, func(scene guestJoinScene) []uint {
		saved = scene.friend("Rahul")
		return []uint{saved.ID}
	})
	user, token := createPaidBillingTestUserSession(t)
	if err := database.DB.Model(&user).Updates(map[string]any{"username": "User_1a2b3c4d", "is_guest": false}).Error; err != nil {
		t.Fatal(err)
	}
	if joined := scene.join(token, map[string]any{"display_name": "Rahul"}); joined.Friend.ID != saved.ID {
		t.Fatalf("the account is the Rahul the owner added, got row %d", joined.Friend.ID)
	}
}
