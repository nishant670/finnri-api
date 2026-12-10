package http

import (
	"testing"

	"finnri/internal/ai"

	"github.com/gin-gonic/gin"
)

// The 8 Dec device report, as the model answered it: one rent payment came
// back as "Rent" and "Rent Split", both ₹32,500.
const rentTranscript = "बत्तीस हज़ार पाँच सौ मंथली रेंट फॉर नोएडा होम पेड टू द ओनर स्प्लिट कर दो बूबू डुडू ग्रुप में पेड बाय कैश टुडे"

const rentSplitBatch = `{"stage":"batch","intent":"capture","items":[` +
	`{"type":"expense","title":"Rent","amount":32500,"mode":"Cash","category":"Bills","merchant":"Owner","date":"2026-12-08","time_slot":null,"mode_carried":false,"source_text":"बत्तीस हज़ार पाँच सौ मंथली रेंट फॉर नोएडा होम पेड टू द ओनर"},` +
	`{"type":"expense","title":"Rent Split","amount":32500,"mode":"Cash","category":"Bills","date":"2026-12-08","time_slot":null,"mode_carried":true,"split_candidate":true,"split_candidate_details":{"group_name":"Bubu Dudu Daily","participants":[],"missing_fields":[]},"source_text":"स्प्लिट कर दो बूबू डुडू ग्रुप में पेड बाय कैश टुडे"}]}`

func TestParseBatchFoldsASplitInstructionIntoItsPayment(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, _ := newBatchTestServer(t, rentSplitBatch, singleMetroDraft)

	response, body := runBatchParse(t, server, rentTranscript, true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if body["kind"] == "batch" || body["items"] != nil {
		t.Fatalf("one rent payment came back as a batch: %s", response.Body.String())
	}
	if body["title"] != "Rent" || body["amount"] != float64(32500) {
		t.Fatalf("draft = %v %v, want Rent 32500", body["title"], body["amount"])
	}
	if body["split_candidate"] != true {
		t.Fatalf("split not turned on: %s", response.Body.String())
	}
	details, _ := body["split_candidate_details"].(map[string]any)
	if details["group_name"] != "Bubu Dudu Daily" {
		t.Fatalf("group = %v, want Bubu Dudu Daily", details["group_name"])
	}
	if body["source_text"] != rentTranscript {
		t.Fatalf("source_text = %q, want the whole sentence", body["source_text"])
	}
}

func TestFoldInstructionItemsKeepsRealPayments(t *testing.T) {
	item := func(title string, amount float64, source string) map[string]any {
		return map[string]any{"type": "expense", "title": title, "amount": amount, "source_text": source}
	}
	cases := []struct {
		name  string
		items []map[string]any
		want  int
	}{
		{"repeat with its own amount", []map[string]any{item("Auto", 60, "auto 60 to office"), item("Auto", 60, "auto 60 back")}, 2},
		{"two split dinners", []map[string]any{item("Dinner", 2400, "dinner 2400 split with Aarav"), item("Movie", 2400, "movie 2400 split with Aarav")}, 2},
		{"split said in English", []map[string]any{item("Rent", 20000, "rent 20000"), item("Rent split", 20000, "split it with the flat group")}, 1},
		{"split with no amount", []map[string]any{item("Rent", 20000, "rent 20000"), {"type": "expense", "title": "Split", "source_text": "and split it with Ria"}}, 1},
		{"event instruction", []map[string]any{item("Cab", 900, "cab 900"), item("Cab", 900, "add it to the Goa trip")}, 1},
		{"paid by cash today", []map[string]any{item("Rent", 32500, "32500 monthly rent to the owner"), item("Rent Payment", 32500, "paid by cash today")}, 1},
		{"पेड बाय कैश टुडे", []map[string]any{item("Rent", 32500, "रेंट"), item("Rent Payment", 32500, "पेड बाय कैश टुडे")}, 1},
		{"a real second cash payment", []map[string]any{item("Rent", 32500, "rent 32500"), item("Maid", 32500, "maid paid cash")}, 2},
		{"split row with the share", []map[string]any{item("Rent", 32500, "रेंट"), item("Split with Bubu Dudu", 16250, "स्प्लिट कर दो बूबू डुडू ग्रुप में")}, 1},
		{"bigger amount stays", []map[string]any{item("Rent", 20000, "rent 20000"), item("Deposit", 40000, "split it with Ria")}, 2},
		{"split AC is a thing", []map[string]any{item("AC", 35000, "split AC 35000"), item("Install", 35000, "split ac installed")}, 2},
		{"movie said in words stays", []map[string]any{item("Dinner", 650, "dinner 650 split with Rahul"), item("Movie tickets", 650, "movie six fifty split with Rahul too")}, 2},
		{"movie with no amount stays", []map[string]any{item("Dinner", 2400, "dinner 2400 on card"), {"type": "expense", "title": "Movie tickets", "source_text": "and movie tickets, split with Rahul"}}, 2},
		{"पचास is an amount", []map[string]any{item("Chai", 50, "चाय 50"), item("Auto", 50, "ऑटो पचास स्प्लिट कर दो")}, 2},
		{"titled with the payment's own words", []map[string]any{item("Rent", 32500, "बत्तीस हज़ार पाँच सौ मंथली रेंट फॉर नोएडा होम"), item("Monthly Noida Rent Split", 32500, "स्प्लिट कर दो बूबू डुडू ग्रुप में")}, 1},
		{"ke saath is not sixty", []map[string]any{item("Rent", 20000, "rent 20000"), item("Rent split", 20000, "Rahul ke saath split kar do")}, 1},
		{"money back is not folded into an expense", []map[string]any{item("Rent", 20000, "rent 20000"), {"type": "income", "title": "Ria", "amount": float64(10000), "source_text": "and Ria paid me back her half, the split"}}, 2},
		{"a split booked as income is folded", []map[string]any{item("Rent", 32500, "रेंट"), {"type": "income", "title": "From Bubu Dudu", "amount": float64(16250), "source_text": "स्प्लिट कर दो बूबू डुडू ग्रुप में पेड बाय कैश टुडे"}}, 1},
		{"income said as income stays", []map[string]any{item("Rent", 20000, "rent 20000"), {"type": "income", "title": "Salary", "amount": float64(20000), "source_text": "salary credited"}}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldInstructionItems(tc.items, "", ai.KnownNames{Groups: []string{"Bubu Dudu Daily"}, Friends: []string{"Rahul", "Ria"}}); len(got) != tc.want {
				t.Fatalf("items = %d, want %d", len(got), tc.want)
			}
		})
	}
}

func TestFoldInstructionCarriesTheSplitAndSaidPayment(t *testing.T) {
	transcript := "rent 20000 to the owner, split it in Flat 4B and paid by UPI"
	items := []map[string]any{
		{"type": "expense", "title": "Rent", "amount": float64(20000), "source_text": "rent 20000 to the owner"},
		{"type": "expense", "title": "Rent split", "amount": float64(20000), "mode": "UPI", "mode_carried": false, "event_name": nil,
			"split_candidate_details": map[string]any{"group_name": "Flat 4B", "participants": []any{}}, "source_text": "split it in Flat 4B and paid by UPI"},
	}
	got := foldInstructionItems(items, transcript, ai.KnownNames{Groups: []string{"Flat 4B"}})
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1", len(got))
	}
	rent := got[0]
	if rent["split_candidate"] != true || !hasSplitDetail(rent) || rent["mode"] != "UPI" {
		t.Fatalf("instruction not carried: %v", rent)
	}
	if rent["source_text"] != "rent 20000 to the owner, split it in Flat 4B and paid by UPI" {
		t.Fatalf("source_text = %q", rent["source_text"])
	}
}

func TestMarkSpokenSplit(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Bubu Dudu Daily", "Flat 4B", "Flat mates"}, Friends: []string{"Rahul", "Aditya", "Ria"}}
	cases := []struct {
		name      string
		source    string
		entry     map[string]any
		wantSplit bool
		wantGroup any
	}{
		{"model forgot, group said", "rent 20000 split with bubu dudu daily group", map[string]any{"type": "expense"}, true, "Bubu Dudu Daily"},
		{"said in part", "rent split kar do Bubu Dudu group mein", map[string]any{"type": "expense"}, true, "Bubu Dudu Daily"},
		{"run together", "rent 20000 split kar do bubududu daily mein", map[string]any{"type": "expense"}, true, "Bubu Dudu Daily"},
		{"Devanagari, no group said", "किराया स्प्लिट कर दो", map[string]any{"type": "expense"}, true, nil},
		{"Devanagari group by sound", rentTranscript, map[string]any{"type": "expense"}, true, "Bubu Dudu Daily"},
		{"Devanagari other group", "रेंट स्प्लिट कर दो फ्लैट मेट्स ग्रुप में", map[string]any{"type": "expense"}, true, "Flat mates"},
		{"share with", "petrol 2000 shared with Rahul", map[string]any{"type": "expense"}, true, nil},
		{"no split words", "rent 20000 to owner", map[string]any{"type": "expense"}, false, nil},
		{"split AC", "split AC 35000 from Croma", map[string]any{"type": "expense"}, false, nil},
		{"shares bought", "bought shares 5000", map[string]any{"type": "expense"}, false, nil},
		{"income untouched", "salary split into two accounts", map[string]any{"type": "income"}, false, nil},
		{"model's group kept", "split with flat", map[string]any{"type": "expense", "split_candidate": true,
			"split_candidate_details": map[string]any{"group_name": "Flat 4B", "participants": []any{}}}, true, "Flat 4B"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			markSpokenSplit(tc.entry, tc.source, known)
			split, _ := tc.entry["split_candidate"].(bool)
			if split != tc.wantSplit {
				t.Fatalf("split = %v, want %v", split, tc.wantSplit)
			}
			if !tc.wantSplit {
				return
			}
			details, _ := tc.entry["split_candidate_details"].(map[string]any)
			if details["group_name"] != tc.wantGroup {
				t.Fatalf("group = %v, want %v", details["group_name"], tc.wantGroup)
			}
		})
	}
}

func TestDevanagariMonthlyIsRecurringLanguage(t *testing.T) {
	if !recurringLanguage.MatchString("बत्तीस हज़ार मंथली रेंट") {
		t.Fatal("मंथली should read as recurring")
	}
}

func TestMarkSpokenSplitFillsPeople(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Bubu Dudu Daily"}, Friends: []string{"Rahul", "Aditya", "Ria"}}

	dinner := map[string]any{"type": "expense"}
	markSpokenSplit(dinner, "dinner 2400 split with Rahul and Aditya", known)
	details := dinner["split_candidate_details"].(map[string]any)
	people, _ := details["participants"].([]any)
	if len(people) != 2 {
		t.Fatalf("people = %v, want Rahul and Aditya", people)
	}

	// "Ria" inside "Victoria" is not Ria.
	cab := map[string]any{"type": "expense"}
	markSpokenSplit(cab, "cab to Victoria 400 split it", known)
	details = cab["split_candidate_details"].(map[string]any)
	if people, _ := details["participants"].([]any); len(people) != 0 {
		t.Fatalf("people = %v, want none", people)
	}

	// Beside a named group, the group itself and unsaid people go.
	rent := map[string]any{"type": "expense", "split_candidate": true, "split_candidate_details": map[string]any{
		"group_name": "Bubu Dudu Daily",
		"participants": []any{
			map[string]any{"friend_name": "Bubu Dudu Daily", "share_amount": 16250.0, "direction": "friend_owes_user"},
			map[string]any{"friend_name": "Rahul", "share_amount": 10833.0, "direction": "friend_owes_user"},
		},
	}}
	markSpokenSplit(rent, rentTranscript, known)
	details = rent["split_candidate_details"].(map[string]any)
	if people, _ := details["participants"].([]any); len(people) != 0 {
		t.Fatalf("people = %v, want the group to expand itself", people)
	}
}

func TestJoinedSourceDoesNotRepeatWords(t *testing.T) {
	into := map[string]any{"source_text": "rent 20000, split kar do flat group mein"}
	from := map[string]any{"source_text": "split kar do flat group mein"}
	if got := joinedSource(into, from, "rent 20000, split kar do flat group mein"); got != "rent 20000, split kar do flat group mein" {
		t.Fatalf("source = %q", got)
	}
}

// Review of api#143: the cases a careless guard gets wrong.

func TestSplitWordsThatAreNotASharing(t *testing.T) {
	for _, text := range []string{
		"Laptop 60000 split into 6 EMIs on HDFC card",
		"phone 30000 split in 3 instalments",
		"Groceries 3000, split between card and cash",
		"dinner 2400 split the payment, half on UPI",
		"settled on Splitwise 500",
		"फ़ोन 30000 6 ईएमआई में स्प्लिट कर दो",
		"phone 30000 6 emi mein split kar do",
	} {
		if asksForSplit(text) {
			t.Errorf("%q read as a split with people", text)
		}
	}
	for _, text := range []string{"split the EMI with Rahul", "split it between Rahul and me", "split kar do flat group mein"} {
		if !asksForSplit(text) {
			t.Errorf("%q should still be a split", text)
		}
	}
}

func TestDevanagariGroupNameIsNotRecurringLanguage(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Bubu Dudu Daily"}}
	entry := map[string]any{"type": "expense", "tag": "Subscription", "subscription_candidate": map[string]any{"interval": "daily"}}
	dropUnstatedSubscription(entry, "पाँच सौ डिनर स्प्लिट कर दो बूबू डुडू डेली ग्रुप में", known)
	if entry["subscription_candidate"] != nil {
		t.Fatalf("the group's डेली kept a subscription: %v", entry)
	}
	monthly := map[string]any{"type": "expense", "subscription_candidate": map[string]any{"interval": "monthly"}}
	dropUnstatedSubscription(monthly, rentTranscript, known)
	if monthly["subscription_candidate"] == nil {
		t.Fatal("मंथली rent lost its subscription")
	}
}

func TestFoldTakesTheSaidPaymentOverACarriedOne(t *testing.T) {
	items := []map[string]any{
		{"type": "expense", "title": "Breakfast", "amount": float64(180), "mode": "UPI", "mode_carried": false, "source_text": "breakfast 180 on UPI"},
		{"type": "expense", "title": "Rent", "amount": float64(32500), "mode": "UPI", "mode_carried": true, "source_text": "rent 32500"},
		{"type": "expense", "title": "Rent split", "amount": float64(32500), "mode": "Cash", "mode_carried": false, "source_text": "split it in the flat group, paid by cash"},
	}
	got := foldInstructionItems(items, "", ai.KnownNames{})
	if len(got) != 2 {
		t.Fatalf("items = %d, want 2", len(got))
	}
	if got[1]["mode"] != "Cash" || got[1]["mode_carried"] != false {
		t.Fatalf("rent mode = %v carried %v, want Cash said", got[1]["mode"], got[1]["mode_carried"])
	}
}

func TestMarkSpokenSplitDoesNotCrossWords(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Goa Trip"}, Friends: []string{"Rahul", "Aditya"}}
	dinner := map[string]any{"type": "expense"}
	markSpokenSplit(dinner, "dinner 2400 split with Rahul and Aditya, got rupees 200 change", known)
	details := dinner["split_candidate_details"].(map[string]any)
	if details["group_name"] != nil {
		t.Fatalf("group = %v, want none", details["group_name"])
	}
	if people, _ := details["participants"].([]any); len(people) != 2 {
		t.Fatalf("people = %v, want Rahul and Aditya", people)
	}
}

func TestMarkSpokenSplitKeepsPeopleSaidInDevanagari(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Flat 4B", "Ria & Me"}, Friends: []string{"Rahul", "Ria", "Mona"}}

	rent := map[string]any{"type": "expense", "split_candidate": true, "split_candidate_details": map[string]any{
		"group_name":   "Flat 4B",
		"participants": []any{map[string]any{"friend_name": "Rahul", "share_amount": 5000.0, "direction": "friend_owes_user"}},
	}}
	markSpokenSplit(rent, "किराया फ्लैट 4B ग्रुप में स्प्लिट कर दो, राहुल का 5000", known)
	if people, _ := rent["split_candidate_details"].(map[string]any)["participants"].([]any); len(people) != 1 {
		t.Fatalf("people = %v, want Rahul kept", people)
	}

	cab := map[string]any{"type": "expense", "split_candidate": true, "split_candidate_details": map[string]any{
		"group_name":   "Ria & Me",
		"participants": []any{map[string]any{"friend_name": "Ria", "share_amount": nil, "direction": "friend_owes_user"}},
	}}
	markSpokenSplit(cab, "cab 400 split in Ria & Me with Ria", known)
	if people, _ := cab["split_candidate_details"].(map[string]any)["participants"].([]any); len(people) != 1 {
		t.Fatalf("people = %v, want Ria kept", people)
	}

	// "में" is not Mona.
	chai := map[string]any{"type": "expense"}
	markSpokenSplit(chai, "चाय स्प्लिट कर दो राहुल के साथ ऑफिस में", known)
	people, _ := chai["split_candidate_details"].(map[string]any)["participants"].([]any)
	if len(people) != 1 || people[0].(map[string]any)["friend_name"] != "Rahul" {
		t.Fatalf("people = %v, want only Rahul", people)
	}
}
