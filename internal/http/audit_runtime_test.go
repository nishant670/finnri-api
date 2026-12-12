package http

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

func TestInviteLookupKeepsNamesAndBlanksContactFields(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, ownerToken := createPaidBillingTestUserSession(t)
	viewer, viewerToken := createPaidBillingTestUserSession(t)
	friend := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]string{"name": "Friend", "email": "friend@example.com", "phone": "9876501234", "upi_id": "sample@bank"}, http.StatusCreated)
	if err := database.DB.Model(&friend).Update("linked_user_id", viewer.ID).Error; err != nil {
		t.Fatal(err)
	}
	group := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Group", "friend_ids": []uint{friend.ID}}, http.StatusCreated)
	invite := performJSONRequest[splitGroupInviteResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/groups/%d/invite-link", group.ID), ownerToken, nil, http.StatusOK)

	details := performJSONRequest[splitGroupInviteDetailsResponse](t, router, http.MethodGet,
		"/v1/split/invites/"+invite.Token, viewerToken, nil, http.StatusOK)
	if details.Group.ID != group.ID || len(details.Group.Members) != 1 {
		t.Fatal("invite lookup changed the group or roster")
	}
	got := details.Group.Members[0].Friend
	if got.Name != friend.Name || got.Email != "" || got.Phone != "" ||
		got.PhoneNormalized != "" || got.OwnerUPIID != "" || got.LinkedUserID != nil {
		t.Fatal("invite lookup must retain the name and clear private friend fields")
	}
	var stored models.SplitFriend
	if err := database.DB.First(&stored, friend.ID).Error; err != nil || stored.Email != friend.Email || stored.Phone != friend.Phone {
		t.Fatal("invite lookup changed the stored friend")
	}
}

func TestPostgresParallelLoginFailuresAreCounted(t *testing.T) {
	usePostgresEntryKeyDB(t)
	user, _ := createPaidBillingTestUserSession(t)
	const attempts = 20
	now := time.Now().UTC().Truncate(time.Microsecond)
	start := make(chan struct{})
	results := make(chan error, attempts)
	var group sync.WaitGroup
	for range attempts {
		stale := user
		group.Go(func() {
			<-start
			_, _, err := recordFailedLoginAttempt(&stale, now)
			results <- err
		})
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := database.DB.First(&user, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if user.FailedLoginAttempts != attempts || user.LoginLockedUntil == nil ||
		!user.LoginLockedUntil.Equal(now.Add(loginLockDuration)) {
		t.Fatalf("counter or lock mismatch: %d, %v", user.FailedLoginAttempts, user.LoginLockedUntil)
	}
}

func TestPostgresMigrationIndexAndLock(t *testing.T) {
	usePostgresEntryKeyDB(t)
	var definition string
	if err := database.DB.Raw(`SELECT indexdef FROM pg_indexes
		WHERE tablename = 'entries' AND indexname = 'idx_entries_user_date'`).Scan(&definition).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(definition, "(user_id, date DESC)") {
		t.Fatalf("missing user/date index: %q", definition)
	}
	if err := database.DB.Connection(func(conn *gorm.DB) error {
		if err := conn.Exec("SELECT pg_advisory_lock(?)", int64(0x46696E6E72694442)).Error; err != nil {
			return err
		}
		defer conn.Exec("SELECT pg_advisory_unlock(?)", int64(0x46696E6E72694442))
		if err := database.Migrate(); err == nil || !strings.Contains(err.Error(), "another Finnri schema migration") {
			t.Fatalf("expected a locked migration to fail fast, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(); err != nil {
		t.Fatalf("repeat migration after releasing the lock: %v", err)
	}
}

func TestRailwayWaitsForGitHubChecks(t *testing.T) {
	config, err := os.ReadFile("../../.railway/railway.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "checkSuites: true") {
		t.Fatal("Railway configuration must wait for GitHub checks")
	}
}
