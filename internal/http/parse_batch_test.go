package http

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"finnri/internal/ai"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/xeipuuv/gojsonschema"
)

// batchFixtureParser answers ParseTextBatch with `batch` and ParseText with
// `single`, and records which one the handler called.
type batchFixtureParser struct {
	batch  []byte
	single []byte
	calls  *[]string
}

func (p batchFixtureParser) Transcribe(context.Context, string, []byte, string) (string, error) {
	return "", nil
}

func (p batchFixtureParser) ParseText(context.Context, string, string, ai.KnownNames) ([]byte, ai.Usage, error) {
	*p.calls = append(*p.calls, "single")
	return p.single, ai.Usage{}, nil
}

func (p batchFixtureParser) ParseTextBatch(context.Context, string, string, ai.KnownNames) ([]byte, ai.Usage, error) {
	*p.calls = append(*p.calls, "batch")
	return p.batch, ai.Usage{}, nil
}

const singleMetroDraft = `{"title":"Metro","amount":45,"type":"expense","currency":"INR","mode":"UPI","category":"Travel","date":"2026-11-18"}`

func batchItem(title string, amount int, mode, slot string, carried bool) string {
	return fmt.Sprintf(`{"title":%q,"amount":%d,"type":"expense","currency":"INR","mode":%q,"category":"Food & Drinks","date":"2026-11-18","time_slot":%q,"mode_carried":%t,"source_text":%q}`,
		title, amount, mode, slot, carried, strings.ToLower(title)+fmt.Sprintf(" %d", amount))
}

func newBatchTestServer(t *testing.T, batch, single string) (*Server, *[]string) {
	t.Helper()
	schema, err := gojsonschema.NewSchema(
		gojsonschema.NewReferenceLoader("file://../../schemas/expense_entry.schema.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	calls := []string{}
	return &Server{
		cfg:       &config.Config{ReqTimeoutSec: 2, TZDefault: "Asia/Kolkata", MaxTranscriptChars: 1000, MaxTranscriptCharsBatch: 3000},
		validator: schema,
		parser:    batchFixtureParser{batch: []byte(batch), single: []byte(single), calls: &calls},
	}, &calls
}

func runBatchParse(t *testing.T, server *Server, text string, multi bool) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	form := url.Values{"hint_text": {text}}
	if multi {
		form.Set("multi", "1")
	}
	request := httptest.NewRequest("POST", "/v1/parse", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = request
	attachParseCreditUser(t, ctx)
	server.handleParse(ctx)
	body := map[string]any{}
	_ = json.Unmarshal(response.Body.Bytes(), &body)
	return response, body
}

func TestParseBatchReturnsItemsChargedOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	batch := `{"stage":"batch","intent":"capture","over_cap_text":null,"items":[` +
		batchItem("Breakfast", 180, "UPI", "morning", false) + `,` +
		batchItem("Auto", 60, "UPI", "Morning", true) + `,` +
		batchItem("Lunch", 450, "Credit Card", "lunchtime", false) + `]}`
	server, calls := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, "breakfast 180 on upi then auto 60, lunch 450 on card", true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if len(*calls) != 1 || (*calls)[0] != "batch" {
		t.Fatalf("parser calls = %v, want one batch call", *calls)
	}
	if body["kind"] != "batch" || body["stage"] != "batch" {
		t.Fatalf("not a batch: %s", response.Body.String())
	}
	if body["credits_charged"] != float64(5) {
		t.Fatalf("credits_charged = %v, want the text price once", body["credits_charged"])
	}
	items, _ := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3: %s", len(items), response.Body.String())
	}
	second := items[1].(map[string]any)
	if second["time_slot"] != "morning" || second["mode_carried"] != true {
		t.Fatalf("batch extras not kept: %v", second)
	}
	if second["source_text"] != "auto 60" {
		t.Fatalf("item source_text = %v, want its own words", second["source_text"])
	}
	if second["stage"] != "draft" {
		t.Fatalf("item was not normalised as a draft: %v", second)
	}
	// The prompt asks for lean items; each still reaches the app with every
	// key a single draft has.
	for _, key := range []string{"merchant", "account_hint", "split_candidate_details", "subscription_candidate", "tags", "needs_confirmation", "clarifications"} {
		if _, present := second[key]; !present {
			t.Fatalf("lean item is missing %q after the server filled it: %v", key, second)
		}
	}
	third := items[2].(map[string]any)
	if third["time_slot"] != nil {
		t.Fatalf("unknown slot should be null, got %v", third["time_slot"])
	}
	if body["ai_request_id"] == nil || body["source_text"] == nil {
		t.Fatalf("batch is missing request id or source text: %s", response.Body.String())
	}
}

func TestParseWithoutMultiKeepsTheSingleRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, calls := newBatchTestServer(t, `{"stage":"batch","items":[]}`, singleMetroDraft)

	response, body := runBatchParse(t, server, "metro 45 via upi", false)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if len(*calls) != 1 || (*calls)[0] != "single" {
		t.Fatalf("parser calls = %v, want the single read for an old app", *calls)
	}
	if body["title"] != "Metro" || body["items"] != nil {
		t.Fatalf("old app got something other than a single draft: %s", response.Body.String())
	}
}

func TestParseBatchOfOneIsASingleDraft(t *testing.T) {
	gin.SetMode(gin.TestMode)
	batch := `{"stage":"batch","items":[` + batchItem("Lunch", 450, "UPI", "afternoon", false) + `]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, "lunch 450 on upi", true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if body["title"] != "Lunch" || body["items"] != nil || body["kind"] == "batch" {
		t.Fatalf("a batch of one should be today's single draft: %s", response.Body.String())
	}
	if _, has := body["time_slot"]; has {
		t.Fatalf("single draft carries a batch-only key: %s", response.Body.String())
	}
}

func TestParseBatchNothingUnderstoodIsFree(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, _ := newBatchTestServer(t, `{"stage":"batch","items":[{},{}]}`, singleMetroDraft)

	response, body := runBatchParse(t, server, "so today I went to the um", true)

	if response.Code != 422 || body["error"] != "non_transactional_prompt" {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if body["credits_charged"] != float64(0) {
		t.Fatalf("credits_charged = %v, want 0", body["credits_charged"])
	}
}

func TestParseBatchCapsAtTenAndReturnsTheRest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	parts := []string{}
	for i := 1; i <= 12; i++ {
		parts = append(parts, batchItem(fmt.Sprintf("Item%d", i), 10*i, "Cash", "evening", i > 1))
	}
	batch := `{"stage":"batch","items":[` + strings.Join(parts, ",") + `]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, "a long day", true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	items, _ := body["items"].([]any)
	if len(items) != ai.MaxBatchItems {
		t.Fatalf("items = %d, want %d", len(items), ai.MaxBatchItems)
	}
	if body["over_cap_text"] != "item11 110, item12 120" {
		t.Fatalf("over_cap_text = %v", body["over_cap_text"])
	}
}

func TestParseBatchDropsUnreadableItemsAndCountsThem(t *testing.T) {
	gin.SetMode(gin.TestMode)
	batch := `{"stage":"batch","items":[` +
		batchItem("Breakfast", 180, "UPI", "morning", false) + `,{},` +
		batchItem("Dinner", 380, "UPI", "night", true) + `]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, "breakfast 180, something, dinner 380", true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	items, _ := body["items"].([]any)
	if len(items) != 2 || body["dropped"] != float64(1) {
		t.Fatalf("items = %d dropped = %v: %s", len(items), body["dropped"], response.Body.String())
	}
}

// mp4WithDuration builds the smallest file mp4DurationSeconds reads: an
// `ftyp` box, an `mdat` box, then `moov` holding a version-0 `mvhd`.
func mp4WithDuration(seconds int, mdatBytes int) []byte {
	box := func(kind string, body []byte) []byte {
		out := make([]byte, 8, 8+len(body))
		binary.BigEndian.PutUint32(out, uint32(8+len(body)))
		copy(out[4:], kind)
		return append(out, body...)
	}
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000)
	binary.BigEndian.PutUint32(mvhd[16:20], uint32(seconds*1000))
	file := box("ftyp", []byte("M4A \x00\x00\x00\x00"))
	file = append(file, box("mdat", make([]byte, mdatBytes))...)
	return append(file, box("moov", box("mvhd", mvhd))...)
}

func TestVoiceIsPricedByLength(t *testing.T) {
	cases := []struct {
		name    string
		audio   []byte
		action  ai.ActionCode
		tooLong bool
	}{
		{"20 s small file", mp4WithDuration(20, 80*1024), ai.ActionTransactionParseVoiceShort, false},
		{"90 s speech-quality day", mp4WithDuration(90, 360*1024), ai.ActionTransactionParseVoiceMedium, false},
		{"31 s under 512 KB is still long", mp4WithDuration(31, 120*1024), ai.ActionTransactionParseVoiceMedium, false},
		{"over two minutes", mp4WithDuration(150, 600*1024), "", true},
		{"unreadable small file falls back to size", make([]byte, 100*1024), ai.ActionTransactionParseVoiceShort, false},
		{"unreadable mid file falls back to size", make([]byte, 900*1024), ai.ActionTransactionParseVoiceMedium, false},
		{"over the byte cap", make([]byte, 1600*1024), "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, tooLong := classifyVoiceParseAction(tc.audio)
			if action != tc.action || tooLong != tc.tooLong {
				t.Fatalf("got (%q, %v), want (%q, %v)", action, tooLong, tc.action, tc.tooLong)
			}
		})
	}
}

func TestMP4DurationReadsVersion1AndRejectsJunk(t *testing.T) {
	mvhd := make([]byte, 112)
	mvhd[0] = 1
	binary.BigEndian.PutUint32(mvhd[20:24], 44100)
	binary.BigEndian.PutUint64(mvhd[24:32], 44100*42)
	box := func(kind string, body []byte) []byte {
		out := make([]byte, 8, 8+len(body))
		binary.BigEndian.PutUint32(out, uint32(8+len(body)))
		copy(out[4:], kind)
		return append(out, body...)
	}
	seconds, ok := mp4DurationSeconds(box("moov", box("mvhd", mvhd)))
	if !ok || seconds != 42 {
		t.Fatalf("v1 duration = %v, %v", seconds, ok)
	}
	if _, ok := mp4DurationSeconds([]byte{0, 0, 0, 200, 'm', 'o', 'o', 'v'}); ok {
		t.Fatal("a box that runs past the end must not parse")
	}
}

// The 26 Nov device test, as the model answered it: three lean items, none
// with a date, though the text opens with "Yesterday".
func TestParseBatchPutsASpokenDayOnUndatedItems(t *testing.T) {
	gin.SetMode(gin.TestMode)
	text := "Yesterday I had sweets in Haldiram for Rs. 175.99 paid by UPI and then had a lunch in office canteen. Aditya paid for it, Rs. 140"
	batch := `{"stage":"batch","intent":"capture","items":[` +
		`{"type":"expense","title":"Sweets","amount":175.99,"mode":"UPI","category":"Food & Drinks","time_slot":null,"mode_carried":false,"source_text":"I had sweets in Haldiram for Rs. 175.99 paid by UPI"},` +
		`{"type":"expense","title":"Lunch","amount":140,"mode":"UPI","category":"Food & Drinks","time_slot":"afternoon","mode_carried":false,"source_text":"had a lunch in office canteen. Aditya paid for it, Rs. 140"}]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	response, body := runBatchParse(t, server, text, true)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	yesterday := todayIn("Asia/Kolkata")
	parsed, _ := time.Parse("2006-01-02", yesterday)
	yesterday = parsed.AddDate(0, 0, -1).Format("2006-01-02")
	for _, value := range body["items"].([]any) {
		item := value.(map[string]any)
		if item["date"] != yesterday {
			t.Fatalf("%v dated %v, want yesterday %s", item["title"], item["date"], yesterday)
		}
		if flags, _ := item["needs_confirmation"].(map[string]any); flags["date"] != nil {
			t.Fatalf("%v still asks to check its date: %v", item["title"], flags)
		}
		for _, field := range item["missing_fields"].([]any) {
			if field == "date" {
				t.Fatalf("%v still lists date as missing", item["title"])
			}
		}
	}
}

func TestFillSpokenDates(t *testing.T) {
	item := func(source string, date any) map[string]any {
		return map[string]any{
			"source_text":        source,
			"date":               date,
			"needs_confirmation": map[string]any{"date": true, "mode": true},
			"missing_fields":     []string{"date"},
		}
	}
	const today = "2026-11-27"

	t.Run("a day word applies forward, not back", func(t *testing.T) {
		items := []map[string]any{
			item("chai 20", nil),
			item("yesterday auto 60", nil),
			item("lunch 140", nil),
			item("today movie 300", nil),
			item("popcorn 200", nil),
		}
		fillSpokenDates(items, "chai 20, yesterday auto 60, lunch 140, today movie 300, popcorn 200", today)
		// The first, with nothing said before it, is today's.
		want := []any{"2026-11-27", "2026-11-26", "2026-11-26", "2026-11-27", "2026-11-27"}
		for i, it := range items {
			if it["date"] != want[i] {
				t.Fatalf("item %d date = %v, want %v", i, it["date"], want[i])
			}
		}
		if flags := items[1]["needs_confirmation"].(map[string]any); flags["date"] != nil || flags["mode"] != true {
			t.Fatalf("flags = %v, want only date cleared", flags)
		}
		if missing := items[1]["missing_fields"].([]string); len(missing) != 0 {
			t.Fatalf("missing_fields = %v", missing)
		}
	})

	t.Run("a date the model gave stands and carries", func(t *testing.T) {
		items := []map[string]any{item("auto 60", "2026-11-23"), item("yesterday lunch 140", nil), item("tea 20", nil)}
		items[0]["needs_confirmation"] = map[string]any{}
		fillSpokenDates(items, "on Sunday auto 60, yesterday lunch 140, tea 20", today)
		if items[0]["date"] != "2026-11-23" || items[1]["date"] != "2026-11-26" || items[2]["date"] != "2026-11-26" {
			t.Fatalf("dates = %v %v %v", items[0]["date"], items[1]["date"], items[2]["date"])
		}
	})

	t.Run("day before yesterday, and words that only look like it", func(t *testing.T) {
		items := []map[string]any{item("dinner 400", nil), item("kal auto 50", nil)}
		fillSpokenDates(items, "day before yesterday dinner 400, kal auto 50", today)
		// kal is a day of its own: yesterday for money paid, still flagged.
		if items[0]["date"] != "2026-11-25" || items[1]["date"] != "2026-11-26" {
			t.Fatalf("dates = %v %v", items[0]["date"], items[1]["date"])
		}
		if !dateFlagged(items[1]) || dateFlagged(items[0]) {
			t.Fatalf("flags = %v %v, want only kal's flagged", items[0]["needs_confirmation"], items[1]["needs_confirmation"])
		}
		paidBack := []map[string]any{item("Priya paid me back 200 for yesterday's dinner", nil), item("chai 30", nil)}
		fillSpokenDates(paidBack, "petrol 500, then Priya paid me back 200 for yesterday's dinner, then chai 30", today)
		if paidBack[0]["date"] != today || paidBack[1]["date"] != today {
			t.Fatalf("yesterday's dinner dated today's items: %v %v", paidBack[0]["date"], paidBack[1]["date"])
		}
		todays := []map[string]any{item("bread 40", nil)}
		fillSpokenDates(todays, "yesterdays bread 40", today)
		if todays[0]["date"] != today {
			t.Fatalf("a word containing yesterday dated the item: %v", todays[0]["date"])
		}
	})

	t.Run("nothing said is today, unless something hints at another day", func(t *testing.T) {
		plain := []map[string]any{item("glue 20", nil), item("tape 30", nil)}
		fillSpokenDates(plain, "glue 20, tape 30", today)
		for _, it := range plain {
			if it["date"] != today || it["needs_confirmation"].(map[string]any)["date"] != nil {
				t.Fatalf("undated item = %v, want today with no date flag", it)
			}
			if it["needs_confirmation"].(map[string]any)["mode"] != true {
				t.Fatal("only the date flag may go")
			}
		}
		for _, text := range []string{"on Sunday auto 50, lunch 140", "auto 50 on the 5th, lunch 140", "3 days ago auto 50, lunch 140", "auto 50 on 5/12, lunch 140"} {
			first, _, _ := strings.Cut(text, ", ")
			hinted := []map[string]any{item(first, nil), item("lunch 140", nil)}
			fillSpokenDates(hinted, text, today)
			for _, it := range hinted {
				if it["date"] != nil || it["needs_confirmation"].(map[string]any)["date"] != true {
					t.Fatalf("%q: item = %v, want undated and flagged", text, it)
				}
			}
		}
		// kal names yesterday, flagged, and the flag carries with the day.
		kal := []map[string]any{item("kal auto 50", nil), item("lunch 140", nil)}
		fillSpokenDates(kal, "kal auto 50, lunch 140", today)
		for _, it := range kal {
			if it["date"] != "2026-11-26" || !dateFlagged(it) {
				t.Fatalf("kal: item = %v, want yesterday and flagged", it)
			}
		}
		// A day said after an item says nothing about it.
		later := []map[string]any{item("glue 20", nil), item("kal tape 30", nil)}
		fillSpokenDates(later, "glue 20, kal tape 30", today)
		if later[0]["date"] != today || dateFlagged(later[0]) || later[1]["date"] != "2026-11-26" || !dateFlagged(later[1]) {
			t.Fatalf("dates = %v %v, want glue today and tape yesterday (flagged)", later[0]["date"], later[1]["date"])
		}
	})

	t.Run("the model's own today, flagged, loses the flag", func(t *testing.T) {
		dated := []map[string]any{item("glue 20", today)}
		fillSpokenDates(dated, "glue 20", today)
		if dated[0]["needs_confirmation"].(map[string]any)["date"] != nil {
			t.Fatalf("flags = %v", dated[0]["needs_confirmation"])
		}
		hinted := []map[string]any{item("auto 50", today)}
		fillSpokenDates(hinted, "kal auto 50", today)
		if hinted[0]["needs_confirmation"].(map[string]any)["date"] != true {
			t.Fatal("a today the model doubted after 'kal' must stay flagged")
		}
	})
}

// The 10 Dec device report: Whisper wrote the day in Devanagari, the model
// left both rows undated, and both were saved as today with nothing flagged.
func TestFillSpokenDatesReadsHindi(t *testing.T) {
	item := func(source string) map[string]any {
		return map[string]any{
			"source_text":        source,
			"date":               nil,
			"needs_confirmation": map[string]any{"date": true},
			"missing_fields":     []any{"date"},
		}
	}
	const today = "2026-12-10"
	check := func(t *testing.T, text string, sources []string, want []any, flagged []bool) {
		t.Helper()
		items := make([]map[string]any, len(sources))
		for i, source := range sources {
			items[i] = item(source)
		}
		fillSpokenDates(items, text, today)
		for i, it := range items {
			if it["date"] != want[i] || dateFlagged(it) != flagged[i] {
				t.Fatalf("%q item %d = %v (flagged %v), want %v (flagged %v)", text, i, it["date"], dateFlagged(it), want[i], flagged[i])
			}
		}
	}

	// A row whose words are the whole text is not placed in it, so a lone row
	// rides with a second one.
	one := func(t *testing.T, source string, want any, flagged bool) {
		t.Helper()
		check(t, source+", चाय 10", []string{source}, []any{want}, []bool{flagged})
	}

	t.Run("the device sentence", func(t *testing.T) {
		text := "दो दिसंबर को पचास हज़ार रुपये अमन को मैंने आईफोन के एडवांस पेमेंट करी तेन कल पचास हज़ार और करी"
		check(t, text,
			[]string{"दो दिसंबर को पचास हज़ार रुपये अमन को मैंने आईफोन के एडवांस पेमेंट करी", "तेन कल पचास हज़ार और करी"},
			[]any{"2026-12-02", "2026-12-09"}, []bool{false, true})
	})

	t.Run("calendar days in every spelling", func(t *testing.T) {
		for text, want := range map[string]string{
			"2 December lunch 400":        "2026-12-02",
			"lunch 400 on the 2nd of Dec": "2026-12-02",
			"December 2nd lunch 400":      "2026-12-02",
			"२ दिसंबर लंच 400":            "2026-12-02",
			"दो दिसम्बर लंच 400":          "2026-12-02",
			"चार नवंबर को रेंट 20000":     "2026-11-04",
		} {
			one(t, text, want, false)
		}
	})

	t.Run("a day still to come is given but flagged", func(t *testing.T) {
		one(t, "पच्चीस दिसंबर पार्टी एडवांस 4000", "2025-12-25", true)
		one(t, "25 Dec 2026 party advance 4000", "2026-12-25", true)
		one(t, "29 Feb lunch 400", nil, true) // 2026 has none: the month still hints
	})

	t.Run("a model date that is neither reading of kal is put right", func(t *testing.T) {
		text := "दो दिसंबर को पचास हज़ार अमन को दिए तेन कल पचास हज़ार और करी"
		items := []map[string]any{item("दो दिसंबर को पचास हज़ार अमन को दिए"), item("तेन कल पचास हज़ार और करी")}
		items[0]["date"], items[1]["date"] = "2026-12-02", "2026-12-08"
		fillSpokenDates(items, text, today)
		if items[0]["date"] != "2026-12-02" || items[1]["date"] != "2026-12-09" || !dateFlagged(items[1]) {
			t.Fatalf("dates = %v %v (flagged %v)", items[0]["date"], items[1]["date"], dateFlagged(items[1]))
		}
		// Yesterday or tomorrow for kal is the model's call; a calendar day too.
		for _, model := range []string{"2026-12-09", "2026-12-11"} {
			kept := []map[string]any{item("kal auto 60")}
			kept[0]["date"] = model
			fillSpokenDates(kept, "kal auto 60, chai 10", today)
			if kept[0]["date"] != model {
				t.Fatalf("kal read as %s became %v", model, kept[0]["date"])
			}
		}
		party := []map[string]any{item("advance for the 25 December party 4000")}
		party[0]["date"] = today
		fillSpokenDates(party, "advance for the 25 December party 4000, chai 10", today)
		if party[0]["date"] != today {
			t.Fatalf("the party's day replaced the payment's: %v", party[0]["date"])
		}
	})

	t.Run("review 10 Dec: promises, possessives, a thing's own day", func(t *testing.T) {
		// kal as a promise: the model's today stands.
		promise := []map[string]any{item("lunch 400, Rahul kal wapas dega")}
		promise[0]["date"] = today
		fillSpokenDates(promise, "lunch 400, Rahul kal wapas dega, chai 10", today)
		if promise[0]["date"] != today {
			t.Fatalf("a promise for tomorrow moved the lunch to %v", promise[0]["date"])
		}
		// A kal with a future verb is a promise: the row is today's.
		one(t, "लंच 400 और राहुल कल वापस देगा", today, false)
		one(t, "lunch 400 rahul kal wapas karega", today, false)
		one(t, "lunch 400, Rahul will return it kal", today, false)
		// The model took yesterday from the promise: today, flagged.
		fromPromise := []map[string]any{item("लंच 400 और राहुल कल वापस देगा")}
		fromPromise[0]["date"] = "2026-12-09"
		fillSpokenDates(fromPromise, "लंच 400 और राहुल कल वापस देगा, चाय 10", today)
		if fromPromise[0]["date"] != today || !dateFlagged(fromPromise[0]) {
			t.Fatalf("promise row = %v (flagged %v), want today flagged", fromPromise[0]["date"], dateFlagged(fromPromise[0]))
		}
		// The past tense still dates it.
		one(t, "राहुल ने कल वापस दिए 400", "2026-12-09", true)
		// "कल के डिनर" is yesterday's dinner: no day from it, only a flag,
		// and a model today is not rewritten.
		one(t, "प्रिया ने कल के डिनर के पैसे वापस दिए 500", nil, true)
		paidBack := []map[string]any{item("priya ne kal ke dinner ke paise wapas diye 500")}
		paidBack[0]["date"] = today
		fillSpokenDates(paidBack, "priya ne kal ke dinner ke paise wapas diye 500, chai 10", today)
		if paidBack[0]["date"] != today {
			t.Fatalf("yesterday's dinner moved the payback to %v", paidBack[0]["date"])
		}
		// A calendar day that may be the order's own: given, flagged.
		one(t, "balance 3000 for the 2 December order", "2026-12-02", true)
		one(t, "2 दिसंबर का ऑर्डर बैलेंस 3000", "2026-12-02", true)
	})

	t.Run("Hindi day words", func(t *testing.T) {
		one(t, "आज चाय 20", today, false)
		one(t, "पेड बाय कैश टुडे चाय 20", today, false)
		one(t, "परसों ऑटो 60", "2026-12-08", true)
	})

	t.Run("words that only look like a day", func(t *testing.T) {
		// "do it" before a pause, not the 2nd.
		check(t, "इसे इवेंट में डाल दो, दिसंबर का रेंट 20000", []string{"दिसंबर का रेंट 20000"}, []any{nil}, []bool{true})
		// "first tea, then auto" is today.
		check(t, "पहले चाय 20, फिर ऑटो 30", []string{"पहले चाय 20", "फिर ऑटो 30"}, []any{today, today}, []bool{false, false})
		// "20 may be 30" is not 20 May (a bare "may" still hints, as before).
		one(t, "auto 20 may be 30", nil, true)
		// "कलम" (pen) is not कल.
		one(t, "कलम 20", today, false)
		// 31 November is no day; November alone still hints.
		one(t, "31 नवंबर रेंट 100", nil, true)
	})

	t.Run("a hint that names no day stops the carry", func(t *testing.T) {
		one(t, "दो दिन पहले चाय 20", nil, true)
		check(t, "2 Dec lunch 400, on Sunday auto 60, tea 20",
			[]string{"2 Dec lunch 400", "on Sunday auto 60", "tea 20"},
			[]any{"2026-12-02", nil, nil}, []bool{false, true, true})
		one(t, "पिछले हफ्ते जूते 2000", nil, true)
	})
}

// The whole batch path: the model named no event, the words said "both … event",
// and the user's saved event goes on both rows with its id.
func TestParseBatchPutsASavedEventSaidForBothOnEveryRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	text := "दो दिसंबर को पचास हज़ार अमन को दिए, तेन कल पचास हज़ार और करी, दोनों को आईफोन इवेंट में डाल दो"
	batch := `{"stage":"batch","intent":"capture","items":[` +
		`{"type":"expense","title":"iPhone Advance","amount":50000,"mode":"Cash","category":"Shopping","time_slot":null,"mode_carried":false,"source_text":"दो दिसंबर को पचास हज़ार अमन को दिए"},` +
		`{"type":"expense","title":"iPhone Payment","amount":50000,"mode":"Cash","category":"Shopping","time_slot":null,"mode_carried":true,"source_text":"तेन कल पचास हज़ार और करी"}]}`
	server, _ := newBatchTestServer(t, batch, singleMetroDraft)

	form := url.Values{"hint_text": {text}, "multi": {"1"}}
	request := httptest.NewRequest("POST", "/v1/parse", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = request
	user := attachParseCreditUser(t, ctx)
	event := models.Event{UserID: user.ID, Name: "iPhone 17"}
	if err := database.DB.Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	server.handleParse(ctx)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	body := map[string]any{}
	_ = json.Unmarshal(response.Body.Bytes(), &body)
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	for _, value := range items {
		item := value.(map[string]any)
		if item["event_name"] != "iPhone 17" || item["event_id"] != float64(event.ID) {
			t.Fatalf("%v: event %v (%v), want iPhone 17 (%d)", item["title"], item["event_name"], item["event_id"], event.ID)
		}
	}
}
