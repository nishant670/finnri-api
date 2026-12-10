package http

import (
	"regexp"
	"strings"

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

// instructionTitleWords are what a model calls an instruction row ("Rent
// Split", "Split with Bubu Dudu", "Rent payment"): none names a new thing.
var instructionTitleWords = map[string]bool{
	"split": true, "splits": true, "splitting": true, "share": true, "shared": true, "sharing": true, "divide": true, "divided": true,
	"payment": true, "paid": true, "pay": true, "with": true, "to": true, "the": true, "in": true, "into": true, "for": true, "of": true,
	"and": true, "a": true, "it": true, "group": true, "event": true, "trip": true, "cash": true, "upi": true, "card": true, "by": true,
	"among": true, "between": true, "friends": true, "today": true, "yesterday": true, "&": true, "-": true,
}

// namesSomethingElse says whether the row's title names a thing the payment
// before it doesn't: "Movie tickets" after "Dinner" is its own payment, even
// with no amount said.
func namesSomethingElse(item, prev map[string]any, known ai.KnownNames) bool {
	title, _ := item["title"].(string)
	allowed := map[string]bool{}
	add := func(text string) {
		for _, word := range titleWords(text) {
			allowed[word] = true
		}
	}
	prevTitle, _ := prev["title"].(string)
	prevMerchant, _ := prev["merchant"].(string)
	prevSource, _ := prev["source_text"].(string)
	add(prevTitle)
	add(prevMerchant)
	add(prevSource)
	// The payment's own words in Devanagari, by sound: "Monthly" is "मंथली".
	spoken := map[string]bool{}
	for _, word := range strings.Fields(transliterateDevanagari(prevSource)) {
		if skeleton := consonantSkeleton(word); len(skeleton) >= 2 {
			spoken[skeleton] = true
		}
	}
	if details, _ := item["split_candidate_details"].(map[string]any); details != nil {
		if name, _ := details["group_name"].(string); name != "" {
			add(name)
		}
		participants, _ := details["participants"].([]any)
		for _, value := range participants {
			if person, _ := value.(map[string]any); person != nil {
				name, _ := person["friend_name"].(string)
				add(name)
			}
		}
	}
	if name, _ := item["event_name"].(string); name != "" {
		add(name)
	}
	for _, names := range [][]string{known.Groups, known.Friends, known.Events} {
		for _, name := range names {
			add(name)
		}
	}
	for _, word := range titleWords(title) {
		if instructionTitleWords[word] || allowed[word] || spoken[consonantSkeleton(word)] {
			continue
		}
		return true
	}
	return false
}

func titleWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return r == ' ' || r == ',' || r == '.' || r == '/' || r == '(' || r == ')' || r == ':' || r == '\''
	})
}

// isInstructionFor says whether item is only an instruction about prev: it
// asks for a split or an event, or only says how or when it was paid, names
// no amount and no new thing of its own, and carries prev's amount (or none).
func isInstructionFor(item, prev map[string]any, known ai.KnownNames) bool {
	source, _ := item["source_text"].(string)
	title, _ := item["title"].(string)
	if strings.TrimSpace(source) == "" || ownAmount.MatchString(withoutNamedThings(source, item)) {
		return false
	}
	kind, _ := item["type"].(string)
	prevKind, _ := prev["type"].(string)
	if kind != "" && prevKind != "" && !strings.EqualFold(kind, prevKind) {
		return false
	}
	if namesSomethingElse(item, prev, known) {
		return false
	}
	split := asksForSplit(source) || asksForSplit(title)
	if amount, ok := coerceParseAmount(item["amount"]); ok && amount > 0 {
		prevAmount, prevOK := coerceParseAmount(prev["amount"])
		// A split row may carry the user's share ("Split with Bubu Dudu",
		// ₹16,250 of ₹32,500); the words still named no amount of their own.
		sameMoney := prevOK && (prevAmount == amount || (split && amount < prevAmount))
		if !sameMoney {
			return false
		}
	}
	return split || eventInstruction.MatchString(source) || onlyPaymentWords(source)
}

// paymentWords say how or when something was paid and nothing else: "paid by
// cash today", "पेड बाय कैश टुडे", "UPI se kiya".
var paymentWords = map[string]bool{
	"and": true, "then": true, "it": true, "this": true, "was": true, "is": true, "i": true, "the": true, "my": true, "done": true,
	"paid": true, "pay": true, "payment": true, "by": true, "via": true, "with": true, "through": true, "using": true, "in": true, "on": true, "from": true,
	"cash": true, "upi": true, "card": true, "credit": true, "debit": true, "gpay": true, "phonepe": true, "paytm": true, "online": true, "wallet": true,
	"today": true, "yesterday": true, "aaj": true, "kal": true, "se": true, "mein": true, "kiya": true, "diya": true, "kar": true, "ke": true,
	"पेड": true, "बाय": true, "कैश": true, "यूपीआई": true, "कार्ड": true, "टुडे": true, "आज": true, "कल": true, "से": true, "में": true,
	"किया": true, "दिया": true, "और": true, "ऑनलाइन": true, "नकद": true, "थ्रू": true, "विद": true, "ऑन": true,
}

func onlyPaymentWords(source string) bool {
	words := strings.FieldsFunc(strings.ToLower(source), func(r rune) bool {
		return r == ' ' || r == ',' || r == '.' || r == '!' || r == '?' || r == '-' || r == '।'
	})
	if len(words) == 0 {
		return false
	}
	for _, word := range words {
		if !paymentWords[word] {
			return false
		}
	}
	return true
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
		if len(kept) == 0 || !isInstructionFor(item, kept[len(kept)-1], known) {
			kept = append(kept, item)
			continue
		}
		mergeInstruction(kept[len(kept)-1], item, transcript)
	}
	return kept
}

func mergeInstruction(into, from map[string]any, transcript string) {
	source, _ := from["source_text"].(string)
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
