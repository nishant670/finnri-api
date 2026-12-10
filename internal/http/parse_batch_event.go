package http

import (
	"strings"

	"finnri/internal/models"
)

/*
An event said for every row (10 Dec 2026, asked after the device report).

"… दोनों को आईफोन इवेंट में डाल दो" (put both in the iPhone event) read live
against gpt-4o-mini put the event on both rows once in three runs; once on the
first row only, once on neither. The prompt now says a word like "both" or
"sab" puts the event on every item. This is the server's hold on it: where the
model gave the event to some rows, and the words that named the event also
said "both", "all" or "sab", every expense in the batch gets that event. Where
the model named none, a saved event said in those words is used (by sound for
Devanagari, as split groups are).

Only one event may be in play: two different events in one batch mean the
person chose per row, and that stands. Income never carries an event.
*/

// everyItemWords say an instruction covers every item.
var everyItemWords = foldedWordSet(
	"both", "all", "these", "everything", "dono", "donon", "sab", "sabhi", "saare", "sare", "saari", "sabko",
	"दोनों", "दोनो", "सब", "सभी", "सारे", "सारी", "सबको", "सबके", "इन्हें", "इनको",
)

// eventWords mark the words that name an event.
var eventWords = foldedWordSet(
	"event", "events", "trip", "occasion", "इवेंट", "ईवेंट", "इवेंट्स", "ट्रिप", "यात्रा",
)

// fileWords ask to file something under an event.
var fileWords = foldedWordSet(
	"add", "put", "move", "file", "tag", "under", "include", "daal", "dal", "daalo", "dalo", "daldo",
	"डाल", "डालो", "डालना", "डालें", "ऐड", "एड", "जोड", "जोडो", "रख", "रखो",
)

// clauseBreakWords start a new instruction: "split both with Rahul and add
// it to Goa trip" says "both" for the split, not the trip.
var clauseBreakWords = foldedWordSet(
	"and", "then", "also", "aur", "phir", "fir", "और", "फिर", "तेन", "दैन", "तब",
)

// everyItemClauses returns each clause of the transcript that names an event
// (an event word, or one of nameWords) and says it covers every item.
func everyItemClauses(transcript string, nameWords map[string]bool) []string {
	words := dateWords(transcript)
	clauses := []string{}
	from, namesEvent, namedByName, files, coversAll := -1, false, false, false, false
	flush := func(end int) {
		// A word of the event's own name ("lunch" of "Office lunch") is an
		// ordinary word too: it names the event only beside "add" or "put".
		named := namesEvent || (namedByName && files)
		if from >= 0 && named && coversAll && !isSplitClause(transcript[from:end]) {
			clauses = append(clauses, transcript[from:end])
		}
		from, namesEvent, namedByName, files, coversAll = -1, false, false, false, false
	}
	for i, word := range words {
		if i > 0 && strings.ContainsAny(transcript[words[i-1].end:word.start], ",.;:!?।") {
			flush(words[i-1].end)
		}
		if clauseBreakWords[word.text] {
			if i > 0 {
				flush(words[i-1].end)
			}
			continue
		}
		if from < 0 {
			from = word.start
		}
		if eventWords[word.text] {
			namesEvent = true
		}
		if nameWords[word.text] {
			namedByName = true
		}
		if fileWords[word.text] {
			files = true
		}
		if everyItemWords[word.text] {
			coversAll = true
		}
	}
	if len(words) > 0 {
		flush(words[len(words)-1].end)
	}
	return clauses
}

// isSplitClause is a clause about a split: "split both in the Goa trip group"
// names a split group, however much it sounds like a trip.
func isSplitClause(clause string) bool {
	if asksForSplit(clause) {
		return true
	}
	for _, word := range spokenWords(clause) {
		if groupNouns[word] {
			return true
		}
	}
	return false
}

// eventNameWords are the words of an event's name worth matching on their own.
func eventNameWords(name string) map[string]bool {
	words := map[string]bool{}
	for _, word := range dateWords(name) {
		if len([]rune(word.text)) >= 3 && !isDigits(word.text) {
			words[word.text] = true
		}
	}
	return words
}

func isDigits(word string) bool {
	for _, r := range word {
		if r < '0' || r > '9' {
			return false
		}
	}
	return word != ""
}

// savedEventSaidIn is the one saved event a clause names, by its words or, in
// Devanagari, by sound ("आईफोन" is "iPhone 17"); nil for none or for two.
func savedEventSaidIn(clause string, events []models.Event) *models.Event {
	var found *models.Event
	for i := range events {
		if !nameIsSaid(clause, events[i].Name) {
			continue
		}
		if found != nil {
			return nil
		}
		found = &events[i]
	}
	return found
}

// spreadEventToEveryItem puts the one event the batch names on every expense,
// when the words said it was for all of them. Where the model named no event
// at all, the clause that said so is matched against the saved events.
func spreadEventToEveryItem(items []map[string]any, transcript string, events []models.Event) {
	var name, id any
	for _, item := range items {
		said, _ := item["event_name"].(string)
		if strings.TrimSpace(said) == "" {
			continue
		}
		if name != nil && !strings.EqualFold(name.(string), said) {
			return
		}
		if name == nil {
			name, id = said, item["event_id"]
		}
	}
	if name != nil {
		if len(everyItemClauses(transcript, eventNameWords(name.(string)))) == 0 {
			return
		}
	} else {
		clauses := everyItemClauses(transcript, nil)
		if len(clauses) != 1 {
			return
		}
		event := savedEventSaidIn(clauses[0], events)
		if event == nil {
			return
		}
		name, id = event.Name, event.ID
	}
	for _, item := range items {
		// Only rows that can hold an event: not income, card-bill payments,
		// a friend's EMI or money set aside. Saving one of those with an event
		// is refused (entryEventProblem), so the whole tray would fail.
		entryType, _ := item["type"].(string)
		purposeType, _ := item["purpose_type"].(string)
		if !entryFitsEvent(entryType, purposeType) {
			continue
		}
		if said, _ := item["event_name"].(string); strings.TrimSpace(said) != "" {
			continue
		}
		item["event_name"], item["event_id"] = name, id
	}
}
