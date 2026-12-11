package http

import (
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// One-on-one expenses between two Finnri accounts.
//
// A group's expenses have always been read from both sides: the fold restates
// what a member wrote about the viewer in the viewer's own terms. An expense
// with no group was read from its author's side only, even when the friend it
// named was another Finnri account. So the two people looked at different
// balances — in production (11 Dec 2026) a ₹333 one-on-one bill was owed on his
// screen and did not exist on hers.
//
// The rule now matches a group's. A bill with no group whose participant row
// is linked to the viewer's account is about the viewer: it counts in their
// balance, it is listed for them (read-only — only its author can change it),
// and it is read back from their side. It is matched to the viewer's own
// friend row for its author; a viewer who keeps no row for them sees nothing,
// because there would be nobody on their screens to show it against.

// directForeignBillRow is one participant line of somebody else's one-on-one
// bill that is about the viewer.
type directForeignBillRow struct {
	BillID    uint
	UserID    uint
	FriendID  uint
	Amount    models.Money
	Direction string
}

// directForeignBillRows finds the lines on other people's one-on-one bills
// that name the viewer, with the viewer's row for each author.
func directForeignBillRows(db *gorm.DB, viewerID uint) ([]directForeignBillRow, map[uint]models.SplitFriend, error) {
	var rows []directForeignBillRow
	if err := db.Table("split_participants").
		Select(`split_bills.id AS bill_id,
			split_bills.user_id,
			split_participants.friend_id,
			split_participants.share_amount AS amount,
			split_participants.direction`).
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Joins("JOIN split_friends ON split_friends.id = split_participants.friend_id").
		Where("split_bills.group_id IS NULL").
		Where("split_bills.user_id <> ?", viewerID).
		Where("split_friends.linked_user_id = ?", viewerID).
		Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	authorIDs := make([]uint, 0, len(rows))
	for _, row := range rows {
		authorIDs = append(authorIDs, row.UserID)
	}
	counterparts, err := counterpartFriendRows(db, viewerID, authorIDs)
	if err != nil {
		return nil, nil, err
	}
	kept := rows[:0]
	for _, row := range rows {
		if _, ok := counterparts[row.UserID]; ok {
			kept = append(kept, row)
		}
	}
	return kept, counterparts, nil
}

// directForeignBillIDs are the one-on-one bills somebody else wrote about the
// viewer, each once, with the viewer's row for each author.
func directForeignBillIDs(db *gorm.DB, viewerID uint) ([]uint, map[uint]models.SplitFriend, error) {
	rows, counterparts, err := directForeignBillRows(db, viewerID)
	if err != nil {
		return nil, nil, err
	}
	seen := map[uint]bool{}
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		if !seen[row.BillID] {
			seen[row.BillID] = true
			ids = append(ids, row.BillID)
		}
	}
	return ids, counterparts, nil
}

// foldDirectSplitBills restates those lines as lines of the viewer's ledger.
func foldDirectSplitBills(db *gorm.DB, viewerID uint) ([]splitLedgerAdjustment, error) {
	rows, counterparts, err := directForeignBillRows(db, viewerID)
	if err != nil {
		return nil, err
	}
	out := make([]splitLedgerAdjustment, 0, len(rows))
	for _, row := range rows {
		direction := flipSplitDirection(row.Direction)
		if direction == "" {
			continue
		}
		out = append(out, splitLedgerAdjustment{
			FriendID:  counterparts[row.UserID].ID,
			Direction: direction,
			Amount:    row.Amount,
		})
	}
	return out, nil
}

// directSplitBillFrame lays one one-on-one bill out the way a group is laid
// out, so the group's own restatement can read it for the viewer: its author
// in the owner's seat, one seat per person on the bill, and the viewer seated
// where the author's row for them is. Nil when the bill does not name the
// viewer, or the viewer keeps no row for its author.
func directSplitBillFrame(bill models.SplitBill, viewerID uint, authorName string, viewerRowForAuthor uint) *splitGroupFrame {
	ownerSlot := models.SplitGroupDefaultSplitOwnerSlot
	frame := splitGroupFrame{
		ownerID:         bill.UserID,
		slotOfUser:      map[uint]string{bill.UserID: ownerSlot},
		ownerSlotFriend: map[string]uint{},
		linkSlotFriend:  map[string]map[uint]uint{ownerSlot: {viewerID: viewerRowForAuthor}},
		slotName:        map[string]string{ownerSlot: authorName},
		slotOrder:       []string{ownerSlot},
	}
	for _, participant := range bill.Participants {
		slot := splitGroupSlotForFriend(participant.FriendID)
		if _, seen := frame.ownerSlotFriend[slot]; !seen {
			frame.slotOrder = append(frame.slotOrder, slot)
		}
		frame.ownerSlotFriend[slot] = participant.FriendID
		frame.slotName[slot] = fallbackSplitFriendName(participant.Friend)
		if linked := participant.Friend.LinkedUserID; linked != nil && *linked == viewerID {
			if _, placed := frame.slotOfUser[viewerID]; !placed {
				frame.slotOfUser[viewerID] = slot
			}
		}
	}
	if _, ok := frame.slotOfUser[viewerID]; !ok || viewerRowForAuthor == 0 {
		return nil
	}
	return &frame
}

// directSplitBillFrames builds directSplitBillFrame for every bill in the list
// that somebody else wrote outside a group, keyed by bill id.
func directSplitBillFrames(db *gorm.DB, bills []models.SplitBill, viewerID uint) (map[uint]splitGroupFrame, error) {
	frames := map[uint]splitGroupFrame{}
	authorIDs := []uint{}
	for _, bill := range bills {
		if bill.GroupID == nil && bill.UserID != viewerID {
			authorIDs = append(authorIDs, bill.UserID)
		}
	}
	if len(authorIDs) == 0 {
		return frames, nil
	}
	counterparts, err := counterpartFriendRows(db, viewerID, authorIDs)
	if err != nil {
		return nil, err
	}
	var authors []models.User
	if err := db.Where("id IN ?", authorIDs).Find(&authors).Error; err != nil {
		return nil, err
	}
	authorNames := map[uint]string{}
	for _, author := range authors {
		authorNames[author.ID] = displayNameForUser(author)
	}
	// The author's rows for the people on each bill, read here rather than
	// trusted to a preload: whether one of them is the viewer is the question.
	friendIDs := []uint{}
	for _, bill := range bills {
		if bill.GroupID == nil && bill.UserID != viewerID {
			for _, participant := range bill.Participants {
				friendIDs = append(friendIDs, participant.FriendID)
			}
		}
	}
	rowsByID := map[uint]models.SplitFriend{}
	if len(friendIDs) > 0 {
		var rows []models.SplitFriend
		if err := db.Where("id IN ?", friendIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			rowsByID[row.ID] = row
		}
	}
	for _, bill := range bills {
		if bill.GroupID != nil || bill.UserID == viewerID {
			continue
		}
		for index := range bill.Participants {
			bill.Participants[index].Friend = rowsByID[bill.Participants[index].FriendID]
		}
		counterpart, ok := counterparts[bill.UserID]
		if !ok {
			continue
		}
		name := fallbackSplitFriendName(counterpart)
		if name == "" {
			name = authorNames[bill.UserID]
		}
		if frame := directSplitBillFrame(bill, viewerID, name, counterpart.ID); frame != nil {
			frames[bill.ID] = *frame
		}
	}
	return frames, nil
}

// loadDirectForeignBills are the bills directForeignBillIDs names, loaded the
// way the bills list loads its own.
func loadDirectForeignBills(viewerID uint) ([]models.SplitBill, error) {
	ids, _, err := directForeignBillIDs(database.DB, viewerID)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var bills []models.SplitBill
	if err := database.DB.Preload("Group").Preload("Participants.Friend").
		Where("id IN ?", ids).Find(&bills).Error; err != nil {
		return nil, err
	}
	return bills, nil
}

// hideForeignDirectBillContacts strips the contact details the author saved
// for each person on a one-on-one bill before it goes to somebody else. The
// author's address book is theirs: a bill shared with a third person must not
// hand the reader that person's phone or email. The names the screens show
// come from viewer_shares, which is built before this runs.
func hideForeignDirectBillContacts(participants []models.SplitParticipant) {
	for index := range participants {
		friend := &participants[index].Friend
		friend.Email = ""
		friend.Phone = ""
		friend.PhoneNormalized = ""
		friend.UPIID = ""
		friend.OwnerUPIID = ""
	}
}
