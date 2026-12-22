package http

import (
	"net/http"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// On real PostgreSQL (TEST_POSTGRES_DSN): the SPL-AUTOREMIND tables and CHECKs
// apply, owed_since reads back as a day, concurrent ticks send each stage
// once, and the end of a cycle takes its sends with it.
func TestPostgresSplitAutoReminders(t *testing.T) {
	usePostgresEntryKeyDB(t)
	onReminderCalendar(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	f := shareFixture{router: router, token: token, user: user}
	f.friend = performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]any{"name": "Rahul"}, http.StatusCreated)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	useReminderClient(t, user.ID, "android", "22")

	syncRemindersAt(t, user.ID, reminderDay(0))
	cycle, ok := reminderCycleFor(t, user.ID, f.friend.ID)
	if !ok || splitReminderDate(cycle.OwedSince) != "2026-12-01" {
		t.Fatalf("cycle: %+v", cycle)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = syncSplitRemindersForOwner(database.DB, user.ID, reminderDay(7), true)
		}()
	}
	wg.Wait()
	if nudges := reminderNotifications(t, user.ID, splitReminderNudgeType); len(nudges) != 1 {
		t.Fatalf("%d nudges after 6 concurrent ticks, want 1", len(nudges))
	}

	if err := database.DB.Create(&models.SplitReminderSend{CycleID: cycle.ID, Stage: "day_28", Channel: "skipped"}).Error; err != nil {
		t.Fatalf("the channel CHECK refused skipped: %v", err)
	}
	if err := database.DB.Create(&models.SplitReminderSend{CycleID: cycle.ID, Stage: "day_3", Channel: "friend"}).Error; err == nil {
		t.Fatal("the stage CHECK let day_3 in")
	}
	if err := database.DB.Create(&models.SplitReminderSend{CycleID: cycle.ID, Stage: "day_14", Channel: "sms"}).Error; err == nil {
		t.Fatal("the channel CHECK let sms in")
	}

	performJSONRequest[models.SplitSettlement](
		t, router, http.MethodPost, "/v1/split/settlements", token,
		map[string]any{
			"friend_id": f.friend.ID, "amount": "850.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-08",
		}, http.StatusCreated,
	)
	var sends int64
	database.DB.Model(&models.SplitReminderSend{}).Count(&sends)
	if _, open := reminderCycleFor(t, user.ID, f.friend.ID); open || sends != 0 {
		t.Fatalf("settled, yet cycle open=%v with %d sends", open, sends)
	}
}
