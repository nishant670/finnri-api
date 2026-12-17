package billing

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"finnri/internal/models"
)

func withGuestTrialCap(t *testing.T, cap int) {
	t.Helper()
	previous := GuestTrialsPerNetworkPerDay
	GuestTrialsPerNetworkPerDay = cap
	t.Cleanup(func() { GuestTrialsPerNetworkPerDay = previous })
}

func TestGuestNetworkKey(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.10":                      "203.0.113.10",
		" 203.0.113.10 ":                    "203.0.113.10",
		"::ffff:203.0.113.10":               "203.0.113.10",
		"2401:4900:1c2a:7b3e:1111:2222:3:4": "2401:4900:1c2a:7b3e::/64",
		"2401:4900:1c2a:7b3e::9":            "2401:4900:1c2a:7b3e::/64",
		"not-an-ip":                         "not-an-ip",
		"":                                  "",
	} {
		if got := GuestNetworkKey(ip); got != want {
			t.Errorf("GuestNetworkKey(%q) = %q, want %q", ip, got, want)
		}
	}
}

// SECA-2: the guest trial was 300 credits for every new device id, and a
// device id is whatever the app sends.
func TestGuestTrialIsCappedPerNetworkPerDay(t *testing.T) {
	withGuestTrialCap(t, 5)
	db := setupCreditTestDB(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	service := NewCreditServiceWithClock(db, func() time.Time { return now })

	for i := range 5 {
		_, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("farm-%d", i), "203.0.113.7")
		if err != nil || !created {
			t.Fatalf("device %d: created=%v err=%v, want a trial", i, created, err)
		}
	}
	grant, created, err := service.EnsureGuestTrialGrant("farm-5", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	if created || grant.ID != 0 || grant.CreditsRemaining != 0 {
		t.Fatalf("sixth device on the network got a trial: created=%v grant=%+v", created, grant)
	}
	var key models.GuestUsageKey
	if err := db.Where("guest_device_id_hash = ?", HashUsageKey("farm-5")).First(&key).Error; err != nil {
		t.Fatalf("the capped guest still needs its usage key: %v", err)
	}
	if key.TrialGrantID != nil {
		t.Fatalf("capped guest key points at a grant: %v", *key.TrialGrantID)
	}

	// A guest that already has its trial keeps it on every visit.
	if again, created, err := service.EnsureGuestTrialGrant("farm-0", "203.0.113.7"); err != nil || created || again.ID == 0 {
		t.Fatalf("existing trial on a full network: created=%v grant=%+v err=%v", created, again, err)
	}
	// Another network is not affected.
	if _, created, err := service.EnsureGuestTrialGrant("elsewhere", "198.51.100.20"); err != nil || !created {
		t.Fatalf("other network: created=%v err=%v", created, err)
	}

	// A day later the network has room again, and the capped guest gets its
	// trial on its next visit.
	now = now.Add(24*time.Hour + time.Minute)
	if _, created, err := service.EnsureGuestTrialGrant("farm-5", "203.0.113.7"); err != nil || !created {
		t.Fatalf("capped guest a day later: created=%v err=%v", created, err)
	}
	var trials int64
	if err := db.Model(&models.CreditGrant{}).Where("source = ? AND guest_device_id_hash <> ''", GrantSourceFreeTrial).Count(&trials).Error; err != nil {
		t.Fatal(err)
	}
	if trials != 7 {
		t.Fatalf("guest trials = %d, want 7 (5 + other network + 1 a day later)", trials)
	}
}

func TestGuestTrialCapCountsAnIPv6BlockAsOneNetwork(t *testing.T) {
	withGuestTrialCap(t, 2)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)

	for i, ip := range []string{"2401:4900:1c2a:7b3e::1", "2401:4900:1c2a:7b3e:ffff::2"} {
		if _, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("v6-%d", i), ip); err != nil || !created {
			t.Fatalf("device %d: created=%v err=%v", i, created, err)
		}
	}
	if _, created, err := service.EnsureGuestTrialGrant("v6-2", "2401:4900:1c2a:7b3e:abcd::3"); err != nil || created {
		t.Fatalf("a third address in the same /64 got a trial: created=%v err=%v", created, err)
	}
	if _, created, err := service.EnsureGuestTrialGrant("v6-3", "2401:4900:1c2a:7b3f::1"); err != nil || !created {
		t.Fatalf("the next /64 is another network: created=%v err=%v", created, err)
	}
}

func TestGuestTrialCapZeroIsOff(t *testing.T) {
	withGuestTrialCap(t, 0)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)
	for i := range 8 {
		if _, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("open-%d", i), "203.0.113.9"); err != nil || !created {
			t.Fatalf("device %d with the cap off: created=%v err=%v", i, created, err)
		}
	}
}

// No address (a request with none we could read) is not one shared network.
func TestGuestTrialCapSkipsAMissingAddress(t *testing.T) {
	withGuestTrialCap(t, 1)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)
	for i := range 3 {
		if _, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("no-ip-%d", i), ""); err != nil || !created {
			t.Fatalf("device %d with no address: created=%v err=%v", i, created, err)
		}
	}
}

// Review of #184: a granted device checking in from a second address used to
// move its network there, freeing its place on the first. Twenty trials came
// from one address in a day with the cap at five.
func TestGuestTrialCapCantBeFreedByCheckingInElsewhere(t *testing.T) {
	withGuestTrialCap(t, 5)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)

	granted := 0
	for round := range 4 {
		for i := range 5 {
			device := fmt.Sprintf("hop-%d-%d", round, i)
			if _, created, err := service.EnsureGuestTrialGrant(device, "203.0.113.77"); err != nil {
				t.Fatal(err)
			} else if created {
				granted++
			}
			// Check in again from somewhere else.
			if _, _, err := service.EnsureGuestTrialGrant(device, fmt.Sprintf("198.51.100.%d", 10+i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if granted != 5 {
		t.Fatalf("one address got %d trials in a day, want 5", granted)
	}
}

// The env var is read on first use, after main has loaded .env.
func TestGuestTrialCapReadsTheEnvironmentOnFirstUse(t *testing.T) {
	previous := GuestTrialsPerNetworkPerDay
	t.Cleanup(func() {
		GuestTrialsPerNetworkPerDay = previous
		guestTrialCapFromEnv = sync.Once{}
	})
	for raw, want := range map[string]int{"": 5, "12": 12, "0": 0, "-3": 5, "lots": 5, "1001": 5} {
		GuestTrialsPerNetworkPerDay = -1
		guestTrialCapFromEnv = sync.Once{}
		t.Setenv("GUEST_TRIALS_PER_NETWORK_PER_DAY", raw)
		if got := guestTrialsPerNetworkPerDay(); got != want {
			t.Errorf("GUEST_TRIALS_PER_NETWORK_PER_DAY=%q gave %d, want %d", raw, got, want)
		}
	}
}
