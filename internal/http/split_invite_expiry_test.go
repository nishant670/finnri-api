package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

func (scene guestJoinScene) share() splitGroupInviteResponse {
	scene.t.Helper()
	return performJSONRequest[splitGroupInviteResponse](
		scene.t, scene.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", scene.group.ID),
		scene.ownerToken, nil, http.StatusOK,
	)
}

// age moves a link back in time: made and shared that long ago.
func (scene guestJoinScene) age(token string, by time.Duration) {
	scene.t.Helper()
	made := time.Now().Add(-by)
	if err := database.DB.Model(&models.SplitGroupInvite{}).Where("token = ?", token).
		Updates(map[string]any{"created_at": made, "expires_at": made.Add(splitInviteLifetime)}).Error; err != nil {
		scene.t.Fatal(err)
	}
}

func (scene guestJoinScene) wantExpired(method, path, token string) {
	scene.t.Helper()
	got := performJSONRequest[map[string]string](scene.t, scene.router, method, path, token, nil, http.StatusGone)
	// Released apps print the message as it is.
	if got["error"] != "split_group_invite_expired" || !strings.Contains(got["message"], "Ask your friend for a new one") {
		scene.t.Fatalf("%s %s = %#v", method, path, got)
	}
}

func wantFullLife(t *testing.T, expiresAt *time.Time) {
	t.Helper()
	if expiresAt == nil {
		t.Fatal("the link has no expiry")
	}
	if left := time.Until(*expiresAt); left > splitInviteLifetime || left < splitInviteLifetime-time.Minute {
		t.Fatalf("the link should have a full %s left, has %s", splitInviteLifetime, left)
	}
}

func invitePaths(token string) (preview, details, accept string) {
	base := "/v1/split/invites/" + token
	return base + "/preview", base, base + "/accept"
}

func TestANewInviteLinkWorksForThreeDays(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	link := scene.share()
	wantFullLife(t, link.ExpiresAt)

	scene.age(link.Token, splitInviteLifetime-time.Minute)
	preview, details, _ := invitePaths(link.Token)
	_, joiner := scene.guest("59d8f84f")
	performJSONRequest[splitGroupInvitePreviewResponse](t, scene.router, http.MethodGet, preview, "", nil, http.StatusOK)
	performJSONRequest[splitGroupInviteDetailsResponse](t, scene.router, http.MethodGet, details, joiner, nil, http.StatusOK)
	scene.join(joiner, nil)
}

func TestAnExpiredInviteLinkLetsNobodyNewIn(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	scene.age(scene.invite, splitInviteLifetime+splitInviteJoinGrace+time.Minute)
	preview, details, accept := invitePaths(scene.invite)
	_, stranger := scene.guest("59d8f84f")

	scene.wantExpired(http.MethodGet, preview, "")
	scene.wantExpired(http.MethodGet, details, stranger)
	scene.wantExpired(http.MethodPost, accept, stranger)
	if scene.groupFor(stranger) != nil {
		t.Fatal("an expired link let somebody into the group")
	}
}

// Opened in time, then the app had to be installed or an account made.
func TestSomebodyWhoOpenedTheLinkInTimeCanFinishJoining(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	scene.age(scene.invite, splitInviteLifetime+splitInviteJoinGrace-time.Minute)
	preview, details, _ := invitePaths(scene.invite)
	_, joiner := scene.guest("59d8f84f")

	scene.wantExpired(http.MethodGet, preview, "")
	performJSONRequest[splitGroupInviteDetailsResponse](t, scene.router, http.MethodGet, details, joiner, nil, http.StatusOK)
	scene.join(joiner, nil)
	if scene.groupFor(joiner) == nil {
		t.Fatal("they should be in the group")
	}
}

func TestSharingAgainGivesAFullThreeDays(t *testing.T) {
	scene := newGuestJoinScene(t, nil)

	// The same day: the same link, renewed.
	scene.age(scene.invite, 20*time.Hour)
	again := scene.share()
	wantFullLife(t, again.ExpiresAt)
	if again.Token != scene.invite {
		t.Fatal("a second share on the same day should reuse the link")
	}

	// Later: a new link, and the old one keeps the end it had.
	scene.age(scene.invite, 30*time.Hour)
	later := scene.share()
	wantFullLife(t, later.ExpiresAt)
	if later.Token == scene.invite {
		t.Fatal("sharing every few days must not keep one link alive for ever")
	}
	var old models.SplitGroupInvite
	if err := database.DB.Where("token = ?", scene.invite).First(&old).Error; err != nil {
		t.Fatal(err)
	}
	if left := time.Until(*old.ExpiresAt); left > 43*time.Hour || left < 41*time.Hour {
		t.Fatalf("the first link should still have its own 42 hours, has %s", left)
	}
	_, early := scene.guest("59d8f84f")
	scene.join(early, nil)

	// After it ran out: the new link works and the dead one stays dead.
	scene.age(scene.invite, 100*time.Hour)
	scene.age(later.Token, 90*time.Hour)
	fresh := scene.share()
	wantFullLife(t, fresh.ExpiresAt)
	_, late := scene.guest("1a2b3c4d")
	oldPreview, _, oldAccept := invitePaths(later.Token)
	scene.wantExpired(http.MethodGet, oldPreview, "")
	scene.wantExpired(http.MethodPost, oldAccept, late)
	scene.invite = fresh.Token
	scene.join(late, nil)
}

func TestMembersReopenTheGroupFromAnExpiredLink(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	_, member := scene.guest("59d8f84f")
	joined := scene.join(member, nil)
	leaverUser, leaver := scene.guest("1a2b3c4d")
	left := scene.join(leaver, nil)
	scene.age(scene.invite, 240*time.Hour)
	_, details, accept := invitePaths(scene.invite)

	if scene.groupFor(member) == nil {
		t.Fatal("a member keeps the group when the link runs out")
	}
	for _, token := range []string{member, scene.ownerToken} {
		got := performJSONRequest[splitGroupInviteDetailsResponse](t, scene.router, http.MethodGet, details, token, nil, http.StatusOK)
		if got.Group.ID != scene.group.ID {
			t.Fatalf("details = %#v", got)
		}
	}
	if again := scene.join(member, nil); again.Friend.ID != joined.Friend.ID {
		t.Fatalf("accepting again gave a member a second row: %d then %d", joined.Friend.ID, again.Friend.ID)
	}

	// Somebody taken off the roster is not a member, even where an older build
	// left their membership active.
	if err := database.DB.Where("group_id = ? AND friend_id = ?", scene.group.ID, left.Friend.ID).
		Delete(&models.SplitGroupMember{}).Error; err != nil {
		t.Fatal(err)
	}
	var active int64
	database.DB.Model(&models.SplitGroupUserMember{}).
		Where("group_id = ? AND user_id = ? AND status = ?", scene.group.ID, leaverUser.ID, "active").Count(&active)
	if active != 1 {
		t.Fatalf("the case under test needs an active membership, got %d", active)
	}
	scene.wantExpired(http.MethodGet, details, leaver)
	scene.wantExpired(http.MethodPost, accept, leaver)
}

// Between the old server's last link and the migration there is none.
func TestALinkWithNoExpiryStillWorksAndGetsOneWhenShared(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	if err := database.DB.Model(&models.SplitGroupInvite{}).Where("token = ?", scene.invite).
		Update("expires_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	preview, _, _ := invitePaths(scene.invite)
	performJSONRequest[splitGroupInvitePreviewResponse](t, scene.router, http.MethodGet, preview, "", nil, http.StatusOK)
	_, joiner := scene.guest("59d8f84f")
	scene.join(joiner, nil)
	wantFullLife(t, scene.share().ExpiresAt)
}

// Apps already on phones share a pending invite straight from this list, and
// the person invited by name must be able to answer from wherever they see it.
func TestAPendingInviteIsAlwaysHandedOutFresh(t *testing.T) {
	scene := newGuestJoinScene(t, nil)
	invitee, inviteeToken := createPaidBillingTestUserSession(t)
	if err := database.DB.Model(&invitee).Update("email", "asha@example.com").Error; err != nil {
		t.Fatal(err)
	}
	invites := fmt.Sprintf("/v1/split/groups/%d/invites", scene.group.ID)
	sent := performJSONRequest[splitGroupDirectInviteResponse](
		t, scene.router, http.MethodPost, invites, scene.ownerToken,
		map[string]any{"email": "asha@example.com"}, http.StatusCreated,
	)
	if !strings.Contains(sent.Message, "works for 3 days: "+sent.URL) {
		t.Fatalf("message = %q", sent.Message)
	}
	waiting := func() []splitPendingInviteResponse {
		return performJSONRequest[[]splitPendingInviteResponse](
			t, scene.router, http.MethodGet, "/v1/split/pending-invites", inviteeToken, nil, http.StatusOK)
	}
	scene.age(scene.invite, 80*time.Hour)
	if got := waiting(); len(got) != 0 {
		t.Fatalf("an expired invite is not offered, got %#v", got)
	}

	listed := performJSONRequest[[]splitGroupDirectInviteResponse](
		t, scene.router, http.MethodGet, invites, scene.ownerToken, nil, http.StatusOK)
	if len(listed) != 1 || strings.Contains(listed[0].URL, scene.invite) || !strings.Contains(listed[0].Message, listed[0].URL) {
		t.Fatalf("listed = %#v", listed)
	}
	fresh := listed[0].URL[strings.LastIndex(listed[0].URL, "/")+1:]
	performJSONRequest[splitGroupInvitePreviewResponse](
		t, scene.router, http.MethodGet, "/v1/split/invites/"+fresh+"/preview", "", nil, http.StatusOK)

	if got := waiting(); len(got) != 1 || got[0].Token != fresh {
		t.Fatalf("the invitee should be asked with the new link, got %#v", got)
	}
	var notification models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", invitee.ID, "split.group_invite.received").
		First(&notification).Error; err != nil {
		t.Fatal(err)
	}
	if notification.ActionURL != splitInvitePath(fresh) {
		t.Fatalf("their notification still opens the dead link: %q", notification.ActionURL)
	}
}

func TestAFriendEMIHandsOutAFreshInviteLink(t *testing.T) {
	f := newEMIPayerFixture(t)
	stranger := performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken,
		map[string]any{"name": "Meera", "phone": "9811122334"}, http.StatusCreated,
	)
	created := f.addPayer(t, map[string]any{"friend_id": stranger.ID})
	first := strings.TrimPrefix(created.Payer.InviteDeepLink, "finnri://invite/split/")
	made := time.Now().Add(-100 * time.Hour)
	if err := database.DB.Model(&models.SplitGroupInvite{}).Where("token = ?", first).
		Updates(map[string]any{"created_at": made, "expires_at": made.Add(splitInviteLifetime)}).Error; err != nil {
		t.Fatal(err)
	}

	token := strings.TrimPrefix(f.ownerPlan(t).Payer.InviteDeepLink, "finnri://invite/split/")
	if token == "" || token == first {
		t.Fatalf("the plan still hands out the expired link %q", token)
	}
	performJSONRequest[splitGroupInvitePreviewResponse](
		t, f.router, http.MethodGet, "/v1/split/invites/"+token+"/preview", "", nil, http.StatusOK)
}

// Migration 0105, on real PostgreSQL (TEST_POSTGRES_DSN): links shared before
// the release get 72 hours from it, and a second deploy changes nothing.
func TestPostgresOlderInviteLinksGetThreeDaysFromTheRelease(t *testing.T) {
	usePostgresEntryKeyDB(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	owner, token := createPaidBillingTestUserSession(t)
	group := performJSONRequest[models.SplitGroup](
		t, router, http.MethodPost, "/v1/split/groups", token,
		map[string]any{"name": "Goa trip", "friend_ids": []uint{}}, http.StatusCreated,
	)
	older := models.SplitGroupInvite{
		UserID: owner.ID, GroupID: group.ID, Token: "older-link", Status: "active",
		CreatedAt: time.Now().Add(-30 * 24 * time.Hour),
	}
	soon := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	shared := models.SplitGroupInvite{UserID: owner.ID, GroupID: group.ID, Token: "shared-link", Status: "active", ExpiresAt: &soon}
	if err := database.DB.Create(&[]*models.SplitGroupInvite{&older, &shared}).Error; err != nil {
		t.Fatal(err)
	}

	expiry := func(id uint) *time.Time {
		var invite models.SplitGroupInvite
		if err := database.DB.First(&invite, id).Error; err != nil {
			t.Fatal(err)
		}
		return invite.ExpiresAt
	}
	if err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	given := expiry(older.ID)
	wantFullLife(t, given)
	if err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	if again := expiry(older.ID); !again.Equal(*given) {
		t.Fatalf("a second deploy moved the expiry from %s to %s", given, again)
	}
	if got := expiry(shared.ID); !got.Equal(soon) {
		t.Fatalf("a link that already had an expiry was moved to %s", got)
	}

	// The renewal's own SQL runs here too: a new link, and the invites moved.
	performJSONRequest[splitGroupDirectInviteResponse](
		t, router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invites", group.ID), token,
		map[string]any{"email": "asha@example.com"}, http.StatusCreated)
	if err := database.DB.Model(&models.SplitGroupInvite{}).Where("group_id = ?", group.ID).
		Updates(map[string]any{"created_at": time.Now().Add(-100 * time.Hour), "expires_at": time.Now().Add(-28 * time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	listed := performJSONRequest[[]splitGroupDirectInviteResponse](
		t, router, http.MethodGet, fmt.Sprintf("/v1/split/groups/%d/invites", group.ID), token, nil, http.StatusOK)
	if len(listed) != 1 {
		t.Fatalf("listed = %#v", listed)
	}
	performJSONRequest[splitGroupInvitePreviewResponse](
		t, router, http.MethodGet, strings.Replace(listed[0].DeepLink, "finnri://invite/split/", "/v1/split/invites/", 1)+"/preview",
		"", nil, http.StatusOK)
}

func TestAListOfEMIsNeverRenewsTheInviteLink(t *testing.T) {
	f := newEMIPayerFixture(t)
	stranger := performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken,
		map[string]any{"name": "Meera", "phone": "9811122334"}, http.StatusCreated,
	)
	created := f.addPayer(t, map[string]any{"friend_id": stranger.ID})
	age := func(by time.Duration) time.Time {
		t.Helper()
		made := time.Now().Add(-by)
		if err := database.DB.Model(&models.SplitGroupInvite{}).Where("group_id = ?", created.Payer.GroupID).
			Updates(map[string]any{"created_at": made, "expires_at": made.Add(splitInviteLifetime)}).Error; err != nil {
			t.Fatal(err)
		}
		return made.Add(splitInviteLifetime)
	}
	lists := []string{"/v1/emi-plans/with-payer", fmt.Sprintf("/v1/accounts/%d/emi-plans", f.plan.AccountID)}
	for _, hours := range []time.Duration{20, 40} {
		runsOut := age(hours * time.Hour)
		for _, path := range lists {
			plans := performJSONRequest[[]cardEMIPlanResponse](t, f.router, http.MethodGet, path, f.ownerToken, nil, http.StatusOK)
			if len(plans) != 1 || plans[0].Payer.InviteURL != created.Payer.InviteURL {
				t.Fatalf("%s: %#v", path, plans)
			}
		}
		var invites []models.SplitGroupInvite
		if err := database.DB.Where("group_id = ?", created.Payer.GroupID).Find(&invites).Error; err != nil {
			t.Fatal(err)
		}
		if len(invites) != 1 || invites[0].ExpiresAt == nil || invites[0].ExpiresAt.Sub(runsOut).Abs() > time.Second {
			t.Fatalf("a list changed the link: %#v", invites)
		}
	}
	age(100 * time.Hour)
	if plans := performJSONRequest[[]cardEMIPlanResponse](t, f.router, http.MethodGet, lists[0], f.ownerToken, nil, http.StatusOK); plans[0].Payer.InviteURL != "" {
		t.Fatalf("a list hands out an expired link: %q", plans[0].Payer.InviteURL)
	}
}
