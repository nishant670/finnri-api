package http

import (
	"testing"

	"finnri/internal/ai"

	"github.com/gin-gonic/gin"
)

// The 10 Dec device report: one ₹611 grocery payment, split in a group, came
// back as two ₹611 rows. Live reads of the sentence named the instruction row
// "Split Expense", "To be split" or "Groceries", so the row is judged by the
// user's words, never by the model's title.
const groceryTranscript = "छः सौ ग्यारह रुपये ग्रोसरी पर खर्च किए हैं एचडीएफसी स्विग्गी कार्ड से पे किया है स्प्लिट कर दो इसको बुबू दुदू डेली ग्रुप में।"

const groceryPayment = "छः सौ ग्यारह रुपये ग्रोसरी पर खर्च किए हैं एचडीएफसी स्विग्गी कार्ड से पे किया है"

const grocerySplitWords = "स्प्लिट कर दो इसको बुबू दुदू डेली ग्रुप में"

func groceryRow() map[string]any {
	return map[string]any{
		"type": "expense", "title": "Groceries", "amount": float64(611), "mode": "Credit Card", "account_hint": "HDFC",
		"merchant": "Swiggy", "category": "Food & Drinks", "source_text": groceryPayment,
	}
}

func TestFoldInstructionRowsWhateverTheModelCalledThem(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Bubu Dudu Daily", "Goa Trip"}, Friends: []string{"QA Ria", "QA Aarav"}}
	cases := []struct {
		name string
		row  map[string]any
	}{
		// Seen live, 10 Dec.
		{"Split Expense", map[string]any{"type": "expense", "title": "Split Expense", "amount": float64(611), "mode": "Credit Card", "source_text": grocerySplitWords}},
		{"To be split, no amount", map[string]any{"title": "To be split", "amount": float64(0), "mode_carried": true, "source_text": grocerySplitWords}},
		// What the device showed: the same title, the payment carried.
		{"Groceries again", map[string]any{"type": "expense", "title": "Groceries", "amount": float64(611), "mode": "Credit Card", "mode_carried": true, "source_text": grocerySplitWords}},
		{"the whole sentence again", map[string]any{"type": "expense", "title": "Groceries Split", "amount": float64(611), "source_text": groceryTranscript}},
		{"the payment's tail and the split", map[string]any{"type": "expense", "title": "Shared bill", "amount": float64(611), "source_text": "कार्ड से पे किया है " + grocerySplitWords}},
		{"the share", map[string]any{"type": "expense", "title": "Bubu Dudu share", "amount": float64(203.67), "source_text": grocerySplitWords}},
		{"the amount said again", map[string]any{"type": "expense", "title": "Groceries", "amount": float64(611), "mode_carried": true, "source_text": "छः सौ ग्यारह रुपये ग्रोसरी " + grocerySplitWords}},
		{"no words, a split title", map[string]any{"type": "expense", "title": "Split", "amount": float64(611)}},
		{"Hinglish", map[string]any{"type": "expense", "title": "Group expense", "amount": float64(611), "source_text": "isko split kar do bubu dudu daily group mein"}},
		{"English", map[string]any{"type": "expense", "title": "Expense to split", "amount": float64(611), "source_text": "and split this one equally in the Bubu Dudu group please"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := foldInstructionItems([]map[string]any{groceryRow(), tc.row}, groceryTranscript, known)
			if len(got) != 1 {
				t.Fatalf("rows = %d, want the one payment", len(got))
			}
			if got[0]["amount"] != float64(611) || got[0]["title"] != "Groceries" || got[0]["split_candidate"] != true {
				t.Fatalf("payment = %v", got[0])
			}
		})
	}
}

func TestFoldPaymentOnlyRowSaidInDevanagari(t *testing.T) {
	transcript := "छः सौ ग्यारह रुपये ग्रोसरी पर खर्च किए हैं एचडीएफसी स्विग्गी कार्ड से पे किया है"
	items := []map[string]any{
		{"type": "expense", "title": "Groceries", "amount": float64(611), "source_text": "छः सौ ग्यारह रुपये ग्रोसरी पर खर्च किए हैं"},
		{"type": "expense", "title": "Card payment", "amount": float64(611), "mode": "Credit Card", "account_hint": "HDFC Swiggy", "source_text": "एचडीएफसी स्विग्गी कार्ड से पे किया है"},
	}
	got := foldInstructionItems(items, transcript, ai.KnownNames{})
	if len(got) != 1 || got[0]["mode"] != "Credit Card" || got[0]["account_hint"] != "HDFC Swiggy" {
		t.Fatalf("rows = %v", got)
	}
}

func TestFoldKeepsRowsThatNameTheirOwnThing(t *testing.T) {
	known := ai.KnownNames{Groups: []string{"Bubu Dudu Daily"}, Friends: []string{"Rahul"}}
	cases := []struct {
		name       string
		transcript string
		items      []map[string]any
	}{
		{"petrol said with no amount", groceryPayment + " और पेट्रोल भी डलवाया स्प्लिट कर दो", []map[string]any{
			groceryRow(),
			{"type": "expense", "title": "Petrol", "amount": nil, "source_text": "और पेट्रोल भी डलवाया स्प्लिट कर दो"},
		}},
		{"the same words said twice", "auto 60, auto 60", []map[string]any{
			{"type": "expense", "title": "Auto", "amount": float64(60), "source_text": "auto 60"},
			{"type": "expense", "title": "Auto", "amount": float64(60), "source_text": "auto 60"},
		}},
		{"the 10 Dec metro and cab", "सत्ताईस रुपये की पापा के लिए मेट्रो की टिकट बुक करी थी युपीआई से पे किया था आज और रिया के लिए उबर कैब करी थी उसको ऑफिस जाने के लिए जिसके लगे हैं सेकंड दो सौ तेरह पॉइंट नब्बे जो अमेज़न पे वॉलेट से पे हुए हैं जो उबर कैब वाला आया उसको स्प्लिट कर दो बूबू डूडू डेली ग्रुप में", []map[string]any{
			{"type": "expense", "title": "Metro Ticket", "amount": float64(27), "mode": "UPI", "source_text": "सत्ताईस रुपये की पापा के लिए मेट्रो की टिकट बुक करी थी युपीआई से पे किया था आज"},
			{"type": "expense", "title": "Uber Cab", "amount": 213.9, "mode": "Wallets", "source_text": "रिया के लिए उबर कैब करी थी उसको ऑफिस जाने के लिए जिसके लगे हैं सेकंड दो सौ तेरह पॉइंट नब्बे जो अमेज़न पे वॉलेट से पे हुए हैं"},
		}},
		{"the same amount for a new thing", "lunch 200 and 200 for coffee, split it with Rahul", []map[string]any{
			{"type": "expense", "title": "Lunch", "amount": float64(200), "source_text": "lunch 200"},
			{"type": "expense", "title": "Coffee", "amount": float64(200), "source_text": "and 200 for coffee, split it with Rahul"},
		}},
		{"a cab with no amount, split", "dinner 2400 on card, and a cab home, split with Rahul", []map[string]any{
			{"type": "expense", "title": "Dinner", "amount": float64(2400), "source_text": "dinner 2400 on card"},
			{"type": "expense", "title": "Split", "amount": nil, "source_text": "and a cab home, split with Rahul"},
		}},
		{"an empty row", "breakfast 180, something", []map[string]any{
			{"type": "expense", "title": "Breakfast", "amount": float64(180), "source_text": "breakfast 180"},
			{},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldInstructionItems(tc.items, tc.transcript, known); len(got) != len(tc.items) {
				t.Fatalf("rows = %d, want %d", len(got), len(tc.items))
			}
		})
	}
}

func TestParseBatchFoldsTheGrocerySplitRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	batch := `{"stage":"batch","intent":"capture","items":[` +
		`{"type":"expense","title":"Groceries","amount":611,"mode":"Credit Card","account_hint":"HDFC","merchant":"Swiggy","category":"Food & Drinks","time_slot":null,"mode_carried":false,"split_candidate":true,"split_candidate_details":{"group_name":"Bubu Dudu Daily","participants":[],"missing_fields":[]},"source_text":"` + groceryPayment + `"},` +
		`{"type":"expense","title":"Split Expense","amount":611,"mode":"Credit Card","time_slot":null,"mode_carried":false,"source_text":"` + grocerySplitWords + `"}]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, groceryTranscript, true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if body["kind"] == "batch" || body["items"] != nil {
		t.Fatalf("one grocery payment came back as a batch: %s", response.Body.String())
	}
	if body["title"] != "Groceries" || body["amount"] != float64(611) || body["split_candidate"] != true {
		t.Fatalf("draft = %v %v split %v", body["title"], body["amount"], body["split_candidate"])
	}
	details, _ := body["split_candidate_details"].(map[string]any)
	if details["group_name"] != "Bubu Dudu Daily" {
		t.Fatalf("group = %v, want Bubu Dudu Daily", details["group_name"])
	}
}
