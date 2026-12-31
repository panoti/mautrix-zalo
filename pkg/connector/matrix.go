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

func files(level event.CapabilitySupportLevel, maxSize int64, caption event.CapabilitySupportLevel, types ...string) *event.FileFeatures {
	features := &event.FileFeatures{MimeTypes: map[string]event.CapabilitySupportLevel{}, Caption: caption, MaxSize: maxSize}
	for _, each := range types {
		features.MimeTypes[each] = level
	}
	return features
}

// GetCapabilities tells the apps what can be sent to a chat. Change the ID with every change here.
func (c *ZaloClient) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	const full, partial = event.CapLevelFullySupported, event.CapLevelPartialSupport
	size := c.maxFile()
	pictures := files(full, size, full, "image/jpeg", "image/png", "image/webp", "image/gif")
	pictures.MimeTypes["image/*"] = partial
	videos := files(full, size, full, "video/mp4", "video/quicktime")
	videos.MimeTypes["video/*"] = partial // as a file
	features := &event.RoomFeatures{
		ID: fmt.Sprintf("com.github.panoti.zalo.capabilities.2+%d", size>>20),
		Formatting: event.FormattingFeatureMap{
			event.FmtBold: full, event.FmtItalic: full, event.FmtUnderline: full, event.FmtStrikethrough: full,
			event.FmtBlockquote: partial, event.FmtInlineLink: partial, event.FmtUnorderedList: partial, event.FmtOrderedList: partial,
		},
		File: event.FileFeatureMap{
			event.MsgImage:      pictures,
			event.MsgVideo:      videos,
			event.MsgAudio:      files(full, size, partial, "*/*"),
			event.MsgFile:       files(full, size, partial, "*/*"),
			event.CapMsgVoice:   files(full, size, partial, "*/*"),
			event.CapMsgGIF:     videos,
			event.CapMsgSticker: files(partial, size, full, "*/*"),
		},
		LocationMessage:     partial,
		Reply:               full,
		Edit:                event.CapLevelRejected,
		Delete:              full,
		Reaction:            full,
		AllowedReactions:    msgconv.Reactions(),
		ReadReceipts:        c.connector.Config.SendSeen,
		TypingNotifications: true,
	}
	if kind, _, _ := parsePortalID(portal.ID); kind == model.ThreadGroup {
		features.ID += "+group"
		features.Formatting[event.FmtUserLink] = full
		features.Formatting[event.FmtAtRoomMention] = full
		features.State = event.StateFeatureMap{
			event.StateRoomName.Type: {Level: full}, event.StateRoomAvatar.Type: {Level: full},
		}
	}
	return features
}

// sendPause keeps two messages apart.
const sendPause = 300 * time.Millisecond

// HandleMatrixMessage sends a message to Zalo.
func (c *ZaloClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return nil, err
	}
	var send func() (model.ID, error)
	switch msg.Content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote, event.MsgLocation:
		var content model.MessageContent
		if msg.Content.MsgType == event.MsgLocation {
			content.Msg = placeText(msg.Content)
		} else {
			text := c.toZalo(ctx, msg.Content)
			content.Msg, content.Styles = text.Text, text.Styles
			if kind == model.ThreadGroup {
				content.Mentions = text.Mentions
			}
		}
		if msg.ReplyTo != nil {
			content.Quote, err = c.quote(ctx, msg.Portal.MXID, msg.ReplyTo)
			if err != nil {
				// The words matter more than what they answer.
				c.login.Log.Err(err).Msg("Sending a reply without its quote")
			}
		}
		send = func() (model.ID, error) {
			answer, err := account.SendMessage(ctx, content, chat, kind)
			if err != nil || answer.Message == nil {
				return "", err
			}
			return answer.Message.MsgID, nil
		}
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile, event.CapMsgSticker:
		send = func() (model.ID, error) { return c.sendMedia(ctx, account, msg.Content, chat, kind) }
	default:
		return nil, bridgev2.WrapErrorInStatus(fmt.Errorf("Zalo has nothing like %s", msg.Content.MsgType)).
			WithIsCertain(true).WithSendNotice(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	}

	c.sending.Lock()
	defer c.sending.Unlock()
	sent, err := send()
	time.Sleep(sendPause)
	if err != nil {
		return nil, sendError(err)
	}
	if sent == "" {
		return nil, errors.New("Zalo didn't say whether it sent the message")
	}
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{
		ID: networkid.MessageID(sent), SenderID: networkid.UserID(c.login.ID), Timestamp: time.Now(),
		Metadata: &MessageMetadata{},
	}}, nil
}

// notSent is a problem before anything went to Zalo, so it is certain that nobody got the message.
type notSent struct{ error }

func (e notSent) Unwrap() error { return e.error }

// sendError makes the bot tell what went wrong.
func sendError(err error) error {
	status := bridgev2.WrapErrorInStatus(err).WithSendNotice(true).WithErrorAsMessage()
	_, refused := errors.AsType[*zca.APIError](err)
	if _, kept := errors.AsType[notSent](err); refused || kept {
		status = status.WithIsCertain(true).WithStatus(event.MessageStatusFail)
	}
	return status
}

// placeText is a link to a map: Zalo has no call to send a place.
func placeText(content *event.MessageEventContent) string {
	where, _, _ := strings.Cut(strings.TrimPrefix(content.GeoURI, "geo:"), ";")
	words := "📍 " + strings.TrimSpace(content.Body)
	if strings.Contains(content.Body, "geo:") || strings.TrimSpace(content.Body) == "" {
		words = "📍" // apps without a name for the place repeat the address
	}
	return words + "\nhttps://maps.google.com/?q=" + where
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

// errNoZaloID is shown to the owner.
var errNoZaloID = errors.New("the phone sent that message without its ID, so this only works in the Zalo app")

// quote describes a message to reply to or to pin. Zalo wants its text again, which only Matrix has.
func (c *ZaloClient) quote(ctx context.Context, room id.RoomID, target *database.Message) (*model.Quote, error) {
	meta, ok := target.Metadata.(*MessageMetadata)
	if !ok || meta.CliMsgID == "" {
		return nil, errors.New("the details of that message from Zalo are missing")
	}
	if strings.HasPrefix(string(target.ID), phonePrefix) {
		return nil, errNoZaloID
	}
	quote := &model.Quote{
		MsgType: meta.MsgType, UIDFrom: model.ID(target.SenderID), MsgID: model.ID(target.ID),
		CliMsgID: model.ID(meta.CliMsgID), TS: model.Timestamp(meta.TS), TTL: meta.TTL,
	}
	if len(meta.Content) > 0 {
		quote.Content.Object = meta.Content
		return quote, nil
	}
	original, err := c.connector.Bridge.Bot.GetEvent(ctx, room, target.MXID)
	if err != nil {
		return nil, fmt.Errorf("failed to read that message: %w", err)
	}
	content, ok := original.Content.Parsed.(*event.MessageEventContent)
	if !ok || content.Body == "" {
		return nil, errors.New("that message has no text")
	}
	quote.Content.Text = c.toZalo(ctx, content).Text
	return quote, nil
}
