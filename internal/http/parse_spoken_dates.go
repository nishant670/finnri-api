package http

import (
	"strconv"
	"strings"
	"time"
	"unicode"
)

/*
Spoken dates, read by the server (10 Dec 2026 device report).

"दो दिसंबर को पचास हज़ार रुपये अमन को … तेन कल पचास हज़ार और करी" came back
with both rows dated today and "No issues flagged". The model dated them
(2 Dec, 9 Dec) in two runs of three and left both out in the third, and the
server's fallback then read the transcript with ASCII-only patterns: Whisper
writes Hindi in Devanagari, so "दिसंबर" and "कल" were invisible, nothing hinted
at another day, and both rows were stamped today with the date flag cleared.

The reader below works on words, not bytes, so Devanagari counts, and knows:
  - plain days: today / aaj / आज, yesterday, day before yesterday;
  - calendar days: "2 December", "दो दिसंबर", "December 2nd", "2nd of Dec",
    each the most recent such day on or before today unless a year is said;
  - kal / कल and parso / परसों: each means a day either side of today, but
    money a person tells as already paid went yesterday (or the day before),
    so that is the day given, with the date still flagged for a look;
  - other-day hints it can't name a day from (weekdays, "last week", "3 days
    ago", "पिछले हफ्ते", "the 5th"): the item stays undated and flagged.
*/

// dateWord is one word of a transcript, by byte offsets, with its text
// folded for lookup.
type dateWord struct {
	start, end int
	text       string
}

// dateWords splits a transcript into words: runs of letters, combining
// marks (Devanagari vowel signs, virama) and digits.
func dateWords(transcript string) []dateWord {
	words := []dateWord{}
	start := -1
	for i, r := range transcript {
		inWord := unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r) || r == '‌' || r == '‍'
		if inWord && start < 0 {
			start = i
		}
		if !inWord && start >= 0 {
			words = append(words, dateWord{start: start, end: i, text: foldSpokenWord(transcript[start:i])})
			start = -1
		}
	}
	if start >= 0 {
		words = append(words, dateWord{start: start, end: len(transcript), text: foldSpokenWord(transcript[start:])})
	}
	return words
}

// foldSpokenWord lower-cases a word, drops the nukta and zero-width joiners
// (Whisper writes "हज़ार" and "हजार" both) and turns Devanagari digits into
// ASCII ones.
func foldSpokenWord(word string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(word) {
		switch {
		case r == '़' || r == '‌' || r == '‍':
			continue
		case r >= 'क़' && r <= 'य़':
			// क़ ख़ ग़ ज़ ड़ ढ़ फ़ य़ written as one code point.
			b.WriteRune([]rune("कखगजडढफय")[r-'क़'])
		case r >= '०' && r <= '९':
			b.WriteRune('0' + (r - '०'))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// daysAgoWords say "ago" after "din" (day).
var daysAgoWords, dayWords = foldedWordSet("पहले", "pehle", "pahle"), foldedWordSet("दिन", "din", "दिनों")

// promiseAfter says a kal or parso is about something still to come: a
// future verb follows it in the same breath ("राहुल कल वापस देगा", "kal
// dunga", "will pay kal"). "लंच 400 और राहुल कल वापस देगा" is today's lunch
// with a promise attached, not yesterday's lunch.
func promiseAfter(transcript string, words []dateWord, i int) bool {
	for j := i - 1; j >= 0 && j >= i-4; j-- {
		if strings.ContainsAny(transcript[words[j].end:words[j+1].start], ",.;:!?।") {
			break
		}
		if words[j].text == "will" {
			return true
		}
	}
	for j := i + 1; j < len(words) && j <= i+5; j++ {
		if strings.ContainsAny(transcript[words[j-1].end:words[j].start], ",.;:!?।") {
			return false
		}
		if isFutureVerb(words[j].text) {
			return true
		}
	}
	return false
}

// isFutureVerb reads Hindi future tense: देगा, करेंगे, दूंगा, dega, karegi,
// dunga, and English "will".
func isFutureVerb(word string) bool {
	if word == "will" || word == "gonna" {
		return true
	}
	runes := []rune(word)
	if len(runes) >= 3 {
		switch string(runes[len(runes)-1:]) {
		case "ा", "ी", "े":
			if runes[len(runes)-2] == 'ग' && word != "आगे" && word != "लगे" && word != "लगा" && word != "लगी" {
				return true
			}
		}
	}
	for _, ending := range []string{"ega", "egi", "enge", "unga", "ungi", "oge", "ogi"} {
		if len(word) > len(ending)+1 && strings.HasSuffix(word, ending) {
			return true
		}
	}
	return false
}

// hindiOf are the Hindi "of" words: "कल का" is "yesterday's".
var hindiOf = foldedWordSet("का", "के", "की", "ka", "ke", "ki")

// plainDayWords name a day outright, as an offset from today.
// Whisper writes English words said in Hindi in Devanagari too ("पेड बाय
// कैश टुडे").
var plainDayWords = map[string]int{"today": 0, "aaj": 0, "आज": 0, "टुडे": 0, "yesterday": -1, "येस्टरडे": -1}

// guessedDayWords each mean a day before or after today. Money told as paid
// went before, so that day is given, flagged for a look.
var guessedDayWords = map[string]int{"kal": -1, "कल": -1, "parso": -2, "parson": -2, "परसों": -2, "परसो": -2}

// otherDayWords hint at another day without naming it. "पहले" (before) is not
// one on its own: "पहले चाय 20, फिर ऑटो 30" is "first tea, then auto". It
// counts only after "din" ("दो दिन पहले", two days ago); see daysAgoWords.
var otherDayWords = foldedWordSet(
	"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
	"mon", "tue", "tues", "wed", "thu", "thur", "thurs", "fri", "sat", "sun",
	"week", "weekend", "month", "ago", "last", "pichhle", "pichle", "pichhla", "pichhli",
	"somvar", "somwar", "mangalvar", "mangalwar", "budhvar", "budhwar", "guruvar", "guruwar",
	"shukravar", "shukrawar", "shanivar", "shaniwar", "ravivar", "raviwar", "itvar", "itwar",
	"सोमवार", "मंगलवार", "बुधवार", "गुरुवार", "बृहस्पतिवार", "वीरवार", "शुक्रवार", "शनिवार", "रविवार", "इतवार",
	"पिछले", "पिछला", "पिछली", "हफ्ते", "हफ्ता", "हफ्तों", "सप्ताह", "महीने", "महीना",
	"तारीख", "tarikh", "tareekh",
	"मंडे", "ट्यूजडे", "वेडनेसडे", "वेनसडे", "थर्सडे", "फ्राइडे", "सैटरडे", "संडे", "वीक", "वीकेंड", "मंथ", "लास्ट", "एगो",
)

var spokenMonths = map[string]time.Month{
	"january": time.January, "jan": time.January, "जनवरी": time.January,
	"february": time.February, "feb": time.February, "फरवरी": time.February,
	"march": time.March, "mar": time.March, "मार्च": time.March,
	"april": time.April, "apr": time.April, "अप्रैल": time.April, "अप्रेल": time.April,
	"may": time.May, "मई": time.May,
	"june": time.June, "jun": time.June, "जून": time.June,
	"july": time.July, "jul": time.July, "जुलाई": time.July,
	"august": time.August, "aug": time.August, "अगस्त": time.August,
	"september": time.September, "sep": time.September, "sept": time.September, "सितंबर": time.September, "सितम्बर": time.September,
	"october": time.October, "oct": time.October, "अक्टूबर": time.October, "अक्तूबर": time.October,
	"november": time.November, "nov": time.November, "नवंबर": time.November, "नवम्बर": time.November,
	"december": time.December, "dec": time.December, "दिसंबर": time.December, "दिसम्बर": time.December,
	"डिसेंबर": time.December, "डिसेम्बर": time.December, "नवेंबर": time.November, "ऑक्टोबर": time.October,
	"सेप्टेंबर": time.September, "जानुअरी": time.January, "फेब्रुअरी": time.February,
}

// hindiDayNumbers are the days of a month as Whisper writes them in Devanagari.
var hindiDayNumbers = map[string]int{
	"एक": 1, "दो": 2, "तीन": 3, "चार": 4, "पांच": 5, "पाँच": 5, "छह": 6, "छः": 6, "छै": 6, "सात": 7,
	"आठ": 8, "नौ": 9, "दस": 10, "ग्यारह": 11, "बारह": 12, "तेरह": 13, "चौदह": 14, "पंद्रह": 15,
	"पन्द्रह": 15, "सोलह": 16, "सत्रह": 17, "अठारह": 18, "उन्नीस": 19, "बीस": 20, "इक्कीस": 21,
	"बाईस": 22, "तेईस": 23, "तेइस": 23, "चौबीस": 24, "पच्चीस": 25, "छब्बीस": 26, "सत्ताईस": 27,
	"सत्ताइस": 27, "अट्ठाईस": 28, "अठाईस": 28, "अट्ठाइस": 28, "उनतीस": 29, "तीस": 30, "इकतीस": 31,
	"इकत्तीस": 31,
}

func foldedWordSet(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[foldSpokenWord(word)] = true
	}
	return set
}

// digitDay reads "2", "02", "2nd" or "21st" as a day of the month. ordinal
// says the word carried a suffix.
func digitDay(word string) (day int, ordinal bool, ok bool) {
	digits := word
	for _, suffix := range []string{"st", "nd", "rd", "th"} {
		if trimmed, found := strings.CutSuffix(word, suffix); found {
			digits, ordinal = trimmed, true
			break
		}
	}
	if digits == "" || len(digits) > 2 {
		return 0, false, false
	}
	day, err := strconv.Atoi(digits)
	if err != nil || day < 1 || day > 31 {
		return 0, false, false
	}
	return day, ordinal, true
}

// monthDayNumber reads a day of the month in digits or Hindi words.
func monthDayNumber(word string) (int, bool) {
	if day, _, ok := digitDay(word); ok {
		return day, true
	}
	day, ok := hindiDayNumbers[word]
	return day, ok
}

// calendarDay is day/month, in year when it is given, else the most recent
// such day on or before today. ahead says the day is after today, or was moved
// back a year for being so: "25 December" said on 10 December is more likely
// the day of what was paid for (an advance for a party) than the payment, so
// it is given but flagged. False for a day the month doesn't have.
func calendarDay(day int, month time.Month, year int, today time.Time) (date string, ahead bool, ok bool) {
	stated := year != 0
	if !stated {
		year = today.Year()
	}
	when := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if when.Day() != day {
		return "", false, false
	}
	ahead = when.After(today)
	if !stated && ahead {
		when = time.Date(year-1, month, day, 0, 0, 0, 0, time.UTC)
		if when.Day() != day {
			return "", false, false
		}
	}
	return when.Format("2006-01-02"), ahead, true
}

// spokenYear reads a four-digit year said after a date.
func spokenYear(word string) int {
	if len(word) != 4 {
		return 0
	}
	year, err := strconv.Atoi(word)
	if err != nil || year < 2000 || year > 2100 {
		return 0
	}
	return year
}

// spokenCalendarDate reads a calendar date starting at words[i]: "2 December",
// "दो दिसंबर", "2nd of Dec", "December 2", each with an optional year. It
// returns the date, whether it is ahead of today (see calendarDay) and how
// many words it used, or 0 when there is none.
//
// The words must follow each other with nothing but spaces between: in "डाल
// दो, दिसंबर में" the दो is "do it", not the 2nd.
func spokenCalendarDate(transcript string, words []dateWord, i int, today time.Time) (date string, ahead bool, used int) {
	at := func(j int) string {
		if j < len(words) && (j == i || strings.TrimSpace(transcript[words[j-1].end:words[j].start]) == "") {
			return words[j].text
		}
		return ""
	}
	if day, ok := monthDayNumber(at(i)); ok {
		j := i + 1
		if at(j) == "of" {
			j++
		}
		// "20 may be more" is not the 20th of May.
		if month, ok := spokenMonths[at(j)]; ok && !(at(j) == "may" && at(j+1) == "be") {
			used := j - i + 1
			year := spokenYear(at(j + 1))
			if year != 0 {
				used++
			}
			if date, ahead, ok := calendarDay(day, month, year, today); ok {
				return date, ahead, used
			}
		}
	}
	// Month first takes digits only: "may 20" too easily means something else,
	// and a Hindi number after a month is more often an amount.
	if month, ok := spokenMonths[at(i)]; ok && at(i) != "may" {
		if day, _, ok := digitDay(at(i + 1)); ok {
			used := 2
			year := spokenYear(at(i + 2))
			if year != 0 {
				used++
			}
			if date, ahead, ok := calendarDay(day, month, year, today); ok {
				return date, ahead, used
			}
		}
	}
	return "", false, 0
}

// dayMention is a place in a transcript that says which day something was.
type dayMention struct {
	start, end int
	// date is the day said, or "" for a hint at another day that names none.
	date string
	// sure is false when the words leave the day open to a look (kal, parso).
	sure bool
	// hint is true for anything but a plain today, yesterday or day before
	// yesterday: an item told after it may not be today's.
	hint bool
	// relative marks a day counted from today (aaj, yesterday, kal, parso);
	// other is the second reading of kal or parso (tomorrow, the day after).
	relative bool
	other    string
	// promise marks a kal said of something still to come ("कल वापस देगा"):
	// it names no day for the row, and the model must not take one from it.
	promise bool
}

// spokenDayMentions finds every day said in a transcript, in order.
func spokenDayMentions(transcript string, today time.Time) []dayMention {
	words := dateWords(transcript)
	day := func(offset int) string { return today.AddDate(0, 0, offset).Format("2006-01-02") }
	// "for yesterday's dinner" names another day's thing, not the day being
	// told: Priya paying back today stays today.
	possessive := func(word dateWord) bool {
		rest := transcript[word.end:]
		return strings.HasPrefix(rest, "'s") || strings.HasPrefix(rest, "’s")
	}
	at := func(j int) string {
		if j >= 0 && j < len(words) {
			return words[j].text
		}
		return ""
	}
	// "कल के डिनर के पैसे" (for yesterday's dinner) and "2 दिसंबर का ऑर्डर"
	// name another day's thing too, but "कल का पेट्रोल" is as likely the
	// petrol bought yesterday: the row gets no day from it, only a flag.
	hindiPossessive := func(last int) bool {
		return last+1 < len(words) && hindiOf[at(last+1)] && strings.TrimSpace(transcript[words[last].end:words[last+1].start]) == ""
	}
	mentions := []dayMention{}
	for i := 0; i < len(words); i++ {
		word := words[i]
		if word.text == "day" && at(i+1) == "before" && at(i+2) == "yesterday" {
			last := words[i+2]
			if !possessive(last) {
				mentions = append(mentions, dayMention{start: word.start, end: last.end, date: day(-2), sure: true, relative: true})
			}
			i += 2
			continue
		}
		_, plain := plainDayWords[word.text]
		_, guessed := guessedDayWords[word.text]
		if (plain || guessed) && hindiPossessive(i) {
			mentions = append(mentions, dayMention{start: word.start, end: word.end, hint: true})
			continue
		}
		if offset, ok := plainDayWords[word.text]; ok {
			if !possessive(word) {
				mentions = append(mentions, dayMention{start: word.start, end: word.end, date: day(offset), sure: true, relative: true})
			}
			continue
		}
		if offset, ok := guessedDayWords[word.text]; ok {
			if promiseAfter(transcript, words, i) {
				mentions = append(mentions, dayMention{start: word.start, end: word.end, date: day(offset), other: day(-offset), promise: true})
				continue
			}
			mentions = append(mentions, dayMention{start: word.start, end: word.end, date: day(offset), hint: true, relative: true, other: day(-offset)})
			continue
		}
		if date, ahead, used := spokenCalendarDate(transcript, words, i, today); used > 0 {
			last := words[i+used-1]
			// "for the 2 December order" and "2 दिसंबर का ऑर्डर" may name the
			// order's day rather than the payment's: given, but flagged.
			forThing := at(i-1) == "for" || (at(i-1) == "the" && at(i-2) == "for") || hindiPossessive(i+used-1)
			mentions = append(mentions, dayMention{start: word.start, end: last.end, date: date, sure: !ahead && !forThing, hint: true})
			i += used - 1
			continue
		}
		_, ordinal, isDay := digitDay(word.text)
		_, isMonth := spokenMonths[word.text]
		// "5/12" or "5-12": a day, but which way round is anyone's guess.
		slashed := false
		if isDay && i+1 < len(words) && words[i+1].start == word.end+1 {
			if sep := transcript[word.end]; sep == '/' || sep == '-' {
				_, _, slashed = digitDay(words[i+1].text)
			}
		}
		daysAgo := daysAgoWords[word.text] && i > 0 && dayWords[words[i-1].text]
		if otherDayWords[word.text] || isMonth || (isDay && ordinal) || slashed || daysAgo {
			mentions = append(mentions, dayMention{start: word.start, end: word.end, hint: true})
		}
	}
	return mentions
}

/*
fillSpokenDates is the server's own hold on "said once, carries forward" for
dates. "Yesterday I had sweets for 176, then lunch 140, then paid Aditya 140"
came back on 26 Nov with no date on any item: the lean batch leaves a key out
when the model doesn't fill it, and the app then showed three rows dated today,
each saying "Date unclear, check it".

An item with no date takes the last day said before or within its own words,
after the previous item's; failing that, the previous item's date. Items the
model dated keep their date, and pass it on. A day said as kal or parso is
given but stays flagged, and so does every item that carries it.

An item that is still undated, with nothing before it that could mean another
day, is today: a day told without a date is today's, as the app's sheet
already says (24 Nov retest: every row of "glue 20, tape 30" read "Date
unclear, check it"). The same goes for an item the model dated today but
flagged. Where such a hint was said, the item keeps its flag for the person.
*/
func fillSpokenDates(items []map[string]any, transcript, today string) {
	todayDate, err := time.Parse("2006-01-02", today)
	if err != nil || len(items) == 0 {
		return
	}
	mentions := spokenDayMentions(transcript, todayDate)
	hintBefore := func(end int) bool {
		for _, mention := range mentions {
			if mention.hint && (end < 0 || mention.start < end) {
				return true
			}
		}
		return false
	}
	lower := strings.ToLower(transcript)
	cursor := 0
	carried, carriedSure := "", true
	for _, item := range items {
		end := -1
		if source, _ := item["source_text"].(string); strings.TrimSpace(source) != "" {
			phrase := strings.ToLower(strings.TrimSpace(source))
			if phrase != strings.TrimSpace(lower) {
				if at := strings.Index(lower[cursor:], phrase); at >= 0 {
					end = cursor + at + len(phrase)
				}
			}
		}
		if date, ok := item["date"].(string); ok && strings.TrimSpace(date) != "" {
			corrected := false
			if fixed, sure, ok := relativeDayOverModel(mentions, cursor, end, date, today); ok {
				corrected = true
				date = fixed
				item["date"] = fixed
				clearDateFlags(item)
				if !sure {
					flagDate(item)
				}
			}
			carried, carriedSure = date, !dateFlagged(item)
			if date == today && !hintBefore(end) && !corrected {
				clearDateFlags(item)
				carriedSure = true
			}
			if end >= 0 {
				cursor = end
			}
			continue
		}
		date, sure := carried, carriedSure
		if end >= 0 {
			for _, mention := range mentions {
				if mention.start >= cursor && mention.start < end && !mention.promise {
					// The last day said wins; a hint that names no day leaves
					// the item undated rather than on the day before it.
					date, sure = mention.date, mention.sure
				}
			}
			cursor = end
		}
		if date == "" && !hintBefore(end) {
			date, sure = today, true
		}
		carried, carriedSure = date, sure
		if date == "" {
			continue
		}
		item["date"] = date
		clearDateFlags(item)
		if !sure {
			flagDate(item)
		}
	}
}

// relativeDayOverModel corrects a date the model gave an item whose own words
// count a day from today, when the model's date is neither reading of them.
// On 10 Dec "तेन कल पचास हज़ार और करी" came back dated 8 Dec once in five
// reads. Calendar days and weekdays are left to the model: "an advance for the
// 25 December party" names the party's day, not the payment's.
//
// A kal that is a promise ("Rahul kal wapas dega", back tomorrow) says nothing
// about the row's own day, so a model date of today stands too.
func relativeDayOverModel(mentions []dayMention, cursor, end int, modelDate, today string) (string, bool, bool) {
	if end < 0 {
		return "", false, false
	}
	var own, promises []dayMention
	for _, mention := range mentions {
		if mention.start < cursor || mention.start >= end {
			continue
		}
		if mention.promise {
			promises = append(promises, mention)
		} else {
			own = append(own, mention)
		}
	}
	// The only day word is a promise's, and the model took the row's day from
	// it: the row is today's, flagged for a look.
	if len(own) == 0 && len(promises) > 0 && modelDate != today &&
		(modelDate == promises[0].date || modelDate == promises[0].other) {
		return today, false, true
	}
	if len(own) != 1 || !own[0].relative {
		return "", false, false
	}
	said := own[0]
	if modelDate == said.date || (said.other != "" && (modelDate == said.other || modelDate == today)) {
		return "", false, false
	}
	return said.date, said.sure, true
}

// dateFlagged says whether an item asks for its date to be checked.
func dateFlagged(item map[string]any) bool {
	flags, _ := item["needs_confirmation"].(map[string]any)
	flagged, _ := flags["date"].(bool)
	return flagged
}

// flagDate asks the person to check an item's date.
func flagDate(item map[string]any) {
	flags, ok := item["needs_confirmation"].(map[string]any)
	if !ok {
		flags = map[string]any{}
		item["needs_confirmation"] = flags
	}
	flags["date"] = true
}
