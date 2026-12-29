package connector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// GetCapabilities tells the apps what can be sent to a chat.
func (c *ZaloClient) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	features := &event.RoomFeatures{
		ID: "com.github.panoti.zalo.capabilities.1",
		Formatting: event.FormattingFeatureMap{
			event.FmtBold: event.CapLevelFullySupported, event.FmtItalic: event.CapLevelFullySupported,
			event.FmtUnderline: event.CapLevelFullySupported, event.FmtStrikethrough: event.CapLevelFullySupported,
			event.FmtBlockquote: event.CapLevelPartialSupport, event.FmtInlineLink: event.CapLevelPartialSupport,
			event.FmtUnorderedList: event.CapLevelPartialSupport, event.FmtOrderedList: event.CapLevelPartialSupport,
		},
		Reply: event.CapLevelFullySupported,
		Edit:  event.CapLevelRejected,
	}
	if kind, _, _ := parsePortalID(portal.ID); kind == model.ThreadGroup {
		features.ID += "+group"
		features.Formatting[event.FmtUserLink] = event.CapLevelFullySupported
		features.Formatting[event.FmtAtRoomMention] = event.CapLevelFullySupported
	}
	return features
}

// sendPause keeps two messages apart.
const sendPause = 300 * time.Millisecond

// HandleMatrixMessage sends a message to Zalo.
func (c *ZaloClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
	default:
		return nil, bridgev2.WrapErrorInStatus(errors.New("only texts can be sent to Zalo so far")).
			WithIsCertain(true).WithSendNotice(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	}
	kind, chat, ok := parsePortalID(msg.Portal.ID)
	if !ok {
		return nil, fmt.Errorf("not a Zalo chat: %s", msg.Portal.ID)
	}
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	text := c.toZalo(ctx, msg.Content)
	content := model.MessageContent{Msg: text.Text, Styles: text.Styles}
	if kind == model.ThreadGroup {
		content.Mentions = text.Mentions
	}
	if msg.ReplyTo != nil {
		content.Quote, err = c.quote(ctx, msg.Portal, msg.ReplyTo)
		if err != nil {
			// The words matter more than what they answer.
			c.login.Log.Err(err).Msg("Sending a reply without its quote")
		}
	}

	c.sending.Lock()
	defer c.sending.Unlock()
	answer, err := account.SendMessage(ctx, content, chat, kind)
	time.Sleep(sendPause)
	if err != nil {
		status := bridgev2.WrapErrorInStatus(err).WithSendNotice(true).WithErrorAsMessage()
		if _, refused := errors.AsType[*zca.APIError](err); refused {
			status = status.WithIsCertain(true).WithStatus(event.MessageStatusFail)
		}
		return nil, status
	}
	if answer.Message == nil || answer.Message.MsgID == "" {
		return nil, errors.New("Zalo didn't say whether it sent the message")
	}
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{
		ID: networkid.MessageID(answer.Message.MsgID), SenderID: networkid.UserID(c.login.ID), Timestamp: time.Now(),
		Metadata: &MessageMetadata{},
	}}, nil
}

func (c *ZaloClient) toZalo(ctx context.Context, content *event.MessageEventContent) msgconv.Text {
	return msgconv.ToZalo(content, func(user id.UserID) (model.ID, string, bool) {
		if user == c.login.UserMXID {
			return c.ownID(), c.login.RemoteName, true
		}
		uid, ok := c.connector.Bridge.Matrix.ParseGhostMXID(user)
		if !ok {
			return "", "", false
		}
		ghost, err := c.connector.Bridge.GetExistingGhostByID(ctx, uid)
		if err != nil || ghost == nil || ghost.Name == "" {
			return "", "", false
		}
		return model.ID(uid), ghost.Name, true
	})
}

// quote describes the message that is replied to. Zalo wants its text again, which only Matrix has.
func (c *ZaloClient) quote(ctx context.Context, portal *bridgev2.Portal, target *database.Message) (*model.Quote, error) {
	meta, ok := target.Metadata.(*MessageMetadata)
	if !ok || meta.CliMsgID == "" {
		return nil, errors.New("the details of that message from Zalo are missing")
	}
	if strings.HasPrefix(string(target.ID), phonePrefix) {
		return nil, errors.New("Zalo's number of that message is not known")
	}
	quote := &model.Quote{
		MsgType: meta.MsgType, UIDFrom: model.ID(target.SenderID), MsgID: model.ID(target.ID),
		CliMsgID: model.ID(meta.CliMsgID), TS: model.Timestamp(meta.TS), TTL: meta.TTL,
	}
	if len(meta.Content) > 0 {
		quote.Content.Object = meta.Content
		return quote, nil
	}
	original, err := portal.Bridge.Bot.GetEvent(ctx, portal.MXID, target.MXID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the message replied to: %w", err)
	}
	content, ok := original.Content.Parsed.(*event.MessageEventContent)
	if !ok || content.Body == "" {
		return nil, errors.New("the message replied to has no text")
	}
	quote.Content.Text = c.toZalo(ctx, content).Text
	return quote, nil
}
