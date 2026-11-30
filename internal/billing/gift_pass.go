package billing

import "gorm.io/gorm"

const ReasonGiftPassRevoked = "gift_pass_revoked"

// GiftPassProvider marks a pass an admin gave away.
const GiftPassProvider = "gift"

// RevokeGiftedPassCreditsTx takes back whatever is left of a gifted pass's
// credits when an admin revokes it. What was already spent stays spent, as on
// a refund: the ledger is append-only and a negative balance would break every
// allowance check. Every grant tied to the pass goes, including a not-yet-valid
// one on a queued period. Safe to call twice.
//
// The caller must mark the pass cancelled in the same transaction: that is what
// tells a read returned later not to give its credits back (see
// revokedGrantReason).
func RevokeGiftedPassCreditsTx(tx *gorm.DB, subscriptionID uint) (int, error) {
	grants := func() *gorm.DB { return tx.Where("subscription_id = ?", subscriptionID) }
	return revokeGrantsTx(tx, grants, ReasonGiftPassRevoked, "gift_revoke:grant:%d")
}
