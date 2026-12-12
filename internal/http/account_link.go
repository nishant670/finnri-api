package http

import (
	"errors"
	"math"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
Linked ways to pay.

A bank account holds money. A debit card and a UPI account do not: they are
ways to spend from a bank account. Before this, each kept its own balance and
nothing tied them together, so a user's ICICI account and its debit card both
read ₹1,13,535 and Money added them to ₹2,27,070 (device report, 2 Dec 2026).

`accounts.linked_account_id` says which bank account a debit card or UPI
account pays from. Three rules follow:

  - A linked account has no balance of its own. Its opening balance is zero and
    it never reports a running balance.
  - Its entries keep its own id. Nothing is rewritten, and "which card did I
    use" survives. The bank account's running balance counts them.
  - Linking or unlinking never moves the bank account's balance. The opening
    balance is re-derived so the figure the user sees is the same before and
    after; only entries logged from then on change it. The balance they typed
    was true when they typed it, and Finnri cannot know better.
*/

// accountLinkFieldMessage is the one answer to a link that cannot be made.
const accountLinkFieldMessage = "must be one of your bank accounts"

// linkedBalanceFieldMessage refuses a balance on a way to pay.
const linkedBalanceFieldMessage = "is kept on the bank account this pays from"

// resolveAccountLink works out which bank account, if any, the account pays
// from after this request, checks it, and writes it onto the account. It runs
// after input.apply, so account.Type is already the requested type.
//
// A nil input leaves the link alone (an older client that does not know the
// field must not unlink by omission), zero clears it, anything else sets it.
func resolveAccountLink(userID uint, account *models.Account, input accountInput) (map[string]string, error) {
	fields := map[string]string{}
	desired := account.LinkedAccountID
	if input.LinkedAccountID != nil {
		desired = nil
		if *input.LinkedAccountID != 0 {
			id := *input.LinkedAccountID
			desired = &id
		}
	}
	if !models.CanLinkAccountType(account.Type) {
		// A link the request asked for on such a type is refused by validate.
		// One inherited from before a type change has no meaning any more.
		desired = nil
	}
	if desired != nil {
		var target models.Account
		err := database.DB.Where("id = ? AND user_id = ?", *desired, userID).First(&target).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			fields["linked_account_id"] = accountLinkFieldMessage
		case err != nil:
			return nil, err
		case target.ID == account.ID,
			normalizeAccountType(target.Type) != models.LinkTargetAccountType,
			target.LinkedAccountID != nil:
			fields["linked_account_id"] = accountLinkFieldMessage
		}
	}
	if account.ID != 0 && account.Type != models.LinkTargetAccountType {
		linked, err := linkedAccountIDs(database.DB, userID, account.ID)
		if err != nil {
			return nil, err
		}
		if len(linked) > 0 {
			fields["type"] = "cannot change while a debit card or UPI account pays from this account"
		}
	}
	// A credit card's figures never read transfers (a card is paid with Pay
	// bill), so an account that money was moved into or out of cannot become
	// one: the moved money would vanish from both sides.
	if account.ID != 0 && normalizeAccountType(account.Type) == "credit_card" {
		count, err := accountTransferCount(database.DB, userID, account.ID)
		if err != nil {
			return nil, err
		}
		if count > 0 {
			fields["type"] = "cannot become a credit card while transfers move money into or out of it"
		}
	}
	account.LinkedAccountID = desired
	return fields, nil
}

// linkedAccountIDs lists the ways to pay linked to a bank account.
func linkedAccountIDs(tx *gorm.DB, userID, accountID uint) ([]uint, error) {
	var ids []uint
	err := tx.Model(&models.Account{}).
		Where("user_id = ? AND linked_account_id = ?", userID, accountID).
		Order("id").
		Pluck("id", &ids).Error
	return ids, err
}

// potNet is money in less money out across an account and every way to pay
// linked to it, in paise. For an account nothing links to, that is just its
// own entries. Transfers into and out of the pot count too.
func potNet(tx *gorm.DB, userID, accountID uint) (models.Money, error) {
	members, err := linkedAccountIDs(tx, userID, accountID)
	if err != nil {
		return 0, err
	}
	members = append(members, accountID)
	var totals struct {
		Spent    float64
		Received float64
	}
	if err := tx.Model(&models.Entry{}).
		Select(`COALESCE(SUM(CASE WHEN LOWER(type) = 'expense' THEN amount ELSE 0 END), 0) AS spent,
			COALESCE(SUM(CASE WHEN LOWER(type) <> 'expense' THEN amount ELSE 0 END), 0) AS received`).
		Where("user_id = ? AND account_id IN ?", userID, members).
		Scan(&totals).Error; err != nil {
		return 0, err
	}
	moved, err := transferNetFor(tx, userID, members)
	if err != nil {
		return 0, err
	}
	return models.Money(math.Round((totals.Received-totals.Spent)*100)) + moved, nil
}

// accountShowsBalance says whether an account reports a running balance: the
// same test summariseAccount applies.
func accountShowsBalance(account models.Account) bool {
	return account.LinkedAccountID == nil &&
		normalizeAccountType(account.Type) != "credit_card" &&
		(account.Balance != 0 || account.BalanceTracked)
}

// accountLinkCarry is what the account held in its own right before the
// request, when it stood alone with a balance. If it is being linked to a bank
// account that has no balance yet, that figure moves to the bank account
// rather than being thrown away.
type accountLinkCarry struct {
	previousLink *uint
	ownBalance   *models.Money
}

// captureAccountLinkCarry reads the stored account before the request changes
// it.
func captureAccountLinkCarry(userID uint, stored models.Account) (accountLinkCarry, error) {
	carry := accountLinkCarry{previousLink: stored.LinkedAccountID}
	if stored.ID == 0 || !accountShowsBalance(stored) {
		return carry, nil
	}
	net, err := potNet(database.DB, userID, stored.ID)
	if err != nil {
		return carry, err
	}
	current := stored.Balance + net
	carry.ownBalance = &current
	return carry, nil
}

// saveAccountWithLink writes the account and, when the bank account it pays
// from changed, re-derives the opening balance of each bank account involved
// so that neither one's running balance moves. It must run in a transaction.
func saveAccountWithLink(tx *gorm.DB, userID uint, account *models.Account, carry accountLinkCarry, create bool) error {
	if account.LinkedAccountID != nil {
		// A way to pay holds nothing. An older client still sends the balance
		// it last read with every edit; it must not bring one back.
		account.Balance = 0
		account.BalanceTracked = false
	}
	write := func() error {
		if create {
			return tx.Create(account).Error
		}
		return tx.Save(account).Error
	}
	if sameOptionalUint(carry.previousLink, account.LinkedAccountID) {
		return write()
	}

	type heldBalance struct {
		pot     models.Account
		current models.Money
		tracked bool
	}
	hold := func(potID *uint) (*heldBalance, error) {
		if potID == nil {
			return nil, nil
		}
		var pot models.Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND user_id = ?", *potID, userID).First(&pot).Error; err != nil {
			return nil, err
		}
		held := &heldBalance{pot: pot, tracked: accountShowsBalance(pot)}
		if held.tracked {
			net, err := potNet(tx, userID, pot.ID)
			if err != nil {
				return nil, err
			}
			held.current = pot.Balance + net
		}
		return held, nil
	}
	settle := func(held *heldBalance) error {
		if held == nil || !held.tracked {
			return nil
		}
		net, err := potNet(tx, userID, held.pot.ID)
		if err != nil {
			return err
		}
		return tx.Model(&models.Account{}).Where("id = ?", held.pot.ID).Updates(map[string]any{
			"balance": held.current - net, "balance_tracked": true,
		}).Error
	}

	from, err := hold(carry.previousLink)
	if err != nil {
		return err
	}
	to, err := hold(account.LinkedAccountID)
	if err != nil {
		return err
	}
	if to != nil && !to.tracked && carry.ownBalance != nil {
		// The bank account had no balance and the way to pay did: the money
		// was always the bank account's, so it shows there from now on.
		to.current = *carry.ownBalance
		to.tracked = true
	}
	if err := write(); err != nil {
		return err
	}
	if err := settle(from); err != nil {
		return err
	}
	return settle(to)
}

// unlinkAccountsFrom clears the link on every way to pay that pays from an
// account about to be deleted. Postgres does the same through the foreign key
// (ON DELETE SET NULL); this keeps a database without it honest.
func unlinkAccountsFrom(tx *gorm.DB, userID, accountID uint) error {
	return tx.Model(&models.Account{}).
		Where("user_id = ? AND linked_account_id = ?", userID, accountID).
		Update("linked_account_id", nil).Error
}

// clearOtherDefaults leaves the given account as the only default among the
// accounts paid through the same method.
func clearOtherDefaults(tx *gorm.DB, userID, keepID uint, accountType string) error {
	return tx.Model(&models.Account{}).
		Where("user_id = ? AND id <> ? AND type IN ?", userID, keepID, models.AccountDefaultGroup(accountType)).
		Update("is_default", false).Error
}

func sameOptionalUint(a, b *uint) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
