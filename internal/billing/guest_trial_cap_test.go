package billing

import (
	"bytes"
	"fmt"
	"log"
	"strings"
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

// Review 2 of #184: one trial per device. A trial since gone (expired and
// purged, or moved to an account at sign-in) is not handed out again.
func TestGuestTrialIsOncePerDevice(t *testing.T) {
	withGuestTrialCap(t, 5)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)

	grant, created, err := service.EnsureGuestTrialGrant("once-device", "203.0.113.90")
	if err != nil || !created {
		t.Fatalf("first trial: created=%v err=%v", created, err)
	}
	// The grant goes, as the 90-day purge or a sign-in's move would take it.
	if err := db.Model(&models.GuestUsageKey{}).Where("trial_grant_id = ?", grant.ID).Update("trial_grant_id", nil).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&models.CreditGrant{}, grant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if again, created, err := service.EnsureGuestTrialGrant("once-device", "203.0.113.90"); err != nil || created || again.ID != 0 {
		t.Fatalf("a device got a second trial: created=%v grant=%+v err=%v", created, again, err)
	}
	if created, err := service.RetryGuestTrialGrant(HashUsageKey("once-device"), "198.51.100.1"); err != nil || created {
		t.Fatalf("the status retry gave a second trial: created=%v err=%v", created, err)
	}
}

// A grant deleted with its account doesn't hand its network's place back.
func TestGuestTrialPlaceStaysTakenWhenTheGrantIsDeleted(t *testing.T) {
	withGuestTrialCap(t, 2)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)

	for i := range 2 {
		grant, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("gone-%d", i), "203.0.113.91")
		if err != nil || !created {
			t.Fatalf("device %d: created=%v err=%v", i, created, err)
		}
		if err := db.Model(&models.GuestUsageKey{}).Where("trial_grant_id = ?", grant.ID).Update("trial_grant_id", nil).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(&models.CreditGrant{}, grant.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, created, err := service.EnsureGuestTrialGrant("gone-2", "203.0.113.91"); err != nil || created {
		t.Fatalf("deleted grants freed the network: created=%v err=%v", created, err)
	}
}

// Review 2 of #184: a home line is often a /56, a server a /48; walking the
// /64s inside one stops at four times the cap.
func TestGuestTrialCapHoldsAcrossAnIPv6Block(t *testing.T) {
	withGuestTrialCap(t, 2)
	db := setupCreditTestDB(t)
	service := NewCreditService(db)

	granted := 0
	for i := range 20 {
		ip := fmt.Sprintf("2401:4900:1c2a:%x::1", i)
		if _, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("walk-%d", i), ip); err != nil {
			t.Fatal(err)
		} else if created {
			granted++
		}
	}
	if granted != 2*guestTrialBlockMultiple {
		t.Fatalf("one /48 got %d trials, want %d", granted, 2*guestTrialBlockMultiple)
	}
	if _, created, err := service.EnsureGuestTrialGrant("next-block", "2401:4900:1c2b::1"); err != nil || !created {
		t.Fatalf("the next /48 is another block: created=%v err=%v", created, err)
	}
	if got := GuestNetworkBlockKey("2401:4900:1c2a:7b3e::1"); got != "2401:4900:1c2a::/48" {
		t.Fatalf("block key = %q", got)
	}
	if got := GuestNetworkBlockKey("203.0.113.5"); got != "203.0.113.5" {
		t.Fatalf("an IPv4 block is the address: %q", got)
	}
}

// The status read retries a capped guest at most every ten minutes, and never
// one with no usage key.
func TestGuestTrialRetryIsThrottled(t *testing.T) {
	withGuestTrialCap(t, 1)
	db := setupCreditTestDB(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	service := NewCreditServiceWithClock(db, func() time.Time { return now })

	if _, created, err := service.EnsureGuestTrialGrant("first-in", "203.0.113.92"); err != nil || !created {
		t.Fatal("first trial", err)
	}
	if _, created, _ := service.EnsureGuestTrialGrant("waiting", "203.0.113.92"); created {
		t.Fatal("second device on a full network got a trial")
	}
	waiting := HashUsageKey("waiting")
	now = now.Add(5 * time.Minute)
	if created, err := service.RetryGuestTrialGrant(waiting, "198.51.100.2"); err != nil || created {
		t.Fatalf("retried within ten minutes: created=%v err=%v", created, err)
	}
	now = now.Add(6 * time.Minute)
	if created, err := service.RetryGuestTrialGrant(waiting, "198.51.100.2"); err != nil || !created {
		t.Fatalf("retry after ten minutes on a network with room: created=%v err=%v", created, err)
	}
	if created, err := service.RetryGuestTrialGrant(HashUsageKey("never-signed-in"), "198.51.100.3"); err != nil || created {
		t.Fatalf("retry made a trial for a device with no key: created=%v err=%v", created, err)
	}
}

// Review 3 of #184: an IPv4 hash without a salt is easy to reverse, so a
// network hash is kept only for the cap's one-day window.
func TestGuestTrialNetworksAreForgottenAfterTheWindow(t *testing.T) {
	withGuestTrialCap(t, 5)
	db := setupCreditTestDB(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	service := NewCreditServiceWithClock(db, func() time.Time { return now })

	if _, created, err := service.EnsureGuestTrialGrant("old-trial", "203.0.113.130"); err != nil || !created {
		t.Fatal(err)
	}
	now = now.Add(23 * time.Hour)
	if _, created, err := service.EnsureGuestTrialGrant("new-trial", "203.0.113.130"); err != nil || !created {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := service.PurgeAnonymousGuestUsage(AnonymousGuestRetention); err != nil {
		t.Fatal(err)
	}
	var old, recent models.GuestUsageKey
	db.Where("guest_device_id_hash = ?", HashUsageKey("old-trial")).First(&old)
	db.Where("guest_device_id_hash = ?", HashUsageKey("new-trial")).First(&recent)
	if old.IPHash != "" || old.BlockHash != "" || old.TrialGrantedAt == nil {
		t.Fatalf("a trial past the window kept its network: %+v", old)
	}
	if recent.IPHash == "" || recent.BlockHash == "" {
		t.Fatalf("a trial inside the window lost its network: %+v", recent)
	}
	// The forgotten one still blocks a second trial for its device.
	if _, created, err := service.EnsureGuestTrialGrant("old-trial", "203.0.113.130"); err != nil || created {
		t.Fatalf("forgetting the network gave a second trial: created=%v err=%v", created, err)
	}
}

// A refused trial leaves a log line naming the cap, so a carrier-wide cap
// (CGNAT, a shared IPv6 /48) is visible after a marketing push. It carries
// no address and no device id.
func TestGuestTrialCapRefusalIsLogged(t *testing.T) {
	withGuestTrialCap(t, 1)
	db := setupCreditTestDB(t)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	service := NewCreditServiceWithClock(db, func() time.Time { return now })

	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	if _, created, err := service.EnsureGuestTrialGrant("first", "203.0.113.9"); err != nil || !created {
		t.Fatalf("first guest: created=%v err=%v", created, err)
	}
	if strings.Contains(out.String(), "guest_trial_capped") {
		t.Fatalf("a granted trial logged a cap: %s", out.String())
	}
	if _, created, err := service.EnsureGuestTrialGrant("second", "203.0.113.9"); err != nil || created {
		t.Fatalf("second guest on a full network: created=%v err=%v", created, err)
	}
	line := out.String()
	if !strings.Contains(line, `"event":"guest_trial_capped"`) || !strings.Contains(line, `"cap":"network"`) {
		t.Fatalf("missing cap log line, got %q", line)
	}
	if strings.Contains(line, "203.0.113") || strings.Contains(line, HashUsageKey("second")) {
		t.Fatalf("cap log line carries an address or device id: %q", line)
	}

	// The /48 block cap is told apart from the network cap.
	out.Reset()
	for i := range guestTrialBlockMultiple {
		ip := fmt.Sprintf("2401:4900:1c2a:%x::1", 0x100+i)
		if _, created, err := service.EnsureGuestTrialGrant(fmt.Sprintf("block-%d", i), ip); err != nil || !created {
			t.Fatalf("block guest %d: created=%v err=%v", i, created, err)
		}
	}
	if _, created, err := service.EnsureGuestTrialGrant("block-last", "2401:4900:1c2a:1ff::1"); err != nil || created {
		t.Fatalf("guest past the block cap: created=%v err=%v", created, err)
	}
	if !strings.Contains(out.String(), `"cap":"block"`) {
		t.Fatalf("block cap not named, got %q", out.String())
	}
}
