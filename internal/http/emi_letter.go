package http

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"finnri/internal/models"
)

/*
An EMI from the bank's own letter.

When a purchase becomes an EMI the bank sends a letter, an email or an app
screen with the amount, the rate, the months and usually a table of them. Every
bank words and lays it out differently, so nothing here looks for a layout: the
model copies out whatever facts the document states (see ai.emiLetterPrompt),
and this file decides what they add up to.

 1. **The model reads; code does the sums.** The months are used only when they
    add up: principal parts to the loan, and principal and interest to the
    instalment. GST, fees and any month the document leaves out are worked out
    here.
 2. **A missing fact is not a failure.** Without a table the months come from
    the amount, the rate and the tenure; without a rate, from the EMI. What
    could not be found is left empty for the person to fill in.
 3. **Nothing is saved by reading.** The app shows it, the person says who pays,
    and only then is the plan created.
*/

// indiaGSTPct is the GST on card interest and fees, when a document says GST
// is extra without saying how much.
const indiaGSTPct = 18

const maxEMILetterFiles = maxStatementScreenshots

// emiLetterMonth is one month of the bank's table, before GST.
type emiLetterMonth struct {
	Date      string       `json:"date"`
	Principal models.Money `json:"principal"`
	Interest  models.Money `json:"interest"`
	// GST on the interest. Filled in on the way out; ignored on the way in.
	Charges models.Money `json:"charges"`
	// What the card bills, without the one-off fee. Also only on the way out.
	Amount models.Money `json:"amount"`
}

// emiLetterTerms is what a letter adds to a plan that is typed in by hand.
// Every field is optional, and a plan without them is worked out as before.
type emiLetterTerms struct {
	// The bank's own months. Empty means work them out.
	Schedule []emiLetterMonth `json:"schedule"`
	// The EMI as the bank states it, before GST.
	EMIAmount *models.Money `json:"emi_amount"`
	// GST charged on each month's interest, in percent. Zero when the EMI
	// already includes it.
	GSTPct float64 `json:"gst_pct"`
	// The processing fee with its GST, billed with the first month.
	FeeWithGST models.Money `json:"fee_with_gst"`
	// The letter itself, as upload URLs.
	LetterFiles models.StringArray `json:"letter_files"`
}

func (terms *emiLetterTerms) validate(tenure int, principal models.Money, fields map[string]string) {
	if len(terms.Schedule) > 0 {
		if message := checkEMILetterSchedule(terms.Schedule, tenure, principal); message != "" {
			fields["schedule"] = message
		}
	}
	if terms.EMIAmount != nil && !terms.EMIAmount.IsPositive() {
		fields["emi_amount"] = "must be positive"
	}
	if terms.GSTPct < 0 || terms.GSTPct > 40 {
		fields["gst_pct"] = "must be between 0 and 40"
	}
	if terms.FeeWithGST < 0 || terms.FeeWithGST > principal {
		fields["fee_with_gst"] = "must be between 0 and the amount"
	}
	if len(terms.LetterFiles) > maxEMILetterFiles {
		fields["letter_files"] = fmt.Sprintf("attach at most %d files", maxEMILetterFiles)
	}
	for _, value := range terms.LetterFiles {
		path, ok := localUploadPathFromAttachment(value)
		if ok {
			_, ok = safeUploadName(filepath.Base(path))
		}
		if !ok {
			fields["letter_files"] = "must be files uploaded through Finnri"
		}
	}
}

// checkEMILetterSchedule says what is wrong with a table of months, or "".
func checkEMILetterSchedule(schedule []emiLetterMonth, tenure int, principal models.Money) string {
	if len(schedule) != tenure {
		return "must have one row per month"
	}
	var total models.Money
	var previous time.Time
	for index, month := range schedule {
		date, err := parseStrictAPIDate(month.Date)
		if err != nil {
			return "must have a YYYY-MM-DD date on every row"
		}
		if index > 0 {
			// A month apart, give or take a bank holiday; anything else is a
			// day read as a month, or a row missed.
			if days := date.Sub(previous).Hours() / 24; days < 20 || days > 45 {
				return "must have one row a month, in order"
			}
		}
		previous = date
		if month.Principal < 0 || month.Interest < 0 || month.Principal+month.Interest <= 0 {
			return "must have amounts on every row"
		}
		total += month.Principal
	}
	// Banks round each month to the rupee.
	if absMoney(total-principal) > models.Money(100*tenure) {
		return "must add up to the amount"
	}
	return ""
}

// installments is the plan's months with their charges: the bank's own when the
// letter had them, else the ones worked out from the amount, rate and tenure.
func (terms emiLetterTerms) installments(plan models.CardEMIPlan, computed []emiScheduleMonth) []models.CardEMIInstallment {
	installments := buildInstallments(plan, computed)
	if len(terms.Schedule) > 0 {
		installments = make([]models.CardEMIInstallment, 0, len(terms.Schedule))
		for index, month := range terms.Schedule {
			installments = append(installments, models.CardEMIInstallment{
				PlanID: plan.ID, UserID: plan.UserID, AccountID: plan.AccountID,
				Seq: index + 1, DueDate: month.Date, Status: emiInstallmentScheduled,
				PrincipalPart: month.Principal, InterestPart: month.Interest,
			})
		}
	}
	for index := range installments {
		month := &installments[index]
		month.ChargesPart = percentOf(month.InterestPart, terms.GSTPct)
		if index == 0 {
			month.ChargesPart += terms.FeeWithGST
		}
		month.Amount = month.PrincipalPart + month.InterestPart + month.ChargesPart
	}
	return installments
}

func percentOf(amount models.Money, pct float64) models.Money {
	return roundToMoney(float64(amount) * pct / 100)
}

// emiLetterFacts is the model's answer, as copied from the document.
type emiLetterFacts struct {
	IsEMI                    bool          `json:"is_emi_document"`
	Issuer                   string        `json:"issuer"`
	CardLast4                string        `json:"card_last4"`
	Merchant                 string        `json:"merchant"`
	LoanAmount               *models.Money `json:"loan_amount"`
	TenureMonths             int           `json:"tenure_months"`
	EMIAmount                *models.Money `json:"emi_amount"`
	MonthlyRatePct           *float64      `json:"monthly_rate_pct"`
	AnnualRatePct            *float64      `json:"annual_rate_pct"`
	ExcludesGST              *bool         `json:"emi_excludes_gst"`
	GSTPct                   *float64      `json:"gst_pct"`
	ProcessingFee            *models.Money `json:"processing_fee"`
	ProcessingFeeIncludesGST *bool         `json:"processing_fee_includes_gst"`
	ConvertedOn              string        `json:"converted_on"`
	PurchasedOn              string        `json:"purchased_on"`
	FirstEMIOn               string        `json:"first_emi_on"`
	Schedule                 []struct {
		Date       string        `json:"date"`
		Principal  *models.Money `json:"principal"`
		Interest   *models.Money `json:"interest"`
		Instalment *models.Money `json:"instalment"`
	} `json:"schedule"`
}

func decodeEMILetter(raw []byte) (emiLetterFacts, error) {
	trimmed := strings.TrimSpace(string(raw))
	trimmed = strings.TrimPrefix(trimmed, "```json")
	trimmed = strings.TrimPrefix(trimmed, "```")
	trimmed = strings.TrimSuffix(trimmed, "```")
	var facts emiLetterFacts
	err := json.Unmarshal([]byte(strings.TrimSpace(trimmed)), &facts)
	return facts, err
}

// Where a letter's months came from.
const (
	emiScheduleFromLetter = "letter"
	emiScheduleWorkedOut  = "worked_out"
)

// emiLetterReading is a letter after the sums: what the app shows, and what it
// sends back to create the plan. An empty field was not in the document.
type emiLetterReading struct {
	Issuer           string           `json:"issuer"`
	CardLast4        string           `json:"card_last4"`
	Merchant         string           `json:"merchant"`
	Principal        models.Money     `json:"principal"`
	AnnualRatePct    *float64         `json:"annual_rate_pct"`
	TenureMonths     int              `json:"tenure_months"`
	EMIAmount        models.Money     `json:"emi_amount"`
	PurchasedOn      string           `json:"purchased_on"`
	FirstInstallment string           `json:"first_installment"`
	GSTPct           float64          `json:"gst_pct"`
	ProcessingFee    models.Money     `json:"processing_fee"`
	FeeWithGST       models.Money     `json:"fee_with_gst"`
	Schedule         []emiLetterMonth `json:"schedule"`
	ScheduleSource   string           `json:"schedule_source"`
	Warnings         []string         `json:"warnings"`
}

// interpretEMILetter turns the facts into a plan. sourceText is a PDF's text:
// an amount not printed in it was invented and is dropped. ok is false when the
// document is not about an EMI.
func interpretEMILetter(facts emiLetterFacts, sourceText string) (emiLetterReading, bool) {
	var printed map[models.Money]bool
	if sourceText != "" {
		printed = printedAmounts(sourceText)
	}
	amount := func(value *models.Money) models.Money {
		if value == nil || !value.IsPositive() || (printed != nil && !printed[*value]) {
			return 0
		}
		return *value
	}
	day := func(value string) string {
		if date, err := parseStrictAPIDate(value); err == nil {
			return date.Format(apiDateLayout)
		}
		return ""
	}

	reading := emiLetterReading{
		Issuer:           clip(strings.Join(strings.Fields(facts.Issuer), " "), 60),
		Merchant:         clip(strings.Join(strings.Fields(facts.Merchant), " "), 120),
		Principal:        amount(facts.LoanAmount),
		TenureMonths:     facts.TenureMonths,
		EMIAmount:        amount(facts.EMIAmount),
		ProcessingFee:    amount(facts.ProcessingFee),
		FirstInstallment: day(facts.FirstEMIOn),
		PurchasedOn:      day(facts.PurchasedOn),
		Schedule:         []emiLetterMonth{},
		Warnings:         []string{},
	}
	if last4 := strings.TrimSpace(facts.CardLast4); fourDigits.MatchString(last4) {
		reading.CardLast4 = last4
	}
	if reading.PurchasedOn == "" {
		reading.PurchasedOn = day(facts.ConvertedOn)
	}
	if reading.TenureMonths < 1 || reading.TenureMonths > maxEMITenureMonths {
		reading.TenureMonths = 0
	}
	if reading.Principal > 0 && reading.ProcessingFee > reading.Principal {
		reading.ProcessingFee = 0
	}

	rows := emiLetterRows(facts, printed, reading.FirstInstallment)
	if len(rows) > 0 && reading.TenureMonths == 0 {
		reading.TenureMonths = len(rows)
	}
	if reading.Principal == 0 {
		// A table with no total above it: the total is its own.
		for _, row := range rows {
			reading.Principal += row.Principal
		}
	}
	if len(rows) > 0 && checkEMILetterSchedule(rows, reading.TenureMonths, reading.Principal) == "" {
		reading.Schedule, reading.ScheduleSource = rows, emiScheduleFromLetter
		reading.FirstInstallment = rows[0].Date
		if reading.EMIAmount == 0 {
			// The first month can carry extra days' interest, so not that one.
			usual := rows[min(1, len(rows)-1)]
			reading.EMIAmount = usual.Principal + usual.Interest
		}
	} else if !facts.IsEMI {
		return emiLetterReading{}, false
	}
	if reading.Principal == 0 && reading.EMIAmount == 0 {
		return emiLetterReading{}, false
	}

	reading.setRate(facts)
	reading.setCharges(facts)
	if reading.ScheduleSource == "" {
		reading.workOutSchedule(len(facts.Schedule) > 0)
	}
	if reading.PurchasedOn != "" && reading.FirstInstallment != "" && reading.PurchasedOn > reading.FirstInstallment {
		reading.PurchasedOn = ""
	}
	for index := range reading.Schedule {
		month := &reading.Schedule[index]
		month.Charges = percentOf(month.Interest, reading.GSTPct)
		month.Amount = month.Principal + month.Interest + month.Charges
	}
	return reading, true
}

// emiLetterRows is the document's table with each row made whole, or nil when
// any row cannot be. Two of principal, interest and instalment give the third.
func emiLetterRows(facts emiLetterFacts, printed map[models.Money]bool, first string) []emiLetterMonth {
	rows := make([]emiLetterMonth, 0, len(facts.Schedule))
	dated := 0
	for _, in := range facts.Schedule {
		for _, value := range []*models.Money{in.Principal, in.Interest, in.Instalment} {
			if value != nil && (*value < 0 || (*value > 0 && printed != nil && !printed[*value])) {
				return nil
			}
		}
		if (in.Principal == nil || *in.Principal == 0) && (in.Instalment == nil || *in.Instalment == 0) &&
			(in.Interest == nil || *in.Interest == 0) {
			continue // the opening row some tables start with
		}
		row := emiLetterMonth{}
		switch {
		case in.Principal != nil && in.Interest != nil:
			row.Principal, row.Interest = *in.Principal, *in.Interest
			if in.Instalment != nil {
				// The instalment may already carry GST on the interest.
				extra := *in.Instalment - row.Principal - row.Interest
				if absMoney(extra) > 100 && absMoney(extra-percentOf(row.Interest, indiaGSTPct)) > 100 {
					return nil
				}
			}
		case in.Principal != nil && in.Instalment != nil && *in.Instalment >= *in.Principal:
			row.Principal, row.Interest = *in.Principal, *in.Instalment-*in.Principal
		case in.Interest != nil && in.Instalment != nil && *in.Instalment >= *in.Interest:
			row.Principal, row.Interest = *in.Instalment-*in.Interest, *in.Interest
		default:
			return nil
		}
		if date, err := parseStrictAPIDate(in.Date); err == nil {
			row.Date = date.Format(apiDateLayout)
			dated++
		}
		rows = append(rows, row)
	}
	if start, err := parseStrictAPIDate(first); err == nil && dated == 0 {
		for index := range rows {
			rows[index].Date = clampDayToMonth(start.Year(), start.Month()+time.Month(index), start.Day()).Format(apiDateLayout)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Date < rows[j].Date })
	return rows
}

// setRate keeps the printed rate when the figures bear it out, and otherwise
// the rate the figures imply: a flat rate, or a monthly one read as a yearly
// one, would give the wrong months.
func (reading *emiLetterReading) setRate(facts emiLetterFacts) {
	var stated *float64
	switch {
	case facts.MonthlyRatePct != nil:
		yearly := math.Round(*facts.MonthlyRatePct*12*1000) / 1000
		stated = &yearly
	case facts.AnnualRatePct != nil:
		stated = facts.AnnualRatePct
	}
	if stated != nil && (*stated < 0 || *stated > maxEMIAnnualRatePercent) {
		stated = nil
	}

	var implied *float64
	if len(reading.Schedule) > 1 {
		// The second month: the first can carry extra days' interest.
		if balance := reading.Principal - reading.Schedule[0].Principal; balance > 0 {
			rate := math.Round(float64(reading.Schedule[1].Interest)/float64(balance)*12*10000) / 100
			implied = &rate
		}
	} else if reading.Principal > 0 && reading.EMIAmount > 0 && reading.TenureMonths > 0 {
		implied = impliedAnnualRate(reading.Principal, reading.EMIAmount, reading.TenureMonths)
	}
	reading.AnnualRatePct = stated
	if implied != nil && *implied <= maxEMIAnnualRatePercent && (stated == nil || math.Abs(*stated-*implied) > 1) {
		reading.AnnualRatePct = implied
	}
}

// impliedAnnualRate is the yearly rate at which this amount is repaid by this
// EMI over this many months, or nil when the EMI does not cover the amount.
func impliedAnnualRate(principal, emi models.Money, tenure int) *float64 {
	paid := emi * models.Money(tenure)
	rate := 0.0
	if paid < principal-models.Money(100*tenure) {
		return nil
	}
	if paid > principal+models.Money(100*tenure) {
		low, high := 0.0, float64(maxEMIAnnualRatePercent)
		for range 60 {
			rate = (low + high) / 2
			if calculateMonthlyEMI(principal, rate/1200, tenure) < emi {
				low = rate
			} else {
				high = rate
			}
		}
		rate = math.Round(rate*100) / 100
	}
	return &rate
}

func (reading *emiLetterReading) setCharges(facts emiLetterFacts) {
	pct := float64(indiaGSTPct)
	if facts.GSTPct != nil && *facts.GSTPct > 0 && *facts.GSTPct <= 40 {
		pct = *facts.GSTPct
	}
	interest := reading.AnnualRatePct != nil && *reading.AnnualRatePct > 0
	switch {
	case !interest:
	case facts.ExcludesGST != nil && !*facts.ExcludesGST:
	case facts.ExcludesGST != nil || facts.GSTPct != nil:
		reading.GSTPct = pct
	default:
		reading.Warnings = append(reading.Warnings,
			"This doesn't say whether GST is extra. Most banks add 18% GST on the interest, so each bill may be a little higher.")
	}
	reading.FeeWithGST = reading.ProcessingFee
	if facts.ProcessingFeeIncludesGST == nil || !*facts.ProcessingFeeIncludesGST {
		reading.FeeWithGST += percentOf(reading.ProcessingFee, pct)
	}
}

// workOutSchedule fills in the months a document does not print, or prints in
// a way that does not add up.
func (reading *emiLetterReading) workOutSchedule(hadTable bool) {
	if reading.Principal == 0 || reading.TenureMonths == 0 || reading.AnnualRatePct == nil {
		reading.Warnings = append(reading.Warnings, "Some details weren't in this file. Fill in what's missing.")
		return
	}
	calculation := buildEMICalculation(emiCalculationInput{
		PrincipalAmount: reading.Principal, AnnualInterestRatePercent: *reading.AnnualRatePct,
		TenureMonths: reading.TenureMonths, Currency: "INR",
	})
	if reading.EMIAmount == 0 {
		reading.EMIAmount = calculation.MonthlyEMI
	}
	message := "This had no month-by-month table, so Finnri worked the months out. A bill may differ by a few rupees."
	if hadTable {
		message = "Finnri couldn't read every month in the table, so it worked the months out. Check them against your file."
	}
	reading.Warnings = append(reading.Warnings, message)
	if reading.FirstInstallment == "" {
		return
	}
	reading.ScheduleSource = emiScheduleWorkedOut
	for _, month := range buildInstallments(models.CardEMIPlan{FirstInstallment: reading.FirstInstallment}, calculation.Schedule) {
		reading.Schedule = append(reading.Schedule, emiLetterMonth{
			Date: month.DueDate, Principal: month.PrincipalPart, Interest: month.InterestPart,
		})
	}
}
