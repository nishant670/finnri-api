package models

import (
	"time"

	"gorm.io/gorm"
)

// Transfer is money moved between two of the user's own accounts: cash from
// an ATM, a wallet topped up from the bank, savings moved to a second bank.
// It lowers FromAccount's balance and raises ToAccount's by the same amount.
//
// A transfer is deliberately not an Entry. Everything that adds up spending
// or income (Spent this month, budgets, categories, insights, Ask Finnri,
// Kept so far, the money check, the afford check, the duplicate warning)
// reads entries, so a transfer can never be counted as either; and app builds
// that predate transfers never receive one. Only account balances read this
// table (internal/http/transfers.go, transferTotals).
//
// Ends are accounts that hold money: not a credit card or pay-later line
// (paying a card bill stays a card_payment entry) and not a debit card or UPI
// account linked to a bank (move the bank's money instead).
//
// The table and its keys come from runtime SQL (migrations/0099_add_transfers.sql)
// so that deleting the user cascades, while deleting an account with
// transfers is refused (by the handler, as for entries, and by a RESTRICT key).
type Transfer struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	UserID        uint      `gorm:"index;not null" json:"user_id"`
	FromAccountID uint      `gorm:"index;not null" json:"from_account_id"`
	ToAccountID   uint      `gorm:"index;not null" json:"to_account_id"`
	Amount        Money     `gorm:"type:numeric(19,2);not null" json:"amount"`
	Date          string    `gorm:"type:date;not null" json:"date"`
	Note          string    `gorm:"type:varchar(200);not null;default:''" json:"note"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// AfterFind keeps the date YYYY-MM-DD in JSON on both dialects (see Entry).
func (transfer *Transfer) AfterFind(_ *gorm.DB) error {
	transfer.Date = CalendarDay(transfer.Date)
	return nil
}
