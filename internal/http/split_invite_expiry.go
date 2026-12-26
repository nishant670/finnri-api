package http

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/models"
)

/*
How long a split group's invite link works (SECN-2, decided 23 Dec 2026).

A link used to work for ever, so anybody who had once seen it — a forwarded
chat, an ex-flatmate — could join later and read every bill.

  - Whenever the owner is handed a link to send, it is good for a full
    splitInviteLifetime from that moment: the share buttons, a pending invite in
    group settings, and the link on a friend's EMI screen. The last two are read from a
    GET and go straight to the share sheet, in builds already on phones too, so
    the renewal is here and not in the app.
  - The same link is renewed for its first day only. After that the owner gets a
    new one, and the old link runs out when it was going to, so sharing often
    never keeps an old link alive.
  - Opening a link stops at the hour. Joining does not: somebody who opened it in
    time still has to install the app or sign in, so a signed-in caller gets
    splitInviteJoinGrace more.
  - People already in the group are never refused: for them the link is only the
    way back in.

A link from before this has no expiry until migration 0105 gives it 72 hours
from the release.
*/
const (
	splitInviteLifetime  = 72 * time.Hour
	splitInviteReuse     = 24 * time.Hour
	splitInviteJoinGrace = 2 * time.Hour

	// splitInviteLifetimeCopy is splitInviteLifetime in the words of a message.
	splitInviteLifetimeCopy = "3 days"
)

// splitGroupInviteExpired is whether the link had run out by the given moment.
func splitGroupInviteExpired(invite models.SplitGroupInvite, at time.Time) bool {
	return invite.ExpiresAt != nil && !invite.ExpiresAt.After(at)
}

// respondSplitGroupInviteExpired carries a message because released apps show
// it as it is; without one they print the code.
func respondSplitGroupInviteExpired(c *gin.Context) {
	c.JSON(http.StatusGone, gin.H{
		"error":   "split_group_invite_expired",
		"message": "This invite link has expired. Ask your friend for a new one.",
	})
}

// shareableSplitGroupInvite is the link to hand the group's owner, good for a
// full splitInviteLifetime from now.
func shareableSplitGroupInvite(db *gorm.DB, userID, groupID uint, now time.Time) (models.SplitGroupInvite, error) {
	var current models.SplitGroupInvite
	if err := db.
		Where("user_id = ? AND group_id = ? AND status = ?", userID, groupID, "active").
		Order("created_at desc, id desc").
		Limit(1).Find(&current).Error; err != nil {
		return models.SplitGroupInvite{}, err
	}

	expiresAt := now.Add(splitInviteLifetime)
	if current.ID != 0 && !splitGroupInviteExpired(current, now) && now.Sub(current.CreatedAt) < splitInviteReuse {
		if err := db.Model(&current).Update("expires_at", expiresAt).Error; err != nil {
			return models.SplitGroupInvite{}, err
		}
		current.ExpiresAt = &expiresAt
		return current, nil
	}

	token, err := generateSplitInviteToken()
	if err != nil {
		return models.SplitGroupInvite{}, err
	}
	fresh := models.SplitGroupInvite{
		UserID: userID, GroupID: groupID, Token: token, Status: "active", ExpiresAt: &expiresAt,
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&fresh).Error; err != nil {
			return err
		}
		if current.ID == 0 {
			return nil
		}
		return moveWaitingSplitInvites(tx, current, fresh)
	})
	if err != nil {
		return models.SplitGroupInvite{}, err
	}
	return fresh, nil
}

// moveWaitingSplitInvites points the people already invited by name at the new
// link: the question their app asks on opening, and the notification they have
// not answered. Left on the old link, both would lead to "expired" while the
// owner is told the invite is waiting for them.
func moveWaitingSplitInvites(tx *gorm.DB, from, to models.SplitGroupInvite) error {
	waiting := func() *gorm.DB {
		return tx.Model(&models.SplitGroupDirectInvite{}).
			Where("group_id = ? AND user_id = ? AND status = ?", to.GroupID, to.UserID, "pending")
	}
	if err := waiting().Update("invite_id", to.ID).Error; err != nil {
		return err
	}
	return tx.Model(&models.Notification{}).
		Where("type = ? AND action_url = ?", "split.group_invite.received", splitInvitePath(from.Token)).
		Where("user_id IN (?)", waiting().Select("invited_user_id").Where("invited_user_id IS NOT NULL")).
		Update("action_url", splitInvitePath(to.Token)).Error
}

// splitGroupIncludesUser is whether somebody is in a group: its owner, or a
// member the owner still lists. A membership alone is not enough — people taken
// off the roster before removal ended access still have one.
func splitGroupIncludesUser(db *gorm.DB, group models.SplitGroup, userID uint) (bool, error) {
	if group.UserID == userID {
		return true, nil
	}
	if active, err := viewerCanAccessSplitGroup(db, group, userID); err != nil || !active {
		return false, err
	}
	var listed int64
	err := db.Model(&models.SplitGroupMember{}).
		Joins("JOIN split_friends ON split_friends.id = split_group_members.friend_id").
		Where("split_group_members.group_id = ? AND split_group_members.user_id = ?", group.ID, group.UserID).
		Where("split_friends.linked_user_id = ? AND split_friends.archived = ?", userID, false).
		Count(&listed).Error
	return listed > 0, err
}

func splitInvitePath(token string) string {
	return fmt.Sprintf("/invite/split/%s", token)
}

// splitGroupInvitePaths is every link a group has had. The owner may have been
// given a newer one since this person was sent theirs, and their notification
// follows the newest.
func splitGroupInvitePaths(db *gorm.DB, groupID uint) []string {
	var tokens []string
	_ = db.Model(&models.SplitGroupInvite{}).Where("group_id = ?", groupID).Pluck("token", &tokens).Error
	paths := make([]string, 0, len(tokens))
	for _, token := range tokens {
		paths = append(paths, splitInvitePath(token))
	}
	return paths
}

func splitInviteMessage(owner models.User, group models.SplitGroup, url string) string {
	return fmt.Sprintf("%s invited you to join %s on Finnri to track shared expenses. The link works for %s: %s",
		displayNameForUser(owner), group.Name, splitInviteLifetimeCopy, url)
}
