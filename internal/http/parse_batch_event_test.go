package http

import (
	"testing"

	"finnri/internal/models"
)

func TestSpreadEventToEveryItem(t *testing.T) {
	row := func(kind, event string, id any) map[string]any {
		item := map[string]any{"type": kind, "event_name": nil, "event_id": nil}
		if event != "" {
			item["event_name"], item["event_id"] = event, id
		}
		return item
	}
	events := func(items []map[string]any) []any {
		out := []any{}
		for _, item := range items {
			out = append(out, item["event_name"])
		}
		return out
	}

	t.Run("both, in Devanagari, reaches the row the model missed", func(t *testing.T) {
		items := []map[string]any{row("expense", "iPhone 17", uint(7)), row("expense", "", nil), row("income", "", nil)}
		spreadEventToEveryItem(items, "दो दिसंबर को पचास हज़ार अमन को, तेन कल पचास हज़ार और करी, दोनों को आईफोन इवेंट में डाल दो", nil)
		if items[1]["event_name"] != "iPhone 17" || items[1]["event_id"] != uint(7) {
			t.Fatalf("second row = %v", items[1])
		}
		if items[2]["event_name"] != nil {
			t.Fatal("income never carries an event")
		}
	})

	t.Run("the event's own name counts as naming it", func(t *testing.T) {
		items := []map[string]any{row("expense", "", nil), row("expense", "Goa trip", nil)}
		spreadEventToEveryItem(items, "hotel 4000, cab 900, put all of these under Goa", nil)
		if items[0]["event_name"] != "Goa trip" {
			t.Fatalf("events = %v", events(items))
		}
	})

	t.Run("rows that cannot hold an event are left out", func(t *testing.T) {
		items := []map[string]any{row("expense", "", nil), row("expense", "Goa trip", nil), row("expense", "", nil)}
		items[0]["purpose_type"] = cardPaymentPurposeType
		items[2]["purpose_type"] = savingsPurposeType
		spreadEventToEveryItem(items, "card bill 5000, hotel 4000, set aside 2000, sab Goa trip mein daal do", nil)
		if items[0]["event_name"] != nil || items[2]["event_name"] != nil {
			t.Fatalf("a card bill or set-aside got the event, which saving refuses: %v", events(items))
		}
	})

	t.Run("nothing said for every row, or two events, stays as it is", func(t *testing.T) {
		cases := map[string][]map[string]any{
			"chai 40, lunch 400 all on UPI, add the lunch to Office lunch":       {row("expense", "", nil), row("expense", "Office lunch", nil)},
			"hotel 4000 add it to Goa trip, cab 900":                             {row("expense", "Goa trip", nil), row("expense", "", nil)},
			"split both with Rahul and add the hotel to Goa trip":                {row("expense", "Goa trip", nil), row("expense", "", nil)},
			"hotel 4000 for Goa trip, cab 900, split both in the Goa trip group": {row("expense", "Goa trip", nil), row("expense", "", nil)},
			"all on UPI. hotel 4000 for Goa trip, cab 900":                       {row("expense", "Goa trip", nil), row("expense", "", nil)},
			"hotel 4000 for Goa trip, cab 900 for Diwali, put both in events":    {row("expense", "Goa trip", nil), row("expense", "Diwali", nil), row("expense", "", nil)},
		}
		for text, items := range cases {
			before := events(items)
			spreadEventToEveryItem(items, text, nil)
			after := events(items)
			for i := range before {
				if before[i] != after[i] {
					t.Fatalf("%q: events %v → %v", text, before, after)
				}
			}
		}
	})

	t.Run("no event from the model: the saved one said for both, by sound", func(t *testing.T) {
		saved := []models.Event{{Name: "Goa trip"}, {Name: "iPhone 17"}}
		saved[0].ID, saved[1].ID = 3, 7
		items := []map[string]any{row("expense", "", nil), row("expense", "", nil)}
		spreadEventToEveryItem(items, "दो दिसंबर को पचास हज़ार अमन को, तेन कल पचास हज़ार और करी, दोनों को आईफोन इवेंट में डाल दो", saved)
		for _, item := range items {
			if item["event_name"] != "iPhone 17" || item["event_id"] != uint(7) {
				t.Fatalf("items = %v", items)
			}
		}
		// Not said for both, or no saved event matching: nothing is guessed.
		for _, text := range []string{
			"दो दिसंबर को पचास हज़ार, इसे आईफोन इवेंट में डाल दो, फिर कल पचास हज़ार",
			"hotel 4000, cab 900, put both in the Diwali event",
		} {
			items := []map[string]any{row("expense", "", nil), row("expense", "", nil)}
			spreadEventToEveryItem(items, text, saved)
			if items[0]["event_name"] != nil || items[1]["event_name"] != nil {
				t.Fatalf("%q: events %v", text, events(items))
			}
		}
	})
}
