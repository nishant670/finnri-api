package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// BUG-2: usernames are unique across all of Finnri, so a guest who types
// "Rahul" when six other Rahuls already exist is stored as `Rahul 7`. That
// counter is ours, not theirs: nobody should ever be shown it.

// someoneElseIsCalled makes an unrelated account that already holds a
// username, the way any common name is already taken on production.
func someoneElseIsCalled(t *testing.T, username string) models.User {
	t.Helper()
	user, _ := createPaidBillingTestUserSession(t)
	if err := database.DB.Model(&user).Update("username", username).Error; err != nil {
		t.Fatalf("name the other account: %v", err)
	}
	user.Username = username
	return user
}

func storedUser(t *testing.T, id uint) models.User {
	t.Helper()
	var user models.User
	if err := database.DB.First(&user, id).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

// shownUsername is the `username` a client reads for this account: every
// auth response and PUT /v1/user serialise the whole user.
func shownUsername(t *testing.T, id uint) string {
	t.Helper()
	encoded, err := json.Marshal(storedUser(t, id))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, leaked := decoded["display_name"]; leaked {
		t.Fatal("the display name rides in username; no second field")
	}
	name, _ := decoded["username"].(string)
	return name
}

func TestATypedNameIsShownAsTypedWhenItIsTakenElsewhere(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	for _, taken := range []string{"Rahul", "Rahul 2", "Rahul 3"} {
		someoneElseIsCalled(t, taken)
	}
	guest, token := scene.guest("59d8f84f")

	joined := scene.join(token, map[string]any{"display_name": "Rahul"})

	// The join response, the friend row and the owner's roster.
	if joined.User == nil || joined.User.Username != "Rahul" {
		t.Fatalf("the join hands back the name they typed, got %#v", joined.User)
	}
	if joined.Friend.Name != "Rahul" {
		t.Fatalf("the owner's row reads as typed, got %q", joined.Friend.Name)
	}
	if got := scene.names(scene.ownerToken); got != "Rahul" {
		t.Fatalf("the owner sees %q", got)
	}
	// The person's own profile (Home greeting, Profile, Edit Profile).
	if got := shownUsername(t, guest.ID); got != "Rahul" {
		t.Fatalf("their own profile reads %q", got)
	}
	// Uniqueness is kept underneath: the stored key still carries the counter.
	stored := storedUser(t, guest.ID)
	if stored.Username != "Rahul 4" || stored.DisplayName != "Rahul" {
		t.Fatalf("stored key %q, display %q", stored.Username, stored.DisplayName)
	}
	if got := displayNameForUser(stored); got != "Rahul" {
		t.Fatalf("copy the API writes (pushes, invites, owner names) uses %q", got)
	}
}

func TestTheJoinersNameReachesOtherMembersAsTyped(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	someoneElseIsCalled(t, "Rahul")
	// Rahul joins nameless first, so the owner's row still says Guest_…,
	// then names himself joining a second group: every generated row that
	// stands for him takes the typed name, not the stored key.
	_, token := scene.guest("59d8f84f")
	first := scene.join(token, nil)
	if !isGeneratedUsername(first.Friend.Name) {
		t.Fatalf("a nameless join keeps the generated name, got %q", first.Friend.Name)
	}
	// A second group of the same owner, with its own invite link.
	other := performJSONRequest[models.SplitGroup](
		t, scene.router, http.MethodPost, "/v1/split/groups", scene.ownerToken,
		map[string]any{"name": "Office lunch", "kind": "other", "friend_ids": []uint{}}, http.StatusCreated,
	)
	otherLink := performJSONRequest[splitGroupInviteResponse](
		t, scene.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", other.ID),
		scene.ownerToken, nil, http.StatusOK,
	)
	second := scene
	second.invite = otherLink.Token
	second.join(token, map[string]any{"display_name": "Rahul"})

	var row models.SplitFriend
	if err := database.DB.First(&row, first.Friend.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.Name != "Rahul" {
		t.Fatalf("the first owner's row now reads %q", row.Name)
	}

	// Rahul, now named, makes a group of his own and invites somebody: the
	// group's owner name everyone else reads is the typed one.
	group := performJSONRequest[models.SplitGroup](
		t, scene.router, http.MethodPost, "/v1/split/groups", token,
		map[string]any{"name": "Flat", "kind": "home", "friend_ids": []uint{}}, http.StatusCreated,
	)
	link := performJSONRequest[splitGroupInviteResponse](
		t, scene.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", group.ID),
		token, nil, http.StatusOK,
	)
	preview := performJSONRequest[map[string]any](
		t, scene.router, http.MethodGet, fmt.Sprintf("/v1/split/invites/%s", link.Token), scene.ownerToken, nil, http.StatusOK,
	)
	if preview["owner_name"] != "Rahul" {
		t.Fatalf("invite preview names the owner %v", preview["owner_name"])
	}
}

func TestTwoRahulsInOneGroupStayApart(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	someoneElseIsCalled(t, "Rahul")
	first, firstToken := scene.guest("59d8f84f")
	second, secondToken := scene.guest("1a2b3c4d")

	one := scene.join(firstToken, map[string]any{"display_name": "Rahul"})
	two := scene.join(secondToken, map[string]any{"display_name": "Rahul"})

	if one.Friend.ID == two.Friend.ID {
		t.Fatal("two people, two rows")
	}
	for _, check := range []struct {
		friend models.SplitFriend
		user   models.User
	}{{one.Friend, first}, {two.Friend, second}} {
		var row models.SplitFriend
		if err := database.DB.First(&row, check.friend.ID).Error; err != nil {
			t.Fatal(err)
		}
		if row.LinkedUserID == nil || *row.LinkedUserID != check.user.ID {
			t.Fatalf("row %d stands for user %v, want %d", row.ID, row.LinkedUserID, check.user.ID)
		}
	}
	// Inside the group the second one is told apart, as R2 intended, so a
	// "who paid" picker never shows two identical names. Each still sees
	// their own name as typed.
	if got := scene.names(scene.ownerToken); got != "Rahul, Rahul 2" {
		t.Fatalf("owner's roster %q", got)
	}
	if got := shownUsername(t, first.ID); got != "Rahul" {
		t.Fatalf("first Rahul's profile %q", got)
	}
	if two.User == nil || two.User.Username != "Rahul" {
		t.Fatalf("second Rahul's join response %#v", two.User)
	}
	if got := shownUsername(t, second.ID); got != "Rahul" {
		t.Fatalf("second Rahul's profile %q", got)
	}
	if a, b := storedUser(t, first.ID).Username, storedUser(t, second.ID).Username; a == b {
		t.Fatalf("stored keys must stay unique, both %q", a)
	}
}

func TestALegacySuffixedNameReadsAsStored(t *testing.T) {
	// Joined on staging before this fix: the counter is in username and there
	// is no display name. Nothing proves the number is ours rather than typed,
	// so it is read as stored, never cut.
	user := models.User{Username: "Rahul 7"}
	if got := displayNameForUser(user); got != "Rahul 7" {
		t.Fatalf("legacy row reads %q", got)
	}
	typed := models.User{Username: "Rahul 2", DisplayName: "Rahul 2"}
	if got := displayNameForUser(typed); got != "Rahul 2" {
		t.Fatalf("a number somebody typed is theirs, got %q", got)
	}
}

func TestEditProfileKeepsTheShownNameWithoutATakenError(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	someoneElseIsCalled(t, "Rahul")
	guest, token := scene.guest("59d8f84f")
	scene.join(token, map[string]any{"display_name": "Rahul"})

	// Edit Profile (app and web) sends back the name it was shown.
	performJSONRequest[map[string]any](t, scene.router, http.MethodPut, "/v1/user", token,
		map[string]any{"username": "Rahul"}, http.StatusOK)
	stored := storedUser(t, guest.ID)
	if stored.Username != "Rahul 2" || stored.DisplayName != "Rahul" {
		t.Fatalf("an unchanged name changes nothing, got %q / %q", stored.Username, stored.DisplayName)
	}

	// A new name they choose is checked and stored as before.
	performJSONRequest[map[string]any](t, scene.router, http.MethodPut, "/v1/user", token,
		map[string]any{"username": "Rahul Verma"}, http.StatusOK)
	stored = storedUser(t, guest.ID)
	if stored.Username != "Rahul Verma" || displayNameForUser(stored) != "Rahul Verma" {
		t.Fatalf("a chosen name replaces both, got %q / %q", stored.Username, stored.DisplayName)
	}
	performJSONRequest[map[string]any](t, scene.router, http.MethodPut, "/v1/user", token,
		map[string]any{"username": "Rahul"}, http.StatusConflict)
}
