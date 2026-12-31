package connector

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// HandleMatrixMessageRemove recalls an own message, or deletes one of someone else in a group you manage.
func (c *ZaloClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return err
	}
	ref, err := reference(msg.TargetMessage, chat)
	if err != nil {
		return err
	}
	if ref.UIDFrom == c.ownID() {
		err = account.Undo(ctx, ref, chat, kind)
	} else if kind == model.ThreadGroup {
		err = account.DeleteMessage(ctx, ref, false, chat, kind)
	} else {
		return errors.New("Zalo can't delete what the other person wrote")
	}
	if err != nil {
		return sendError(err)
	}
	// Zalo still sends it when asked for missed messages.
	c.changeMetadata(func(meta *UserLoginMetadata) { meta.addRecalled(ref.MsgID) })
	return nil
}

const (
	seenPerCall = 50
	// longestUnread is how far back messages are marked as seen in a chat that was never read here.
	longestUnread = 7 * 24 * time.Hour
)

// HandleMatrixReadReceipt shows the others that their messages were read.
func (c *ZaloClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if !c.connector.Config.SendSeen {
		return nil
	}
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return err
	}
	from := msg.LastRead
	if oldest := msg.ReadUpTo.Add(-longestUnread); from.Before(oldest) {
		from = oldest
	}
	messages, err := c.connector.Bridge.DB.Message.GetMessagesBetweenTimeQuery(ctx, msg.Portal.PortalKey, from, msg.ReadUpTo)
	if err != nil {
		return err
	}
	slices.SortFunc(messages, func(a, b *database.Message) int { return a.Timestamp.Compare(b.Timestamp) })
	var seen []model.MessageRef
	for _, message := range messages {
		ref, err := reference(message, chat)
		if err != nil || ref.UIDFrom == c.ownID() || strings.HasPrefix(ref.MsgType, "phone.") {
			continue
		}
		if kind == model.ThreadUser {
			ref.IDTo = c.ownID()
			if ref.UIDFrom != chat {
				continue
			}
		}
		seen = append(seen, ref)
	}
	if len(seen) == 0 {
		return nil
	}
	return account.SendSeenEvent(ctx, seen[max(0, len(seen)-seenPerCall):], kind)
}

// typingRepeat is how often to say that someone still types. Apps stop to show it after some seconds.
const typingRepeat = 5 * time.Second

// HandleMatrixTyping shows the others that you are typing. There is no way to say that you stopped.
func (c *ZaloClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !msg.IsTyping || msg.Type != bridgev2.TypingTypeText {
		return nil
	}
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil || chat == account.SendToMeID() {
		return err
	}
	return account.SendTypingEvent(ctx, chat, kind, 0)
}

var errNotGroup = errors.New("only groups have a name and a picture of their own in Zalo")

// HandleMatrixRoomName renames a group.
func (c *ZaloClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return false, err
	}
	if kind != model.ThreadGroup {
		return false, errNotGroup
	}
	name := strings.TrimSpace(msg.Content.Name)
	if name == "" {
		return false, errors.New("a group needs a name")
	}
	if err := account.ChangeGroupName(ctx, name, chat); err != nil {
		return false, sendError(err)
	}
	msg.Portal.Name, msg.Portal.NameSet = name, true
	return true, nil
}

// HandleMatrixRoomAvatar changes the picture of a group.
func (c *ZaloClient) HandleMatrixRoomAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return false, err
	}
	if kind != model.ThreadGroup {
		return false, errNotGroup
	}
	if msg.Content.URL == "" {
		return false, errors.New("the picture of a group can't be removed in Zalo")
	}
	data, err := c.connector.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.MSC3414File)
	if err != nil {
		return false, err
	}
	if width, _ := pictureSize(data); width == 0 {
		return false, errors.New("the picture must be a JPEG or a PNG")
	}
	ending := strings.TrimPrefix(sniff(data), "image/")
	if err := account.ChangeGroupAvatar(ctx, model.AttachmentSource{Name: "avatar." + ending, Data: data}, chat); err != nil {
		return false, sendError(err)
	}
	msg.Portal.AvatarMXC, msg.Portal.AvatarHash, msg.Portal.AvatarSet = msg.Content.URL, sha256.Sum256(data), true
	return true, nil
}

// ResolveIdentifier finds a person by phone number or by the number of their account, for the command start-chat.
func (c *ZaloClient) ResolveIdentifier(ctx context.Context, identifier string, _ bool) (*bridgev2.ResolveIdentifierResponse, error) {
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	wanted := strings.NewReplacer(" ", "", ".", "", "-", "", "(", "", ")", "").Replace(identifier)
	digits := strings.TrimPrefix(wanted, "+")
	if !isNumber(digits) {
		return nil, errors.New("that is neither a phone number nor the number of a Zalo account. To find a friend by name, use open")
	}
	if len(digits) > 15 { // longer than any phone number
		found, err := findUser(ctx, account, model.ID(digits))
		if err != nil {
			return nil, err
		}
		return c.found(model.ID(digits), found), nil
	}
	user, err := account.FindUser(ctx, digits, model.AvatarLarge)
	if err != nil {
		return nil, err
	}
	if user.UID == "" {
		return nil, errors.New("Zalo finds nobody with this number, or they don't want to be found by it")
	}
	return c.found(user.UID, person{cmp.Or(user.DisplayName, user.ZaloName), user.Avatar}), nil
}

func (c *ZaloClient) found(id model.ID, p person) *bridgev2.ResolveIdentifierResponse {
	info := c.directChat(id)
	if !c.hasRoom(model.ThreadUser, id) {
		info.UserLocal = c.localOf(portalID(model.ThreadUser, id))
	}
	return &bridgev2.ResolveIdentifierResponse{
		UserID: networkid.UserID(id), UserInfo: p.info(),
		Chat: &bridgev2.CreateChatResponse{PortalKey: c.portalKey(model.ThreadUser, id), PortalInfo: info},
	}
}

// SearchUsers finds friends by name.
func (c *ZaloClient) SearchUsers(ctx context.Context, query string) ([]*bridgev2.ResolveIdentifierResponse, error) {
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	friends, err := account.GetAllFriends(ctx, api.GetAllFriendsOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get the friends: %w", err)
	}
	var results []*bridgev2.ResolveIdentifierResponse
	for _, friend := range friends {
		if strings.Contains(simplify(friend.DisplayName), simplify(strings.TrimSpace(query))) {
			results = append(results, c.found(friend.UserID, person{strings.TrimSpace(friend.DisplayName), friend.Avatar}))
		}
	}
	return results, nil
}
