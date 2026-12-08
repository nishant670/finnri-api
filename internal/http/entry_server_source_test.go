package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Device report 9 Dec: adding a split to an autopay entry failed with
// "source must be manual, text, voice, or receipt". The edit checked the
// entry's stored source, and autopay writes "recurring", so every edit of a
// server-written entry was refused, even a note.
func TestEditingAServerWrittenEntryKeepsItsSource(t *testing.T) {
	for _, source := range []string{models.EntrySourceRecurring, models.EntrySourceStatement} {
		t.Run(source, func(t *testing.T) {
			w := newAttachmentWorld(t)
			entry := models.Entry{
				UserID: w.owner.ID, Title: "Car loan EMI", Type: "expense", Amount: 13776,
				Currency: "INR", Source: source, Mode: "Cash", Category: "Bills", Date: "2026-12-04",
			}
			mustCreate(t, &entry)

			w.ownerDoes(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID),
				map[string]any{"notes": "Shared with family", "title": "Car loan EMI (Dec)"})

			var saved models.Entry
			if err := database.DB.First(&saved, entry.ID).Error; err != nil {
				t.Fatal(err)
			}
			if saved.Source != source {
				t.Fatalf("source = %q, want %q kept", saved.Source, source)
			}
			if saved.Title != "Car loan EMI (Dec)" {
				t.Fatalf("title = %q, edit not saved", saved.Title)
			}
		})
	}
}

// A client still may not claim a server-only source.
func TestEditCannotSetAServerOnlySource(t *testing.T) {
	w := newAttachmentWorld(t)
	entry := models.Entry{
		UserID: w.owner.ID, Title: "Lunch", Type: "expense", Amount: 250,
		Currency: "INR", Source: models.EntrySourceManual, Mode: "Cash", Category: "Food & Drinks", Date: "2026-12-04",
	}
	mustCreate(t, &entry)

	status, body := w.request(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), w.ownerToken,
		map[string]any{"source": models.EntrySourceRecurring})
	if status != 422 || !strings.Contains(body, `"source"`) {
		t.Fatalf("status %d body %s, want 422 on source", status, body)
	}
}

// The case reported from the phone: putting a split with a group onto an
// autopay entry. It saves, the split bill is made, and the entry stays
// "recurring".
func TestSplittingAnAutopayEntry(t *testing.T) {
	w := newAttachmentWorld(t)
	entry := models.Entry{
		UserID: w.owner.ID, Title: "AVRWA", Type: "expense", Amount: mustMoney(t, "1500"),
		Currency: "INR", Source: models.EntrySourceRecurring, Mode: "UPI", Category: "Bills", Date: "2026-12-02",
	}
	mustCreate(t, &entry)

	w.ownerDoes(t, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), map[string]any{
		"split": map[string]any{
			"group_name": "Bubu Dudu Daily",
			"participants": []map[string]any{
				{"friend": map[string]any{"name": "Biwi"}, "share_amount": "600.00"},
			},
		},
	})

	var saved models.Entry
	if err := database.DB.First(&saved, entry.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Source != models.EntrySourceRecurring {
		t.Fatalf("source = %q, want recurring kept", saved.Source)
	}
	var bills []models.SplitBill
	if err := database.DB.Where("entry_id = ?", entry.ID).Find(&bills).Error; err != nil {
		t.Fatal(err)
	}
	if len(bills) != 1 || bills[0].GroupID == nil {
		t.Fatalf("want one grouped split bill for the entry, got %#v", bills)
	}
}
