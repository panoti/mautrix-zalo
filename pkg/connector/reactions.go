package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
)

// queueReaction hands over a reaction from Zalo. People can have more than one on a message, but only take back all of
// them at once.
func (c *ZaloClient) queueReaction(r *model.Reaction) {
	kind := model.ThreadUser
	if r.IsGroup {
		kind = model.ThreadGroup
	}
	icon := r.Data.Content.RIcon
	for _, target := range r.Data.Content.RMsg {
		id := cmp.Or(c.knownMessage(c.connector.Bridge.BackgroundCtx, target.GMsgID, target.CMsgID), messageID(target.GMsgID, target.CMsgID))
		if id == "" || r.IsSelf && c.echoes.seen(echoOfReaction(target.GMsgID, model.ReactionIcon(icon))) {
			continue
		}
		if icon == "" {
			c.send(&simplevent.ReactionSync{
				EventMeta:     c.existing(bridgev2.RemoteEventReactionSync, kind, r.ThreadID, r.Data.UIDFrom, r.Data.TS.Time()),
				TargetMessage: id,
				Reactions: &bridgev2.ReactionSyncData{Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{
					networkid.UserID(r.Data.UIDFrom): {HasAllReactions: true},
				}},
			})
			continue
		}
		c.send(&simplevent.Reaction{
			EventMeta:     c.existing(bridgev2.RemoteEventReaction, kind, r.ThreadID, r.Data.UIDFrom, r.Data.TS.Time()),
			TargetMessage: id,
			Emoji:         msgconv.ReactionToMatrix(icon),
			EmojiID:       networkid.EmojiID(icon),
		})
	}
}

// PreHandleMatrixReaction says which reaction of Zalo is meant.
func (c *ZaloClient) PreHandleMatrixReaction(_ context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	emoji := msg.Content.RelatesTo.Key
	icon, ok := msgconv.ReactionToZalo(emoji)
	if !ok {
		return bridgev2.MatrixReactionPreResponse{}, bridgev2.WrapErrorInStatus(fmt.Errorf("Zalo has no reaction like %s", emoji)).
			WithIsCertain(true).WithSendNotice(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	}
	return bridgev2.MatrixReactionPreResponse{SenderID: networkid.UserID(c.login.ID), EmojiID: networkid.EmojiID(icon), Emoji: emoji}, nil
}

// HandleMatrixReaction reacts in Zalo.
func (c *ZaloClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	return &database.Reaction{}, c.react(ctx, msg.Portal, msg.TargetMessage, model.ReactionIcon(msg.PreHandleResp.EmojiID))
}

// HandleMatrixReactionRemove takes a reaction back. Zalo only knows how to take back all, so the others are made again.
func (c *ZaloClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	removed := msg.TargetReaction
	if removed.SenderID != networkid.UserID(c.login.ID) {
		return errors.New("only your own reactions can be taken back in Zalo")
	}
	db := c.connector.Bridge.DB
	target, err := db.Message.GetPartByID(ctx, c.login.ID, removed.MessageID, removed.MessagePartID)
	if err != nil || target == nil {
		return cmp.Or(err, errors.New("the message of that reaction is missing"))
	}
	all, err := db.Reaction.GetAllToMessageBySender(ctx, c.login.ID, removed.MessageID, removed.SenderID)
	if err != nil {
		return err
	}
	icons := []model.ReactionIcon{model.ReactionNone}
	for _, other := range all {
		if other.EmojiID != removed.EmojiID {
			icons = append(icons, model.ReactionIcon(other.EmojiID))
		}
	}
	return c.react(ctx, msg.Portal, target, icons...)
}

func (c *ZaloClient) react(ctx context.Context, portal *bridgev2.Portal, target *database.Message, icons ...model.ReactionIcon) error {
	kind, chat, account, err := c.reach(portal)
	if err != nil {
		return err
	}
	ref, err := reference(target, chat)
	if err != nil {
		return err
	}
	c.sending.Lock()
	defer c.sending.Unlock()
	for _, icon := range icons {
		key := echoOfReaction(ref.MsgID, icon)
		c.echoes.expect(key)
		_, err := account.AddReaction(ctx, icon, ref, chat, kind)
		time.Sleep(sendPause)
		if err != nil {
			c.echoes.seen(key)
			return sendError(err)
		}
	}
	return nil
}

// reach returns the chat of a room and the account to use for it.
func (c *ZaloClient) reach(portal *bridgev2.Portal) (kind model.ThreadType, chat model.ID, account Account, err error) {
	kind, chat, ok := parsePortalID(portal.ID)
	if !ok {
		return 0, "", nil, fmt.Errorf("not a Zalo chat: %s", portal.ID)
	}
	account, err = c.connected()
	return kind, chat, account, err
}

// reference names a message the way Zalo wants it.
func reference(message *database.Message, chat model.ID) (model.MessageRef, error) {
	meta, ok := message.Metadata.(*MessageMetadata)
	if !ok || meta.CliMsgID == "" {
		return model.MessageRef{}, errors.New("the details of that message from Zalo are missing")
	}
	if strings.HasPrefix(string(message.ID), phonePrefix) {
		return model.MessageRef{}, errors.New("that message has no number of Zalo's")
	}
	return model.MessageRef{
		MsgID: model.ID(message.ID), CliMsgID: model.ID(meta.CliMsgID), UIDFrom: model.ID(message.SenderID), IDTo: chat,
		MsgType: meta.MsgType,
	}, nil
}
