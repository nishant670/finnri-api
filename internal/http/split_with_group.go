package http

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/models"
)

// An expense "split with the group" is split equally between the group's owner
// and everybody on its roster, whoever that turns out to be.
//
// It exists for the owner who makes a group, records what they have already
// spent, and only then shares the invite link. Before this the composer let
// them fill in a whole expense and then refused it at Save ("Choose at least one
// friend"), because a bill was nothing but debts against named friends and the
// group had nobody to name yet.
//
// So the bill is written with the shares the roster gives today — none, in a
// group of one — and resplitGroupSharedBills works them out again each time
// somebody is added. It stops there once the shares stop being the owner's
// alone to move: an edit by hand clears the flag on that bill, and anybody
// settling up in the group clears it on all of them, because re-dividing a bill
// after money has changed hands would quietly rewrite what that payment was
// for.

// splitGroupShareFriendIDs is the owner-side roster an equal split is taken
// over: active friend rows only, read through the given transaction so a member
// added earlier in it is counted.
func splitGroupShareFriendIDs(tx *gorm.DB, group models.SplitGroup) ([]uint, error) {
	var friendIDs []uint
	err := tx.Model(&models.SplitGroupMember{}).
		Joins("JOIN split_friends ON split_friends.id = split_group_members.friend_id").
		Where("split_group_members.group_id = ?", group.ID).
		Where("split_group_members.user_id = ?", group.UserID).
		Where("split_friends.archived = ?", false).
		Order("split_group_members.friend_id").
		Pluck("split_group_members.friend_id", &friendIDs).Error
	return friendIDs, err
}

// equalFriendShares divides total between the owner and `friends` other
// people. Each friend owes the same whole number of paise; the owner carries
// whatever paise are left over, so the friends' shares never add up to more
// than the bill.
func equalFriendShares(total models.Money, friends int) []models.Money {
	if friends <= 0 || total <= 0 {
		return nil
	}
	each := total / models.Money(friends+1)
	shares := make([]models.Money, friends)
	for index := range shares {
		shares[index] = each
	}
	return shares
}

// writeGroupShares replaces a split-with-group bill's participants with an
// equal split over the group's current roster.
func writeGroupShares(tx *gorm.DB, bill models.SplitBill, group models.SplitGroup) error {
	friendIDs, err := splitGroupShareFriendIDs(tx, group)
	if err != nil {
		return err
	}
	if err := tx.Where("user_id = ? AND bill_id = ?", bill.UserID, bill.ID).
		Delete(&models.SplitParticipant{}).Error; err != nil {
		return err
	}
	shares := equalFriendShares(bill.TotalAmount, len(friendIDs))
	participants := make([]models.SplitParticipant, 0, len(friendIDs))
	for index, friendID := range friendIDs {
		if shares[index] <= 0 {
			continue
		}
		participants = append(participants, models.SplitParticipant{
			UserID:      bill.UserID,
			BillID:      bill.ID,
			FriendID:    friendID,
			ShareAmount: shares[index],
			Direction:   splitDirectionFriendOwesUser,
		})
	}
	if len(participants) == 0 {
		return nil
	}
	return tx.Create(&participants).Error
}

// resplitGroupSharedBills re-divides every split-with-group bill in the group
// over its roster as it stands now. Called wherever people are added to a
// group; a no-op for groups with no such bills.
func resplitGroupSharedBills(tx *gorm.DB, groupID uint) error {
	if groupID == 0 {
		return nil
	}
	// Locked so two people joining at once re-divide one after the other.
	// Each re-split deletes the participant rows and writes them again, and
	// two of those interleaved would leave both sets of rows on the bill.
	var group models.SplitGroup
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&group, groupID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		return err
	}
	var bills []models.SplitBill
	if err := tx.Where("group_id = ? AND user_id = ? AND split_with_group = ?", group.ID, group.UserID, true).
		Find(&bills).Error; err != nil {
		return err
	}
	if len(bills) == 0 {
		return nil
	}

	// Only a payment made since these bills were written counts: a group that
	// was emptied out and is being filled again should not be held to a
	// settlement from its earlier life.
	since := bills[0].CreatedAt
	for _, bill := range bills[1:] {
		if bill.CreatedAt.Before(since) {
			since = bill.CreatedAt
		}
	}
	billIDs := make([]uint, 0, len(bills))
	for _, bill := range bills {
		billIDs = append(billIDs, bill.ID)
	}
	settled, err := groupSettledSince(tx, group, billIDs, since)
	if err != nil {
		return err
	}
	if settled {
		// Money has changed hands against these shares; they stay as they are.
		return tx.Model(&models.SplitBill{}).
			Where("group_id = ? AND user_id = ? AND split_with_group = ?", group.ID, group.UserID, true).
			Update("split_with_group", false).Error
	}

	for _, bill := range bills {
		if err := writeGroupShares(tx, bill, group); err != nil {
			return err
		}
	}
	return nil
}

// groupSettledSince says whether money has changed hands, since `since`,
// between the group's owner and anybody who holds a share of these bills.
//
// A settlement does not have to name the group. One recorded from a friend's
// own page, or from a UPI payment made through the owner's share link, carries
// no group at all, and still paid off shares this group's bills gave out. So
// besides the group's own settlements this counts any settlement between the
// owner and a share holder, recorded from either side.
//
// It asks about share holders, not the roster: this runs as somebody is
// added, so the roster already includes them, and they hold no share yet.
// Reading the roster let an unrelated payment from an old friend (a dinner
// settled the day before they were added) pass for money paid against these
// bills, which froze them all with the newcomer owing nothing.
func groupSettledSince(tx *gorm.DB, group models.SplitGroup, billIDs []uint, since time.Time) (bool, error) {
	var friendIDs []uint
	if len(billIDs) > 0 {
		if err := tx.Model(&models.SplitParticipant{}).
			Where("user_id = ? AND bill_id IN ?", group.UserID, billIDs).
			Distinct().
			Pluck("friend_id", &friendIDs).Error; err != nil {
			return false, err
		}
	}
	var memberUserIDs []uint
	if len(friendIDs) > 0 {
		if err := tx.Model(&models.SplitFriend{}).
			Where("id IN ? AND linked_user_id IS NOT NULL", friendIDs).
			Pluck("linked_user_id", &memberUserIDs).Error; err != nil {
			return false, err
		}
	}

	involves := tx.Where("group_id = ?", group.ID)
	if len(friendIDs) > 0 {
		involves = involves.Or("user_id = ? AND friend_id IN ?", group.UserID, friendIDs)
	}
	if len(memberUserIDs) > 0 {
		involves = involves.Or("user_id IN ? AND counterparty_user_id = ?", memberUserIDs, group.UserID)
	}
	var settled int64
	if err := tx.Model(&models.SplitSettlement{}).
		Where("status <> ? AND created_at >= ?", models.SplitSettlementDenied, since).
		// An EMI adjustment pays off nothing in this group.
		Where("emi_offset_id IS NULL").
		Where(involves).
		Count(&settled).Error; err != nil {
		return false, err
	}
	return settled > 0, nil
}

// resplitIfSharedWithGroup puts a split-with-group bill back to an equal split
// of its total, for a caller that has just changed that total. Any other bill
// is left alone.
func resplitIfSharedWithGroup(tx *gorm.DB, billID uint) error {
	var bill models.SplitBill
	if err := tx.First(&bill, billID).Error; err != nil {
		return err
	}
	if !bill.SplitWithGroup || bill.GroupID == nil {
		return nil
	}
	var group models.SplitGroup
	if err := tx.First(&group, *bill.GroupID).Error; err != nil {
		return err
	}
	return writeGroupShares(tx, bill, group)
}

// freezeSharedSplitsForSettlement stops every split-with-group bill that the
// settlement paid against from following its roster any further. Called as a
// settlement is written, so the flag never outlives the payment: an app that
// read it afterwards would offer the expense as "split with everyone who
// joins" and send it back that way on the next edit, re-dividing a bill that
// money has already been paid against.
//
// The bills are the group's own when the settlement names one, and otherwise
// those in every group the two people share, from whichever side recorded it.
func freezeSharedSplitsForSettlement(tx *gorm.DB, settlement models.SplitSettlement) error {
	ownerSideGroups := tx.Model(&models.SplitGroupMember{}).
		Select("group_id").
		Where("user_id = ? AND friend_id = ?", settlement.UserID, settlement.FriendID)
	involved := tx.Where("user_id = ? AND group_id IN (?)", settlement.UserID, ownerSideGroups)
	if settlement.GroupID != nil {
		involved = involved.Or("group_id = ?", *settlement.GroupID)
	}
	if settlement.CounterpartyUserID != nil {
		// Recorded by a member: the bills are the counterparty's, in the groups
		// where the counterparty's row for this member is on the roster.
		counterparty := *settlement.CounterpartyUserID
		memberRows := tx.Model(&models.SplitFriend{}).
			Select("id").
			Where("user_id = ? AND linked_user_id = ?", counterparty, settlement.UserID)
		counterpartyGroups := tx.Model(&models.SplitGroupMember{}).
			Select("group_id").
			Where("user_id = ? AND friend_id IN (?)", counterparty, memberRows)
		involved = involved.Or("user_id = ? AND group_id IN (?)", counterparty, counterpartyGroups)
	}
	return tx.Model(&models.SplitBill{}).
		Where("split_with_group = ?", true).
		Where(involved).
		Update("split_with_group", false).Error
}
