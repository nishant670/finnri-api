package http

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/models"
)

var (
	errMoneyKeyReused  = errors.New("idempotency_key_reused")
	errMoneyKeyDeleted = errors.New("idempotency_key_deleted")
)

func moneyWriteKey(c *gin.Context, validationCode string) (string, bool) {
	key, fields := parseIdempotencyKey(c.GetHeader("Idempotency-Key"))
	if len(fields) != 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": validationCode, "fields": fields})
		return "", false
	}
	return key, true
}

func respondMoneyKeyError(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, errMoneyKeyReused):
		c.JSON(http.StatusConflict, gin.H{"error": "idempotency_key_reused"})
	case errors.Is(err, errMoneyKeyDeleted):
		c.JSON(http.StatusConflict, gin.H{"error": "idempotency_key_deleted"})
	default:
		return false
	}
	return true
}

// claimMoneyWrite and recordMoneyWriteResult must run in the same transaction
// as the write they protect. The unique key makes overlapping sends wait for
// a committed result (or lets the second send run if the first rolled back).
func claimMoneyWrite(tx *gorm.DB, userID uint, operation, key string, payload any) (uint, error) {
	if key == "" {
		return 0, nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	digest := sha256.Sum256(body)
	row := models.MoneyWriteClaim{
		UserID: userID, Operation: operation, Key: key, Digest: hex.EncodeToString(digest[:]),
	}
	insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if insert.Error != nil || insert.RowsAffected == 1 {
		return 0, insert.Error
	}
	var previous models.MoneyWriteClaim
	if err := tx.Where("user_id = ? AND operation = ? AND key = ?", userID, operation, key).
		Take(&previous).Error; err != nil {
		return 0, err
	}
	if previous.Digest != row.Digest {
		return 0, errMoneyKeyReused
	}
	return previous.ResourceID, nil
}

func recordMoneyWriteResult(tx *gorm.DB, userID uint, operation, key string, id uint) error {
	if key == "" {
		return nil
	}
	return tx.Model(&models.MoneyWriteClaim{}).
		Where("user_id = ? AND operation = ? AND key = ?", userID, operation, key).
		Update("resource_id", id).Error
}
