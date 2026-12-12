package http

import (
	"strings"
	"unicode"
)

// The words that mark a fee or interest, in one place. The card statement
// matcher (classifyLine) and the money check (C2) read the same lists, so the
// two can never disagree about what a fee is — the lesson of the category
// drift in categories.go.
//
// Every marker is compared as whole words (see descriptionWords and
// hasFeeMarker): COFFEE holds FEE, RECHARGE holds CHARGE, TAXI holds TAX.

// interestWords mark interest and finance charges.
var interestWords = []string{"INTEREST", "FINANCE CHARGE", "FINANCE CHARGES", "FIN CHARGE", "FIN CHARGES"}

// statementFeeWords mark a fee line on a bank's statement. A bank row is
// written by the bank, so bare CHARGE and TAX are safe there.
var statementFeeWords = []string{
	"FEE", "FEES", "CHARGE", "CHARGES", "GST", "IGST", "CGST", "SGST", "TAX", "TAXES",
	"SURCHARGE", "PENALTY", "LATE PAY", "LATE PAYMENT", "MARKUP",
}

// loggedFeeWords mark a fee in an entry the user wrote. Much narrower than
// the statement list, because people log ordinary spending with these words
// in it: "School fees", "Doctor fee", "Electricity charges", "Income tax",
// and a dinner noted "incl GST" is a dinner, not a fee. So a bare FEE, CHARGE,
// TAX or GST never counts; only the kinds of fee that are a leak do.
var loggedFeeWords = []string{
	"LATE FEE", "LATE FEES", "LATE PAYMENT", "LATE PAY", "LATE CHARGE", "LATE CHARGES",
	"CONVENIENCE FEE", "CONVENIENCE FEES", "CONVENIENCE CHARGE", "PLATFORM FEE", "PLATFORM FEES",
	"HANDLING FEE", "HANDLING CHARGE", "SERVICE FEE", "TRANSACTION FEE", "TRANSACTION FEES",
	"PROCESSING FEE", "PROCESSING FEES", "ANNUAL FEE", "ANNUAL FEES", "JOINING FEE", "RENEWAL FEE",
	"CANCELLATION FEE", "CANCELLATION CHARGE", "FORECLOSURE CHARGE", "FORECLOSURE CHARGES",
	"ATM FEE", "ATM FEES", "ATM CHARGE", "ATM CHARGES", "SURCHARGE", "FUEL SURCHARGE",
	// Not a bare BOUNCE: Bounce is also a scooter rental.
	"PENALTY", "TRAFFIC FINE", "PARKING FINE", "CHALLAN", "BOUNCED", "BOUNCE CHARGE", "BOUNCE CHARGES",
	"CHEQUE BOUNCE", "ECS BOUNCE", "EMI BOUNCE",
	"MIN BALANCE", "MINIMUM BALANCE", "NON MAINTENANCE", "MARKUP", "FOREX MARKUP",
}

// loggedInterestWords mark interest charged in an entry the user wrote. A
// bare INTEREST is everywhere in ordinary notes ("No cost EMI, zero
// interest", "Home loan EMI, interest 8.5%"), so only interest that was
// charged counts. Loan and card EMI payments are left out by their tag, and
// their interest comes from the schedules instead.
var loggedInterestWords = []string{
	"INTEREST CHARGED", "INTEREST CHARGE", "INTEREST CHARGES", "LATE INTEREST", "OVERDUE INTEREST",
	"PENAL INTEREST", "FINANCE CHARGE", "FINANCE CHARGES", "FIN CHARGE", "FIN CHARGES",
}

// descriptionWords splits a bank description into upper-case words. Markers
// are compared as whole words because merchant names contain them: COFFEE
// holds FEE, RECHARGE holds CHARGE, TAXI holds TAX, PREMIUM holds EMI.
func descriptionWords(description string) []string {
	return strings.FieldsFunc(strings.ToUpper(description), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// hasFeeMarker reports whether text holds any marker as whole words.
func hasFeeMarker(text string, markers []string) bool {
	normalized := " " + strings.Join(descriptionWords(text), " ") + " "
	for _, marker := range markers {
		if strings.Contains(normalized, " "+marker+" ") {
			return true
		}
	}
	return false
}
