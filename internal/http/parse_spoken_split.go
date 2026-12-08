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
    the split is turned on, with the saved group when its name was said. The
    normaliser then asks for the friend or group if none is known.

Whisper writes Hinglish in Devanagari ("स्प्लिट"), and Go's \b only knows
ASCII letters, so the Devanagari words sit outside the \b group.
*/

var splitLanguage = regexp.MustCompile(`(?i)\b(split\w*|divid\w*\s+(it\s+)?(with|between|among|amongst)|shar(e|ed|ing)\s+(it\s+|this\s+)?(with|between|among|amongst)|baant\w*|batwara)\b` +
	`|स्प्लिट|बांट|बाँट|बंटवारा|बँटवारा|डिवाइड`)

// notASplit is "split" that names a thing, not a sharing: a split AC.
var notASplit = regexp.MustCompile(`(?i)\bsplit\s+(ac|a\.c\.?|air\s*conditioner\w*|unit|system|screen|view|pea\w*|ends?)\b|स्प्लिट\s+(एसी|ए\.सी\.)`)

// eventInstruction is "add it to the Goa trip": an instruction, not a payment.
var eventInstruction = regexp.MustCompile(`(?i)\b(add|put|move|log)\s+(it|this|that|them)\s+(to|in|into|under)\b|\bin\s+(the\s+)?event\b|इवेंट`)

// ownAmount spots words that state an amount: digits, or the number words an
// amount is spoken with in English, Hinglish and Hindi.
var ownAmount = regexp.MustCompile(`(?i)[0-9०-९]|\b(hundred|thousand|lakh|lac|crore|sau|hazaa?r|hajaa?r|rupees?|rs)\b|सौ|हज़ार|हजार|लाख|करोड़|रुपये|रुपए`)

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
		dropPeopleNotSaid(details, source)
		return
	}
	if participants, _ := details["participants"].([]any); len(participants) > 0 {
		return
	}
	if group := savedGroupIn(source, known.Groups); group != "" {
		details["group_name"] = group
		return
	}
	if group := savedGroupBySound(source, known.Groups); group != "" {
		details["group_name"] = group
		return
	}
	// The batch read often drops the split's people (8 Dec live check:
	// "dinner 2400 split with Rahul and Aditya" came back with none). Saved
	// friends named in the words go in with no share: the app splits equally.
	people := []any{}
	for _, friend := range savedFriendsIn(source, known.Friends) {
		people = append(people, map[string]any{"friend_name": friend, "share_amount": nil, "direction": "friend_owes_user"})
	}
	if len(people) > 0 {
		details["participants"] = people
	}
}

// dropPeopleNotSaid keeps, beside a named group, only the people the words
// name: the model sometimes lists the group itself, or made-up members, as
// people.
func dropPeopleNotSaid(details map[string]any, source string) {
	participants, _ := details["participants"].([]any)
	if len(participants) == 0 {
		return
	}
	group, _ := details["group_name"].(string)
	said := strings.ToLower(source)
	kept := make([]any, 0, len(participants))
	for _, value := range participants {
		person, _ := value.(map[string]any)
		name, _ := person["friend_name"].(string)
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || strings.Contains(strings.ToLower(group), name) || !containsWord(said, name) {
			continue
		}
		kept = append(kept, value)
	}
	details["participants"] = kept
}

// savedFriendsIn returns the saved friends named, as whole words, in the text.
func savedFriendsIn(text string, friends []string) []string {
	said := strings.ToLower(text)
	found := []string{}
	for _, friend := range friends {
		name := strings.ToLower(strings.TrimSpace(friend))
		if len([]rune(name)) >= 3 && containsWord(said, name) {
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

// withoutNamedThings drops the group and event the item names from its words:
// "Flat 4B" is a name, not an amount.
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
		lower = strings.ReplaceAll(lower, strings.ToLower(strings.TrimSpace(name)), " ")
	}
	return lower
}

// isInstructionFor says whether item is only an instruction about prev: it
// asks for a split or an event, or only says how or when it was paid, names no amount of its own, and carries
// prev's amount (or none).
func isInstructionFor(item, prev map[string]any) bool {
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
func foldInstructionItems(items []map[string]any, transcript string) []map[string]any {
	if len(items) < 2 {
		return items
	}
	kept := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if len(kept) == 0 || !isInstructionFor(item, kept[len(kept)-1]) {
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
	// own; one merely carried onto it says nothing new.
	if carried, _ := from["mode_carried"].(bool); !carried && isBlank(into["mode"]) && !isBlank(from["mode"]) {
		into["mode"] = from["mode"]
		if !isBlank(from["account_hint"]) {
			into["account_hint"] = from["account_hint"]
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
Dudu group" or "बूबू डुडू ग्रुप" for "Bubu Dudu Daily". Both are brought to a
consonant skeleton ("bbdd"), and a group counts when the start of its skeleton,
at least four consonants long, is in the words' skeleton. Only a single such
group is returned.
*/
func savedGroupBySound(text string, groups []string) string {
	said := consonantSkeleton(withoutGroupWords(transliterateDevanagari(text)))
	found := ""
	for _, group := range groups {
		skeleton := consonantSkeleton(withoutGroupWords(strings.ToLower(group)))
		if len(skeleton) < 4 {
			continue
		}
		head := skeleton
		if len(head) > 6 {
			head = head[:6]
		}
		// The spoken name may stop short of the saved one ("Bubu Dudu" of
		// "Bubu Dudu Daily"): try the longest start that is still four long.
		for n := len(head); n >= 4; n-- {
			if strings.Contains(said, head[:n]) {
				if found != "" && found != group {
					return ""
				}
				found = group
				break
			}
		}
	}
	return found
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
		} else if r == '\u093C' || r == '\u094D' { // nukta, virama
			continue
		} else if isDevanagari(r) {
			out.WriteRune(' ')
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}
