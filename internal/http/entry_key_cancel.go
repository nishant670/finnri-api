package http

import (
	"errors"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

var (
	errEntryKeyCancelled = errors.New("entry key cancelled")
	errEntryKeyDeleted   = errors.New("entry key's entry was deleted")
	// errEntryKeyReplayed rolls a create back so the caller answers with the
	// entry another create of the key just saved.
	errEntryKeyReplayed = errors.New("entry key already saved")
)

// claimEntryKey takes the key's row for the rest of the transaction, creating
// it if need be, and returns it. existed says the row was there before this
// call: a create or a cancel of this key has already finished.
//
// That is what tells a deleted entry from a key never used. A claim is only
// ever written in the same transaction as the create or cancel that needs it,
// so a claim that is not cancelled and has no entry under its key means the
// entry was saved and later deleted, by whatever path deleted it.
func claimEntryKey(tx *gorm.DB, userID uint, key string) (claim models.EntryKeyClaim, existed bool, err error) {
	inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&models.EntryKeyClaim{UserID: userID, Key: key})
	if inserted.Error != nil {
		return claim, false, inserted.Error
	}
	existed = inserted.RowsAffected == 0
	if existed {
		// Changes nothing: it is there to lock the row, and to wait for
		// whoever holds it.
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}, {Name: "idempotency_key"}},
			DoUpdates: clause.Assignments(map[string]any{"cancelled": gorm.Expr("entry_key_claims.cancelled")}),
		}).Create(&models.EntryKeyClaim{UserID: userID, Key: key}).Error; err != nil {
			return claim, existed, err
		}
	}
	err = tx.Where("user_id = ? AND idempotency_key = ?", userID, key).First(&claim).Error
	return claim, existed, err
}

// cancelEntryKey settles a create the client never heard back about. It answers
// with the entry when the key saved one; with deleted when it saved one that
// has since been deleted; and otherwise cancels the key, so a create still on
// its way is refused. Either answer is final, which is what lets
// the client save that money another way without counting it twice.
//
// "Not saved" is a 200, so it can't be mistaken for the 404 an older server
// gives for a route it doesn't have.
func (s *Server) cancelEntryKey(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	key, fields := parseIdempotencyKey(c.Param("key"))
	if key == "" && len(fields) == 0 {
		fields = map[string]string{"idempotency_key": "is required"}
	}
	if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
		return
	}
	var saved *models.Entry
	deleted := false
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		// First the row, so a create holding it has finished before we look.
		claim, existed, err := claimEntryKey(tx, userID, key)
		if err != nil {
			return err
		}
		var entry models.Entry
		err = ownedEntries(tx, userID).Preload("Account").
			Where("idempotency_key = ?", key).First(&entry).Error
		if err == nil {
			saved = &entry
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existed && !claim.Cancelled {
			// Saved, then deleted. Left as it is, so asking again says the same.
			deleted = true
			return nil
		}
		return tx.Model(&models.EntryKeyClaim{}).
			Where("user_id = ? AND idempotency_key = ?", userID, key).
			Update("cancelled", true).Error
	})
	if err != nil {
		fail(c, 500, gin.H{"error": "entry_key_cancel_failed"}, "entry_key_cancel_failed", err)
		return
	}
	if saved != nil {
		c.JSON(200, gin.H{"saved": true, "cancelled": false, "entry": saved})
		return
	}
	if deleted {
		// Neither "saved" nor "cancelled": an app that knows only those two
		// reads this as "can't tell", which never saves the money again.
		c.JSON(200, gin.H{"saved": false, "cancelled": false, "deleted": true})
		return
	}
	c.JSON(200, gin.H{"saved": false, "cancelled": true})
}
