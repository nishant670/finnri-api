package http

import (
	"regexp"
	"strings"
	"unicode"

	"finnri/internal/ai"
)

/*
Spoken splits (8 Dec 2026 device report).

"बत्तीस हज़ार पाँच सौ मंथली रेंट फॉर नोएडा होम पेड टू द ओनर, स्प्लिट कर दो
बूबू डुडू ग्रुप में, पेड बाय कैश टुडे" is one rent payment, to be split in the
Bubu Dudu group. The speak-your-day read returned two rows, "Rent" and "Rent
Split", both ₹32,500, and neither had the split turned on. Two guards:

  - foldInstructionItems: an item that is only an instruction about the
    payment before it (split it, add it to an event) is folded into that
    payment, not saved as a second ₹32,500.
  - markSpokenSplit: when the words ask for a split and the draft forgot it,
    the split is turned on, with the saved group or friends that were said.
    The normaliser then asks for the friend or group if none is known.

Whisper writes Hinglish in Devanagari ("स्प्लिट"), and Go's \b only knows
ASCII letters, so the Devanagari words sit outside the \b group.
*/

var splitLanguage = regexp.MustCompile(`(?i)\b(split\w*|divid\w*\s+(it\s+)?(with|between|among|amongst)|shar(e|ed|ing)\s+(it\s+|this\s+)?(with|between|among|amongst)|baant\w*|batwara)\b` +
	`|स्प्लिट|बांट|बाँट|बंटवारा|बँटवारा|डिवाइड`)

// paymentMeans are the ways a bill is paid; splitting across them is how it
// was paid, not a sharing with anyone.
const paymentMeans = `(my\s+)?(two\s+|2\s+)?(cards?|cash|upi|wallets?|gpay|google\s*pay|phone\s*pe|phonepe|paytm|accounts?|hdfc|sbi|icici|axis|kotak|amex|credit|debit|bank)`

// notASplit is "split" that is not a sharing: a split AC, a bill paid half on
// card and half in cash, a purchase turned into EMIs, the Splitwise app.
var notASplit = regexp.MustCompile(`(?i)` +
	`\bsplit\s+(ac|a\.c\.?|air\s*conditioner\w*|unit|system|screen|view|pea\w*|ends?)\b` +
	`|\bsplitwise\b` +
	`|\bsplit\s+(the\s+)?(payment|pay|tender)\b` +
	`|\bsplit\w*\s+(it\s+|this\s+|that\s+|the\s+(bill|payment|amount)\s+)?(between|across|over|on|in)\s+` + paymentMeans + `\b` +
	`|\bsplit\w*\s+(it\s+|this\s+|that\s+|the\s+\w+\s+)?(into|in)\s+(\d+|[a-z]+)\s+(emis?|instal?l?ments?|parts?|payments?|months?)\b` +
	`|\b(emis?|instal?l?ments?|kisht\w*|kist\w*)\s+(mein|me|mai|में|मे)\s+split\w*` +
	`|स्प्लिट\s+(एसी|ए\.सी\.|पेमेंट)` +
	`|(ईएमआई|किश्त\S*|किस्त\S*|emis?)\s+(में|मे|mein|me)\s+स्प्लिट`)

// eventInstruction is "add it to the Goa trip": an instruction, not a payment.
var eventInstruction = regexp.MustCompile(`(?i)\b(add|put|move|log)\s+(it|this|that|them)\s+(to|in|into|under)\b|\bin\s+(the\s+)?event\b|इवेंट`)

// ownAmount spots words that state an amount: digits, or the number words an
// amount is spoken with in English, Hinglish and Hindi. Not "saath": it is
// sixty, but far more often "with" ("Rahul ke saath split kar do").
var ownAmount = regexp.MustCompile(`(?i)[0-9०-९]` +
	`|\b(hundred|thousand|lakh|lac|crore|sau|hazaa?r|hajaa?r|rupees?|rs|bucks|` +
	`ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|` +
	`das|gyarah|barah|pandrah|bees|pachees|tees|chalees|chalis|pachaas|pachas|sattar|assi|nabbe)\b` +
	`|सौ|हज़ार|हजार|लाख|करोड़|रुपये|रुपए|रुपया|दस|ग्यारह|बारह|पंद्रह|पन्द्रह|बीस|पच्चीस|तीस|चालीस|पचास|साठ|सत्तर|अस्सी|नब्बे`)

func asksForSplit(text string) bool {
	return splitLanguage.MatchString(notASplit.ReplaceAllString(text, " "))
}

// markSpokenSplit turns the split on when the words asked for one.
func markSpokenSplit(entry map[string]any, source string, known ai.KnownNames) {
	if entry == nil || !asksForSplit(source) {
		return
	}
	if kind, _ := entry["type"].(string); kind != "" && !strings.EqualFold(kind, "expense") {
		return
	}
	entry["split_candidate"] = true
	details, _ := entry["split_candidate_details"].(map[string]any)
	if details == nil {
		details = map[string]any{"group_name": nil, "participants": []any{}, "missing_fields": []any{}}
		entry["split_candidate_details"] = details
	}
	if name, _ := details["group_name"].(string); strings.TrimSpace(name) != "" {
		dropPeopleNotSaid(details, source, known.Friends)
		return
	}
	if participants, _ := details["participants"].([]any); len(participants) > 0 {
		return
	}
	group := savedGroupIn(source, known.Groups)
	if group == "" {
		group = savedGroupBySound(source, known.Groups)
	}
	if group != "" {
		details["group_name"] = group
	}
	// The batch read often drops the split's people (8 Dec live check:
	// "dinner 2400 split with Rahul and Aditya" came back with none). Saved
	// friends named in the words go in with no share: the app splits equally.
	// Beside a group, a friend whose name is a piece of the group's name was
	// saying the group.
	people := []any{}
	for _, friend := range savedFriendsIn(source, known.Friends) {
		if group != "" && isWordOf(group, friend) {
			continue
		}
		people = append(people, map[string]any{"friend_name": friend, "share_amount": nil, "direction": "friend_owes_user"})
	}
	if len(people) > 0 {
		details["participants"] = people
	}
}

// dropPeopleNotSaid keeps, beside a named group, only the people the words
// name: the model sometimes lists the group itself, its pieces, or made-up
// members, as people. A saved friend is kept when said, even when the group's
// name holds their name too ("Ria & me").
func dropPeopleNotSaid(details map[string]any, source string, friends []string) {
	participants, _ := details["participants"].([]any)
	if len(participants) == 0 {
		return
	}
	group, _ := details["group_name"].(string)
	kept := make([]any, 0, len(participants))
	for _, value := range participants {
		person, _ := value.(map[string]any)
		name, _ := person["friend_name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(name, strings.TrimSpace(group)) {
			continue
		}
		if isWordOf(group, name) && !isSavedName(friends, name) {
			continue
		}
		if !nameIsSaid(source, name) {
			continue
		}
		kept = append(kept, value)
	}
	details["participants"] = kept
}

// isWordOf says whether name is one or more whole words of phrase.
func isWordOf(phrase, name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return name != "" && containsWord(strings.ToLower(phrase), name)
}

func isSavedName(names []string, name string) bool {
	for _, saved := range names {
		if strings.EqualFold(strings.TrimSpace(saved), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// nameIsSaid says whether a person's name is in the words, as whole words, or
// by sound when the words are in Devanagari ("राहुल" for Rahul).
func nameIsSaid(text, name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	return containsWord(strings.ToLower(text), lower) || saidBySound(text, name)
}

// hindiFunctionWords are short Devanagari words whose consonants look like a
// name's: "में" is "Mona" to a skeleton.
var hindiFunctionWords = map[string]bool{
	"में": true, "मे": true, "मैं": true, "से": true, "के": true, "की": true, "का": true, "को": true, "ने": true,
	"है": true, "हैं": true, "और": true, "कर": true, "दो": true, "दिया": true, "किया": true, "था": true, "थे": true,
	"भी": true, "तो": true, "पर": true, "लिए": true, "साथ": true, "वाला": true, "वाले": true, "मेरा": true, "मेरे": true,
}

// saidBySound says whether every word of name (two consonants or more) is a
// Devanagari word of the text, compared by consonants.
func saidBySound(text, name string) bool {
	if !strings.ContainsFunc(text, isDevanagari) {
		return false
	}
	spoken := map[string]bool{}
	for _, word := range strings.Fields(text) {
		if !strings.ContainsFunc(word, isDevanagari) || hindiFunctionWords[word] {
			continue
		}
		if skeleton := consonantSkeleton(transliterateDevanagari(word)); len(skeleton) >= 2 {
			spoken[skeleton] = true
		}
	}
	matched := false
	for _, word := range strings.Fields(strings.ToLower(name)) {
		skeleton := consonantSkeleton(word)
		if len(skeleton) < 2 {
			continue
		}
		if !spoken[skeleton] {
			return false
		}
		matched = true
	}
	return matched
}

// savedFriendsIn returns the saved friends named in the text: as whole words,
// or by sound in Devanagari.
func savedFriendsIn(text string, friends []string) []string {
	found := []string{}
	for _, friend := range friends {
		name := strings.TrimSpace(friend)
		if len([]rune(name)) >= 3 && nameIsSaid(text, name) {
			found = append(found, friend)
		}
	}
	return found
}

// savedGroupIn returns the one saved group whose name is said in the text,
// spaces or not ("bubududu daily"), or "" when none or several are.
func savedGroupIn(text string, groups []string) string {
	said := strings.ToLower(text)
	compact := strings.Join(strings.Fields(said), "")
	found := ""
	for _, group := range groups {
		name := strings.ToLower(strings.TrimSpace(group))
		if len([]rune(name)) < 3 {
			continue
		}
		if strings.Contains(said, name) || strings.Contains(compact, strings.Join(strings.Fields(name), "")) {
			if found != "" && found != group {
				return ""
			}
			found = group
		}
	}
	return found
}

// withoutNamedThings drops the group, event and saved names the item names
// from its words: "Flat 4B" is a name, not an amount.
func withoutNamedThings(source string, item map[string]any) string {
	names := []string{}
	if details, _ := item["split_candidate_details"].(map[string]any); details != nil {
		if name, _ := details["group_name"].(string); name != "" {
			names = append(names, name)
		}
	}
	if name, _ := item["event_name"].(string); name != "" {
		names = append(names, name)
	}
	lower := strings.ToLower(source)
	for _, name := range names {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			lower = strings.ReplaceAll(lower, name, " ")
		}
	}
	return lower
}

/*
Which rows are only instructions (10 Dec 2026 device report).

"छः सौ ग्यारह रुपये ग्रोसरी पर खर्च किए हैं एचडीएफसी स्विग्गी कार्ड से पे किया
है स्प्लिट कर दो इसको बुबू दुदू डेली ग्रुप में" is one ₹611 payment. The batch
read sometimes makes "स्प्लिट कर दो इसको बुबू दुदू डेली ग्रुप में" a row of its
own, and names it whatever it likes: "Split Expense", "To be split", "Groceries".
The first guard judged a row by its title against a list of known title words,
so every new title the model made up ("expense", "be") let the row through as
a second ₹611. In live runs of that sentence, 2 in 20 reads came back so.

The title is the model's; the source words are the user's. So a row is judged
by its own words: the part of the transcript that is the row's and not the
payment's before it. When those words state no amount and name nothing new
(only split, event, payment, date and filler words, saved names, and the
payment's own words), the row has no payment of its own to be.
*/

// instructionWords never name a thing that was bought: filler, split and
// event words, and what models call an instruction row ("Split Expense").
var instructionWords = wordSet(
	// English
	"a", "an", "the", "it", "its", "it's", "one", "this", "that", "these", "those", "them", "him", "her", "me", "us", "my", "our", "your",
	"and", "also", "too", "then", "please", "pls", "just", "all", "each", "equally", "equal", "half", "halves", "both",
	"with", "to", "for", "of", "in", "into", "on", "among", "amongst", "between", "from", "by", "via", "through", "using", "under",
	"is", "was", "be", "been", "being", "are", "were", "do", "did", "done", "make", "made", "add", "added", "put", "move", "log", "logged",
	"split", "splits", "splitting", "share", "shared", "sharing", "divide", "divided", "dividing",
	"group", "grp", "event", "trip", "friends", "friend", "people", "everyone", "everybody",
	"expense", "expenses", "spend", "spends", "spent", "bill", "bills", "amount", "transaction", "entry", "item", "cost", "charge", "same", "above",
	// Hinglish
	"kar", "karo", "kardo", "karna", "karde", "de", "dena", "dedo", "do", "kiya", "diya", "hai", "hain", "tha", "thi", "the",
	"isko", "usko", "ise", "use", "ye", "yeh", "wo", "woh", "isme", "usme", "mein", "me", "mai", "se", "ke", "ki", "ka", "ko", "par", "pe",
	"pehla", "pehli", "pehle", "doosra", "doosri", "doosre", "dusra", "dusri", "dusre", "teesra", "teesri", "dono", "first", "second", "third", "last", "latter", "former", "other",
	"aur", "bhi", "saath", "sath", "beech", "bich", "sab", "sabke", "sabme", "barabar", "baant", "baanto", "baantna", "batwara", "wala", "wale", "waala", "waale",
	// Devanagari
	"कर", "करो", "करना", "करदो", "करके", "दो", "दे", "देना", "दीजिए", "दिया", "किया", "किए", "है", "हैं", "था", "थी", "थे",
	"इसको", "उसको", "इसे", "उसे", "ये", "यह", "वो", "वह", "इस", "उस", "इसमें", "उसमें", "में", "मे", "मैं", "से", "के", "की", "का", "को", "ने", "पर",
	"और", "भी", "साथ", "बीच", "सब", "सबके", "सबमें", "बराबर", "आपस", "वाला", "वाले", "वाली", "ग्रुप", "इवेंट", "ट्रिप", "प्लीज", "खर्चा", "खर्च", "बिल",
	"पहला", "पहली", "पहले", "दूसरा", "दूसरी", "दूसरे", "तीसरा", "तीसरी", "दोनों", "आखिरी",
	"जी", "तो", "ही", "ना", "न", "या", "एक", "अब", "फिर", "बस", "हम", "हमारे", "मेरा", "मेरे", "मेरी", "इसका", "उसका", "इसकी", "उसकी", "हुआ", "हुए", "हुई",
)

// paymentWords say how or when something was paid, and nothing else.
var paymentWords = wordSet(
	"paid", "pay", "payment", "cash", "upi", "card", "cards", "credit", "debit", "gpay", "phonepe", "paytm", "online", "wallet", "wallets",
	"bank", "account", "netbanking", "hdfc", "sbi", "icici", "axis", "kotak", "amex", "rupay", "visa", "mastercard",
	"today", "yesterday", "tonight", "morning", "evening", "aaj", "kal", "subah", "shaam", "raat",
	"पेड", "बाय", "पे", "पेमेंट", "कैश", "नकद", "यूपीआई", "कार्ड", "क्रेडिट", "डेबिट", "ऑनलाइन", "वॉलेट", "बैंक", "अकाउंट", "खाते", "खाता",
	"एचडीएफसी", "एसबीआई", "आईसीआईसीआई", "एक्सिस", "कोटक", "अमेक्स", "पेटीएम", "फोनपे", "जीपे", "गूगल", "रुपे", "वीजा",
	"टुडे", "आज", "कल", "सुबह", "शाम", "रात", "थ्रू", "विद", "ऑन", "बाय",
)

func wordSet(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[word] = true
	}
	return set
}

// spokenWords splits words on spaces and punctuation, the Devanagari danda
// included.
func spokenWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '.' || r == '!' || r == '?' || r == '-' || r == '/' || r == '(' || r == ')' ||
			r == ':' || r == ';' || r == '"' || r == '\'' || r == '&' || r == '।' || r == '॥'
	})
}

// moneyCameBack is money said to have come back, not a split still to ask for.
var moneyCameBack = regexp.MustCompile(`(?i)\b(back|returned|returns?|received|receive|got|gave|given|refund\w*|credited|repaid|mila|mile|mili|wapas|vapas|lautaa?\w*|diye|diya\s+mujhe)\b` +
	`|वापस|मिला|मिले|मिली|लौटा\S*|रिफंड|दिए\s+मुझे|मुझे\s+दि\S*`)

// ownWords is the part of the row's words that is not the payment before it.
// A model that gave the row the whole sentence, or the payment's words again,
// left the row nothing of its own but the instruction. When the transcript
// holds the words twice ("auto 60, auto 60"), each said one is its own.
func ownWords(source, prevSource, transcript string) string {
	source, prevSource = strings.TrimSpace(source), strings.TrimSpace(prevSource)
	if source == "" || prevSource == "" || transcript == "" {
		return source
	}
	if strings.Count(transcript, source) != 1 || strings.Count(transcript, prevSource) != 1 {
		return source
	}
	start, prevStart := strings.Index(transcript, source), strings.Index(transcript, prevSource)
	end, prevEnd := start+len(source), prevStart+len(prevSource)
	if prevEnd <= start || end <= prevStart {
		return source
	}
	before, after := "", ""
	if start < prevStart {
		before = transcript[start:prevStart]
	}
	if end > prevEnd {
		after = transcript[prevEnd:end]
	}
	return strings.TrimSpace(before + " " + after)
}

// withoutRestatedWords drops the words the payment before already said, and
// the transcript says no more often than that: a row that repeats "छः सौ
// ग्यारह रुपये" before "स्प्लिट कर दो" restates that payment's amount. "Uber
// 300 aur Uber 300" says the 300 twice, so the second is a payment's own.
func withoutRestatedWords(text, said, transcript string) string {
	saidCount := map[string]int{}
	for _, word := range spokenWords(said) {
		saidCount[word]++
	}
	spokenCount := map[string]int{}
	for _, word := range spokenWords(transcript) {
		spokenCount[word]++
	}
	kept := []string{}
	for _, word := range spokenWords(text) {
		restated := saidCount[word] > 0 && (transcript == "" || spokenCount[word] <= saidCount[word])
		if !restated {
			kept = append(kept, word)
		}
	}
	return strings.Join(kept, " ")
}

// saysSomethingNew says whether the row's own words name anything that is not
// an instruction about the payment before it: a word that is not filler, a
// split, event, payment or date word, a saved name, or the payment's own.
func saysSomethingNew(words string, item, prev map[string]any, known ai.KnownNames) bool {
	words = notASplit.ReplaceAllStringFunc(words, func(match string) string {
		// "split AC" is a thing: keep its words, without the "split".
		return strings.Replace(strings.ToLower(match), "split", "", 1)
	})
	named := map[string]bool{}
	sounds := []string{}
	add := func(text string, bySound bool) {
		for _, word := range spokenWords(text) {
			named[word] = true
			if bySound && !strings.ContainsFunc(word, isDevanagari) {
				sounds = append(sounds, word)
			}
		}
	}
	prevSource, _ := prev["source_text"].(string)
	add(prevSource, false)
	for _, key := range []string{"title", "merchant", "account_hint", "category"} {
		value, _ := prev[key].(string)
		add(value, true)
	}
	// The row's own payment ("HDFC Swiggy card") is folded in with it.
	if hint, _ := item["account_hint"].(string); hint != "" {
		add(hint, true)
	}
	if details, _ := item["split_candidate_details"].(map[string]any); details != nil {
		name, _ := details["group_name"].(string)
		add(name, true)
		participants, _ := details["participants"].([]any)
		for _, value := range participants {
			if person, _ := value.(map[string]any); person != nil {
				friend, _ := person["friend_name"].(string)
				add(friend, true)
			}
		}
	}
	if name, _ := item["event_name"].(string); name != "" {
		add(name, true)
	}
	for _, names := range [][]string{known.Groups, known.Friends, known.Events} {
		for _, name := range names {
			add(name, true)
		}
	}
	for _, word := range namesBeforeGroupWords(words) {
		named[word] = true
	}
	for _, word := range spokenWords(words) {
		if instructionWords[word] || paymentWords[word] || named[word] || splitLanguage.MatchString(word) {
			continue
		}
		// No length rule: "चाय" and "ऑटो" are a consonant or one each.
		if strings.ContainsFunc(word, isDevanagari) && soundsLikeAny(consonantSkeleton(transliterateDevanagari(word)), sounds) {
			continue
		}
		return true
	}
	return false
}

// groupNouns end a spoken group's name: "the flat group", "बुबू दुदू ग्रुप".
// eventNouns end an event's: "the Goa trip".
var (
	groupNouns = wordSet("group", "grp", "ग्रुप")
	eventNouns = wordSet("trip", "event", "ट्रिप", "इवेंट")
)

// namesBeforeGroupWords returns the words of a name said before a group word,
// up to three back, unsaved names included: "split it in the flat group"
// names the group "flat". Before "trip" or "event" only when the words put
// the payment in one ("add it to the Goa trip"): "a cab trip" is a ride.
func namesBeforeGroupWords(text string) []string {
	words := spokenWords(text)
	toEvent := eventInstruction.MatchString(text)
	names := []string{}
	for i, word := range words {
		if !groupNouns[word] && !(toEvent && eventNouns[word]) {
			continue
		}
		for j := i - 1; j >= 0 && j >= i-3; j-- {
			if instructionWords[words[j]] || paymentWords[words[j]] || splitLanguage.MatchString(words[j]) {
				break
			}
			names = append(names, words[j])
		}
	}
	return names
}

func hasPaymentWord(text string) bool {
	for _, word := range spokenWords(text) {
		if paymentWords[word] {
			return true
		}
	}
	return false
}

// soundsLikeAny compares a Devanagari word's consonants with Latin words':
// "स्विग्गी" is Swiggy, "ग्रोसरी" is Groceries. Latin "c" is read both as k
// and as s, and an English plural still counts. A word that only starts the
// same is another word: "कुर्ती" is not Kartik.
func soundsLikeAny(spoken string, latin []string) bool {
	if len(spoken) < 2 {
		return false
	}
	for _, word := range latin {
		base := consonantSkeleton(word)
		for _, variant := range []string{base, strings.ReplaceAll(base, "c", "k"), strings.ReplaceAll(base, "c", "s")} {
			if variant == spoken || variant == spoken+"s" {
				return true
			}
		}
	}
	return false
}

// isInstructionFor says whether item is only an instruction about prev: its
// own words state no amount and name nothing new, and it carries prev's
// amount, a share of it for a split, or none.
func isInstructionFor(item, prev map[string]any, transcript string, known ai.KnownNames) bool {
	source, _ := item["source_text"].(string)
	prevSource, _ := prev["source_text"].(string)
	words := ownWords(source, prevSource, transcript)
	kind, _ := item["type"].(string)
	prevKind, _ := prev["type"].(string)
	if kind != "" && prevKind != "" && !strings.EqualFold(kind, prevKind) {
		// The model sometimes books "split it in the group" as the money
		// coming back ("From Bubu Dudu", income ₹16,250). Money that did
		// come back is said so, in the row's own words: "Ria paid me back".
		splitBack := strings.EqualFold(kind, "income") && strings.EqualFold(prevKind, "expense") &&
			asksForSplit(words) && !moneyCameBack.MatchString(words)
		if !splitBack {
			return false
		}
	}
	// A payment said twice ("auto 60, auto 60") is two payments. An
	// instruction said twice ("split kar do" for two payments) is still one.
	if trimmed := strings.TrimSpace(source); trimmed != "" && strings.Count(transcript, trimmed) >= 2 && ownAmount.MatchString(trimmed) {
		return false
	}
	if strings.TrimSpace(source) == "" {
		// No words to go by: the title is all there is, and it must say
		// what the instruction was ("Split"); an empty row is not one.
		words, _ = item["title"].(string)
		if !asksForSplit(words) && !eventInstruction.MatchString(words) && !hasPaymentWord(words) {
			return false
		}
	} else if ownAmount.MatchString(withoutRestatedWords(withoutNamedThings(words, item), prevSource, transcript)) {
		return false
	}
	if amount, ok := coerceParseAmount(item["amount"]); ok && amount > 0 {
		prevAmount, prevOK := coerceParseAmount(prev["amount"])
		split := asksForSplit(words) || asksForSplit(source)
		// A split row may carry the user's share ("Split with Bubu Dudu",
		// ₹16,250 of ₹32,500); the words still named no amount of their own.
		if !prevOK || !(prevAmount == amount || (split && amount < prevAmount)) {
			return false
		}
	}
	if saysSomethingNew(words, item, prev, known) {
		return false
	}
	// It must say what it asks of the payment: a split, an event, how it was
	// paid. "Rahul ko bhi diya" names no new thing, but is no instruction.
	// A row with no words of its own only repeats the payment.
	return strings.TrimSpace(words) == "" || asksForSplit(words) || eventInstruction.MatchString(words) ||
		hasPaymentWord(words) || hasGroupNoun(words)
}

func hasGroupNoun(text string) bool {
	for _, word := range spokenWords(text) {
		if groupNouns[word] || eventNouns[word] {
			return true
		}
	}
	return false
}

/*
foldInstructionItems folds each instruction-only item into the item before it.
What the instruction carried (the split, its group, an event, a payment or a
date the payment didn't have) moves onto that payment, and the payment's
source_text grows to cover both, so the app still lights the words up.
*/
func foldInstructionItems(items []map[string]any, transcript string, known ai.KnownNames) []map[string]any {
	if len(items) < 2 {
		return items
	}
	kept := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if len(kept) == 0 || !isInstructionFor(item, kept[len(kept)-1], transcript, known) {
			kept = append(kept, item)
			continue
		}
		mergeInstruction(kept[len(kept)-1], item, transcript)
	}
	return kept
}

func mergeInstruction(into, from map[string]any, transcript string) {
	source, _ := from["source_text"].(string)
	if strings.TrimSpace(source) == "" {
		source, _ = from["title"].(string)
	}
	if wants, _ := from["split_candidate"].(bool); wants || asksForSplit(source) {
		into["split_candidate"] = true
		if hasSplitDetail(from) && !hasSplitDetail(into) {
			into["split_candidate_details"] = from["split_candidate_details"]
		}
	}
	for _, key := range []string{"event_name", "date"} {
		if isBlank(into[key]) && !isBlank(from[key]) {
			into[key] = from[key]
		}
	}
	// A payment said for the instruction ("…paid by cash") is the payment's
	// own, and beats one the payment only carried from an earlier item; one
	// merely carried onto the instruction says nothing new.
	fromCarried, _ := from["mode_carried"].(bool)
	intoCarried, _ := into["mode_carried"].(bool)
	if !fromCarried && !isBlank(from["mode"]) && (isBlank(into["mode"]) || intoCarried) {
		into["mode"] = from["mode"]
		into["mode_carried"] = false
		if !isBlank(from["account_hint"]) || intoCarried {
			into["account_hint"] = from["account_hint"]
		}
		if needs, _ := into["needs_confirmation"].(map[string]any); needs != nil {
			delete(needs, "mode")
		}
	}
	into["source_text"] = joinedSource(into, from, transcript)
}

func hasSplitDetail(entry map[string]any) bool {
	details, _ := entry["split_candidate_details"].(map[string]any)
	if details == nil {
		return false
	}
	if name, _ := details["group_name"].(string); strings.TrimSpace(name) != "" {
		return true
	}
	participants, _ := details["participants"].([]any)
	return len(participants) > 0
}

func isBlank(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	}
	return false
}

// joinedSource is the transcript's own words from the start of the payment's
// words to the end of the instruction's, or the two joined when they can't be
// found in order.
func joinedSource(into, from map[string]any, transcript string) string {
	first, _ := into["source_text"].(string)
	second, _ := from["source_text"].(string)
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	if first == "" {
		return second
	}
	if second == "" || strings.Contains(first, second) {
		return first
	}
	if start := strings.Index(transcript, first); start >= 0 {
		if at := strings.Index(transcript[start+len(first):], second); at >= 0 {
			return transcript[start : start+len(first)+at+len(second)]
		}
	}
	return first + " " + second
}

/*
savedGroupBySound finds a saved group said in part or in Devanagari: "Bubu
Dudu group" or "बूबू डुडू ग्रुप" for "Bubu Dudu Daily". Both are brought to
consonant skeletons ("bb", "dd"), and a group counts when whole spoken words,
one after another, spell the start of its skeleton, at least four consonants
long. Words are never cut: "got rupees" is not "Goa Trip". Only a single such
group is returned.
*/
func savedGroupBySound(text string, groups []string) string {
	spoken := []string{}
	for _, word := range strings.Fields(withoutGroupWords(transliterateDevanagari(text))) {
		if skeleton := consonantSkeleton(word); skeleton != "" {
			spoken = append(spoken, skeleton)
		}
	}
	found := ""
	for _, group := range groups {
		skeleton := consonantSkeleton(withoutGroupWords(strings.ToLower(group)))
		if len(skeleton) < 4 || !spellsStartOf(spoken, skeleton) {
			continue
		}
		if found != "" && found != group {
			return ""
		}
		found = group
	}
	return found
}

// spellsStartOf says whether some run of whole words, joined, is the start of
// skeleton and at least four consonants long.
func spellsStartOf(words []string, skeleton string) bool {
	for start := range words {
		joined := ""
		for _, word := range words[start:] {
			joined += word
			if !strings.HasPrefix(skeleton, joined) {
				break
			}
			if len(joined) >= 4 {
				return true
			}
		}
	}
	return false
}

func isDevanagari(r rune) bool { return r >= 0x0900 && r <= 0x097F }

var groupWords = regexp.MustCompile(`(?i)\b(group|grp|the|my|our)\b`)

func withoutGroupWords(text string) string { return groupWords.ReplaceAllString(text, " ") }

// consonantSkeleton keeps the consonants of a Latin spelling, with the sounds
// Hindi spellings blur folded together (ph/f, w/v, z/j, k/q/c).
func consonantSkeleton(text string) string {
	text = strings.ToLower(text)
	text = strings.NewReplacer("ph", "f", "bh", "b", "dh", "d", "th", "t", "kh", "k", "gh", "g", "ch", "c", "jh", "j", "sh", "s").Replace(text)
	var out strings.Builder
	for _, r := range text {
		switch {
		case r == 'w':
			out.WriteRune('v')
		case r == 'z':
			out.WriteRune('j')
		case r == 'q':
			out.WriteRune('k')
		case r >= 'a' && r <= 'z' && !strings.ContainsRune("aeiouyh", r):
			out.WriteRune(r)
		}
	}
	return out.String()
}

var devanagariLatin = map[rune]string{
	'क': "k", 'ख': "kh", 'ग': "g", 'घ': "gh", 'ङ': "n", 'च': "ch", 'छ': "chh", 'ज': "j", 'झ': "jh", 'ञ': "n",
	'ट': "t", 'ठ': "th", 'ड': "d", 'ढ': "dh", 'ण': "n", 'त': "t", 'थ': "th", 'द': "d", 'ध': "dh", 'न': "n",
	'प': "p", 'फ': "ph", 'ब': "b", 'भ': "bh", 'म': "m", 'य': "y", 'र': "r", 'ल': "l", 'व': "v", 'श': "sh",
	'ष': "sh", 'स': "s", 'ह': "h", 'ळ': "l",
	'अ': "a", 'आ': "a", 'इ': "i", 'ई': "i", 'उ': "u", 'ऊ': "u", 'ए': "e", 'ऐ': "ai", 'ओ': "o", 'औ': "au", 'ऑ': "o", 'ऋ': "ri",
	'ा': "a", 'ि': "i", 'ी': "i", 'ु': "u", 'ू': "u", 'े': "e", 'ै': "ai", 'ो': "o", 'ौ': "au", 'ॉ': "o", 'ृ': "ri", 'ं': "n", 'ँ': "n",
}

func transliterateDevanagari(text string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(text) {
		if latin, ok := devanagariLatin[r]; ok {
			out.WriteString(latin)
		} else if r == '़' || r == '्' { // nukta, virama
			continue
		} else if isDevanagari(r) {
			out.WriteRune(' ')
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// withoutSpokenGroupNames takes a saved group's name out of Devanagari words
// when the group was said by sound: "बूबू डुडू डेली" is the group "Bubu Dudu
// Daily", and its "डेली" says nothing about how often anything is paid.
func withoutSpokenGroupNames(text string, groups []string) string {
	if !strings.ContainsFunc(text, isDevanagari) {
		return text
	}
	for _, group := range groups {
		if savedGroupBySound(text, []string{group}) == "" {
			continue
		}
		pieces := map[string]bool{}
		for _, word := range strings.Fields(withoutGroupWords(strings.ToLower(group))) {
			if skeleton := consonantSkeleton(word); skeleton != "" {
				pieces[skeleton] = true
			}
		}
		words := strings.Fields(text)
		for i, word := range words {
			if strings.ContainsFunc(word, isDevanagari) && pieces[consonantSkeleton(transliterateDevanagari(word))] {
				words[i] = " "
			}
		}
		text = strings.Join(words, " ")
	}
	return text
}
