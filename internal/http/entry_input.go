package http

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"finnri/internal/models"
)

type entryInput struct {
	// AIRequestID is the request_id of the AI read whose draft this is, when
	// it is one; it links the read to the entry in AI usage (P57). Not stored
	// on the entry.
	AIRequestID      string             `json:"ai_request_id"`
	Title            string             `json:"title"`
	Type             string             `json:"type"`
	Amount           models.Money       `json:"amount"`
	Currency         string             `json:"currency"`
	Source           string             `json:"source"`
	Mode             string             `json:"mode"`
	CardNetwork      string             `json:"card_network"`
	Category         string             `json:"category"`
	Merchant         string             `json:"merchant"`
	PurposeType      string             `json:"purpose_type"`
	Tag              string             `json:"tag"`
	Tags             models.StringArray `json:"tags"`
	Notes            string             `json:"notes"`
	Date             string             `json:"date"`
	Time             string             `json:"time"`
	SourceText       string             `json:"source_text"`
	Attachment       string             `json:"attachment"`
	RefundableAmount *models.Money      `json:"refundable_amount"`
	RefundExpectedOn *string            `json:"refund_expected_on"`
	RefundReminderAt *time.Time         `json:"refund_reminder_at"`
	RefundStatus     *string            `json:"refund_status"`
	AccountID        *uint              `json:"account_id"`
	EventID          *uint              `json:"event_id"`
	GoalID           *uint              `json:"goal_id"`
	Split            *entrySplitInput   `json:"split"`
}

type entrySplitInput struct {
	GroupID      *uint                        `json:"group_id"`
	GroupName    string                       `json:"group_name"`
	Notes        string                       `json:"notes"`
	Participants []entrySplitParticipantInput `json:"participants"`
	// SplitWithGroup asks for the expense to be split equally with everybody
	// in the group, now and as people join. The server works the shares out
	// from the roster, so Participants is ignored; it is how an owner records
	// expenses in a group nobody has joined yet. See models.SplitBill.
	SplitWithGroup bool `json:"split_with_group"`
}

type entrySplitParticipantInput struct {
	FriendID    *uint            `json:"friend_id"`
	Friend      splitFriendInput `json:"friend"`
	ShareAmount models.Money     `json:"share_amount"`
	Direction   string           `json:"direction"`
}

type updateEntryInput struct {
	Title            *string             `json:"title"`
	Type             *string             `json:"type"`
	Amount           *models.Money       `json:"amount"`
	Currency         *string             `json:"currency"`
	Source           *string             `json:"source"`
	Mode             *string             `json:"mode"`
	CardNetwork      *string             `json:"card_network"`
	Category         *string             `json:"category"`
	Merchant         *string             `json:"merchant"`
	PurposeType      *string             `json:"purpose_type"`
	Tag              *string             `json:"tag"`
	Tags             *models.StringArray `json:"tags"`
	Notes            *string             `json:"notes"`
	Date             *string             `json:"date"`
	Time             *string             `json:"time"`
	SourceText       *string             `json:"source_text"`
	Attachment       *string             `json:"attachment"`
	RefundableAmount *models.Money       `json:"refundable_amount"`
	RefundExpectedOn *string             `json:"refund_expected_on"`
	RefundReminderAt *time.Time          `json:"refund_reminder_at"`
	RefundStatus     *string             `json:"refund_status"`
	AccountID        optionalAccountID   `json:"account_id"`
	EventID          optionalAccountID   `json:"event_id"` // same nullable-id shape
	GoalID           optionalAccountID   `json:"goal_id"`
	Split            optionalEntrySplit  `json:"split"`
}

type optionalAccountID struct {
	Set   bool
	Value *uint
}

type optionalEntrySplit struct {
	Set   bool
	Value *entrySplitInput
}

func (field *optionalAccountID) UnmarshalJSON(data []byte) error {
	field.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		field.Value = nil
		return nil
	}

	var value uint
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	field.Value = &value
	return nil
}

func (field *optionalEntrySplit) UnmarshalJSON(data []byte) error {
	field.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		field.Value = nil
		return nil
	}

	var value entrySplitInput
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	field.Value = &value
	return nil
}

func validateEntryValues(amount models.Money, title, entryType, currency, source, mode, category, date string) map[string]string {
	fields := map[string]string{}
	if !amount.IsPositive() {
		fields["amount"] = "must be greater than zero"
	}
	switch strings.ToLower(entryType) {
	case "expense", "income":
	default:
		fields["type"] = "must be expense or income"
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		fields["date"] = "must use YYYY-MM-DD"
	}
	if normalized := strings.ToUpper(strings.TrimSpace(currency)); normalized != "" && normalized != "INR" {
		fields["currency"] = "must be INR"
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "manual", "text", "voice", "receipt":
	default:
		fields["source"] = "must be manual, text, voice, or receipt"
	}
	if strings.TrimSpace(title) == "" {
		fields["title"] = "is required"
	}
	// Mode may be omitted from an entry request because account_id already
	// carries the payment source. The handler derives it after verifying account
	// ownership. A supplied value must still be canonical (or a known alias).
	if strings.TrimSpace(mode) != "" {
		if _, ok := canonicalMode(mode); !ok {
			fields["mode"] = modeMessage()
		}
	}
	if strings.TrimSpace(category) == "" {
		fields["category"] = "is required"
	} else if _, ok := categoryForSave(category, entryType); !ok {
		// Custom categories from the picker are allowed through; only the length
		// is bounded. Legacy names like "Food" are accepted and canonicalized by
		// toModel, which keeps older app builds saving successfully.
		fields["category"] = categoryLengthMessage()
	}
	return fields
}

func (input entryInput) validate() map[string]string {
	fields := validateEntryValues(
		input.Amount, input.Title, input.Type, input.Currency,
		input.Source, input.Mode, input.Category, input.Date,
	)
	if input.AccountID != nil && *input.AccountID == 0 {
		fields["account_id"] = "must be a positive integer"
	}
	if input.AccountID == nil && strings.TrimSpace(input.Mode) == "" {
		fields["mode"] = "is required when account_id is omitted"
	}
	for field, message := range validateRefundableFields(
		input.Type, input.Tag, input.Amount, input.RefundableAmount,
		input.RefundExpectedOn, input.RefundReminderAt, input.RefundStatus,
	) {
		fields[field] = message
	}
	for field, message := range input.Split.validate() {
		fields[field] = message
	}
	if input.Split != nil {
		if !strings.EqualFold(input.Type, "expense") {
			fields["split"] = "can be added only to expenses"
		}
	}
	// Split with the group: the server works out the shares, so whatever
	// participants came with the request are not checked against the amount.
	if input.Split != nil && !input.Split.SplitWithGroup {
		totalShares := models.Money(0)
		for _, participant := range input.Split.Participants {
			totalShares += participant.ShareAmount
		}
		if totalShares > input.Amount {
			fields["split.participants"] = "shares must not exceed transaction amount"
		}
	}
	return fields
}

func validateRefundableFields(
	entryType, tag string,
	amount models.Money,
	refundableAmount *models.Money,
	expectedOn *string,
	reminderAt *time.Time,
	status *string,
) map[string]string {
	fields := map[string]string{}
	isRefundable := strings.EqualFold(strings.TrimSpace(tag), "Refundable") || refundableAmount != nil
	if !isRefundable {
		if expectedOn != nil || reminderAt != nil || status != nil {
			fields["refundable_amount"] = "is required when refund details are supplied"
		}
		return fields
	}
	if !strings.EqualFold(entryType, "expense") {
		fields["refundable_amount"] = "can be tracked only on expenses"
	}
	if refundableAmount == nil || !refundableAmount.IsPositive() {
		fields["refundable_amount"] = "must be greater than zero"
	} else if *refundableAmount > amount {
		fields["refundable_amount"] = "must not exceed the transaction amount"
	}
	if expectedOn == nil {
		fields["refund_expected_on"] = "is required"
	} else if _, err := time.Parse("2006-01-02", strings.TrimSpace(*expectedOn)); err != nil {
		fields["refund_expected_on"] = "must use YYYY-MM-DD"
	}
	if reminderAt != nil && expectedOn == nil {
		fields["refund_reminder_at"] = "requires an expected refund date"
	}
	if status != nil {
		switch strings.ToLower(strings.TrimSpace(*status)) {
		case "pending", "received", "written_off":
		default:
			fields["refund_status"] = "must be pending, received, or written_off"
		}
	}
	return fields
}

func (input *entrySplitInput) validate() map[string]string {
	fields := map[string]string{}
	if input == nil {
		return fields
	}
	if input.GroupID != nil && *input.GroupID == 0 {
		fields["split.group_id"] = "must be a positive integer"
	}
	if input.SplitWithGroup {
		// The shares come from the group's roster, not from the request.
		if input.GroupID == nil {
			fields["split.group_id"] = "is required to split with the group"
		}
		return fields
	}
	if len(input.Participants) == 0 {
		fields["split.participants"] = "must include at least one friend share"
	}
	seen := map[string]bool{}
	for index, participant := range input.Participants {
		prefix := "split.participants[" + strconv.Itoa(index) + "]"
		if participant.FriendID == nil && strings.TrimSpace(participant.Friend.Name) == "" {
			fields[prefix+".friend"] = "must include friend_id or friend.name"
		}
		if participant.FriendID != nil && *participant.FriendID == 0 {
			fields[prefix+".friend_id"] = "must be a positive integer"
		}
		if !participant.ShareAmount.IsPositive() {
			fields[prefix+".share_amount"] = "must be positive"
		}
		direction := normalizeSplitDirection(participant.Direction)
		if strings.TrimSpace(participant.Direction) == "" {
			direction = splitDirectionFriendOwesUser
		}
		if direction == "" {
			fields[prefix+".direction"] = "must be friend_owes_user or user_owes_friend"
		}
		key := strings.ToLower(strings.TrimSpace(participant.Friend.Name))
		if participant.FriendID != nil {
			key = strconv.Itoa(int(*participant.FriendID))
		}
		key += ":" + direction
		if seen[key] {
			fields[prefix+".friend"] = "duplicate friend and direction"
		}
		seen[key] = true
	}
	return fields
}

func (input entryInput) toModel(userID uint) models.Entry {
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))
	if currency == "" {
		currency = "INR"
	}
	source := strings.ToLower(strings.TrimSpace(input.Source))
	if source == "" {
		source = "manual"
	}
	// Rewrites recognised aliases to canonical form and passes a user's own
	// custom category through untouched.
	category := input.Category
	if resolved, ok := categoryForSave(category, input.Type); ok {
		category = resolved
	}
	refundStatus := input.RefundStatus
	if input.RefundableAmount != nil && refundStatus == nil {
		pending := "pending"
		refundStatus = &pending
	}
	return models.Entry{
		Title: input.Title, Type: strings.ToLower(input.Type), Amount: input.Amount,
		Currency: currency, Source: source, Mode: input.Mode, CardNetwork: input.CardNetwork,
		Category: category, Merchant: input.Merchant, PurposeType: serverOwnedPurposeType("", input.PurposeType),
		Tag: input.Tag, Tags: input.Tags, Notes: input.Notes, Date: input.Date,
		Time: input.Time, SourceText: input.SourceText, Attachment: input.Attachment,
		RefundableAmount: input.RefundableAmount, RefundExpectedOn: input.RefundExpectedOn,
		RefundReminderAt: input.RefundReminderAt, RefundStatus: refundStatus,
		AccountID: input.AccountID, EventID: input.EventID, GoalID: input.GoalID, UserID: userID,
	}
}
