package http

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"finnri/internal/database"
	"finnri/internal/identity"
	"finnri/internal/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	splitDirectionFriendOwesUser = "friend_owes_user"
	splitDirectionUserOwesFriend = "user_owes_friend"

	settlementDirectionFriendPaidUser = "friend_paid_user"
	settlementDirectionUserPaidFriend = "user_paid_friend"
)

type splitFriendInput struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Phone string `json:"phone"`
	// UPIID is optional and a pointer: an update from a build that does not
	// send it keeps the saved one instead of clearing it (B5).
	UPIID *string `json:"upi_id"`
}

type splitParticipantInput struct {
	FriendID    uint         `json:"friend_id"`
	ShareAmount models.Money `json:"share_amount"`
	Direction   string       `json:"direction"`
}

type splitGroupInput struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// KindLabel and KindIcon are an "other" group's own name and icon. Like the
	// photo they are nil when the client is not touching them, so an app build
	// that predates them cannot wipe a label set from a newer one.
	KindLabel *string `json:"kind_label"`
	KindIcon  *string `json:"kind_icon"`
	// BalanceAlertAmount is the group's balance limit; 0 turns the alert off.
	// Nil leaves it alone, for the same reason as the label.
	BalanceAlertAmount *models.Money `json:"balance_alert_amount"`
	// PhotoURL is a URL this server issued from POST /v1/upload. It is nil when
	// the client is not touching the photo, so an app build that does not know
	// about group photos cannot clear one by omission — an empty string is the
	// explicit "remove it".
	PhotoURL  *string `json:"photo_url"`
	FriendIDs []uint  `json:"friend_ids"`
	// RemovedFriendIDs is who the owner took off the group on this save: the
	// members on screen when the editor opened that are unticked now. Only
	// updates read it.
	//
	// friend_ids is built from whatever roster the client had loaded, so
	// somebody who joined by invite link after that is missing from it. When
	// this field is present only the friends named here leave; anyone else
	// already on the roster stays. Builds up to 1.8 (18–20) never send it, and
	// for them the roster is rewritten from friend_ids as before, but nobody's
	// own access is ended — a stale list cannot tell "removed" from "joined
	// since". Nil when absent; an empty list means "nobody removed".
	RemovedFriendIDs *[]uint `json:"removed_friend_ids"`
}

type splitGroupDefaultSplitInput struct {
	// A nil DefaultSplit clears the group's default and sends every expense
	// back to the equal split.
	DefaultSplit *splitGroupDefaultSplitBody `json:"default_split"`
}

type splitGroupDefaultSplitBody struct {
	Payer        string                             `json:"payer"`
	FullAmount   bool                               `json:"full_amount"`
	Tab          string                             `json:"tab"`
	Participants []splitGroupDefaultSplitShareInput `json:"participants"`
}

type splitGroupDefaultSplitShareInput struct {
	Slot   string `json:"slot"`
	Weight string `json:"weight"`
}

type splitGroupDirectInviteInput struct {
	Email string `json:"email"`
	Phone string `json:"phone"`
}

type splitBillInput struct {
	// Pointers preserve details when older clients omit the new fields.
	Mode       *string `json:"mode"`
	Category   *string `json:"category"`
	Merchant   *string `json:"merchant"`
	Tag        *string `json:"tag"`
	Time       *string `json:"time"`
	Attachment *string `json:"attachment"`

	EntryID      *uint                   `json:"entry_id"`
	GroupID      *uint                   `json:"group_id"`
	Title        string                  `json:"title"`
	TotalAmount  models.Money            `json:"total_amount"`
	Currency     string                  `json:"currency"`
	Date         string                  `json:"date"`
	Notes        string                  `json:"notes"`
	Participants []splitParticipantInput `json:"participants"`
}

type splitSettlementInput struct {
	FriendID uint `json:"friend_id"`
	// Optional: the group whose expenses this payment closes. Absent for a
	// settlement recorded straight against a friend.
	GroupID   *uint        `json:"group_id"`
	Amount    models.Money `json:"amount"`
	Direction string       `json:"direction"`
	Date      string       `json:"date"`
	Notes     string       `json:"notes"`
	// Optional so that app builds which do not ask can still record one.
	PaymentMode string `json:"payment_mode"`
	// Optional: ask before saving a one-on-one payment the other person seems
	// to have recorded already (409 possible_duplicate_settlement). Builds that
	// do not send it save exactly as before; the app sends false to save one
	// the person has said is a different payment.
	DuplicateCheck bool `json:"duplicate_check"`
}

type splitBalance struct {
	Friend            models.SplitFriend `json:"friend"`
	TotalOwedByFriend models.Money       `json:"total_owed_by_friend"`
	TotalOwedToFriend models.Money       `json:"total_owed_to_friend"`
	NetBalance        models.Money       `json:"net_balance"`
}

type splitActivityItem struct {
	ID               string                    `json:"id"`
	Type             string                    `json:"type"`
	RecordID         uint                      `json:"record_id"`
	Title            string                    `json:"title"`
	Date             string                    `json:"date"`
	Amount           *models.Money             `json:"amount,omitempty"`
	GroupID          *uint                     `json:"group_id,omitempty"`
	Group            *models.SplitGroup        `json:"group,omitempty"`
	FriendID         *uint                     `json:"friend_id,omitempty"`
	Friend           *models.SplitFriend       `json:"friend,omitempty"`
	Direction        string                    `json:"direction,omitempty"`
	ParticipantCount int                       `json:"participant_count,omitempty"`
	Participants     []models.SplitParticipant `json:"participants,omitempty"`
	Notes            string                    `json:"notes,omitempty"`
	// Set only when somebody else recorded this, named the way the viewer names
	// them. A shared group's feed is otherwise silent about who did what.
	ActorName string `json:"actor_name,omitempty"`
	// A settlement's standing, on settlement rows only. The feed carried
	// claimed payments and agreed ones under the same wording, which is the
	// difference the person being asked to agree most needs to see.
	Status string `json:"status,omitempty"`
	// How a settlement was paid, on settlement rows only.
	PaymentMode string `json:"payment_mode,omitempty"`
	// On settlement rows: the group it settled, by name, so a history of
	// payments between two people can say which shared ledger each one closed.
	GroupName string `json:"group_name,omitempty"`
	// On settlement rows: when the other side confirmed or denied it.
	RespondedAt *time.Time `json:"responded_at,omitempty"`
	// Set when the row is one half of an EMI adjustment: no money moved.
	EMIOffsetID *uint     `json:"emi_offset_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	// When this row last happened: added, edited, or — for a settlement —
	// answered. The feed is ordered on it; see sortSplitActivity.
	ActivityAt time.Time `json:"activity_at"`
}

// latestTime is the later of a row's timestamps, ignoring the ones not set.
func latestTime(first time.Time, rest ...*time.Time) time.Time {
	latest := first
	for _, candidate := range rest {
		if candidate != nil && candidate.After(latest) {
			latest = *candidate
		}
	}
	return latest
}

// sortSplitActivity orders the feed newest first.
//
// By default that is the order things happened in, not the dates they carry.
// It used to be the bill's date, so an expense added today for last Tuesday
// slid in below a week of older entries, and the feed stopped saying what had
// just happened — which is all a feed is for. A friend's settlement history
// asks for "date": there it is a ledger of payments, read by when each was
// paid.
func sortSplitActivity(items []splitActivityItem, order string) {
	sort.SliceStable(items, func(i, j int) bool {
		if order == "date" && items[i].Date != items[j].Date {
			return items[i].Date > items[j].Date
		}
		if !items[i].ActivityAt.Equal(items[j].ActivityAt) {
			return items[i].ActivityAt.After(items[j].ActivityAt)
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
}

type splitGroupInviteResponse struct {
	Token     string            `json:"token"`
	URL       string            `json:"url"`
	DeepLink  string            `json:"deep_link"`
	Group     models.SplitGroup `json:"group"`
	ExpiresAt *time.Time        `json:"expires_at"`
}

type splitGroupDirectInviteResponse struct {
	ID               uint              `json:"id"`
	TargetEmail      string            `json:"target_email"`
	TargetPhone      string            `json:"target_phone"`
	MatchedUser      bool              `json:"matched_user"`
	NotificationSent bool              `json:"notification_sent"`
	URL              string            `json:"url"`
	DeepLink         string            `json:"deep_link"`
	Message          string            `json:"message"`
	Status           string            `json:"status"`
	Group            models.SplitGroup `json:"group"`
	CreatedAt        time.Time         `json:"created_at"`
}

// splitPendingInviteResponse is one invite waiting on the signed-in user, which
// is what the in-app prompt needs to ask "join this group?" without a second
// round trip for the group's name or who sent it.
type splitPendingInviteResponse struct {
	ID        uint      `json:"id"`
	Token     string    `json:"token"`
	GroupID   uint      `json:"group_id"`
	GroupName string    `json:"group_name"`
	OwnerName string    `json:"owner_name"`
	CreatedAt time.Time `json:"created_at"`
}

type splitGroupInviteDetailsResponse struct {
	Token       string            `json:"token"`
	Group       models.SplitGroup `json:"group"`
	OwnerName   string            `json:"owner_name"`
	MemberCount int               `json:"member_count"`
	Status      string            `json:"status"`
	ExpiresAt   *time.Time        `json:"expires_at"`
}

// splitGroupInvitePreviewResponse deliberately exposes only the information a
// logged-out recipient needs to decide whether to continue. Returning a
// partially populated SplitGroup would also serialize internal zero-value
// fields and make the public contract much broader than this landing page.
type splitGroupInvitePreviewResponse struct {
	Token       string     `json:"token"`
	GroupID     uint       `json:"group_id"`
	GroupName   string     `json:"group_name"`
	OwnerName   string     `json:"owner_name"`
	MemberCount int        `json:"member_count"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expires_at"`
}

type splitGroupInviteAcceptResponse struct {
	Group  models.SplitGroup       `json:"group"`
	Friend models.SplitFriend      `json:"friend"`
	Member models.SplitGroupMember `json:"member"`
	// User is the caller, sent only when joining gave them their name, so the
	// client can stop showing the generated one.
	User *models.User `json:"user,omitempty"`
}

func (s *Server) createSplitFriend(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var input splitFriendInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_friend", "fields": fields})
		return
	}

	friend := input.toModel(userID)
	if err := database.DB.Create(&friend).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_friend"}, "failed_create_split_friend", err)
		return
	}
	friend.ShowUPIID()
	c.JSON(http.StatusCreated, friend)
}

func (s *Server) getSplitGroupInvite(c *gin.Context) {
	invite, group, owner, ok := loadActiveSplitGroupInvite(c, c.MustGet("userID").(uint))
	if !ok {
		return
	}

	// Keep the roster names and the existing response shape for released
	// clients. Private friend fields are only needed on the accept path.
	for index := range group.Members {
		friend := &group.Members[index].Friend
		friend.Email = ""
		friend.Phone = ""
		friend.PhoneNormalized = ""
		friend.LinkedUserID = nil
		friend.OwnerUPIID = ""
	}

	c.JSON(http.StatusOK, splitGroupInviteDetailsResponse{
		Token:       invite.Token,
		Group:       group,
		OwnerName:   displayNameForUser(owner),
		MemberCount: len(group.Members) + 1,
		Status:      invite.Status,
		ExpiresAt:   invite.ExpiresAt,
	})
}

func (s *Server) previewSplitGroupInvite(c *gin.Context) {
	invite, group, owner, ok := loadActiveSplitGroupInvite(c, 0)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, splitGroupInvitePreviewResponse{
		Token:       invite.Token,
		GroupID:     group.ID,
		GroupName:   group.Name,
		OwnerName:   displayNameForUser(owner),
		MemberCount: len(group.Members) + 1,
		Status:      invite.Status,
		ExpiresAt:   invite.ExpiresAt,
	})
}

func (s *Server) acceptSplitGroupInvite(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	// The body is optional: clients that predate the name send none.
	var input struct {
		DisplayName string `json:"display_name"`
	}
	if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	_, group, owner, ok := loadActiveSplitGroupInvite(c, userID)
	if !ok {
		return
	}
	if owner.ID == userID {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "cannot_accept_own_split_group_invite"})
		return
	}

	var user models.User
	if err := database.DB.First(&user, userID).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_not_found"})
		return
	}

	var friend models.SplitFriend
	var member models.SplitGroupMember
	var userMember models.SplitGroupUserMember
	joinName := displayNameForUser(user)
	// Whether the name they join under is only what they type here. A guest's
	// always is, and so is that of a signed-in account still on a generated
	// `User_xxxxxxxx` (Google with no name on the token, an early email or
	// phone sign-up). Read before the typed name replaces the generated one.
	nameIsTyped := user.IsGuest || isGeneratedUsername(user.Username)
	named := false
	// Whether this accept put them in the group, as opposed to finding them
	// already there. Only an arrival is news to the owner.
	joined := false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		// A guest is `Guest_59d8f84f` until they say who they are, and three of
		// those in one group cannot be told apart. Only a generated name is
		// replaced; one somebody chose is theirs.
		if typed := normalizeGoogleDisplayName(input.DisplayName); typed != "" && !isGeneratedUsername(typed) && isGeneratedUsername(user.Username) {
			joinName = typed
			// Usernames are unique across Finnri, so the stored key may need a
			// counter (`Rahul 7`). That counter is ours: the name they typed is
			// kept beside it and is the only one anybody is shown (BUG-2).
			user.Username = availableUsername(tx, typed)
			user.DisplayName = typed
			if err := tx.Model(&user).Updates(map[string]any{
				"username": user.Username, "display_name": user.DisplayName,
			}).Error; err != nil {
				return err
			}
			named = true
		}
		found, err := resolveSplitGroupFriendForUser(tx, owner, group, user, joinName, nameIsTyped)
		if err != nil {
			return err
		}
		if found != nil {
			friend = *found
		}
		if found == nil {
			joinName, err = distinctSplitGroupMemberName(tx, owner, group.ID, joinName)
			if err != nil {
				return err
			}
			friend = models.SplitFriend{
				UserID:       owner.ID,
				Name:         joinName,
				Email:        stringFromPointer(user.Email),
				Phone:        stringFromPointer(user.Phone),
				LinkedUserID: &user.ID,
			}
			if err := tx.Create(&friend).Error; err != nil {
				return err
			}
		} else if friend.LinkedUserID == nil || *friend.LinkedUserID != user.ID {
			// The row already existed from before the link was recorded, or was
			// written by hand. Accepting the invite is the moment we know for
			// certain which account stands behind it.
			friend.LinkedUserID = &user.ID
			if err := tx.Save(&friend).Error; err != nil {
				return err
			}
		}
		if named {
			if err := replaceGeneratedFriendNames(tx, user); err != nil {
				return err
			}
			if err := tx.First(&friend, friend.ID).Error; err != nil {
				return err
			}
		}

		// The invite has done its job; leaving it pending would keep it in the
		// owner's "pending invites" list after the person is already in.
		if err := tx.Model(&models.SplitGroupDirectInvite{}).
			Where("group_id = ? AND status = ?", group.ID, "pending").
			Where("invited_user_id = ? OR friend_id = ?", user.ID, friend.ID).
			Update("status", "accepted").Error; err != nil {
			return err
		}

		err = tx.Where("user_id = ? AND group_id = ? AND friend_id = ?", owner.ID, group.ID, friend.ID).
			First(&member).Error
		if err != nil && err != gorm.ErrRecordNotFound {
			return err
		}
		if err == gorm.ErrRecordNotFound {
			member = models.SplitGroupMember{
				UserID:   owner.ID,
				GroupID:  group.ID,
				FriendID: friend.ID,
			}
			if err := tx.Create(&member).Error; err != nil {
				return err
			}
			// Taking somebody off the roster leaves their user membership
			// active, so the roster row is what says they came back.
			joined = true
		}
		err = tx.Where("group_id = ? AND user_id = ?", group.ID, user.ID).
			First(&userMember).Error
		if err != nil && err != gorm.ErrRecordNotFound {
			return err
		}
		if err == gorm.ErrRecordNotFound {
			userMember = models.SplitGroupUserMember{
				GroupID: group.ID,
				UserID:  user.ID,
				Role:    "member",
				Status:  "active",
			}
			if err := tx.Create(&userMember).Error; err != nil {
				return err
			}
			joined = true
		} else if userMember.Status != "active" || userMember.Role != "member" {
			joined = joined || userMember.Status != "active"
			userMember.Status = "active"
			userMember.Role = "member"
			if err := tx.Save(&userMember).Error; err != nil {
				return err
			}
		}
		// The arriving member needs a row of their own for everybody already in
		// the group, and everybody already in needs one for them. Without it
		// they can name nobody but themselves — see SplitGroupMemberLink.
		if err := syncSplitGroupMemberLinks(tx, group.ID); err != nil {
			return err
		}
		// Expenses the owner recorded as "split with everyone" take them in.
		return resplitGroupSharedBills(tx, group.ID)
	}); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_accept_split_group_invite"}, "failed_accept_split_group_invite", err)
		return
	}
	// Taking the new member in can have given them shares past the limit.
	checkSplitGroupBalanceAlerts(database.DB, group.ID)

	// Accepting is reading: the invite prompt, the notifications screen and a
	// deep link all land here, and none of them should leave the invitation
	// sitting unread afterwards.
	_ = database.DB.Model(&models.Notification{}).
		Where("user_id = ? AND type = ? AND read_at IS NULL", userID, "split.group_invite.received").
		Where("action_url IN ?", splitGroupInvitePaths(database.DB, group.ID)).
		Update("read_at", time.Now()).Error

	// Joining the group of an EMI the owner put them on: now that they have an
	// account, the request to accept it can reach them.
	linkEMIPayersForJoinedMember(database.DB, group.ID, friend.ID, time.Now())

	// An invite link stays live, so somebody already in the group can accept it
	// again. The owner has been told about them once.
	if joined {
		_ = createNotification(
			owner.ID,
			"split.group_invite.accepted",
			fmt.Sprintf("%s joined %s", joinName, group.Name),
			fmt.Sprintf("%s accepted your Finnri split group invite.", joinName),
			fmt.Sprintf("/split/groups/%d", group.ID),
		)
	}

	_ = database.DB.Preload("Members.Friend").First(&group, group.ID).Error
	applySplitGroupViewerPermissions(&group, userID)
	_ = decorateSplitGroupForViewer(database.DB, &group, userID)
	response := splitGroupInviteAcceptResponse{
		Group:  group,
		Friend: friend,
		Member: member,
	}
	if named {
		user.HasPin = user.PinHash != ""
		response.User = &user
	}
	c.JSON(http.StatusOK, response)
}

// resolveSplitGroupFriendForUser decides which of the owner's friend rows the
// arriving user already is.
//
// Order matters, strongest evidence first. Guessing wrongly is not a cosmetic
// slip: the owner has usually been splitting against that row for weeks, and a
// miss strands every one of those expenses on an orphan while the person joins
// under a fresh row with a zero balance.
func resolveSplitGroupFriendForUser(
	tx *gorm.DB,
	owner models.User,
	group models.SplitGroup,
	user models.User,
	name string,
	nameIsTyped bool,
) (*models.SplitFriend, error) {
	ownerFriends := func() *gorm.DB {
		return tx.Where("user_id = ? AND archived = ?", owner.ID, false)
	}

	// 1. A recorded link is certain.
	var linked models.SplitFriend
	err := ownerFriends().Where("linked_user_id = ?", user.ID).First(&linked).Error
	if err == nil {
		return &linked, nil
	}
	if err != gorm.ErrRecordNotFound {
		return nil, err
	}

	// 2. An invite raised by adding this person to the group names the row
	//    outright — the only signal that survives a friend saved as "Wife" with
	//    no contact details of her own.
	inviteQuery := tx.Where("group_id = ? AND friend_id IS NOT NULL", group.ID)
	if targetQuery, targetArgs := splitInviteTargetIdentityQuery(user); targetQuery != "" {
		// Also matched on the address the invite was sent to, so somebody who
		// signed up after being added still lands on their own row.
		inviteQuery = inviteQuery.Where(
			tx.Where("invited_user_id = ?", user.ID).Or(targetQuery, targetArgs...),
		)
	} else {
		inviteQuery = inviteQuery.Where("invited_user_id = ?", user.ID)
	}
	var directInvite models.SplitGroupDirectInvite
	err = inviteQuery.Order("created_at desc").First(&directInvite).Error
	if err == nil && directInvite.FriendID != nil {
		var invited models.SplitFriend
		if err := ownerFriends().First(&invited, *directInvite.FriendID).Error; err == nil {
			return &invited, nil
		} else if err != gorm.ErrRecordNotFound {
			return nil, err
		}
	} else if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}

	// 3. The email or phone the owner saved against the row.
	if identityQuery, identityArgs := splitInviteUserIdentityQuery(user); identityQuery != "" {
		var byIdentity models.SplitFriend
		err := ownerFriends().Where(identityQuery, identityArgs...).First(&byIdentity).Error
		if err == nil {
			return &byIdentity, nil
		}
		if err != gorm.ErrRecordNotFound {
			return nil, err
		}
	}

	// 4. Last resort: the name, and only among this group's own members, where
	//    a same-name collision with some unrelated friend cannot happen.
	//
	//    Only a row nobody stands behind yet. One already linked belongs to a
	//    different account, and a second person of the same name joining used to
	//    take it over, history and all.
	var sameName []models.SplitFriend
	err = ownerFriends().
		Where("LOWER(TRIM(name)) = ? AND linked_user_id IS NULL", strings.ToLower(strings.TrimSpace(name))).
		Where("id IN (?)", tx.Model(&models.SplitGroupMember{}).
			Select("friend_id").
			Where("group_id = ?", group.ID)).
		Order("id asc").
		Find(&sameName).Error
	if err != nil {
		return nil, err
	}
	for index := range sameName {
		// A typed name — a guest's, or a signed-in account still on a
		// generated one — has nothing behind it but the typing. It may claim
		// the row the owner made for this group, but not one that also carries
		// money from outside it, such as private one-to-one bills.
		if nameIsTyped {
			outside, err := splitFriendHasHistoryOutsideGroup(tx, sameName[index].ID, group.ID)
			if err != nil {
				return nil, err
			}
			if outside {
				continue
			}
		}
		return &sameName[index], nil
	}

	// 5. The home of a friend's EMI is made for one person. Whoever comes in
	//    through its link is the friend the owner sent it to, whatever name the
	//    owner saved them under. Without this, a "Tester" with no phone or email
	//    saved joined as a stranger: the request never reached them, and the
	//    owner could not put it right.
	return emiGroupPayerAwaitingAccount(tx, owner.ID, group.ID)
}

func splitFriendHasHistoryOutsideGroup(tx *gorm.DB, friendID, groupID uint) (bool, error) {
	var count int64
	if err := tx.Model(&models.SplitParticipant{}).
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Where("split_participants.friend_id = ?", friendID).
		Where("split_bills.group_id IS NULL OR split_bills.group_id <> ?", groupID).
		Count(&count).Error; err != nil || count > 0 {
		return count > 0, err
	}
	err := tx.Model(&models.SplitSettlement{}).
		Where("friend_id = ?", friendID).
		Where("group_id IS NULL OR group_id <> ?", groupID).
		Count(&count).Error
	return count > 0, err
}

// distinctSplitGroupMemberName is the name a newcomer is listed under: the one
// they go by, or with a counter when the group already has somebody called that.
func distinctSplitGroupMemberName(tx *gorm.DB, owner models.User, groupID uint, name string) (string, error) {
	var names []string
	if err := tx.Model(&models.SplitFriend{}).
		Where("id IN (?)", tx.Model(&models.SplitGroupMember{}).Select("friend_id").
			Where("group_id = ? AND user_id = ?", groupID, owner.ID)).
		Pluck("name", &names).Error; err != nil {
		return "", err
	}
	taken := map[string]bool{strings.ToLower(displayNameForUser(owner)): true}
	for _, existing := range names {
		taken[strings.ToLower(strings.TrimSpace(existing))] = true
	}
	candidate := name
	for counter := 2; taken[strings.ToLower(candidate)]; counter++ {
		candidate = fmt.Sprintf("%s %d", name, counter)
	}
	return candidate, nil
}

// replaceGeneratedFriendNames puts a person's real name on every friend row
// that stands for them and still says `Guest_59d8f84f`. A name the row's owner
// typed is never touched.
func replaceGeneratedFriendNames(tx *gorm.DB, user models.User) error {
	name := displayNameForUser(user)
	if isGeneratedUsername(name) {
		return nil
	}
	var rows []models.SplitFriend
	if err := tx.Where("linked_user_id = ?", user.ID).Find(&rows).Error; err != nil {
		return err
	}
	for index := range rows {
		if !isGeneratedUsername(rows[index].Name) {
			continue
		}
		if err := tx.Model(&rows[index]).Update("name", name).Error; err != nil {
			return err
		}
	}
	return nil
}

// applySplitGroupRosterRemovals is the roster change a client that names its
// removals asks for: the friends in removed that are on the roster leave, and
// the friends in listed that are not yet on it arrive. Everybody else already
// on the roster stays — including somebody who joined after the client loaded
// the group and so is in neither list. A friend in both lists stays.
//
// The people behind the rows that left lose their own access to the group, so
// the ids of those users come back for the EMI clean-up after the commit.
func applySplitGroupRosterRemovals(
	tx *gorm.DB,
	userID, groupID uint,
	existing map[uint]bool,
	listed, removed []uint,
) (added []uint, removedUserIDs []uint, err error) {
	keep := map[uint]bool{}
	for _, friendID := range listed {
		keep[friendID] = true
	}
	leaving := make([]uint, 0, len(removed))
	seen := map[uint]bool{}
	for _, friendID := range removed {
		if !existing[friendID] || keep[friendID] || seen[friendID] {
			continue
		}
		seen[friendID] = true
		leaving = append(leaving, friendID)
	}
	if len(leaving) > 0 {
		if err := tx.Where("user_id = ? AND group_id = ? AND friend_id IN ?", userID, groupID, leaving).
			Delete(&models.SplitGroupMember{}).Error; err != nil {
			return nil, nil, err
		}
	}
	// Rows already on the roster are skipped, so this is only the arrivals.
	if added, err = createSplitGroupMembers(tx, userID, groupID, listed); err != nil {
		return nil, nil, err
	}
	if removedUserIDs, err = endRemovedSplitGroupAccess(tx, groupID, leaving); err != nil {
		return nil, nil, err
	}
	return added, removedUserIDs, nil
}

// rewriteSplitGroupRoster is the roster change for builds 18–20, which send
// only the full list: the roster becomes exactly listed, and the arrivals come
// back.
//
// It deliberately ends nobody's access. The list was read from whatever the
// client had loaded, so a member missing from it may have been unticked or may
// simply have joined by invite link since; ending access for the second takes
// somebody out of a group they were just let into. Their own membership stays
// active, as it did before removals ended access, and accepting the invite
// again puts their roster row back.
func rewriteSplitGroupRoster(
	tx *gorm.DB,
	userID, groupID uint,
	existing map[uint]bool,
	listed []uint,
) ([]uint, error) {
	if err := tx.Where("user_id = ? AND group_id = ?", userID, groupID).Delete(&models.SplitGroupMember{}).Error; err != nil {
		return nil, err
	}
	created, err := createSplitGroupMembers(tx, userID, groupID, listed)
	if err != nil {
		return nil, err
	}
	var added []uint
	for _, friendID := range created {
		if !existing[friendID] {
			added = append(added, friendID)
		}
	}
	return added, nil
}

// endRemovedSplitGroupAccess closes the group to the people behind friend rows
// the owner has just taken off it, and returns their user ids. Taking somebody
// off the roster used to leave their own membership active, so they went on
// reading the group, and adding to it, after being removed.
func endRemovedSplitGroupAccess(tx *gorm.DB, groupID uint, friendIDs []uint) ([]uint, error) {
	if len(friendIDs) == 0 {
		return nil, nil
	}
	// Somebody the owner listed twice is still here while one row remains.
	stillListed := tx.Model(&models.SplitFriend{}).Select("linked_user_id").
		Where("linked_user_id IS NOT NULL AND id IN (?)",
			tx.Model(&models.SplitGroupMember{}).Select("friend_id").Where("group_id = ?", groupID))
	var userIDs []uint
	if err := tx.Model(&models.SplitFriend{}).
		Where("id IN ? AND linked_user_id IS NOT NULL", friendIDs).
		Where("linked_user_id NOT IN (?)", stillListed).
		Pluck("linked_user_id", &userIDs).Error; err != nil || len(userIDs) == 0 {
		return nil, err
	}
	if err := tx.Model(&models.SplitGroupUserMember{}).
		Where("group_id = ? AND user_id IN ? AND status = ?", groupID, userIDs, "active").
		Update("status", "removed").Error; err != nil {
		return nil, err
	}
	return userIDs, tx.Where("group_id = ? AND user_id IN ?", groupID, userIDs).
		Delete(&models.SplitGroupMemberLink{}).Error
}

// loadActiveSplitGroupInvite reads the invite in the path and answers the
// request itself when the link cannot be used. userID is the signed-in caller,
// or 0 on the public preview; it decides how strictly the expiry is read (see
// split_invite_expiry.go).
func loadActiveSplitGroupInvite(c *gin.Context, userID uint) (models.SplitGroupInvite, models.SplitGroup, models.User, bool) {
	token := strings.TrimSpace(c.Param("token"))
	if token == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_invite_token"})
		return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
	}

	var invite models.SplitGroupInvite
	if err := database.DB.Where("token = ? AND status = ?", token, "active").First(&invite).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_invite_not_found"})
		return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
	}
	deadline := time.Now()
	if userID != 0 {
		deadline = deadline.Add(-splitInviteJoinGrace)
	}
	expired := splitGroupInviteExpired(invite, deadline)
	if expired && userID == 0 {
		respondSplitGroupInviteExpired(c)
		return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
	}

	var group models.SplitGroup
	if err := database.DB.Preload("Members.Friend").
		Where("id = ? AND archived = ?", invite.GroupID, false).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
	}
	if expired {
		included, err := splitGroupIncludesUser(database.DB, group, userID)
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_split_group_invite"}, "failed_load_split_group_invite", err)
			return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
		}
		if !included {
			respondSplitGroupInviteExpired(c)
			return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
		}
	}

	var owner models.User
	if err := database.DB.First(&owner, invite.UserID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_owner_not_found"})
		return models.SplitGroupInvite{}, models.SplitGroup{}, models.User{}, false
	}

	return invite, group, owner, true
}

func (s *Server) createSplitGroupInvite(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	groupID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	webBaseURL := s.webBaseURL()
	if strings.TrimSpace(webBaseURL) == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "public_web_url_not_configured"})
		return
	}

	var group models.SplitGroup
	if err := ownedSplitGroups(database.DB.Preload("Members.Friend"), userID).
		Where("id = ?", groupID).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}

	invite, err := shareableSplitGroupInvite(database.DB, userID, group.ID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_group_invite"}, "failed_create_split_group_invite", err)
		return
	}
	url := splitInviteURL(webBaseURL, invite.Token)

	applySplitGroupViewerPermissions(&group, userID)
	c.JSON(http.StatusOK, splitGroupInviteResponse{
		Token:     invite.Token,
		URL:       url,
		DeepLink:  splitInviteDeepLink(invite.Token),
		Group:     group,
		ExpiresAt: invite.ExpiresAt,
	})
}

func (s *Server) createSplitGroupDirectInvite(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	groupID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	webBaseURL := s.webBaseURL()
	if strings.TrimSpace(webBaseURL) == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "public_web_url_not_configured"})
		return
	}

	var input splitGroupDirectInviteInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	targetEmail := strings.TrimSpace(input.Email)
	targetPhone := strings.TrimSpace(input.Phone)
	if targetEmail == "" && targetPhone == "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group_invite", "fields": gin.H{"email": "email or phone is required"}})
		return
	}
	if targetEmail != "" {
		identifierType, normalized, err := normalizeIdentifier(targetEmail)
		if err != nil || identifierType != "email" || len(normalized) > 254 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group_invite", "fields": gin.H{"email": "must be a valid email"}})
			return
		}
		targetEmail = normalized
	}
	if targetPhone != "" {
		identifierType, normalized, err := normalizeIdentifier(targetPhone)
		if err != nil || identifierType != "phone" || len(normalized) > 32 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group_invite", "fields": gin.H{"phone": "must be a valid phone"}})
			return
		}
		targetPhone = normalized
	}

	var group models.SplitGroup
	if err := ownedSplitGroups(database.DB.Preload("Members.Friend"), userID).
		Where("id = ?", groupID).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}

	var owner models.User
	if err := database.DB.First(&owner, userID).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_not_found"})
		return
	}

	var invitedUser models.User
	var invitedUserID *uint
	matchedUser := false
	userQuery := database.DB
	if targetEmail != "" && targetPhone != "" {
		userQuery = userQuery.Where("LOWER(email) = ? OR phone_normalized = ?", targetEmail, identity.NormalizePhone(targetPhone))
	} else if targetEmail != "" {
		userQuery = userQuery.Where("LOWER(email) = ?", targetEmail)
	} else {
		userQuery = userQuery.Where("phone_normalized = ?", identity.NormalizePhone(targetPhone))
	}
	if err := userQuery.First(&invitedUser).Error; err != nil && err != gorm.ErrRecordNotFound {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_lookup_invited_user"}, "failed_lookup_invited_user", nil)
		return
	} else if err == nil {
		if invitedUser.ID == userID {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "cannot_invite_self_to_split_group"})
			return
		}
		matchedUser = true
		invitedUserID = &invitedUser.ID
	}

	invite, err := shareableSplitGroupInvite(database.DB, userID, group.ID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_group_invite"}, "failed_create_split_group_invite", err)
		return
	}

	directInvite, err := getOrCreateSplitGroupDirectInvite(database.DB, userID, group.ID, invite.ID, targetEmail, targetPhone, invitedUserID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_group_direct_invite"}, "failed_create_split_group_direct_invite", err)
		return
	}

	url := splitInviteURL(webBaseURL, invite.Token)
	deepLink := splitInviteDeepLink(invite.Token)
	message := splitInviteMessage(owner, group, url)
	notificationSent := false
	if matchedUser {
		if err := createNotification(
			invitedUser.ID,
			"split.group_invite.received",
			fmt.Sprintf("Join %s on Finnri", group.Name),
			fmt.Sprintf("%s invited you to a split group.", displayNameForUser(owner)),
			splitInvitePath(invite.Token),
		); err == nil {
			notificationSent = true
		}
	}

	applySplitGroupViewerPermissions(&group, userID)
	response := splitGroupDirectInviteToResponse(directInvite, group, owner, webBaseURL)
	response.MatchedUser = matchedUser
	response.NotificationSent = notificationSent
	response.URL = url
	response.DeepLink = deepLink
	response.Message = message
	c.JSON(http.StatusCreated, response)
}

// listPendingSplitGroupInvites returns the invites addressed to the caller.
//
// The owner-facing list answers "who have I invited"; this answers "who wants me
// in their group", which is the question the app has to ask on every launch to
// stop an invite from living only in a notifications screen nobody opens.
func (s *Server) listPendingSplitGroupInvites(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var invites []models.SplitGroupDirectInvite
	if err := database.DB.
		Preload("Group").
		Preload("Invite").
		Where("invited_user_id = ? AND status = ?", userID, "pending").
		Order("created_at desc").
		Find(&invites).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_pending_split_group_invites"}, "failed_list_pending_split_group_invites", err)
		return
	}

	joinedGroupIDs, err := activeSharedSplitGroupIDs(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_pending_split_group_invites"}, "failed_list_pending_split_group_invites", err)
		return
	}
	joined := map[uint]bool{}
	for _, groupID := range joinedGroupIDs {
		joined[groupID] = true
	}

	ownerNames := map[uint]string{}
	responses := make([]splitPendingInviteResponse, 0, len(invites))
	seenGroups := map[uint]bool{}
	for _, invite := range invites {
		// An invite is only worth surfacing while it can still do something:
		// the group has to exist, be live, be one the caller has not already
		// joined, and have an active link behind it.
		if invite.Group.ID == 0 || invite.Group.Archived || joined[invite.GroupID] {
			continue
		}
		if invite.Invite.ID == 0 || invite.Invite.Status != "active" || invite.Invite.Token == "" {
			continue
		}
		if splitGroupInviteExpired(invite.Invite, time.Now()) {
			continue
		}
		// Two invites for the same group (email and phone) are one question.
		if seenGroups[invite.GroupID] {
			continue
		}
		seenGroups[invite.GroupID] = true

		if _, ok := ownerNames[invite.Group.UserID]; !ok {
			var owner models.User
			if err := database.DB.First(&owner, invite.Group.UserID).Error; err != nil {
				continue
			}
			ownerNames[invite.Group.UserID] = displayNameForUser(owner)
		}

		responses = append(responses, splitPendingInviteResponse{
			ID:        invite.ID,
			Token:     invite.Invite.Token,
			GroupID:   invite.GroupID,
			GroupName: invite.Group.Name,
			OwnerName: ownerNames[invite.Group.UserID],
			CreatedAt: invite.CreatedAt,
		})
	}

	c.JSON(http.StatusOK, responses)
}

func (s *Server) listSplitGroupDirectInvites(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	groupID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var group models.SplitGroup
	if err := ownedSplitGroups(database.DB, userID).
		Where("id = ? AND archived = ?", groupID, false).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}
	var owner models.User
	if err := database.DB.First(&owner, userID).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_not_found"})
		return
	}

	var invites []models.SplitGroupDirectInvite
	if err := database.DB.
		Preload("Invite").
		Where("user_id = ? AND group_id = ? AND status = ?", userID, group.ID, "pending").
		Order("created_at desc").
		Find(&invites).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_group_invites"}, "failed_list_split_group_invites", err)
		return
	}

	responses := make([]splitGroupDirectInviteResponse, 0, len(invites))
	if len(invites) > 0 {
		// The app's share button on these rows sends the link it is given here,
		// so it has to be one that will last.
		link, err := shareableSplitGroupInvite(database.DB, userID, group.ID, time.Now())
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_group_invites"}, "failed_list_split_group_invites", err)
			return
		}
		for index := range invites {
			invites[index].Invite = link
		}
	}
	for _, invite := range invites {
		responses = append(responses, splitGroupDirectInviteToResponse(invite, group, owner, s.webBaseURL()))
	}
	c.JSON(http.StatusOK, responses)
}

func (s *Server) revokeSplitGroupDirectInvite(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	groupID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	inviteID, ok := parseUintParam(c, "invite_id")
	if !ok {
		return
	}

	var group models.SplitGroup
	if err := ownedSplitGroups(database.DB, userID).
		Where("id = ? AND archived = ?", groupID, false).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}

	result := database.DB.Model(&models.SplitGroupDirectInvite{}).
		Where("id = ? AND user_id = ? AND group_id = ? AND status = ?", inviteID, userID, group.ID, "pending").
		Update("status", "revoked")
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_revoke_split_group_invite"}, "failed_revoke_split_group_invite", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_invite_not_found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "split group invite revoked"})
}

func (s *Server) listSplitFriends(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	query := database.DB.Where("user_id = ?", userID)
	if !strings.EqualFold(c.Query("status"), "all") {
		query = query.Where("archived = ?", false)
	}

	var friends []models.SplitFriend
	if err := query.Order("name asc, created_at desc").Find(&friends).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_friends"}, "failed_list_split_friends", err)
		return
	}
	for index := range friends {
		friends[index].ShowUPIID()
	}
	c.JSON(http.StatusOK, friends)
}

func (s *Server) updateSplitFriend(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var input splitFriendInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_friend", "fields": fields})
		return
	}

	var friend models.SplitFriend
	if err := ownedSplitFriends(database.DB, userID).Where("id = ?", id).First(&friend).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_friend_not_found"})
		return
	}
	input.apply(&friend)
	if err := database.DB.Save(&friend).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_friend"}, "failed_update_split_friend", err)
		return
	}
	if matchedUser, err := splitFriendUser(database.DB, friend); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_reconcile_split_friend"}, "failed_reconcile_split_friend", err)
		return
	} else if matchedUser != nil {
		if err := reconcileSplitIdentities(database.DB, matchedUser.ID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_reconcile_split_friend"}, "failed_reconcile_split_friend", err)
			return
		}
		_ = database.DB.First(&friend, friend.ID).Error
	}
	friend.ShowUPIID()
	c.JSON(http.StatusOK, friend)
}

// Archiving a friend takes them out of the groups they were in.
//
// It used to set `archived` and stop there, and the `split_group_members` rows
// survived — pointing at a friend `listSplitFriends` will never return again,
// because it filters on that same flag. Every group the person was in went on
// listing a member the app could not resolve to anybody.
//
// That is not a tidiness problem. The expense composer decides who *carries* a
// share from the group's member list and who gets a *row* from the friends
// list, so the two came apart at exactly this point: a split over two visible
// people totalled three people's worth, and the third had nothing on screen to
// edit. It is also how a duplicate gets cleaned up — the whole reason somebody
// archives a friend row is that it turned out to be a second copy of a person
// who is already in the group under another one.
//
// Their bills and participant rows are left alone. `buildSplitBalances` walks
// active friends and never reaches an archived one, so the balance is already
// zero; deleting the history as well would be a different and much larger
// promise than the button makes.
func (s *Server) archiveSplitFriend(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		result := ownedSplitFriends(tx.Model(&models.SplitFriend{}), userID).
			Where("id = ?", id).
			Update("archived", true)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		var groupIDs []uint
		if err := tx.Model(&models.SplitGroupMember{}).
			Where("user_id = ? AND friend_id = ?", userID, id).
			Pluck("group_id", &groupIDs).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND friend_id = ?", userID, id).
			Delete(&models.SplitGroupMember{}).Error; err != nil {
			return err
		}
		// Off the roster means off every member's list of people they can
		// name. The rows their links pointed at stay, carrying the history.
		for _, groupID := range groupIDs {
			if _, err := endRemovedSplitGroupAccess(tx, groupID, []uint{id}); err != nil {
				return err
			}
			if err := syncSplitGroupMemberLinks(tx, groupID); err != nil {
				return err
			}
		}
		// Somebody archived cannot go on being billed an EMI every month.
		return endEMIPayersForArchivedFriend(tx, userID, id)
	})
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_friend_not_found"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_archive_split_friend"}, "failed_archive_split_friend", err)
		return
	}
	// And the other way round: archiving the row for somebody whose EMI the
	// caller was paying back stops that EMI's reminders, and they are told.
	stopEMIPayersForArchivedOwnerRow(database.DB, userID, id)
	c.JSON(http.StatusOK, gin.H{"message": "split friend archived"})
}

func (s *Server) createSplitGroup(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var input splitGroupInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group", "fields": fields})
		return
	}
	if !ensureAttachable(c, userID, "invalid_split_group", "photo_url", optionalValue(input.PhotoURL)) {
		return
	}
	if fields, err := validateSplitGroupFriends(userID, input.FriendIDs); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group", "fields": fields})
		return
	}

	var group models.SplitGroup
	var addedFriendIDs []uint
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		group = models.SplitGroup{
			UserID: userID,
			Name:   strings.TrimSpace(input.Name),
			Kind:   normalizedSplitGroupKind(input.Kind),
		}
		input.applyKindLabel(&group)
		if input.BalanceAlertAmount != nil {
			group.BalanceAlertAmount = *input.BalanceAlertAmount
		}
		if input.PhotoURL != nil {
			group.PhotoURL, _ = splitGroupPhotoURL(*input.PhotoURL)
		}
		if err := tx.Create(&group).Error; err != nil {
			return err
		}
		added, err := createSplitGroupMembers(tx, userID, group.ID, input.FriendIDs)
		addedFriendIDs = added
		return err
	}); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_group"}, "failed_create_split_group", err)
		return
	}
	// Invites are raised after the group is committed: a notification that
	// cannot be rolled back must not be sent for a group that never existed.
	memberInvites := inviteSplitGroupMembersForOwner(userID, group, addedFriendIDs)
	_ = database.DB.Preload("Members.Friend").First(&group, group.ID).Error
	applySplitGroupViewerPermissions(&group, userID)
	_ = decorateSplitGroupForViewer(database.DB, &group, userID)
	group.MemberInvites = memberInvites
	c.JSON(http.StatusCreated, group)
}

// backfillSplitGroupMemberLinks provisions slot translations for shared groups
// the viewer joined before those translations existed.
//
// Membership used to be all a member got, so every group already in flight has
// a roster its members cannot name anybody in. Healing on read means an
// existing group fixes itself the first time it is opened, instead of waiting
// for its owner to happen to edit the roster. Sync is idempotent and must run
// for every active membership: testing only for the presence of *any* link
// leaves a partially migrated group permanently incomplete.
func backfillSplitGroupMemberLinks(db *gorm.DB, userID uint) error {
	var groupIDs []uint
	if err := db.Model(&models.SplitGroupUserMember{}).
		Where("split_group_user_members.user_id = ? AND split_group_user_members.status = ?", userID, "active").
		Pluck("split_group_user_members.group_id", &groupIDs).Error; err != nil {
		return err
	}
	for _, groupID := range groupIDs {
		if err := db.Transaction(func(tx *gorm.DB) error {
			return syncSplitGroupMemberLinks(tx, groupID)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) listSplitGroups(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	if err := backfillSplitGroupMemberLinks(database.DB, userID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}

	sharedGroupIDs, err := activeSharedSplitGroupIDs(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}

	query := database.DB.Preload("Members.Friend")
	if len(sharedGroupIDs) > 0 {
		query = query.Where("user_id = ? OR id IN ?", userID, sharedGroupIDs)
	} else {
		query = query.Where("user_id = ?", userID)
	}
	if !strings.EqualFold(c.Query("status"), "all") {
		query = query.Where("archived = ?", false)
	}

	var groups []models.SplitGroup
	if err := query.Order("name asc, created_at desc").Find(&groups).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}
	applySplitGroupListViewerPermissions(groups, userID)
	if err := markSplitGroupsHoldingEMI(database.DB, groups); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}
	if err := decorateSplitGroupsForViewer(database.DB, groups, userID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}
	groupBalances, err := buildSplitGroupBalances(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_groups"}, "failed_list_split_groups", err)
		return
	}
	for index := range groups {
		group := &groups[index]
		perFriend := groupBalances[group.ID]
		group.ViewerBalances = make([]models.SplitGroupFriendBalance, 0, len(perFriend))
		group.ViewerNetBalance = 0
		for friendID, net := range perFriend {
			group.ViewerBalances = append(group.ViewerBalances, models.SplitGroupFriendBalance{
				FriendID:   friendID,
				NetBalance: net,
			})
			group.ViewerNetBalance += net
		}
		// Map iteration order is random, and a list that reshuffles on every
		// poll makes the rows built from it animate for no reason.
		sort.SliceStable(group.ViewerBalances, func(i, j int) bool {
			return group.ViewerBalances[i].FriendID < group.ViewerBalances[j].FriendID
		})
	}
	c.JSON(http.StatusOK, groups)
}

func (s *Server) updateSplitGroup(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var input splitGroupInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group", "fields": fields})
		return
	}
	if !ensureAttachable(c, userID, "invalid_split_group", "photo_url", optionalValue(input.PhotoURL)) {
		return
	}
	if fields, err := validateSplitGroupFriends(userID, input.FriendIDs); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group", "fields": fields})
		return
	}

	var group models.SplitGroup
	var addedFriendIDs []uint
	var removedUserIDs []uint
	var previousPhoto string
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := ownedSplitGroups(tx, userID).Where("id = ?", id).First(&group).Error; err != nil {
			return err
		}
		previousPhoto = group.PhotoURL
		group.Name = strings.TrimSpace(input.Name)
		group.Kind = normalizedSplitGroupKind(input.Kind)
		input.applyKindLabel(&group)
		if input.BalanceAlertAmount != nil {
			group.BalanceAlertAmount = *input.BalanceAlertAmount
		}
		// Absent means "leave it alone", empty string means "remove it". An
		// older app build sends neither the field nor a photo, and must not
		// wipe one set from a newer build on another device.
		if input.PhotoURL != nil {
			group.PhotoURL, _ = splitGroupPhotoURL(*input.PhotoURL)
		}
		if err := tx.Save(&group).Error; err != nil {
			return err
		}
		var existingFriendIDs []uint
		if err := tx.Model(&models.SplitGroupMember{}).
			Where("user_id = ? AND group_id = ?", userID, group.ID).
			Pluck("friend_id", &existingFriendIDs).Error; err != nil {
			return err
		}
		existing := map[uint]bool{}
		for _, friendID := range existingFriendIDs {
			existing[friendID] = true
		}
		var err error
		if input.RemovedFriendIDs != nil {
			addedFriendIDs, removedUserIDs, err = applySplitGroupRosterRemovals(
				tx, userID, group.ID, existing, input.FriendIDs, *input.RemovedFriendIDs)
		} else {
			addedFriendIDs, err = rewriteSplitGroupRoster(tx, userID, group.ID, existing, input.FriendIDs)
		}
		if err != nil {
			return err
		}
		if err := syncSplitGroupMemberLinks(tx, group.ID); err != nil {
			return err
		}
		// Only an arrival re-divides. Taking somebody off leaves the shares
		// alone; the next arrival divides over the roster as it is then.
		if len(addedFriendIDs) > 0 {
			return resplitGroupSharedBills(tx, group.ID)
		}
		return nil
	}); err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_group"}, "failed_update_split_group", err)
		return
	}
	for _, removedUserID := range removedUserIDs {
		stopEMIPayerForLeavingMember(database.DB, group.ID, removedUserID)
	}
	deleteDroppedFiles([]string{previousPhoto}, group.PhotoURL)
	// A new or lowered limit can already be passed.
	checkSplitGroupBalanceAlerts(database.DB, group.ID)
	memberInvites := inviteSplitGroupMembersForOwner(userID, group, addedFriendIDs)
	_ = database.DB.Preload("Members.Friend").First(&group, group.ID).Error
	applySplitGroupViewerPermissions(&group, userID)
	_ = decorateSplitGroupForViewer(database.DB, &group, userID)
	if single := []models.SplitGroup{group}; markSplitGroupsHoldingEMI(database.DB, single) == nil {
		group.HoldsEMI = single[0].HoldsEMI
	}
	group.MemberInvites = memberInvites
	c.JSON(http.StatusOK, group)
}

// updateSplitGroupDefaultSplit sets the split every new expense in the group
// starts from. Unlike renaming or re-membering a group, this is open to any
// active member: the default describes how the group divides its costs, and the
// people living under it are the ones who know when it changes.
func (s *Server) updateSplitGroupDefaultSplit(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var input splitGroupDefaultSplitInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}

	var group models.SplitGroup
	if err := database.DB.Preload("Members.Friend").
		Where("id = ? AND archived = ?", id, false).
		First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}

	accessible, err := viewerCanAccessSplitGroup(database.DB, group, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_group_default_split"}, "failed_update_split_group_default_split", err)
		return
	}
	if !accessible {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}

	memberFriendIDs := map[string]bool{}
	for _, member := range group.Members {
		memberFriendIDs[strconv.FormatUint(uint64(member.FriendID), 10)] = true
	}

	normalized, fields := normalizeSplitGroupDefaultSplit(input.DefaultSplit, memberFriendIDs)
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_group_default_split", "fields": fields})
		return
	}

	// A map update rather than a struct one: clearing the default writes NULL,
	// and GORM would read a typed nil pointer in a struct as "leave it alone".
	if err := database.DB.Model(&models.SplitGroup{ID: group.ID}).
		Updates(map[string]any{"default_split": normalized}).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_group_default_split"}, "failed_update_split_group_default_split", err)
		return
	}

	// Re-read into a fresh struct: scanning a NULL default split leaves the
	// destination pointer untouched, so reusing `group` would hand back the
	// value that was just cleared.
	var saved models.SplitGroup
	if err := database.DB.Preload("Members.Friend").First(&saved, group.ID).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_group_default_split"}, "failed_update_split_group_default_split", err)
		return
	}
	applySplitGroupViewerPermissions(&saved, userID)
	_ = decorateSplitGroupForViewer(database.DB, &saved, userID)
	c.JSON(http.StatusOK, saved)
}

func viewerCanAccessSplitGroup(db *gorm.DB, group models.SplitGroup, viewerUserID uint) (bool, error) {
	if group.UserID == viewerUserID {
		return true, nil
	}
	var count int64
	err := db.Model(&models.SplitGroupUserMember{}).
		Where("group_id = ? AND user_id = ? AND status = ?", group.ID, viewerUserID, "active").
		Count(&count).Error
	return count > 0, err
}

var splitGroupDefaultSplitTabs = map[string]bool{"equally": true, "percentages": true, "shares": true}

// normalizeSplitGroupDefaultSplit validates a default split against the group's
// actual roster and returns the value to store, or the fields that were wrong.
//
// The weights are checked here rather than at expense time on purpose: a
// default whose percentages do not reach 100 would otherwise sit in settings
// looking saved and fail on every expense that tried to use it.
func normalizeSplitGroupDefaultSplit(
	body *splitGroupDefaultSplitBody,
	memberFriendIDs map[string]bool,
) (*models.SplitGroupDefaultSplit, map[string]string) {
	if body == nil {
		return nil, nil
	}

	fields := map[string]string{}
	validSlot := func(slot string) bool {
		return slot == models.SplitGroupDefaultSplitOwnerSlot || memberFriendIDs[slot]
	}

	payer := strings.TrimSpace(body.Payer)
	if payer == "" {
		payer = models.SplitGroupDefaultSplitOwnerSlot
	}
	if !validSlot(payer) {
		fields["payer"] = "must be the group owner or a group member"
	}

	tab := strings.ToLower(strings.TrimSpace(body.Tab))
	if tab == "" {
		tab = "equally"
	}
	if !splitGroupDefaultSplitTabs[tab] {
		fields["tab"] = "must be one of equally, percentages, shares"
	}

	if len(body.Participants) == 0 {
		fields["participants"] = "must include at least one person"
	}

	seen := map[string]bool{}
	participants := make([]models.SplitGroupDefaultSplitShare, 0, len(body.Participants))
	weightTotal := 0.0
	for index, participant := range body.Participants {
		slot := strings.TrimSpace(participant.Slot)
		if !validSlot(slot) {
			fields[fmt.Sprintf("participants[%d].slot", index)] = "must be the group owner or a group member"
			continue
		}
		if seen[slot] {
			fields[fmt.Sprintf("participants[%d].slot", index)] = "duplicate participant"
			continue
		}
		seen[slot] = true

		weight := strings.TrimSpace(participant.Weight)
		if tab == "equally" {
			// An equal split carries no weights; storing them would leave stale
			// numbers to reappear when someone switches tabs later.
			participants = append(participants, models.SplitGroupDefaultSplitShare{Slot: slot})
			continue
		}
		parsed, err := strconv.ParseFloat(weight, 64)
		if err != nil || parsed <= 0 {
			fields[fmt.Sprintf("participants[%d].weight", index)] = "must be a positive number"
			continue
		}
		weightTotal += parsed
		participants = append(participants, models.SplitGroupDefaultSplitShare{Slot: slot, Weight: weight})
	}

	if tab == "percentages" && len(fields) == 0 && math.Abs(weightTotal-100) > 0.009 {
		fields["participants"] = "percentages must add up to 100"
	}

	if len(fields) > 0 {
		return nil, fields
	}
	return &models.SplitGroupDefaultSplit{
		Payer:        payer,
		FullAmount:   body.FullAmount,
		Tab:          tab,
		Participants: participants,
	}, nil
}

func inviteSplitGroupMembersForOwner(
	ownerID uint,
	group models.SplitGroup,
	addedFriendIDs []uint,
) []models.SplitGroupMemberInvite {
	if len(addedFriendIDs) == 0 {
		return nil
	}
	var owner models.User
	if err := database.DB.First(&owner, ownerID).Error; err != nil {
		return nil
	}
	return inviteSplitGroupMembers(database.DB, owner, group, addedFriendIDs)
}

// Deleting a group retires what it was keeping track of.
//
// Archiving the row alone was the whole of this handler, and it left every bill
// the group had raised sitting in `split_participants` — where
// `buildSplitBalances` sums them without ever looking at which group they came
// from. So a group the app showed as gone, on a screen that also said "settled
// up", kept contributing to the overall figure above it. The two statements
// were contradicting each other on the same screen.
//
// The bills go. What happens to the *transactions* behind them is the user's
// call, and it is a genuine choice rather than an implementation detail: a
// split bill and a Finnri entry are two different records of the same evening.
// The bill says who owes whom; the entry says money left the account, which it
// did, and which deleting a group does not undo. So the entries are kept unless
// the user says otherwise — see `entries=delete`.
func (s *Server) archiveSplitGroup(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	deleteEntries, ok := splitGroupEntryDisposition(c)
	if !ok {
		return
	}

	var removedEntries int64
	var droppedFiles []string
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		result := ownedSplitGroups(tx.Model(&models.SplitGroup{}), userID).
			Where("id = ?", id).
			Update("archived", true)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}

		// A group that holds a friend's EMI: its bills go below, so the dues
		// that point at them go here, first, and the payer ends.
		if err := endEMIPayersForArchivedGroup(tx, id); err != nil {
			return err
		}

		// Settlements first, and unconditionally: they are not attached to a
		// bill, so an early return on "this group had no bills" would leave
		// them behind. A settlement closes debts from this group's expenses,
		// and once those are gone it is applying its amount against nothing —
		// which is how a deleted group used to leave a permanent balance on a
		// screen with nothing on it.
		// Unscoped: gone with the group, including any taken back.
		if err := tx.Unscoped().Where("user_id = ? AND group_id = ?", userID, id).
			Delete(&models.SplitSettlement{}).Error; err != nil {
			return err
		}

		var bills []models.SplitBill
		if err := tx.Where("user_id = ? AND group_id = ?", userID, id).Find(&bills).Error; err != nil {
			return err
		}
		if len(bills) == 0 {
			return nil
		}

		billIDs := make([]uint, 0, len(bills))
		entryIDs := make([]uint, 0, len(bills))
		for _, bill := range bills {
			billIDs = append(billIDs, bill.ID)
			droppedFiles = append(droppedFiles, bill.Attachment)
			if bill.EntryID != nil {
				entryIDs = append(entryIDs, *bill.EntryID)
			}
		}
		// Read while the rows are still there.
		if deleteEntries {
			droppedFiles = append(droppedFiles, entryFiles(tx, userID, entryIDs...)...)
		}

		// Participants first: they are what the balances are summed from, and
		// the bill row is only the thing that groups them.
		if err := tx.Where("user_id = ? AND bill_id IN ?", userID, billIDs).
			Delete(&models.SplitParticipant{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND id IN ?", userID, billIDs).
			Delete(&models.SplitBill{}).Error; err != nil {
			return err
		}

		if !deleteEntries || len(entryIDs) == 0 {
			return nil
		}
		// Scoped by user_id as well as by id: the ids came from this user's own
		// bills, and the second predicate is what makes that a guarantee rather
		// than an inference.
		entriesResult := tx.Where("user_id = ? AND id IN ?", userID, entryIDs).Delete(&models.Entry{})
		if entriesResult.Error != nil {
			return entriesResult.Error
		}
		removedEntries = entriesResult.RowsAffected
		return nil
	})
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_archive_split_group"}, "failed_archive_split_group", err)
		return
	}
	deleteLocalUploadFiles(droppedFiles)

	c.JSON(http.StatusOK, gin.H{
		"message": "split group archived",
		// Reported rather than assumed, so the app can say what it actually did
		// instead of what it asked for.
		"deleted_entries": removedEntries,
	})
}

// splitGroupEntryDisposition reads the one choice the delete carries.
//
// `keep` is the default and the absent value, so an older app build — which
// sends no parameter at all — gets the behaviour that destroys nothing.
func splitGroupEntryDisposition(c *gin.Context) (deleteEntries bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(c.Query("entries"))) {
	case "", "keep":
		return false, true
	case "delete":
		return true, true
	}
	c.JSON(http.StatusUnprocessableEntity, gin.H{
		"error":  "invalid_entry_disposition",
		"fields": gin.H{"entries": "must be keep or delete"},
	})
	return false, false
}

func (s *Server) leaveSplitGroup(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var group models.SplitGroup
	if err := database.DB.Where("id = ? AND archived = ?", id, false).First(&group).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_not_found"})
		return
	}
	if group.UserID == userID {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "split_group_owner_cannot_leave"})
		return
	}

	result := database.DB.Model(&models.SplitGroupUserMember{}).
		Where("group_id = ? AND user_id = ? AND status = ?", id, userID, "active").
		Update("status", "removed")
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_leave_split_group"}, "failed_leave_split_group", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_group_membership_not_found"})
		return
	}
	// The slot translations go with the membership. The friend rows they point
	// at stay: they carry whatever was already split in this group, and that
	// history outlives leaving it.
	if err := database.DB.Where("group_id = ? AND user_id = ?", id, userID).
		Delete(&models.SplitGroupMemberLink{}).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_leave_split_group"}, "failed_leave_split_group", err)
		return
	}
	// Leaving the group of an EMI they were paying back stops its reminders,
	// and the owner is told.
	stopEMIPayerForLeavingMember(database.DB, id, userID)
	c.JSON(http.StatusOK, gin.H{"message": "split group left"})
}

func (s *Server) createSplitBill(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var input splitBillInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": fields})
		return
	}
	key, ok := moneyWriteKey(c, "invalid_split_bill")
	if !ok {
		return
	}
	// Validation can rewrite participant IDs, but a retry's digest is based
	// on what the client sent.
	request := input
	request.Participants = append([]splitParticipantInput(nil), input.Participants...)
	if !ensureAttachable(c, userID, "invalid_split_bill", "attachment", optionalValue(input.Attachment)) {
		return
	}
	if input.EntryID != nil {
		if ok, err := userOwnsEntry(userID, *input.EntryID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "entry_lookup_failed"}, "entry_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": gin.H{"entry_id": "must belong to the current user"}})
			return
		}
	}
	if err := resolveMergedSplitBillParticipants(userID, input.GroupID, input.Participants); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if fields, err := validateSplitBillParticipantFriends(userID, input.GroupID, input.Participants); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": fields})
		return
	}
	if input.GroupID != nil {
		if ok, err := userCanAccessActiveSplitGroup(userID, *input.GroupID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_group_lookup_failed"}, "split_group_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": gin.H{"group_id": "must be a group you can access"}})
			return
		}
	}
	// A plan's group holds that EMI and nothing else.
	if refuseBillInEMIGroup(c, input.GroupID) {
		return
	}

	const operation = "split_bill"
	var bill models.SplitBill
	replayed := false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		previousID, err := claimMoneyWrite(tx, userID, operation, key, request)
		if err != nil {
			return err
		}
		if previousID != 0 {
			replayed = true
			err := tx.Preload("Group").Preload("Participants.Friend").
				Where("id = ? AND user_id = ?", previousID, userID).First(&bill).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errMoneyKeyDeleted
			}
			return err
		}
		bill = input.toModel(userID)
		if err := tx.Create(&bill).Error; err != nil {
			return err
		}
		participants := make([]models.SplitParticipant, 0, len(input.Participants))
		for _, participant := range input.Participants {
			participants = append(participants, participant.toModel(userID, bill.ID))
		}
		if err := tx.Create(&participants).Error; err != nil {
			return err
		}
		if err := tx.Preload("Group").Preload("Participants.Friend").First(&bill, bill.ID).Error; err != nil {
			return err
		}
		return recordMoneyWriteResult(tx, userID, operation, key, bill.ID)
	}); err != nil {
		if respondMoneyKeyError(c, err) {
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_bill"}, "failed_create_split_bill", err)
		return
	}
	if !replayed {
		checkSplitGroupBalanceAlerts(database.DB, derefUint(bill.GroupID))
	}

	applySplitBillViewerPermissions(&bill, userID)
	decorateSplitBillForViewer(database.DB, &bill, userID)
	c.JSON(moneyWriteStatus(c, replayed), bill)
}

func (s *Server) listSplitBills(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	accessibleGroupIDs, err := accessibleActiveSplitGroupIDs(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_bills"}, "failed_list_split_bills", err)
		return
	}

	query := database.DB.Preload("Group").Preload("Participants.Friend")
	if len(accessibleGroupIDs) > 0 {
		query = query.Where("(user_id = ? AND group_id IS NULL) OR group_id IN ?", userID, accessibleGroupIDs)
	} else {
		query = query.Where("user_id = ? AND group_id IS NULL", userID)
	}

	var bills []models.SplitBill
	if err := query.
		Order("date desc, created_at desc").
		Find(&bills).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_bills"}, "failed_list_split_bills", err)
		return
	}
	// And the one-on-one expenses the other side wrote about this user.
	foreignDirect, err := loadDirectForeignBills(userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_bills"}, "failed_list_split_bills", err)
		return
	}
	if len(foreignDirect) > 0 {
		bills = append(bills, foreignDirect...)
		sort.SliceStable(bills, func(i, j int) bool {
			if bills[i].Date != bills[j].Date {
				return bills[i].Date > bills[j].Date
			}
			return bills[i].CreatedAt.After(bills[j].CreatedAt)
		})
	}
	applySplitBillListViewerPermissions(bills, userID)
	if err := decorateSplitBillsForViewer(database.DB, bills, userID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_bills"}, "failed_list_split_bills", err)
		return
	}
	for index := range bills {
		if bills[index].GroupID == nil && bills[index].UserID != userID {
			hideForeignDirectBillContacts(bills[index].Participants)
		}
	}
	c.JSON(http.StatusOK, bills)
}

func (s *Server) getSplitBillByEntry(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	entryID, ok := parseUintParam(c, "entry_id")
	if !ok {
		return
	}

	var bill models.SplitBill
	err := database.DB.
		Preload("Group").
		Preload("Participants.Friend").
		Where("user_id = ? AND entry_id = ?", userID, entryID).
		First(&bill).Error
	if err == gorm.ErrRecordNotFound {
		c.JSON(http.StatusOK, nil)
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_get_split_bill"}, "failed_get_split_bill", err)
		return
	}

	applySplitBillViewerPermissions(&bill, userID)
	decorateSplitBillForViewer(database.DB, &bill, userID)
	c.JSON(http.StatusOK, bill)
}

func (s *Server) updateSplitBill(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var input splitBillInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": fields})
		return
	}
	if !ensureAttachable(c, userID, "invalid_split_bill", "attachment", optionalValue(input.Attachment)) {
		return
	}
	if input.EntryID != nil {
		if ok, err := userOwnsEntry(userID, *input.EntryID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "entry_lookup_failed"}, "entry_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": gin.H{"entry_id": "must belong to the current user"}})
			return
		}
	}
	if err := resolveMergedSplitBillParticipants(userID, input.GroupID, input.Participants); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if fields, err := validateSplitBillParticipantFriends(userID, input.GroupID, input.Participants); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": fields})
		return
	}
	if input.GroupID != nil {
		if ok, err := userCanAccessActiveSplitGroup(userID, *input.GroupID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_group_lookup_failed"}, "split_group_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": gin.H{"group_id": "must be a group you can access"}})
			return
		}
	}

	var bill models.SplitBill
	var previousGroupID uint
	var previousFiles []string
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ? AND id = ?", userID, id).First(&bill).Error; err != nil {
			return err
		}
		// One month of a friend's EMI is changed from the plan, not here.
		if isDue, err := splitBillIsEMIDue(tx, bill.ID); err != nil {
			return err
		} else if isDue {
			return errSplitBillIsEMIDue
		}
		previousGroupID = derefUint(bill.GroupID)
		// Nor is an ordinary bill moved into a plan's group.
		if input.GroupID != nil && *input.GroupID != previousGroupID {
			if holds, err := splitGroupHoldsEMI(tx, *input.GroupID); err != nil {
				return err
			} else if holds {
				return errSplitGroupHoldsEMI
			}
		}
		previousFiles = []string{bill.Attachment}
		// Omission from an older split client must not detach its transaction.
		if input.EntryID != nil {
			bill.EntryID = input.EntryID
		}
		bill.GroupID = input.GroupID
		bill.Title = strings.TrimSpace(input.Title)
		bill.TotalAmount = input.TotalAmount
		bill.Currency = normalizedSplitCurrency(input.Currency)
		bill.Date = input.Date
		bill.Notes = strings.TrimSpace(input.Notes)
		input.applyDetails(&bill)
		if bill.EntryID != nil {
			var entry models.Entry
			if err := tx.Where("user_id = ? AND id = ?", userID, *bill.EntryID).First(&entry).Error; err != nil {
				return err
			}
			previousFiles = append(previousFiles, entry.Attachment)
			entry.Title, entry.Amount, entry.Currency, entry.Date, entry.Notes = bill.Title, bill.TotalAmount, bill.Currency, bill.Date, bill.Notes
			if input.Mode != nil {
				entry.Mode = bill.Mode
			}
			if input.Category != nil {
				entry.Category = bill.Category
			}
			if input.Merchant != nil {
				entry.Merchant = bill.Merchant
			}
			if input.Tag != nil {
				entry.Tag = bill.Tag
			}
			if input.Time != nil {
				entry.Time = bill.Time
			}
			if input.Attachment != nil {
				entry.Attachment = bill.Attachment
			}
			// Refund tracking needs the full transaction editor to change safely.
			if len(validateRefundableFields(entry.Type, entry.Tag, entry.Amount, entry.RefundableAmount, entry.RefundExpectedOn, entry.RefundReminderAt, entry.RefundStatus)) > 0 {
				return errSplitLinkedRefund
			}
			if err := tx.Save(&entry).Error; err != nil {
				return err
			}
			copyEntryDetailsToSplitBill(&bill, entry)
		}
		// Shares named by hand replace "split with everyone who joins".
		bill.SplitWithGroup = false
		if err := tx.Save(&bill).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND bill_id = ?", userID, bill.ID).Delete(&models.SplitParticipant{}).Error; err != nil {
			return err
		}
		participants := make([]models.SplitParticipant, 0, len(input.Participants))
		for _, participant := range input.Participants {
			participants = append(participants, participant.toModel(userID, bill.ID))
		}
		if err := tx.Create(&participants).Error; err != nil {
			return err
		}
		return tx.Preload("Group").Preload("Participants.Friend").First(&bill, bill.ID).Error
	}); err != nil {
		if err == errSplitLinkedRefund {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_bill", "fields": gin.H{"total_amount": "update refund details in the linked transaction first"}})
			return
		}
		if err == errSplitBillIsEMIDue {
			respondSplitBillIsEMIDue(c)
			return
		}
		if err == errSplitGroupHoldsEMI {
			respondSplitGroupHoldsEMI(c)
			return
		}
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_bill_not_found"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_bill"}, "failed_update_split_bill", err)
		return
	}
	deleteDroppedFiles(previousFiles, bill.Attachment)
	// Both sides of a bill moved between groups.
	checkSplitGroupBalanceAlerts(database.DB, previousGroupID, derefUint(bill.GroupID))

	applySplitBillViewerPermissions(&bill, userID)
	decorateSplitBillForViewer(database.DB, &bill, userID)
	c.JSON(http.StatusOK, bill)
}

// errSplitBillIsEMIDue stops the ordinary bill editor changing one month of a
// friend's EMI. That bill exists because a card instalment was billed; its
// amount, its date and whether it exists at all follow the plan.
var errSplitBillIsEMIDue = errors.New("split_bill_is_emi_due")

func respondSplitBillIsEMIDue(c *gin.Context) {
	c.JSON(http.StatusConflict, gin.H{
		"error":   errSplitBillIsEMIDue.Error(),
		"message": "This is one month of an EMI. Change it from the EMI plan.",
	})
}

func (s *Server) deleteSplitBill(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var deletedGroupID uint
	var receipt string
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		// Read into the model: plucking group_id alone failed on a bill outside
		// any group, whose group_id is NULL.
		var found []models.SplitBill
		if err := tx.Select("group_id", "attachment").Where("user_id = ? AND id = ?", userID, id).
			Find(&found).Error; err != nil {
			return err
		}
		if len(found) > 0 {
			deletedGroupID, receipt = derefUint(found[0].GroupID), found[0].Attachment
			// A due and its bill are written and removed together, from the
			// plan. Deleting the bill alone would leave the due behind.
			if isDue, err := splitBillIsEMIDue(tx, id); err != nil {
				return err
			} else if isDue {
				return errSplitBillIsEMIDue
			}
		}
		if err := tx.Where("user_id = ? AND bill_id = ?", userID, id).Delete(&models.SplitParticipant{}).Error; err != nil {
			return err
		}
		result := tx.Where("user_id = ? AND id = ?", userID, id).Delete(&models.SplitBill{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	}); err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_bill_not_found"})
			return
		}
		if err == errSplitBillIsEMIDue {
			respondSplitBillIsEMIDue(c)
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_split_bill"}, "failed_delete_split_bill", err)
		return
	}
	deleteLocalUploadFiles([]string{receipt})
	checkSplitGroupBalanceAlerts(database.DB, deletedGroupID)

	c.JSON(http.StatusOK, gin.H{"message": "split bill deleted"})
}

func (s *Server) createSplitSettlement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var input splitSettlementInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_settlement", "fields": fields})
		return
	}
	key, ok := moneyWriteKey(c, "invalid_split_settlement")
	if !ok {
		return
	}
	// Checked before the friend, because whether the caller can reach the group
	// decides which rule the friend is judged by.
	if input.GroupID != nil {
		if ok, err := userCanAccessActiveSplitGroup(userID, *input.GroupID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_group_lookup_failed"}, "split_group_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "invalid_split_settlement",
				"fields": gin.H{"group_id": "must be a group you can access"},
			})
			return
		}
	}

	// Same two repairs the bill path makes: an owner-namespace id from an older
	// build becomes the caller's own row for the same person, and a row merged
	// away since the screen was opened becomes the row that absorbed it.
	rewrite, err := splitGroupLocalFriendRewrite(userID, input.GroupID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if local, ok := rewrite[input.FriendID]; ok {
		input.FriendID = local
	}
	resolvedFriendID, err := resolveMergedSplitFriendID(database.DB, userID, input.FriendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	input.FriendID = resolvedFriendID

	// Inside a group a settlement follows the rule its expenses follow — the
	// roster, read in the caller's own frame. Ownership alone would let a
	// member close a group balance against a friend who has nothing to do with
	// it. Outside a group there is no roster, so ownership is all there is.
	if input.GroupID != nil {
		allowed, err := splitGroupBillableFriendIDs(*input.GroupID, userID)
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
			return
		}
		if !allowed[input.FriendID] {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "invalid_split_settlement",
				"fields": gin.H{"friend_id": "must belong to this group"},
			})
			return
		}
	} else if ok, err := userOwnsActiveSplitFriend(userID, input.FriendID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	} else if !ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_split_settlement", "fields": gin.H{"friend_id": "must belong to the current user"}})
		return
	}

	settlement := input.toModel(userID)
	if key != "" {
		settlement.IdempotencyKey = &key
	}
	// Who, if anybody, has to agree this payment happened. A settlement moves
	// somebody else's ledger as well as the caller's, and until this lookup
	// existed that person was neither asked nor told.
	counterpartyID, err := splitSettlementCounterparty(database.DB, userID, input.FriendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	settlement.CounterpartyUserID = counterpartyID
	settlement.Status = settlementStatusAtCreation(counterpartyID, settlement.Direction)

	// Both people can write down the same money, and since one-on-one
	// payments count on both sides that counts it twice. Never dropped
	// silently — two ₹500 payments an hour apart are both real — so the app
	// asks first and the person decides. Nothing is saved and no key is
	// spent: the same Idempotency-Key can carry the answer. A retry of a send
	// that already saved skips the question and replays below.
	if input.DuplicateCheck && input.GroupID == nil && counterpartyID != nil {
		alreadySaved := false
		if key != "" {
			_, found, err := findSplitSettlementByKey(database.DB, userID, key)
			if err != nil {
				fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_settlement"}, "failed_create_split_settlement", err)
				return
			}
			alreadySaved = found
		}
		if !alreadySaved {
			match, err := findDuplicateSettlement(database.DB, userID, *counterpartyID, settlement, time.Now())
			if err != nil {
				fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_settlement"}, "failed_create_split_settlement", err)
				return
			}
			if match != nil {
				c.JSON(http.StatusConflict, gin.H{"error": "possible_duplicate_settlement", "match": match})
				return
			}
		}
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&settlement).Error; err != nil {
			return err
		}
		// Shares paid against stop following the group's roster.
		return freezeSharedSplitsForSettlement(tx, settlement)
	}); err != nil {
		if key != "" {
			prior, found, lookupErr := findSplitSettlementByKey(database.DB, userID, key)
			if lookupErr == nil && found {
				if prior.DeletedAt.Valid {
					// Its author has since taken that payment back.
					respondMoneyKeyError(c, errMoneyKeyDeleted)
					return
				}
				if !matchesSplitSettlement(prior, settlement) {
					respondMoneyKeyError(c, errMoneyKeyReused)
					return
				}
				_ = database.DB.Preload("Friend").First(&prior, prior.ID).Error
				c.JSON(moneyWriteStatus(c, true), prior)
				return
			}
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_settlement"}, "failed_create_split_settlement", err)
		return
	}
	_ = database.DB.Preload("Friend").First(&settlement, settlement.ID).Error
	if settlement.CounterpartyUserID != nil {
		var recorder models.User
		if err := database.DB.First(&recorder, userID).Error; err == nil {
			notifySettlementRecorded(database.DB, settlement, recorder)
		}
	}
	checkSplitGroupBalanceAlerts(database.DB, derefUint(settlement.GroupID))
	// Settling up in an EMI's group pays its months, whichever screen it came
	// from: a month that is now covered stops reminding.
	syncEMIPayerResolutions(database.DB, derefUint(settlement.GroupID), time.Now())
	// A payment recorded, answered or removed: the friendly reminders on both
	// sides catch up now rather than at the next tick (SPL-AUTOREMIND).
	refreshSplitRemindersForFriendRow(database.DB, settlement.FriendID)
	c.JSON(http.StatusCreated, settlement)
}

func matchesSplitSettlement(existing, request models.SplitSettlement) bool {
	return existing.FriendID == request.FriendID &&
		derefUint(existing.GroupID) == derefUint(request.GroupID) &&
		existing.Amount == request.Amount && existing.Direction == request.Direction &&
		existing.Date == request.Date && existing.Notes == request.Notes &&
		existing.PaymentMode == request.PaymentMode
}

func (s *Server) listSplitSettlements(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var settlements []models.SplitSettlement
	if err := activeLedgerSettlements(database.DB, userID).Preload("Friend").
		Order("split_settlements.date desc, split_settlements.created_at desc").
		Find(&settlements).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_settlements"}, "failed_list_split_settlements", err)
		return
	}
	c.JSON(http.StatusOK, settlements)
}

func (s *Server) listSplitActivity(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	page, pageSize := parseBillingPagination(c.Query("page"), c.Query("page_size"))
	// Optional narrowing, applied before paging so a filtered page is a full
	// one. A friend's page asks for type=settlement&friend_id=N: every payment
	// between the viewer and that one person, whichever of them recorded it and
	// whether or not the other side agreed.
	typeFilter := strings.TrimSpace(c.Query("type"))
	var friendFilter uint
	if raw := strings.TrimSpace(c.Query("friend_id")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || parsed == 0 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "invalid_filters",
				"fields": gin.H{"friend_id": "must be a positive integer"},
			})
			return
		}
		friendFilter = uint(parsed)
	}

	// Activity is a history of the ledger the user still has, not of everything
	// that ever happened to it. A deleted group kept narrating itself here —
	// "Ma Beta created", the expenses inside it, the settlements that closed
	// them — for a group no other screen would open.
	// Scoped like the bills list rather than to the viewer's own rows. A shared
	// group's feed used to narrate only half of itself: the expenses the viewer
	// had entered, and none of what anybody else in the group had — while the
	// very same expenses were listed on the group's own screen.
	accessibleGroupIDs, err := accessibleActiveSplitGroupIDs(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	frames, err := loadSplitGroupFrames(database.DB, accessibleGroupIDs)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}

	// Bare rows: the feed is sorted and paged on a bill's date, title and
	// author alone. Its participants and group are loaded below for the page
	// being returned, not for every bill the user has ever split — which is
	// what every page used to pay for, and the app now reads the feed a page
	// at a time all the way to the end.
	var bills []models.SplitBill
	billQuery := database.DB.Model(&models.SplitBill{})
	if len(accessibleGroupIDs) > 0 {
		billQuery = billQuery.Where(
			"(split_bills.user_id = ? AND split_bills.group_id IS NULL) OR split_bills.group_id IN ?",
			userID, accessibleGroupIDs)
	} else {
		billQuery = billQuery.Where("split_bills.user_id = ? AND split_bills.group_id IS NULL", userID)
	}
	if err := billQuery.Find(&bills).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	// One-on-one expenses the other side wrote about the viewer.
	directBillIDs, directBillAuthors, hiddenGroupBills, err := directForeignBillIDs(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	if len(directBillIDs) > 0 {
		var directBills []models.SplitBill
		if err := database.DB.Where("id IN ?", directBillIDs).Find(&directBills).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
			return
		}
		for index := range directBills {
			// From a group the viewer cannot open: one-on-one from their side.
			if hiddenGroupBills[directBills[index].ID] {
				directBills[index].GroupID = nil
			}
		}
		bills = append(bills, directBills...)
	}
	// Scoped to the ledger that still exists, but *not* filtered by status: a
	// settlement somebody denied is the one row the person who recorded it most
	// needs to find again, and dropping it would leave a balance that sprang
	// back with nothing anywhere to explain why.
	var settlements []models.SplitSettlement
	if err := splitSettlementHistory(database.DB, userID).Preload("Friend").
		Find(&settlements).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	// Payments the other side recorded. Restated below, because a settlement's
	// direction and title are written from its author's point of view.
	var foreignSettlements []models.SplitSettlement
	if len(accessibleGroupIDs) > 0 {
		if err := database.DB.
			Where("group_id IN ? AND user_id <> ?", accessibleGroupIDs, userID).
			Find(&foreignSettlements).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
			return
		}
	}
	// And the ones outside any group that name the viewer, denied included:
	// they are the viewer's history as much as their author's.
	directSettlements, directCounterparts, err := directForeignSettlements(database.DB, userID, true)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	foreignSettlements = append(foreignSettlements, directSettlements...)
	var groups []models.SplitGroup
	if err := database.DB.Preload("Members.Friend").
		Where("user_id = ? AND archived = ?", userID, false).
		Find(&groups).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	// Groups the viewer joined rather than made. Dated from when they joined,
	// which is the moment it entered *their* history — the group's own creation
	// date belongs to somebody else's.
	var sharedMemberships []models.SplitGroupUserMember
	if err := database.DB.Preload("Group").Preload("Group.Members").
		Where("user_id = ? AND status = ?", userID, "active").
		Find(&sharedMemberships).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	var friends []models.SplitFriend
	if err := database.DB.
		Where("user_id = ? AND archived = ?", userID, false).
		Find(&friends).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}

	items := make([]splitActivityItem, 0, len(bills)+len(settlements)+len(groups)+len(friends))
	for _, group := range groups {
		groupCopy := group
		items = append(items, splitActivityItem{
			ID:               fmt.Sprintf("group-%d", group.ID),
			Type:             "group_created",
			RecordID:         group.ID,
			Title:            fmt.Sprintf("%s created", group.Name),
			Date:             group.CreatedAt.Format("2006-01-02"),
			GroupID:          &group.ID,
			Group:            &groupCopy,
			ParticipantCount: len(group.Members),
			CreatedAt:        group.CreatedAt,
			ActivityAt:       group.CreatedAt,
		})
	}
	for _, friend := range friends {
		friendID := friend.ID
		friendCopy := friend
		items = append(items, splitActivityItem{
			ID:         fmt.Sprintf("friend-%d", friend.ID),
			Type:       "friend_created",
			RecordID:   friend.ID,
			Title:      fmt.Sprintf("%s added", fallbackSplitFriendName(friend)),
			Date:       friend.CreatedAt.Format("2006-01-02"),
			FriendID:   &friendID,
			Friend:     &friendCopy,
			CreatedAt:  friend.CreatedAt,
			ActivityAt: friend.CreatedAt,
		})
	}
	friendsByID := map[uint]models.SplitFriend{}
	for _, friend := range friends {
		friendsByID[friend.ID] = friend
	}
	groupNames := map[uint]string{}
	for _, group := range groups {
		groupNames[group.ID] = group.Name
	}
	for _, membership := range sharedMemberships {
		if membership.Group.ID != 0 {
			groupNames[membership.Group.ID] = membership.Group.Name
		}
	}
	groupNameOf := func(groupID *uint) string {
		if groupID == nil {
			return ""
		}
		return groupNames[*groupID]
	}
	// How the viewer knows whoever wrote a line in a shared group. Their account
	// name would be a name the viewer has never seen; the friend row they keep
	// for that person is the one every other screen shows.
	actorName := func(groupID *uint, authorID uint) string {
		if authorID == userID {
			return ""
		}
		if groupID == nil {
			// A one-on-one expense the other side wrote.
			if author, ok := directBillAuthors[authorID]; ok {
				return fallbackSplitFriendName(author)
			}
			return ""
		}
		frame, ok := frames[*groupID]
		if !ok {
			return ""
		}
		authorSlot, ok := frame.slotOfUser[authorID]
		if !ok {
			return ""
		}
		friend, ok := friendsByID[frame.friendFor(authorSlot, userID)]
		if !ok {
			return ""
		}
		return fallbackSplitFriendName(friend)
	}

	for _, bill := range bills {
		amount := bill.TotalAmount
		item := splitActivityItem{
			ID:        fmt.Sprintf("bill-%d", bill.ID),
			Type:      "bill",
			RecordID:  bill.ID,
			Title:     bill.Title,
			Date:      bill.Date,
			Amount:    &amount,
			GroupID:   bill.GroupID,
			Notes:     bill.Notes,
			ActorName: actorName(bill.GroupID, bill.UserID),
			CreatedAt: bill.CreatedAt,
			// An edit is news too: the feed is the only place a changed
			// amount in a shared group shows up for the others.
			ActivityAt: latestTime(bill.CreatedAt, &bill.UpdatedAt),
		}
		items = append(items, item)
	}

	for _, settlement := range foreignSettlements {
		var counterpartID uint
		if settlement.GroupID == nil {
			// A direct payment, already matched to the viewer's row for its author.
			direct, ok := directCounterparts[settlement.UserID]
			if !ok {
				continue
			}
			counterpartID = direct.ID
		} else {
			frame, ok := frames[*settlement.GroupID]
			if !ok {
				continue
			}
			restated, aboutViewer := restateForeignSplitRow(frame, userID, settlement.UserID, settlement.FriendID)
			if !aboutViewer {
				continue
			}
			counterpartID = restated
		}
		direction := flipSettlementDirection(settlement.Direction)
		if direction == "" {
			continue
		}
		counterpart, ok := friendsByID[counterpartID]
		if !ok {
			continue
		}
		amount := settlement.Amount
		title := "Settlement"
		if direction == settlementDirectionFriendPaidUser {
			title = fmt.Sprintf("%s paid you", fallbackSplitFriendName(counterpart))
		} else if direction == settlementDirectionUserPaidFriend {
			title = fmt.Sprintf("You paid %s", fallbackSplitFriendName(counterpart))
		}
		if settlement.EMIOffsetID != nil {
			title = fmt.Sprintf("EMI adjusted with %s", fallbackSplitFriendName(counterpart))
		}
		friendID := counterpart.ID
		friendCopy := counterpart
		// Whoever recorded it is the counterpart. Left empty, the friend's
		// Settlements screen reads the row as the viewer's own ("Recorded by
		// you") about a payment the other side wrote.
		actor := actorName(settlement.GroupID, settlement.UserID)
		if settlement.GroupID == nil {
			actor = fallbackSplitFriendName(counterpart)
		}
		items = append(items, splitActivityItem{
			ID:          fmt.Sprintf("settlement-%d", settlement.ID),
			Type:        "settlement",
			RecordID:    settlement.ID,
			Title:       title,
			Date:        settlement.Date,
			Amount:      &amount,
			GroupID:     settlement.GroupID,
			FriendID:    &friendID,
			Friend:      &friendCopy,
			Direction:   direction,
			Notes:       settlement.Notes,
			ActorName:   actor,
			Status:      settlementStatusOrDefault(settlement.Status),
			PaymentMode: settlement.PaymentMode,
			GroupName:   groupNameOf(settlement.GroupID),
			RespondedAt: settlement.RespondedAt,
			EMIOffsetID: settlement.EMIOffsetID,
			CreatedAt:   settlement.CreatedAt,
			ActivityAt:  latestTime(settlement.CreatedAt, settlement.RespondedAt),
		})
	}

	for _, membership := range sharedMemberships {
		group := membership.Group
		if group.ID == 0 || group.Archived || group.UserID == userID {
			continue
		}
		groupID := group.ID
		groupCopy := group
		items = append(items, splitActivityItem{
			ID:       fmt.Sprintf("group-joined-%d", group.ID),
			Type:     "group_created",
			RecordID: group.ID,
			Title:    fmt.Sprintf("Joined %s", group.Name),
			Date:     membership.CreatedAt.Format("2006-01-02"),
			GroupID:  &groupID,
			Group:    &groupCopy,
			// The roster count is what the card's caption reads; without it a
			// group you joined announces itself as having nobody in it.
			ParticipantCount: len(group.Members),
			CreatedAt:        membership.CreatedAt,
			ActivityAt:       membership.CreatedAt,
		})
	}
	for _, settlement := range settlements {
		friendID := settlement.FriendID
		amount := settlement.Amount
		title := "Settlement"
		if settlement.Direction == settlementDirectionFriendPaidUser {
			title = fmt.Sprintf("%s paid you", fallbackSplitFriendName(settlement.Friend))
		} else if settlement.Direction == settlementDirectionUserPaidFriend {
			title = fmt.Sprintf("You paid %s", fallbackSplitFriendName(settlement.Friend))
		}
		if settlement.EMIOffsetID != nil {
			title = fmt.Sprintf("EMI adjusted with %s", fallbackSplitFriendName(settlement.Friend))
		}
		item := splitActivityItem{
			ID:          fmt.Sprintf("settlement-%d", settlement.ID),
			Type:        "settlement",
			RecordID:    settlement.ID,
			Title:       title,
			Date:        settlement.Date,
			Amount:      &amount,
			GroupID:     settlement.GroupID,
			FriendID:    &friendID,
			Direction:   settlement.Direction,
			Notes:       settlement.Notes,
			Status:      settlementStatusOrDefault(settlement.Status),
			PaymentMode: settlement.PaymentMode,
			GroupName:   groupNameOf(settlement.GroupID),
			RespondedAt: settlement.RespondedAt,
			EMIOffsetID: settlement.EMIOffsetID,
			CreatedAt:   settlement.CreatedAt,
			ActivityAt:  latestTime(settlement.CreatedAt, settlement.RespondedAt),
		}
		if settlement.Friend.ID != 0 {
			friend := settlement.Friend
			item.Friend = &friend
		}
		items = append(items, item)
	}

	if typeFilter != "" || friendFilter != 0 {
		kept := items[:0]
		for _, item := range items {
			if typeFilter != "" && item.Type != typeFilter {
				continue
			}
			if friendFilter != 0 && (item.FriendID == nil || *item.FriendID != friendFilter) {
				continue
			}
			kept = append(kept, item)
		}
		items = kept
	}

	sortSplitActivity(items, strings.TrimSpace(c.Query("order")))

	total := len(items)
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	pageItems := items[start:end]
	if err := hydrateSplitActivityBills(database.DB, pageItems, userID, hiddenGroupBills); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_activity"}, "failed_list_split_activity", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"items":     pageItems,
		"page":      page,
		"page_size": pageSize,
		"total":     total,
	})
}

// hydrateSplitActivityBills fills in the participants and group of the bill
// rows on one page of the feed, in two queries however long the page is.
//
// hiddenGroupBills are bills from a group the viewer cannot open, shown as
// one-on-one (see maskHiddenGroupBill).
func hydrateSplitActivityBills(db *gorm.DB, items []splitActivityItem, viewerID uint, hiddenGroupBills map[uint]bool) error {
	billIDs := make([]uint, 0, len(items))
	for _, item := range items {
		if item.Type == "bill" {
			billIDs = append(billIDs, item.RecordID)
		}
	}
	if len(billIDs) == 0 {
		return nil
	}
	var bills []models.SplitBill
	if err := db.Preload("Group").Preload("Participants.Friend").
		Where("id IN ?", billIDs).Find(&bills).Error; err != nil {
		return err
	}
	byID := make(map[uint]models.SplitBill, len(bills))
	for _, bill := range bills {
		byID[bill.ID] = bill
	}
	for i := range items {
		if items[i].Type != "bill" {
			continue
		}
		bill, ok := byID[items[i].RecordID]
		if !ok {
			continue
		}
		if hiddenGroupBills[bill.ID] && bill.UserID != viewerID {
			maskHiddenGroupBill(&bill, viewerID)
		}
		items[i].Participants = bill.Participants
		if bill.GroupID == nil && bill.UserID != viewerID {
			hideForeignDirectBillContacts(items[i].Participants)
		}
		items[i].ParticipantCount = len(bill.Participants)
		if bill.Group != nil && bill.Group.ID != 0 {
			items[i].Group = bill.Group
		}
	}
	return nil
}

func (s *Server) listSplitBalances(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	balances, err := buildSplitBalances(database.DB, userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_split_balances"}, "failed_list_split_balances", err)
		return
	}
	c.JSON(http.StatusOK, balances)
}

func fallbackSplitFriendName(friend models.SplitFriend) string {
	if strings.TrimSpace(friend.Name) == "" {
		return "Friend"
	}
	return friend.Name
}

func (input splitFriendInput) validate() map[string]string {
	fields := map[string]string{}
	if strings.TrimSpace(input.Name) == "" {
		fields["name"] = "is required"
	}
	if len(strings.TrimSpace(input.Name)) > 120 {
		fields["name"] = "must not exceed 120 characters"
	}
	if len(strings.TrimSpace(input.Email)) > 254 {
		fields["email"] = "must not exceed 254 characters"
	}
	if len(strings.TrimSpace(input.Phone)) > 32 {
		fields["phone"] = "must not exceed 32 characters"
	}
	if strings.TrimSpace(input.Phone) != "" && identity.NormalizePhone(input.Phone) == "" {
		fields["phone"] = "must contain at least 10 digits"
	}
	if input.UPIID != nil {
		if _, ok := normalizeUPIID(*input.UPIID); !ok {
			fields["upi_id"] = "must look like name@bank"
		}
	}
	return fields
}

func (input splitFriendInput) toModel(userID uint) models.SplitFriend {
	friend := models.SplitFriend{
		UserID: userID,
		Name:   strings.TrimSpace(input.Name),
		Email:  strings.TrimSpace(input.Email),
		Phone:  strings.TrimSpace(input.Phone),
	}
	if input.UPIID != nil {
		friend.UPIID, _ = normalizeUPIID(*input.UPIID)
	}
	return friend
}

func (input splitFriendInput) apply(friend *models.SplitFriend) {
	friend.Name = strings.TrimSpace(input.Name)
	friend.Email = strings.TrimSpace(input.Email)
	friend.Phone = strings.TrimSpace(input.Phone)
	if input.UPIID != nil {
		friend.UPIID, _ = normalizeUPIID(*input.UPIID)
	}
}

var splitGroupKinds = map[string]bool{"trip": true, "home": true, "couple": true, "other": true}

func normalizedSplitGroupKind(kind string) string {
	normalized := strings.ToLower(strings.TrimSpace(kind))
	if normalized == "" {
		return "other"
	}
	return normalized
}

const (
	splitGroupKindLabelMaxRunes = 32
	splitGroupKindIconMaxLength = 48
)

// splitGroupKindIconPattern is the shape of an icon name in the app's icon
// set. The server does not keep the set itself — the app falls back to its
// own icon for a name it does not know — it only refuses anything that could
// not be one.
var splitGroupKindIconPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// applyKindLabel stores an "other" group's own label and icon, and clears
// them whenever the group is one of the built-in kinds, so a group moved from
// Other to Trip does not keep calling itself "Office".
func (input splitGroupInput) applyKindLabel(group *models.SplitGroup) {
	if group.Kind != "other" {
		group.KindLabel = ""
		group.KindIcon = ""
		return
	}
	if input.KindLabel != nil {
		group.KindLabel = strings.Join(strings.Fields(*input.KindLabel), " ")
	}
	if input.KindIcon != nil {
		group.KindIcon = strings.TrimSpace(*input.KindIcon)
	}
	// An icon with no label would read as an unnamed custom kind; the label is
	// what the user typed, the icon only decorates it.
	if group.KindLabel == "" {
		group.KindIcon = ""
	}
}

// splitGroupPhotoURL keeps a group photo pointing at our own upload origin.
//
// The value is rendered by every member's app, so accepting an arbitrary URL
// would let one member's group settings pull an image — and the request that
// fetches it — from anywhere. Uploading through POST /v1/upload is the only way
// to get a URL this accepts, and that handler already sniffs the bytes.
func splitGroupPhotoURL(value string) (string, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", true
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", false
	}
	if !strings.HasPrefix(strings.TrimPrefix(parsed.Path, "/"), uploadDir+"/") {
		return "", false
	}
	return trimmed, true
}

func (input splitGroupInput) validate() map[string]string {
	fields := map[string]string{}
	if strings.TrimSpace(input.Name) == "" {
		fields["name"] = "is required"
	}
	if len(strings.TrimSpace(input.Name)) > 120 {
		fields["name"] = "must not exceed 120 characters"
	}
	if !splitGroupKinds[normalizedSplitGroupKind(input.Kind)] {
		fields["kind"] = "must be one of trip, home, couple, other"
	}
	seen := map[uint]bool{}
	for index, friendID := range input.FriendIDs {
		if friendID == 0 {
			fields[fmt.Sprintf("friend_ids[%d]", index)] = "must be a positive integer"
		}
		if seen[friendID] {
			fields[fmt.Sprintf("friend_ids[%d]", index)] = "duplicate friend"
		}
		seen[friendID] = true
	}
	if input.KindLabel != nil &&
		utf8.RuneCountInString(strings.Join(strings.Fields(*input.KindLabel), " ")) > splitGroupKindLabelMaxRunes {
		fields["kind_label"] = fmt.Sprintf("must not exceed %d characters", splitGroupKindLabelMaxRunes)
	}
	if input.BalanceAlertAmount != nil &&
		(*input.BalanceAlertAmount < 0 || *input.BalanceAlertAmount > maxSplitGroupBalanceAlert) {
		fields["balance_alert_amount"] = "must be between 0 and 1,00,00,000"
	}
	if input.KindIcon != nil {
		icon := strings.TrimSpace(*input.KindIcon)
		if icon != "" && (len(icon) > splitGroupKindIconMaxLength || !splitGroupKindIconPattern.MatchString(icon)) {
			fields["kind_icon"] = "must be an icon name"
		}
	}
	if input.PhotoURL != nil {
		if _, ok := splitGroupPhotoURL(*input.PhotoURL); !ok {
			fields["photo_url"] = "must be an image uploaded to Finnri"
		}
	}
	return fields
}

func (input splitBillInput) validate() map[string]string {
	fields := map[string]string{}
	if input.Mode != nil {
		if _, ok := canonicalMode(*input.Mode); !ok {
			fields["mode"] = modeMessage()
		}
	}
	if input.Category != nil {
		if _, ok := categoryForSave(*input.Category, "expense"); !ok {
			fields["category"] = categoryLengthMessage()
		}
	}
	if input.Time != nil && *input.Time != "" {
		if _, err := time.Parse("15:04", *input.Time); err != nil {
			fields["time"] = "must use HH:MM"
		}
	}
	if input.Attachment != nil && *input.Attachment != "" {
		if _, ok := localUploadPathFromAttachment(*input.Attachment); !ok {
			fields["attachment"] = "must be an uploaded receipt"
		}
	}
	if strings.TrimSpace(input.Title) == "" {
		fields["title"] = "is required"
	}
	if !input.TotalAmount.IsPositive() {
		fields["total_amount"] = "must be positive"
	}
	currency := normalizedSplitCurrency(input.Currency)
	if currency != "INR" {
		fields["currency"] = "must be INR"
	}
	if _, err := time.Parse("2006-01-02", input.Date); err != nil {
		fields["date"] = "must use YYYY-MM-DD"
	}
	if input.GroupID != nil && *input.GroupID == 0 {
		fields["group_id"] = "must be a positive integer"
	}
	if len(input.Participants) == 0 {
		fields["participants"] = "must include at least one friend share"
	}

	seen := map[string]bool{}
	totalShares := models.Money(0)
	for index, participant := range input.Participants {
		prefix := fmt.Sprintf("participants[%d]", index)
		if participant.FriendID == 0 {
			fields[prefix+".friend_id"] = "must be a positive integer"
		}
		if !participant.ShareAmount.IsPositive() {
			fields[prefix+".share_amount"] = "must be positive"
		}
		direction := normalizeSplitDirection(participant.Direction)
		if direction == "" {
			fields[prefix+".direction"] = "must be friend_owes_user or user_owes_friend"
		}
		key := fmt.Sprintf("%d:%s", participant.FriendID, direction)
		if participant.FriendID != 0 && direction != "" {
			if seen[key] {
				fields[prefix+".friend_id"] = "duplicate friend and direction"
			}
			seen[key] = true
		}
		totalShares += participant.ShareAmount
	}
	if totalShares > input.TotalAmount {
		fields["participants"] = "shares must not exceed total_amount"
	}
	return fields
}

var errSplitLinkedRefund = fmt.Errorf("linked split refund details need updating")

func (input splitBillInput) applyDetails(bill *models.SplitBill) {
	if input.Mode != nil {
		bill.Mode, _ = canonicalMode(*input.Mode)
	}
	if input.Category != nil {
		bill.Category, _ = categoryForSave(*input.Category, "expense")
	}
	if input.Merchant != nil {
		bill.Merchant = strings.TrimSpace(*input.Merchant)
	}
	if input.Tag != nil {
		bill.Tag = strings.TrimSpace(*input.Tag)
	}
	if input.Time != nil {
		bill.Time = *input.Time
	}
	if input.Attachment != nil {
		bill.Attachment = *input.Attachment
	}
}

// Share payment details, never the owner's account or private reminder settings.
func copyEntryDetailsToSplitBill(bill *models.SplitBill, entry models.Entry) {
	bill.Mode, bill.Category, bill.Merchant, bill.Tag = entry.Mode, entry.Category, entry.Merchant, entry.Tag
	bill.Time, bill.Attachment = entry.Time, entry.Attachment
}

func (input splitBillInput) toModel(userID uint) models.SplitBill {
	bill := models.SplitBill{
		UserID:      userID,
		EntryID:     input.EntryID,
		GroupID:     input.GroupID,
		Title:       strings.TrimSpace(input.Title),
		TotalAmount: input.TotalAmount,
		Currency:    normalizedSplitCurrency(input.Currency),
		Date:        input.Date,
		Notes:       strings.TrimSpace(input.Notes),
	}
	input.applyDetails(&bill)
	return bill
}

func (input splitParticipantInput) toModel(userID, billID uint) models.SplitParticipant {
	return models.SplitParticipant{
		UserID:      userID,
		BillID:      billID,
		FriendID:    input.FriendID,
		ShareAmount: input.ShareAmount,
		Direction:   normalizeSplitDirection(input.Direction),
	}
}

func (input splitSettlementInput) validate() map[string]string {
	fields := map[string]string{}
	if input.FriendID == 0 {
		fields["friend_id"] = "must be a positive integer"
	}
	if !input.Amount.IsPositive() {
		fields["amount"] = "must be positive"
	}
	if normalizeSettlementDirection(input.Direction) == "" {
		fields["direction"] = "must be friend_paid_user or user_paid_friend"
	}
	if _, err := time.Parse("2006-01-02", input.Date); err != nil {
		fields["date"] = "must use YYYY-MM-DD"
	}
	if _, ok := normalizeSettlementPaymentMode(input.PaymentMode); !ok {
		fields["payment_mode"] = "must be cash, upi, bank_transfer, card, wallet or other"
	}
	return fields
}

func (input splitSettlementInput) toModel(userID uint) models.SplitSettlement {
	mode, _ := normalizeSettlementPaymentMode(input.PaymentMode)
	return models.SplitSettlement{
		UserID:      userID,
		FriendID:    input.FriendID,
		GroupID:     input.GroupID,
		Amount:      input.Amount,
		Direction:   normalizeSettlementDirection(input.Direction),
		Date:        input.Date,
		Notes:       strings.TrimSpace(input.Notes),
		PaymentMode: mode,
	}
}

// settlementPaymentModes are the ways a settlement can be paid, with the words
// a sentence uses for each. Kept to how money actually moves between two
// people, not the full list of account types an expense can come from.
var settlementPaymentModes = map[string]string{
	"cash":          "in cash",
	"upi":           "by UPI",
	"bank_transfer": "by bank transfer",
	"card":          "by card",
	"wallet":        "from a wallet",
	"other":         "",
}

// normalizeSettlementPaymentMode accepts a known mode in any case, and empty
// for a client that does not ask.
func normalizeSettlementPaymentMode(raw string) (string, bool) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return "", true
	}
	_, ok := settlementPaymentModes[mode]
	return mode, ok
}

// splitGroupFrame is one shared group's roster, in every namespace at once.
//
// A group names its people by slot — the owner, or one of the owner's friend
// rows — but every *bill* names them by a friend row belonging to whoever wrote
// it. Reading somebody else's bill therefore means two translations: which slot
// the line is about, and which of my own rows stands for the person who wrote
// it. This holds both directions so neither has to be queried per row.
type splitGroupFrame struct {
	ownerID uint
	// Which slot each Finnri account in this group occupies.
	slotOfUser map[uint]string
	// slot -> the owner's friend row for it. The owner's own slot is absent:
	// nobody is one of their own friend rows.
	ownerSlotFriend map[string]uint
	// slot -> member -> that member's own friend row for the slot.
	linkSlotFriend map[string]map[uint]uint
	// slot -> the group's own name for the person in it: the owner's account
	// name, and the owner's name for each member row. Only a fallback, for a
	// reader who has no row of their own for somebody — without it that person
	// renders as a blank in a roster that is otherwise complete.
	slotName map[string]string
	// The order the group is written in: the owner, then the roster.
	slotOrder []string
}

// slotsForUser is friendFor read backwards: which slot each of one person's
// own friend rows stands for. It is how a line on somebody else's bill is
// traced back to the person it is actually about.
func (frame splitGroupFrame) slotsForUser(userID uint) map[uint]string {
	slots := map[uint]string{}
	if userID == frame.ownerID {
		for slot, friendID := range frame.ownerSlotFriend {
			slots[friendID] = slot
		}
		return slots
	}
	for slot, byUser := range frame.linkSlotFriend {
		if friendID, ok := byUser[userID]; ok {
			slots[friendID] = slot
		}
	}
	return slots
}

// friendFor is the row `forUser` would name to mean the person in `slot`, or 0
// when they have none — which is exactly what the owner has for themselves.
func (frame splitGroupFrame) friendFor(slot string, forUser uint) uint {
	if forUser == frame.ownerID {
		return frame.ownerSlotFriend[slot]
	}
	return frame.linkSlotFriend[slot][forUser]
}

func loadSplitGroupFrames(db *gorm.DB, groupIDs []uint) (map[uint]splitGroupFrame, error) {
	frames := map[uint]splitGroupFrame{}
	if len(groupIDs) == 0 {
		return frames, nil
	}

	var groups []models.SplitGroup
	if err := db.Where("id IN ?", groupIDs).Find(&groups).Error; err != nil {
		return nil, err
	}
	ownerIDs := make([]uint, 0, len(groups))
	for _, group := range groups {
		ownerIDs = append(ownerIDs, group.UserID)
	}
	var owners []models.User
	if err := db.Where("id IN ?", ownerIDs).Find(&owners).Error; err != nil {
		return nil, err
	}
	ownerNames := map[uint]string{}
	for _, owner := range owners {
		ownerNames[owner.ID] = displayNameForUser(owner)
	}

	for _, group := range groups {
		frames[group.ID] = splitGroupFrame{
			ownerID:         group.UserID,
			slotOfUser:      map[uint]string{group.UserID: models.SplitGroupDefaultSplitOwnerSlot},
			ownerSlotFriend: map[string]uint{},
			linkSlotFriend:  map[string]map[uint]uint{},
			slotName: map[string]string{
				models.SplitGroupDefaultSplitOwnerSlot: ownerNames[group.UserID],
			},
			slotOrder: []string{models.SplitGroupDefaultSplitOwnerSlot},
		}
	}

	var members []models.SplitGroupMember
	// Ordered so the roster every viewer is shown comes out the same way twice
	// running; the rows built from it animate for no reason otherwise.
	if err := db.Preload("Friend").Where("group_id IN ?", groupIDs).
		Order("id asc").Find(&members).Error; err != nil {
		return nil, err
	}
	for _, member := range members {
		frame, ok := frames[member.GroupID]
		// Only the owner's rows are the roster; a stray written by an older
		// build is not somebody this group can bill.
		if !ok || member.UserID != frame.ownerID || member.Friend.Archived {
			continue
		}
		slot := splitGroupSlotForFriend(member.FriendID)
		if _, seen := frame.ownerSlotFriend[slot]; !seen {
			frame.slotOrder = append(frame.slotOrder, slot)
			frames[member.GroupID] = frame
		}
		frame.ownerSlotFriend[slot] = member.FriendID
		frame.slotName[slot] = fallbackSplitFriendName(member.Friend)
		if member.Friend.LinkedUserID != nil {
			frame.slotOfUser[*member.Friend.LinkedUserID] = slot
		}
	}

	var links []models.SplitGroupMemberLink
	if err := db.Where("group_id IN ?", groupIDs).Find(&links).Error; err != nil {
		return nil, err
	}
	for _, link := range links {
		frame, ok := frames[link.GroupID]
		if !ok {
			continue
		}
		if frame.linkSlotFriend[link.Slot] == nil {
			frame.linkSlotFriend[link.Slot] = map[uint]uint{}
		}
		frame.linkSlotFriend[link.Slot][link.UserID] = link.FriendID
	}
	return frames, nil
}

// restateForeignSplitRow answers, for a line somebody else wrote in a shared
// group: is it about the viewer, and if so which of the viewer's own friend
// rows stands for the person who wrote it?
//
// A line is about the viewer when the row it names is the one its author uses
// for the viewer's slot. The counterpart is then the author, named the way the
// viewer names them — which is the only name the viewer's screens can resolve.
func restateForeignSplitRow(frame splitGroupFrame, viewerID, authorID, friendID uint) (uint, bool) {
	viewerSlot, ok := frame.slotOfUser[viewerID]
	if !ok {
		return 0, false
	}
	authorSlot, ok := frame.slotOfUser[authorID]
	if !ok {
		return 0, false
	}
	if frame.friendFor(viewerSlot, authorID) != friendID {
		return 0, false
	}
	counterpart := frame.friendFor(authorSlot, viewerID)
	if counterpart == 0 {
		return 0, false
	}
	return counterpart, true
}

func flipSplitDirection(direction string) string {
	switch direction {
	case splitDirectionFriendOwesUser:
		return splitDirectionUserOwesFriend
	case splitDirectionUserOwesFriend:
		return splitDirectionFriendOwesUser
	}
	return ""
}

func flipSettlementDirection(direction string) string {
	switch direction {
	case settlementDirectionFriendPaidUser:
		return settlementDirectionUserPaidFriend
	case settlementDirectionUserPaidFriend:
		return settlementDirectionFriendPaidUser
	}
	return ""
}

// splitLedgerAdjustment is one line of somebody else's ledger, restated in the
// viewer's own terms: their friend row, and the direction seen from their side.
type splitLedgerAdjustment struct {
	FriendID  uint
	GroupID   uint
	Direction string
	Amount    models.Money
}

// foldForeignSplitLedger restates every line another member of a shared group
// wrote *about the viewer* as a line of the viewer's own ledger.
//
// A bill records the debts of its author and nobody else's, against friend rows
// only its author owns. So a group's ledger was only ever half-read: the owner
// summed their own bills and never saw a rupee of what a member recorded, and
// the member saw nothing of the owner's. Both sides showed "settled up" over a
// group with money moving through it.
//
// A line belongs to the viewer when the row it names is the one its author uses
// for the viewer's slot. The counterpart is then the author, named by whichever
// of the viewer's own rows stands for *them* — and the direction flips, because
// "they owe me" written by somebody else means "I owe them" here.
//
// One-on-one records fold too, by a simpler rule: a settlement naming the
// viewer as its counterparty, and a bill whose participant row is linked to
// the viewer's account, are between the viewer and their author. See
// foldDirectSplitSettlements and foldDirectSplitBills.
func foldForeignSplitLedger(db *gorm.DB, userID uint) (
	participants []splitLedgerAdjustment,
	settlements []splitLedgerAdjustment,
	err error,
) {
	participants, settlements, err = foldForeignGroupLedger(db, userID)
	if err != nil {
		return nil, nil, err
	}
	direct, err := foldDirectSplitSettlements(db, userID)
	if err != nil {
		return nil, nil, err
	}
	directBills, err := foldDirectSplitBills(db, userID)
	if err != nil {
		return nil, nil, err
	}
	return append(participants, directBills...), append(settlements, direct...), nil
}

// counterpartFriendRows maps each Finnri account the viewer keeps a friend row
// for to that row: the name the viewer's own screens know them by. The oldest
// live row wins when there are two, the same row every time.
func counterpartFriendRows(db *gorm.DB, viewerID uint, authorIDs []uint) (map[uint]models.SplitFriend, error) {
	rows := map[uint]models.SplitFriend{}
	if len(authorIDs) == 0 {
		return rows, nil
	}
	var friends []models.SplitFriend
	if err := db.Where("user_id = ? AND archived = ? AND linked_user_id IN ?", viewerID, false, authorIDs).
		Order("id asc").
		Find(&friends).Error; err != nil {
		return nil, err
	}
	for _, friend := range friends {
		if friend.LinkedUserID == nil {
			continue
		}
		if _, seen := rows[*friend.LinkedUserID]; !seen {
			rows[*friend.LinkedUserID] = friend
		}
	}
	return rows, nil
}

// directForeignSettlements are the settlements somebody else recorded about
// the viewer that no group fold reaches, paired with the viewer's own row for
// whoever recorded them. A row with no such pair is left out: the viewer has
// no friend on their screens it could be shown against.
//
// "About the viewer" is the rule bills use: the author's own friend row for
// the payment is linked to the viewer's account *now*. counterparty_user_id is
// fixed when the row is written and is NULL for anything recorded before the
// two were linked, so a pre-link bill folded while the payment against it did
// not.
//
// "No group fold reaches" is a payment outside any group, or one inside a
// group the viewer cannot open (invited and never joined, or left). Groups the
// viewer can open are foldForeignGroupLedger's, so nothing is counted twice; a
// friend's-EMI group is left to its own flow. Rows from a hidden group come
// back with GroupID cleared: to the viewer they are between two people.
//
// Before this, such a payment moved only its author's ledger. The other side
// was asked to confirm it, and told it was "already counted in your balance",
// while their balance never moved — so they went on to settle the same debt a
// second time (production, 11 Dec 2026).
func directForeignSettlements(db *gorm.DB, viewerID uint, includeDenied bool) ([]models.SplitSettlement, map[uint]models.SplitFriend, error) {
	accessible, err := accessibleActiveSplitGroupIDs(db, viewerID)
	if err != nil {
		return nil, nil, err
	}
	reach, reachArgs := foreignReachableGroupClause("split_settlements", accessible)
	query := db.Model(&models.SplitSettlement{}).
		Joins("JOIN split_friends ON split_friends.id = split_settlements.friend_id AND split_friends.user_id = split_settlements.user_id").
		Joins("LEFT JOIN split_groups ON split_groups.id = split_settlements.group_id").
		Where("split_friends.linked_user_id = ? AND split_settlements.user_id <> ?", viewerID, viewerID).
		Where(reach, reachArgs...)
	if !includeDenied {
		query = query.Where("split_settlements.status <> ?", models.SplitSettlementDenied)
	}
	var settlements []models.SplitSettlement
	if err := query.Find(&settlements).Error; err != nil {
		return nil, nil, err
	}
	for index := range settlements {
		settlements[index].GroupID = nil
	}
	authorIDs := make([]uint, 0, len(settlements))
	for _, settlement := range settlements {
		authorIDs = append(authorIDs, settlement.UserID)
	}
	counterparts, err := counterpartFriendRows(db, viewerID, authorIDs)
	if err != nil {
		return nil, nil, err
	}
	kept := settlements[:0]
	for _, settlement := range settlements {
		if _, ok := counterparts[settlement.UserID]; ok {
			kept = append(kept, settlement)
		}
	}
	return kept, counterparts, nil
}

// foldDirectSplitSettlements restates direct settlements naming the viewer as
// lines of the viewer's own ledger, with the direction turned round.
func foldDirectSplitSettlements(db *gorm.DB, userID uint) ([]splitLedgerAdjustment, error) {
	settlements, counterparts, err := directForeignSettlements(db, userID, false)
	if err != nil {
		return nil, err
	}
	out := make([]splitLedgerAdjustment, 0, len(settlements))
	for _, settlement := range settlements {
		direction := flipSettlementDirection(settlement.Direction)
		if direction == "" {
			continue
		}
		out = append(out, splitLedgerAdjustment{
			FriendID:  counterparts[settlement.UserID].ID,
			Direction: direction,
			Amount:    settlement.Amount,
		})
	}
	return out, nil
}

func foldForeignGroupLedger(db *gorm.DB, userID uint) (
	participants []splitLedgerAdjustment,
	settlements []splitLedgerAdjustment,
	err error,
) {
	groupIDs, err := accessibleActiveSplitGroupIDs(db, userID)
	if err != nil || len(groupIDs) == 0 {
		return nil, nil, err
	}
	frames, err := loadSplitGroupFrames(db, groupIDs)
	if err != nil {
		return nil, nil, err
	}

	type foreignRow struct {
		UserID    uint
		FriendID  uint
		Amount    models.Money
		Direction string
		GroupID   uint
	}

	translate := func(rows []foreignRow, flip func(string) string) []splitLedgerAdjustment {
		out := make([]splitLedgerAdjustment, 0, len(rows))
		for _, row := range rows {
			frame, ok := frames[row.GroupID]
			if !ok {
				continue
			}
			counterpart, aboutViewer := restateForeignSplitRow(frame, userID, row.UserID, row.FriendID)
			direction := flip(row.Direction)
			if !aboutViewer || direction == "" {
				continue
			}
			out = append(out, splitLedgerAdjustment{
				FriendID:  counterpart,
				GroupID:   row.GroupID,
				Direction: direction,
				Amount:    row.Amount,
			})
		}
		return out
	}

	var participantRows []foreignRow
	if err := db.Table("split_participants").
		Select(`split_participants.user_id,
			split_participants.friend_id,
			split_participants.share_amount AS amount,
			split_participants.direction,
			split_bills.group_id`).
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Where("split_bills.group_id IN ?", groupIDs).
		Where("split_participants.user_id <> ?", userID).
		Scan(&participantRows).Error; err != nil {
		return nil, nil, err
	}

	// Settlements fold for the same reason the expenses do. Leaving them out
	// would show the viewer everything they are owed and none of what has
	// already been paid back against it, which is worse than showing neither.
	var settlementRows []foreignRow
	if err := db.Table("split_settlements").
		Select("user_id, friend_id, amount, direction, group_id").
		Where("group_id IN ?", groupIDs).
		Where("user_id <> ?", userID).
		Where("status <> ?", models.SplitSettlementDenied).
		Where(emiOffsetCountsInLedger).
		// A raw table read: GORM's soft delete does not reach it.
		Where("deleted_at IS NULL").
		Scan(&settlementRows).Error; err != nil {
		return nil, nil, err
	}

	return translate(participantRows, flipSplitDirection),
		translate(settlementRows, flipSettlementDirection),
		nil
}

// buildSplitGroupBalances is every group's ledger, per person, from the
// viewer's side. Keyed group id -> the viewer's friend id -> net.
//
// It exists because the group cards used to work this out on the client by
// summing every participant row in the group and reading `direction` as if it
// were absolute. It is not: a bill states the debts of whoever wrote it, so
// somebody else's expense came out inverted — a card telling the owner that a
// member owed him money she had in fact laid out for him. The same fold that
// fixes the headline balances is the only thing that can answer this correctly,
// so it is answered here and sent, rather than guessed at twice.
func buildSplitGroupBalances(db *gorm.DB, userID uint) (map[uint]map[uint]models.Money, error) {
	balances := map[uint]map[uint]models.Money{}
	add := func(groupID, friendID uint, amount models.Money) {
		if groupID == 0 || friendID == 0 {
			return
		}
		if balances[groupID] == nil {
			balances[groupID] = map[uint]models.Money{}
		}
		balances[groupID][friendID] += amount
	}

	type ledgerRow struct {
		FriendID  uint
		GroupID   uint
		Amount    models.Money
		Direction string
	}

	// The viewer's own bills, which already name their own friend rows.
	var ownParticipants []ledgerRow
	if err := db.Table("split_participants").
		Select(`split_participants.friend_id,
			split_bills.group_id,
			split_participants.share_amount AS amount,
			split_participants.direction`).
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Joins("JOIN split_groups ON split_groups.id = split_bills.group_id").
		Where("split_participants.user_id = ?", userID).
		Where("split_groups.archived = ?", false).
		Scan(&ownParticipants).Error; err != nil {
		return nil, err
	}
	for _, row := range ownParticipants {
		switch row.Direction {
		case splitDirectionFriendOwesUser:
			add(row.GroupID, row.FriendID, row.Amount)
		case splitDirectionUserOwesFriend:
			add(row.GroupID, row.FriendID, -row.Amount)
		}
	}

	var ownSettlements []ledgerRow
	if err := db.Table("split_settlements").
		Select("split_settlements.friend_id, split_settlements.group_id, split_settlements.amount, split_settlements.direction").
		Joins("JOIN split_groups ON split_groups.id = split_settlements.group_id").
		Where("split_settlements.user_id = ?", userID).
		Where("split_settlements.status <> ?", models.SplitSettlementDenied).
		Where(emiOffsetCountsInLedger).
		Where("split_settlements.deleted_at IS NULL").
		Where("split_groups.archived = ?", false).
		Scan(&ownSettlements).Error; err != nil {
		return nil, err
	}
	for _, row := range ownSettlements {
		switch row.Direction {
		case settlementDirectionFriendPaidUser:
			add(row.GroupID, row.FriendID, -row.Amount)
		case settlementDirectionUserPaidFriend:
			add(row.GroupID, row.FriendID, row.Amount)
		}
	}

	// And everybody else's, restated in the viewer's terms.
	foreignParticipants, foreignSettlements, err := foldForeignSplitLedger(db, userID)
	if err != nil {
		return nil, err
	}
	for _, adjustment := range foreignParticipants {
		switch adjustment.Direction {
		case splitDirectionFriendOwesUser:
			add(adjustment.GroupID, adjustment.FriendID, adjustment.Amount)
		case splitDirectionUserOwesFriend:
			add(adjustment.GroupID, adjustment.FriendID, -adjustment.Amount)
		}
	}
	for _, adjustment := range foreignSettlements {
		switch adjustment.Direction {
		case settlementDirectionFriendPaidUser:
			add(adjustment.GroupID, adjustment.FriendID, -adjustment.Amount)
		case settlementDirectionUserPaidFriend:
			add(adjustment.GroupID, adjustment.FriendID, adjustment.Amount)
		}
	}
	return balances, nil
}

func buildSplitBalances(db *gorm.DB, userID uint) ([]splitBalance, error) {
	var friends []models.SplitFriend
	if err := ownedSplitFriends(db, userID).Order("name asc, created_at desc").Find(&friends).Error; err != nil {
		return nil, err
	}

	balancesByFriend := map[uint]*splitBalance{}
	for _, friend := range friends {
		friend := friend
		balancesByFriend[friend.ID] = &splitBalance{Friend: friend}
	}

	// Joined to the bill rather than read on its own. A participant row is a
	// line on a bill and has no meaning without one: when the bill is gone the
	// share is not an unpaid debt, it is a fragment of a deleted record. Read
	// flat, those fragments moved the headline figure while appearing on no
	// screen that could explain or clear them — an account with every group
	// deleted still reported an outstanding balance.
	//
	// Bills belonging to an archived group are excluded for the same reason:
	// the group is off every list, so nothing that sums it can be reconciled.
	var participants []models.SplitParticipant
	if err := db.Model(&models.SplitParticipant{}).
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Joins("LEFT JOIN split_groups ON split_groups.id = split_bills.group_id").
		Where("split_participants.user_id = ?", userID).
		Where("split_bills.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false).
		Find(&participants).Error; err != nil {
		return nil, err
	}
	for _, participant := range participants {
		balance := balancesByFriend[participant.FriendID]
		if balance == nil {
			continue
		}
		switch participant.Direction {
		case splitDirectionFriendOwesUser:
			balance.TotalOwedByFriend += participant.ShareAmount
			balance.NetBalance += participant.ShareAmount
		case splitDirectionUserOwesFriend:
			balance.TotalOwedToFriend += participant.ShareAmount
			balance.NetBalance -= participant.ShareAmount
		}
	}

	// Same rule for the other side of the ledger. A settlement recorded inside
	// a group is only meaningful while that group's expenses exist; once the
	// group is gone it has nothing left to settle, and applying it anyway is
	// what turned a deleted group into a permanent phantom balance.
	var settlements []models.SplitSettlement
	if err := db.Model(&models.SplitSettlement{}).
		Joins("LEFT JOIN split_groups ON split_groups.id = split_settlements.group_id").
		Where("split_settlements.user_id = ?", userID).
		Where("split_settlements.status <> ?", models.SplitSettlementDenied).
		Where(emiOffsetCountsInLedger).
		Where("split_settlements.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false).
		Find(&settlements).Error; err != nil {
		return nil, err
	}
	for _, settlement := range settlements {
		balance := balancesByFriend[settlement.FriendID]
		if balance == nil {
			continue
		}
		switch settlement.Direction {
		case settlementDirectionFriendPaidUser:
			balance.TotalOwedByFriend -= settlement.Amount
			balance.NetBalance -= settlement.Amount
		case settlementDirectionUserPaidFriend:
			balance.TotalOwedToFriend -= settlement.Amount
			balance.NetBalance += settlement.Amount
		}
	}

	// And now the other half of every shared group: what the people in it wrote
	// about this user. Their rows name friend ids this user does not own, so
	// nothing above reaches them — which is how a group with money moving
	// through it managed to report "settled up" to both people in it.
	foreignParticipants, foreignSettlements, err := foldForeignSplitLedger(db, userID)
	if err != nil {
		return nil, err
	}
	for _, adjustment := range foreignParticipants {
		balance := balancesByFriend[adjustment.FriendID]
		if balance == nil {
			continue
		}
		switch adjustment.Direction {
		case splitDirectionFriendOwesUser:
			balance.TotalOwedByFriend += adjustment.Amount
			balance.NetBalance += adjustment.Amount
		case splitDirectionUserOwesFriend:
			balance.TotalOwedToFriend += adjustment.Amount
			balance.NetBalance -= adjustment.Amount
		}
	}
	for _, adjustment := range foreignSettlements {
		balance := balancesByFriend[adjustment.FriendID]
		if balance == nil {
			continue
		}
		switch adjustment.Direction {
		case settlementDirectionFriendPaidUser:
			balance.TotalOwedByFriend -= adjustment.Amount
			balance.NetBalance -= adjustment.Amount
		case settlementDirectionUserPaidFriend:
			balance.TotalOwedToFriend -= adjustment.Amount
			balance.NetBalance += adjustment.Amount
		}
	}

	result := make([]splitBalance, 0, len(friends))
	for _, friend := range friends {
		result = append(result, *balancesByFriend[friend.ID])
	}
	return result, nil
}

// resolveMergedSplitBillParticipants rewrites friend ids the caller is holding
// to the rows that absorbed them, in place.
//
// The composer reads its people list once and is then open for as long as the
// user takes. A duplicate merged away in between leaves it naming an archived
// row, and rejecting that is a validation error about somebody the user can see
// on screen and cannot do anything about.
func resolveMergedSplitBillParticipants(userID uint, groupID *uint, participants []splitParticipantInput) error {
	rewrite, err := splitGroupLocalFriendRewrite(userID, groupID)
	if err != nil {
		return err
	}
	for index := range participants {
		if participants[index].FriendID == 0 {
			continue
		}
		if local, ok := rewrite[participants[index].FriendID]; ok {
			participants[index].FriendID = local
		}
		resolved, err := resolveMergedSplitFriendID(database.DB, userID, participants[index].FriendID)
		if err != nil {
			return err
		}
		participants[index].FriendID = resolved
	}
	return nil
}

func validateSplitParticipantFriends(userID uint, participants []splitParticipantInput) (gin.H, error) {
	fields := gin.H{}
	for index, participant := range participants {
		if participant.FriendID == 0 {
			continue
		}
		ok, err := userOwnsActiveSplitFriend(userID, participant.FriendID)
		if err != nil {
			return nil, err
		}
		if !ok {
			fields[fmt.Sprintf("participants[%d].friend_id", index)] = "must belong to the current user"
		}
	}
	return fields, nil
}

func validateSplitBillParticipantFriends(userID uint, groupID *uint, participants []splitParticipantInput) (gin.H, error) {
	if groupID == nil {
		return validateSplitParticipantFriends(userID, participants)
	}

	// Joined against the friend rows rather than read from the membership table
	// alone, because membership survives archiving. A share recorded against an
	// archived friend is money that leaves the payer's side of the ledger and
	// arrives nowhere: `buildSplitBalances` walks active friends and never
	// reaches that participant row, so the amount is gone from every figure the
	// app shows rather than merely misfiled.
	//
	// Scoped by the group and by `archived`, and deliberately not by `userID`.
	// Membership always names the *owner's* friend rows, and a member recording
	// an expense in a shared group names them too — so the caller is usually
	// not the person those rows belong to.
	allowedFriendIDs, err := splitGroupBillableFriendIDs(*groupID, userID)
	if err != nil {
		return nil, err
	}

	fields := gin.H{}
	for index, participant := range participants {
		if participant.FriendID == 0 {
			continue
		}
		if !allowedFriendIDs[participant.FriendID] {
			fields[fmt.Sprintf("participants[%d].friend_id", index)] = "must belong to this group"
		}
	}
	return fields, nil
}

func validateSplitGroupFriends(userID uint, friendIDs []uint) (gin.H, error) {
	fields := gin.H{}
	for index, friendID := range friendIDs {
		if friendID == 0 {
			continue
		}
		ok, err := userOwnsActiveSplitFriend(userID, friendID)
		if err != nil {
			return nil, err
		}
		if !ok {
			fields[fmt.Sprintf("friend_ids[%d]", index)] = "must belong to the current user"
		}
	}
	return fields, nil
}

// decorateSplitGroupsForViewer fills in the two things a shared group cannot
// answer from its own row: who owns it, and which of its member friend rows is
// the person reading it. The default split names people by the owner's friend
// ids, so without the second answer a member could not tell which slot is
// theirs.
func decorateSplitGroupsForViewer(db *gorm.DB, groups []models.SplitGroup, viewerUserID uint) error {
	if len(groups) == 0 {
		return nil
	}

	ownerIDs := map[uint]bool{}
	friendIDs := []uint{}
	groupIDs := make([]uint, 0, len(groups))
	for index := range groups {
		ownerIDs[groups[index].UserID] = true
		groupIDs = append(groupIDs, groups[index].ID)
		for _, member := range groups[index].Members {
			friendIDs = append(friendIDs, member.FriendID)
		}
	}

	// The slot translations this viewer holds, across every group at once.
	var links []models.SplitGroupMemberLink
	if err := db.Where("user_id = ? AND group_id IN ?", viewerUserID, groupIDs).
		Find(&links).Error; err != nil {
		return err
	}
	slotFriendsByGroup := map[uint]map[string]uint{}
	for _, link := range links {
		if slotFriendsByGroup[link.GroupID] == nil {
			slotFriendsByGroup[link.GroupID] = map[string]uint{}
		}
		slotFriendsByGroup[link.GroupID][link.Slot] = link.FriendID
	}

	ownerNames := map[uint]string{}
	if len(ownerIDs) > 0 {
		ids := make([]uint, 0, len(ownerIDs))
		for ownerID := range ownerIDs {
			ids = append(ids, ownerID)
		}
		var owners []models.User
		if err := db.Where("id IN ?", ids).Find(&owners).Error; err != nil {
			return err
		}
		for _, owner := range owners {
			ownerNames[owner.ID] = displayNameForUser(owner)
		}
	}

	viewerFriendIDs := map[uint]bool{}
	if len(friendIDs) > 0 {
		var linked []uint
		if err := db.Model(&models.SplitFriend{}).
			Where("id IN ? AND linked_user_id = ?", friendIDs, viewerUserID).
			Pluck("id", &linked).Error; err != nil {
			return err
		}
		for _, friendID := range linked {
			viewerFriendIDs[friendID] = true
		}
	}

	// The reader's own address book, which is where every name and contact in
	// the roster below comes from. A group's membership rows carry the owner's
	// names for people, and those are not the reader's to show.
	var viewerFriends []models.SplitFriend
	if err := db.Where("user_id = ?", viewerUserID).Find(&viewerFriends).Error; err != nil {
		return err
	}
	viewerFriendByID := make(map[uint]models.SplitFriend, len(viewerFriends))
	for _, friend := range viewerFriends {
		viewerFriendByID[friend.ID] = friend
	}

	// The roster, read rather than trusted from the caller's preloads: this
	// runs on single-group responses too, and half of those never preloaded
	// Members at all.
	var rosterRows []models.SplitGroupMember
	if err := db.Preload("Friend").Where("group_id IN ?", groupIDs).
		Order("id asc").Find(&rosterRows).Error; err != nil {
		return err
	}
	rosterByGroup := map[uint][]models.SplitGroupMember{}
	for _, row := range rosterRows {
		rosterByGroup[row.GroupID] = append(rosterByGroup[row.GroupID], row)
	}

	for index := range groups {
		group := &groups[index]
		group.OwnerName = ownerNames[group.UserID]
		group.ViewerFriendID = nil
		group.ViewerSlotFriends = nil
		// The owner is never one of their own friend rows, so they are always
		// the owner slot and never a member slot — and every slot already names
		// a row they own, so they need no translation either.
		if group.UserID != viewerUserID {
			group.ViewerSlotFriends = slotFriendsByGroup[group.ID]
			for _, member := range rosterByGroup[group.ID] {
				if member.UserID == group.UserID && viewerFriendIDs[member.FriendID] {
					friendID := member.FriendID
					group.ViewerFriendID = &friendID
					break
				}
			}
		}
		group.ViewerMembers = splitGroupViewerRoster(
			*group,
			rosterByGroup[group.ID],
			viewerUserID,
			viewerFriendByID,
		)
	}
	return nil
}

// splitGroupViewerRoster is everybody in a group, named the way one reader
// names them — the reader included, flagged as themselves.
//
// Every screen that wanted this used to build it out of `Members`, which is
// the owner's list of the owner's own friend rows. For the owner that happens
// to be right. For everybody else it was somebody else's address book read as
// if it were theirs: the member saw one row, her own, labelled "(you)", and the
// person who owned the group was not in the list at all.
//
// FriendID is left at zero where the reader has no row of their own for
// somebody — a slot whose link has not been provisioned yet. The person still
// appears, by name, so the roster is complete; they simply cannot be settled
// with until there is a row to settle against.
func splitGroupViewerRoster(
	group models.SplitGroup,
	roster []models.SplitGroupMember,
	viewerUserID uint,
	viewerFriendByID map[uint]models.SplitFriend,
) []models.SplitGroupViewerMember {
	viewerSlot := models.SplitGroupDefaultSplitOwnerSlot
	if group.UserID != viewerUserID {
		if group.ViewerFriendID == nil {
			// Nothing identifies the reader inside this group yet, so there is
			// no honest way to say which row is them. Better no roster than one
			// with the reader listed twice, once as themselves.
			return nil
		}
		viewerSlot = splitGroupSlotForFriend(*group.ViewerFriendID)
	}
	slotFriends := group.ViewerSlotFriends

	members := make([]models.SplitGroupViewerMember, 0, len(roster)+1)
	appendSlot := func(slot string, ownerSideName, fallbackName string) {
		entry := models.SplitGroupViewerMember{Slot: slot, IsViewer: slot == viewerSlot}
		if entry.IsViewer {
			members = append(members, entry)
			return
		}
		if group.UserID == viewerUserID {
			// The roster is already written in the owner's own rows.
			if parsed, err := strconv.ParseUint(slot, 10, 64); err == nil {
				entry.FriendID = uint(parsed)
			}
		} else {
			entry.FriendID = slotFriends[slot]
		}
		if friend, ok := viewerFriendByID[entry.FriendID]; ok {
			entry.Name = fallbackSplitFriendName(friend)
			entry.Email = friend.Email
			entry.Phone = friend.Phone
		} else {
			entry.Name = ownerSideName
			if strings.TrimSpace(entry.Name) == "" {
				entry.Name = fallbackName
			}
		}
		members = append(members, entry)
	}

	appendSlot(models.SplitGroupDefaultSplitOwnerSlot, group.OwnerName, "Group owner")
	for _, member := range roster {
		// Only the owner's rows are the roster. Anything else in this table is
		// a stray from an older build, and listing it would put a second copy
		// of somebody in the group.
		if member.UserID != group.UserID || member.Friend.Archived {
			continue
		}
		appendSlot(
			splitGroupSlotForFriend(member.FriendID),
			fallbackSplitFriendName(member.Friend),
			"Group member",
		)
	}
	return members
}

func decorateSplitGroupForViewer(db *gorm.DB, group *models.SplitGroup, viewerUserID uint) error {
	if group == nil {
		return nil
	}
	groups := []models.SplitGroup{*group}
	if err := decorateSplitGroupsForViewer(db, groups, viewerUserID); err != nil {
		return err
	}
	*group = groups[0]
	return nil
}

func applySplitGroupViewerPermissions(group *models.SplitGroup, viewerUserID uint) {
	if group == nil {
		return
	}
	group.ViewerCanAddExpense = true
	if group.UserID == viewerUserID {
		group.ViewerRole = "owner"
		group.ViewerCanManage = true
		return
	}
	group.ViewerRole = "member"
	group.ViewerCanManage = false
}

func applySplitGroupListViewerPermissions(groups []models.SplitGroup, viewerUserID uint) {
	for index := range groups {
		applySplitGroupViewerPermissions(&groups[index], viewerUserID)
	}
}

func applySplitBillViewerPermissions(bill *models.SplitBill, viewerUserID uint) {
	if bill == nil {
		return
	}
	canModify := bill.UserID == viewerUserID
	bill.ViewerCanEdit = canModify
	bill.ViewerCanDelete = canModify
	if bill.Group != nil {
		applySplitGroupViewerPermissions(bill.Group, viewerUserID)
	}
}

// decorateSplitBillForViewer is the single-bill form of the restatement.
//
// A failure is swallowed rather than turned into a 500: the bill itself saved,
// and refusing to hand it back over a decoration would lose the write the
// caller just made. The screen falls back to showing no per-person breakdown.
func decorateSplitBillForViewer(db *gorm.DB, bill *models.SplitBill, viewerUserID uint) {
	if bill == nil {
		return
	}
	bills := []models.SplitBill{*bill}
	if err := decorateSplitBillsForViewer(db, bills, viewerUserID); err != nil {
		return
	}
	bill.ViewerShares = bills[0].ViewerShares
}

func applySplitBillListViewerPermissions(bills []models.SplitBill, viewerUserID uint) {
	for index := range bills {
		applySplitBillViewerPermissions(&bills[index], viewerUserID)
	}
}

// validateEntrySplitReferences checks the split attached to a transaction, and
// repairs the ids it can before judging them.
//
// It used to apply a stricter rule than the standalone split composer next to
// it, and rejected two things that composer accepts:
//
//   - A group somebody else owns. Membership of a shared group is exactly the
//     permission to record expenses in it, so "must belong to the current user"
//     was wrong about a group the user was actively splitting with.
//   - The owner's friend rows inside such a group. A member's own friend list
//     never contains them, so every participant in a shared group failed.
//
// The third failure was self-inflicted: merging two duplicate friends archives
// one of them, and a composer opened before the merge still names the archived
// id. All three arrived together as a wall of "must belong to the current
// user" under a Save button, about people plainly on screen, with nothing the
// user could do about any of it.
//
// Stale ids are rewritten in place rather than reported, so the bill this input
// goes on to create is recorded against the surviving row.
func validateEntrySplitReferences(userID uint, input *entrySplitInput) (gin.H, error) {
	fields := gin.H{}
	if input == nil {
		return fields, nil
	}
	if input.GroupID != nil {
		ok, err := userCanAccessActiveSplitGroup(userID, *input.GroupID)
		if err != nil {
			return nil, err
		}
		if !ok {
			fields["split.group_id"] = "must be a group you can access"
		}
	}

	if input.SplitWithGroup {
		// Splitting with whoever joins is the owner's call, because the shares
		// it writes are debts in the owner's own namespace. The participants
		// are worked out from the roster when the bill is written.
		input.Participants = nil
		if len(fields) > 0 || input.GroupID == nil {
			return fields, nil
		}
		var group models.SplitGroup
		if err := database.DB.First(&group, *input.GroupID).Error; err != nil {
			return nil, err
		}
		if group.UserID != userID {
			fields["split.split_with_group"] = "only the group's owner can split an expense with everyone who joins"
		}
		return fields, nil
	}

	for index := range input.Participants {
		if input.Participants[index].FriendID == nil {
			continue
		}
		resolved, err := resolveMergedSplitFriendID(database.DB, userID, *input.Participants[index].FriendID)
		if err != nil {
			return nil, err
		}
		input.Participants[index].FriendID = &resolved
	}

	// Inside a group the rule is the roster — the same one createSplitBill
	// uses — read in the caller's own frame: their friend rows if they own the
	// group, the rows their slot links gave them otherwise. Outside a group
	// there is no roster to check against, so ownership is all there is.
	if input.GroupID != nil {
		rewrite, err := splitGroupLocalFriendRewrite(userID, input.GroupID)
		if err != nil {
			return nil, err
		}
		for index := range input.Participants {
			friendID := input.Participants[index].FriendID
			if friendID == nil {
				continue
			}
			if local, ok := rewrite[*friendID]; ok {
				localID := local
				input.Participants[index].FriendID = &localID
			}
		}
		allowed, err := splitGroupBillableFriendIDs(*input.GroupID, userID)
		if err != nil {
			return nil, err
		}
		for index, participant := range input.Participants {
			if participant.FriendID == nil {
				continue
			}
			if !allowed[*participant.FriendID] {
				fields[fmt.Sprintf("split.participants[%d].friend_id", index)] = "must belong to this group"
			}
		}
		return fields, nil
	}

	for index, participant := range input.Participants {
		if participant.FriendID == nil {
			continue
		}
		ok, err := userOwnsActiveSplitFriend(userID, *participant.FriendID)
		if err != nil {
			return nil, err
		}
		if !ok {
			fields[fmt.Sprintf("split.participants[%d].friend_id", index)] = "must belong to the current user"
		}
	}
	return fields, nil
}

// activeSplitGroupFriendIDs is the set of friend rows a group expense may name.
//
// Joined against the friend rows rather than read from the membership table
// alone, because membership survives archiving: a share recorded against an
// archived friend is money that leaves the payer's side of the ledger and
// arrives nowhere, since buildSplitBalances walks active friends and never
// reaches that participant row.
//
// Scoped to the *owner's* membership rows. A member's expense composer used to
// be able to write membership into somebody else's group, and those strays
// survived every roster rewrite — which only deletes the owner's rows — leaving
// people permanently in a group with no way to take them out. They are excluded
// here so an old stray cannot widen who may be named on a bill.
func activeSplitGroupFriendIDs(groupID uint) (map[uint]bool, error) {
	var group models.SplitGroup
	if err := database.DB.First(&group, groupID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return map[uint]bool{}, nil
		}
		return nil, err
	}
	var friendIDs []uint
	if err := database.DB.Model(&models.SplitGroupMember{}).
		Joins("JOIN split_friends ON split_friends.id = split_group_members.friend_id").
		Where("split_group_members.group_id = ?", groupID).
		Where("split_group_members.user_id = ?", group.UserID).
		Where("split_friends.archived = ?", false).
		Pluck("split_group_members.friend_id", &friendIDs).Error; err != nil {
		return nil, err
	}
	allowed := make(map[uint]bool, len(friendIDs))
	for _, friendID := range friendIDs {
		allowed[friendID] = true
	}
	return allowed, nil
}

// splitGroupBillableFriendIDs is the set of friend rows `userID` may name on a
// bill in `groupID`, expressed in their own frame.
//
// The owner names their own friend rows, because the roster is written in their
// namespace. Everybody else names the rows `split_group_member_links` gave
// them — which is what finally lets a member record that the *owner* owes them,
// rather than only ever being able to name themselves.
func splitGroupBillableFriendIDs(groupID, userID uint) (map[uint]bool, error) {
	var group models.SplitGroup
	if err := database.DB.First(&group, groupID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return map[uint]bool{}, nil
		}
		return nil, err
	}
	if group.UserID == userID {
		return activeSplitGroupFriendIDs(groupID)
	}

	var friendIDs []uint
	if err := database.DB.Model(&models.SplitGroupMemberLink{}).
		Joins("JOIN split_friends ON split_friends.id = split_group_member_links.friend_id").
		Where("split_group_member_links.group_id = ?", groupID).
		Where("split_group_member_links.user_id = ?", userID).
		Where("split_friends.archived = ?", false).
		Pluck("split_group_member_links.friend_id", &friendIDs).Error; err != nil {
		return nil, err
	}
	allowed := make(map[uint]bool, len(friendIDs))
	for _, friendID := range friendIDs {
		allowed[friendID] = true
	}
	return allowed, nil
}

// splitGroupLocalFriendRewrite maps the owner's friend ids onto the caller's
// own rows for one group. Nil when the caller needs no translation.
//
// Members used to be handed the owner's rows to split against, because those
// were the only rows the roster named. Balances never reach them —
// buildSplitBalances walks the friends the viewer owns — so the share was
// written to the database and then shown on no screen at all. Anything still
// holding one, an old bill being edited or an app build from before the links
// existed, is rewritten to the row now standing for the same person, so the
// bill heals on its next save instead of failing validation about somebody
// plainly in the group.
func splitGroupLocalFriendRewrite(userID uint, groupID *uint) (map[uint]uint, error) {
	if groupID == nil {
		return nil, nil
	}
	var group models.SplitGroup
	if err := database.DB.First(&group, *groupID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if group.UserID == userID {
		return nil, nil
	}
	slots, err := splitGroupSlotFriendIDs(database.DB, group.ID, userID)
	if err != nil || len(slots) == 0 {
		return nil, err
	}
	rewrite := make(map[uint]uint, len(slots))
	for slot, localFriendID := range slots {
		ownerSide, parseErr := strconv.ParseUint(slot, 10, 64)
		if parseErr != nil {
			// The owner slot stands for a user, not a friend row, so there is
			// no owner-side id anybody could have been holding.
			continue
		}
		rewrite[uint(ownerSide)] = localFriendID
	}
	return rewrite, nil
}

func createEntrySplitBill(tx *gorm.DB, userID uint, entry models.Entry, input *entrySplitInput) error {
	if input == nil {
		return nil
	}

	friendIDs := make([]uint, 0, len(input.Participants))
	participants := make([]models.SplitParticipant, 0, len(input.Participants))
	for _, participant := range input.Participants {
		friendID := uint(0)
		if participant.FriendID != nil {
			friendID = *participant.FriendID
		} else {
			friend := participant.Friend.toModel(userID)
			if err := tx.Create(&friend).Error; err != nil {
				return err
			}
			friendID = friend.ID
		}
		friendIDs = append(friendIDs, friendID)
		direction := normalizeSplitDirection(participant.Direction)
		if direction == "" {
			direction = splitDirectionFriendOwesUser
		}
		participants = append(participants, models.SplitParticipant{
			UserID:      userID,
			FriendID:    friendID,
			ShareAmount: participant.ShareAmount,
			Direction:   direction,
		})
	}

	groupID := input.GroupID
	if groupID == nil && strings.TrimSpace(input.GroupName) != "" {
		group := models.SplitGroup{UserID: userID, Name: strings.TrimSpace(input.GroupName)}
		if err := tx.Create(&group).Error; err != nil {
			return err
		}
		groupID = &group.ID
	}
	if groupID != nil {
		// Only the group's owner writes its roster. A member splitting into a
		// shared group names people who are already in it, through their own
		// slot links — and adding membership from here wrote rows in the
		// member's name that the owner's roster rewrite can neither see nor
		// remove, leaving ghosts nobody could take out of the group.
		var group models.SplitGroup
		if err := tx.First(&group, *groupID).Error; err != nil {
			return err
		}
		if group.UserID == userID {
			added, err := createSplitGroupMembers(tx, userID, *groupID, friendIDs)
			if err != nil {
				return err
			}
			if err := syncSplitGroupMemberLinks(tx, *groupID); err != nil {
				return err
			}
			// Somebody named here for the first time is now in the group, so
			// its split-with-everyone expenses take them in too.
			if len(added) > 0 {
				if err := resplitGroupSharedBills(tx, *groupID); err != nil {
					return err
				}
			}
		}
	}

	entryID := entry.ID
	// A refund shared with this split came off the bill's total; an edit
	// keeps it off, so the bill still adds up to what the expense cost.
	total := entry.Amount
	if entry.RefundSplit != nil && entry.RefundSplit.Amount < total {
		total -= entry.RefundSplit.Amount
	}
	bill := models.SplitBill{
		UserID:      userID,
		EntryID:     &entryID,
		GroupID:     groupID,
		Title:       entry.Title,
		TotalAmount: total,
		Currency:    entry.Currency,
		Date:        entry.Date,
		Notes:       strings.TrimSpace(input.Notes),
		// Validation only lets the group's owner ask for this.
		SplitWithGroup: input.SplitWithGroup && groupID != nil,
	}
	copyEntryDetailsToSplitBill(&bill, entry)
	if bill.Title == "" {
		bill.Title = "Split transaction"
	}
	if bill.Currency == "" {
		bill.Currency = "INR"
	}
	var existing models.SplitBill
	err := tx.Where("user_id = ? AND entry_id = ?", userID, entry.ID).First(&existing).Error
	if err == nil {
		bill.ID, bill.CreatedAt = existing.ID, existing.CreatedAt
		if err := tx.Where("user_id = ? AND bill_id = ?", userID, bill.ID).Delete(&models.SplitParticipant{}).Error; err != nil {
			return err
		}
		if err := tx.Save(&bill).Error; err != nil {
			return err
		}
	} else if err == gorm.ErrRecordNotFound {
		if err := tx.Create(&bill).Error; err != nil {
			return err
		}
	} else {
		return err
	}
	if bill.SplitWithGroup {
		var group models.SplitGroup
		if err := tx.First(&group, *bill.GroupID).Error; err != nil {
			return err
		}
		return writeGroupShares(tx, bill, group)
	}
	for index := range participants {
		participants[index].BillID = bill.ID
	}
	if len(participants) == 0 {
		return nil
	}
	return tx.Create(&participants).Error
}

func replaceEntrySplitBill(tx *gorm.DB, userID uint, entry models.Entry, input *entrySplitInput) error {
	if input == nil {
		if entry.RefundSplit != nil {
			// No split left for a shared refund to have cut.
			if err := tx.Model(&models.Entry{}).Where("id = ?", entry.ID).
				Update("refund_split", nil).Error; err != nil {
				return err
			}
		}
		return deleteEntrySplitBills(tx, userID, entry.ID)
	}
	return createEntrySplitBill(tx, userID, entry, input)
}

func deleteEntrySplitBills(tx *gorm.DB, userID, entryID uint) error {
	var billIDs []uint
	if err := tx.Model(&models.SplitBill{}).
		Where("user_id = ? AND entry_id = ?", userID, entryID).
		Pluck("id", &billIDs).Error; err != nil {
		return err
	}
	if len(billIDs) == 0 {
		return nil
	}
	if err := tx.Where("user_id = ? AND bill_id IN ?", userID, billIDs).
		Delete(&models.SplitParticipant{}).Error; err != nil {
		return err
	}
	return tx.Where("user_id = ? AND id IN ?", userID, billIDs).
		Delete(&models.SplitBill{}).Error
}

// createSplitGroupMembers returns the friends it actually added, so the caller
// can invite exactly those people and nobody gets told twice when a group is
// saved again with the same roster.
func createSplitGroupMembers(tx *gorm.DB, userID, groupID uint, friendIDs []uint) ([]uint, error) {
	seen := map[uint]bool{}
	members := make([]models.SplitGroupMember, 0, len(friendIDs))
	added := make([]uint, 0, len(friendIDs))
	for _, friendID := range friendIDs {
		if friendID == 0 || seen[friendID] {
			continue
		}
		seen[friendID] = true
		var count int64
		if err := tx.Model(&models.SplitGroupMember{}).
			Where("user_id = ? AND group_id = ? AND friend_id = ?", userID, groupID, friendID).
			Count(&count).Error; err != nil {
			return nil, err
		}
		if count > 0 {
			continue
		}
		members = append(members, models.SplitGroupMember{
			UserID:   userID,
			GroupID:  groupID,
			FriendID: friendID,
		})
		added = append(added, friendID)
	}
	if len(members) == 0 {
		return added, nil
	}
	return added, tx.Create(&members).Error
}

// splitFriendUser finds the account behind a friend row: the recorded link
// first, then the email or phone the owner saved. Returns nil when the row
// stands for somebody who has no Finnri account, or none we can identify.
func splitFriendUser(db *gorm.DB, friend models.SplitFriend) (*models.User, error) {
	if friend.LinkedUserID != nil {
		var linked models.User
		err := db.First(&linked, *friend.LinkedUserID).Error
		if err == nil {
			return &linked, nil
		}
		if err != gorm.ErrRecordNotFound {
			return nil, err
		}
	}

	email := strings.ToLower(strings.TrimSpace(friend.Email))
	phone := friend.PhoneNormalized
	if phone == "" {
		phone = identity.NormalizePhone(friend.Phone)
	}
	if email == "" && phone == "" {
		return nil, nil
	}

	query := db
	switch {
	case email != "" && phone != "":
		query = query.Where("LOWER(email) = ? OR phone_normalized = ?", email, phone)
	case email != "":
		query = query.Where("LOWER(email) = ?", email)
	default:
		query = query.Where("phone_normalized = ?", phone)
	}
	var matched models.User
	err := query.First(&matched).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &matched, nil
}

// inviteSplitGroupMembers raises an invite for each person just added to a
// group and tells whoever has an account about it.
//
// Adding somebody to a group has always been a private bookkeeping act — the
// owner can split against a friend who has never heard of Finnri. What it must
// not do is leave that person unaware that a group now exists in their name, so
// every added friend either gets an invite they can accept or is reported back
// as someone the owner has to reach themselves. Membership still only follows
// acceptance; nothing here grants sight of the group.
func inviteSplitGroupMembers(
	db *gorm.DB,
	owner models.User,
	group models.SplitGroup,
	friendIDs []uint,
) []models.SplitGroupMemberInvite {
	if len(friendIDs) == 0 {
		return nil
	}

	results := make([]models.SplitGroupMemberInvite, 0, len(friendIDs))
	var invite models.SplitGroupInvite
	inviteLoaded := false

	for _, friendID := range friendIDs {
		var friend models.SplitFriend
		if err := db.Where("user_id = ?", owner.ID).First(&friend, friendID).Error; err != nil {
			continue
		}

		result := models.SplitGroupMemberInvite{
			FriendID: friend.ID,
			Name:     fallbackSplitFriendName(friend),
			Status:   models.SplitMemberInviteNoContact,
		}

		targetEmail := strings.ToLower(strings.TrimSpace(friend.Email))
		targetPhone := strings.TrimSpace(friend.Phone)
		invitedUser, err := splitFriendUser(db, friend)
		if err != nil {
			results = append(results, result)
			continue
		}
		// Somebody the owner listed as a friend but who turns out to be the
		// owner's own account cannot be invited to their own group.
		if invitedUser != nil && invitedUser.ID == owner.ID {
			invitedUser = nil
		}
		if invitedUser != nil {
			if targetEmail == "" {
				targetEmail = strings.ToLower(strings.TrimSpace(stringFromPointer(invitedUser.Email)))
			}
			if targetPhone == "" {
				targetPhone = strings.TrimSpace(stringFromPointer(invitedUser.Phone))
			}
		}
		if targetEmail == "" && targetPhone == "" {
			results = append(results, result)
			continue
		}

		if !inviteLoaded {
			loaded, inviteErr := shareableSplitGroupInvite(db, owner.ID, group.ID, time.Now())
			if inviteErr != nil {
				results = append(results, result)
				continue
			}
			invite = loaded
			inviteLoaded = true
		}

		var invitedUserID *uint
		if invitedUser != nil {
			invitedUserID = &invitedUser.ID
		}
		directInvite, inviteErr := getOrCreateSplitGroupDirectInvite(
			db, owner.ID, group.ID, invite.ID, targetEmail, targetPhone, invitedUserID,
		)
		if inviteErr != nil {
			results = append(results, result)
			continue
		}
		if directInvite.FriendID == nil || *directInvite.FriendID != friend.ID {
			directInvite.FriendID = &friend.ID
			_ = db.Save(&directInvite).Error
		}

		result.Status = models.SplitMemberInviteLinkNeeded
		if invitedUser != nil {
			// Record the link now that we know who this row stands for; it is
			// what lets the group tell them apart from the owner's other
			// friends when they accept.
			if friend.LinkedUserID == nil || *friend.LinkedUserID != invitedUser.ID {
				_ = db.Model(&models.SplitFriend{}).
					Where("id = ?", friend.ID).
					Update("linked_user_id", invitedUser.ID).Error
			}
			if err := createNotification(
				invitedUser.ID,
				"split.group_invite.received",
				fmt.Sprintf("Join %s on Finnri", group.Name),
				fmt.Sprintf("%s added you to a split group.", displayNameForUser(owner)),
				splitInvitePath(invite.Token),
			); err == nil {
				result.Status = models.SplitMemberInviteNotified
			}
		}
		results = append(results, result)
	}

	return results
}

func normalizedSplitCurrency(currency string) string {
	if strings.TrimSpace(currency) == "" {
		return "INR"
	}
	return strings.ToUpper(strings.TrimSpace(currency))
}

func normalizeSplitDirection(direction string) string {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case splitDirectionFriendOwesUser:
		return splitDirectionFriendOwesUser
	case splitDirectionUserOwesFriend:
		return splitDirectionUserOwesFriend
	default:
		return ""
	}
}

func normalizeSettlementDirection(direction string) string {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case settlementDirectionFriendPaidUser:
		return settlementDirectionFriendPaidUser
	case settlementDirectionUserPaidFriend:
		return settlementDirectionUserPaidFriend
	default:
		return ""
	}
}

func generateSplitInviteToken() (string, error) {
	bytes := make([]byte, 24)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func getOrCreateSplitGroupDirectInvite(db *gorm.DB, userID, groupID, inviteID uint, targetEmail, targetPhone string, invitedUserID *uint) (models.SplitGroupDirectInvite, error) {
	query := db.Where("user_id = ? AND group_id = ? AND status = ?", userID, groupID, "pending")
	if targetEmail != "" {
		query = query.Where("LOWER(target_email) = ?", strings.ToLower(targetEmail))
	} else {
		query = query.Where("target_phone_normalized = ?", identity.NormalizePhone(targetPhone))
	}

	var directInvite models.SplitGroupDirectInvite
	err := query.First(&directInvite).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return models.SplitGroupDirectInvite{}, err
	}
	if err == nil {
		changed := false
		if directInvite.InviteID != inviteID {
			directInvite.InviteID = inviteID
			changed = true
		}
		if invitedUserID != nil && (directInvite.InvitedUserID == nil || *directInvite.InvitedUserID != *invitedUserID) {
			directInvite.InvitedUserID = invitedUserID
			changed = true
		}
		if changed {
			return directInvite, db.Save(&directInvite).Error
		}
		return directInvite, nil
	}

	directInvite = models.SplitGroupDirectInvite{
		UserID:        userID,
		GroupID:       groupID,
		InviteID:      inviteID,
		TargetEmail:   targetEmail,
		TargetPhone:   targetPhone,
		InvitedUserID: invitedUserID,
		Status:        "pending",
	}
	if err := db.Create(&directInvite).Error; err != nil {
		return models.SplitGroupDirectInvite{}, err
	}
	return directInvite, nil
}

func splitGroupDirectInviteToResponse(invite models.SplitGroupDirectInvite, group models.SplitGroup, owner models.User, webBaseURL string) splitGroupDirectInviteResponse {
	token := invite.Invite.Token
	url := ""
	deepLink := ""
	message := ""
	if token != "" {
		url = splitInviteURL(webBaseURL, token)
		deepLink = splitInviteDeepLink(token)
		message = splitInviteMessage(owner, group, url)
	}
	return splitGroupDirectInviteResponse{
		ID:          invite.ID,
		TargetEmail: invite.TargetEmail,
		TargetPhone: invite.TargetPhone,
		MatchedUser: invite.InvitedUserID != nil,
		URL:         url,
		DeepLink:    deepLink,
		Message:     message,
		Status:      invite.Status,
		Group:       group,
		CreatedAt:   invite.CreatedAt,
	}
}

func splitInviteURL(webBaseURL, token string) string {
	baseURL := strings.TrimRight(strings.TrimSpace(webBaseURL), "/")
	if baseURL == "" || strings.TrimSpace(token) == "" {
		return ""
	}
	return fmt.Sprintf("%s/invite/split/%s", baseURL, token)
}

func (s *Server) webBaseURL() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return s.cfg.WebBaseURL
}

func splitInviteDeepLink(token string) string {
	return fmt.Sprintf("finnri://invite/split/%s", token)
}

func displayNameForUser(user models.User) string {
	if name := user.ShownName(); name != "" {
		return name
	}
	if user.Email != nil && strings.TrimSpace(*user.Email) != "" {
		return strings.TrimSpace(*user.Email)
	}
	if user.Phone != nil && strings.TrimSpace(*user.Phone) != "" {
		return strings.TrimSpace(*user.Phone)
	}
	return "Finnri user"
}

func stringFromPointer(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// splitInviteTargetIdentityQuery is the same identity test as
// splitInviteUserIdentityQuery, against the address an invite was sent to
// rather than the columns of a friend row.
func splitInviteTargetIdentityQuery(user models.User) (string, []any) {
	parts := []string{}
	args := []any{}
	if user.Email != nil && strings.TrimSpace(*user.Email) != "" {
		parts = append(parts, "LOWER(target_email) = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(*user.Email)))
	}
	if user.PhoneNormalized != "" {
		parts = append(parts, "target_phone_normalized = ?")
		args = append(args, user.PhoneNormalized)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

func splitInviteUserIdentityQuery(user models.User) (string, []any) {
	parts := []string{}
	args := []any{}
	if user.Email != nil && strings.TrimSpace(*user.Email) != "" {
		parts = append(parts, "LOWER(email) = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(*user.Email)))
	}
	if user.PhoneNormalized != "" {
		parts = append(parts, "phone_normalized = ?")
		args = append(args, user.PhoneNormalized)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

func userOwnsActiveSplitFriend(userID, friendID uint) (bool, error) {
	var count int64
	err := ownedSplitFriends(database.DB.Model(&models.SplitFriend{}), userID).
		Where("id = ? AND archived = ?", friendID, false).
		Count(&count).Error
	return count == 1, err
}

func userOwnsActiveSplitGroup(userID, groupID uint) (bool, error) {
	var count int64
	err := ownedSplitGroups(database.DB.Model(&models.SplitGroup{}), userID).
		Where("id = ? AND archived = ?", groupID, false).
		Count(&count).Error
	return count == 1, err
}

func userCanAccessActiveSplitGroup(userID, groupID uint) (bool, error) {
	var count int64
	err := database.DB.Model(&models.SplitGroup{}).
		Where("id = ? AND archived = ?", groupID, false).
		Where(
			"user_id = ? OR id IN (?)",
			userID,
			database.DB.Model(&models.SplitGroupUserMember{}).
				Select("group_id").
				Where("user_id = ? AND status = ?", userID, "active"),
		).
		Count(&count).Error
	return count == 1, err
}

func activeSharedSplitGroupIDs(db *gorm.DB, userID uint) ([]uint, error) {
	var ids []uint
	err := db.Model(&models.SplitGroupUserMember{}).
		Where("user_id = ? AND status = ?", userID, "active").
		Pluck("group_id", &ids).Error
	return ids, err
}

func accessibleActiveSplitGroupIDs(db *gorm.DB, userID uint) ([]uint, error) {
	var ids []uint
	err := db.Model(&models.SplitGroup{}).
		Where("archived = ?", false).
		Where(
			"user_id = ? OR id IN (?)",
			userID,
			db.Model(&models.SplitGroupUserMember{}).
				Select("group_id").
				Where("user_id = ? AND status = ?", userID, "active"),
		).
		Pluck("id", &ids).Error
	return ids, err
}

func userOwnsEntry(userID, entryID uint) (bool, error) {
	var count int64
	err := ownedEntries(database.DB.Model(&models.Entry{}), userID).
		Where("id = ?", entryID).
		Count(&count).Error
	return count == 1, err
}

// activeLedgerSettlements scopes settlements to the ledger that still exists.
//
// A settlement recorded inside a group only means anything while that group's
// expenses do. Deleting a group removes its bills, and a settlement left
// applying its full amount against nothing is what made a Splits screen with no
// groups on it report an outstanding balance.
func activeLedgerSettlements(db *gorm.DB, userID uint) *gorm.DB {
	return db.Model(&models.SplitSettlement{}).
		Joins("LEFT JOIN split_groups ON split_groups.id = split_settlements.group_id").
		Where("split_settlements.user_id = ?", userID).
		Where("split_settlements.status <> ?", models.SplitSettlementDenied).
		Where("split_settlements.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false)
}

// splitSettlementHistory is the same scope as activeLedgerSettlements without
// the status filter.
//
// The ledger must not count a denied payment; the feed must still show it. A
// denial moves a balance back, and the row is the only thing on any screen that
// says why — dropping it from history too would leave the person who recorded
// the payment with a number that changed and no account of it anywhere.
func splitSettlementHistory(db *gorm.DB, userID uint) *gorm.DB {
	return db.Model(&models.SplitSettlement{}).
		Joins("LEFT JOIN split_groups ON split_groups.id = split_settlements.group_id").
		Where("split_settlements.user_id = ?", userID).
		Where("split_settlements.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false)
}

func ownedSplitFriends(db *gorm.DB, userID uint) *gorm.DB {
	return db.Where("user_id = ?", userID)
}

func ownedSplitGroups(db *gorm.DB, userID uint) *gorm.DB {
	return db.Where("user_id = ?", userID)
}

func parseUintParam(c *gin.Context, name string) (uint, bool) {
	value, err := strconv.ParseUint(c.Param(name), 10, 32)
	if err != nil || value == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return 0, false
	}
	return uint(value), true
}
