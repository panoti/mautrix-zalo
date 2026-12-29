package connector

import (
	"context"
	"strings"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// People and groups could share a number, so a chat's id says which one it is.
const (
	userPrefix  = "u:"
	groupPrefix = "g:"
)

func portalID(kind model.ThreadType, id model.ID) networkid.PortalID {
	if kind == model.ThreadGroup {
		return networkid.PortalID(groupPrefix + string(id))
	}
	return networkid.PortalID(userPrefix + string(id))
}

func parsePortalID(id networkid.PortalID) (kind model.ThreadType, chat model.ID, ok bool) {
	if chat, found := strings.CutPrefix(string(id), groupPrefix); found && isNumber(chat) {
		return model.ThreadGroup, model.ID(chat), true
	}
	if chat, found := strings.CutPrefix(string(id), userPrefix); found && isNumber(chat) {
		return model.ThreadUser, model.ID(chat), true
	}
	return 0, "", false
}

func isNumber(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// ValidateUserID says whether it looks like a Zalo user.
func (zc *ZaloConnector) ValidateUserID(id networkid.UserID) bool { return isNumber(string(id)) }

// portalKey names a chat. Every account has its own rooms, also for groups.
func (c *ZaloClient) portalKey(kind model.ThreadType, id model.ID) networkid.PortalKey {
	return networkid.PortalKey{ID: portalID(kind, id), Receiver: c.login.ID}
}

func (c *ZaloClient) ownID() model.ID { return model.ID(c.login.ID) }

func (c *ZaloClient) sender(id model.ID) bridgev2.EventSender {
	sender := bridgev2.EventSender{Sender: networkid.UserID(id)}
	if id == c.ownID() {
		sender.IsFromMe, sender.SenderLogin = true, c.login.ID
	}
	return sender
}

// phonePrefix marks messages for which the phone knew only the number of the app that sent them, not the one of Zalo.
const phonePrefix = "c"

func messageID(msgID, cliMsgID model.ID) networkid.MessageID {
	switch {
	case isNumber(string(msgID)) && msgID != "0":
		return networkid.MessageID(msgID)
	case isNumber(string(cliMsgID)) && cliMsgID != "0":
		return networkid.MessageID(phonePrefix + cliMsgID)
	}
	return ""
}

// knownMessage returns under which id a message is in the database, or nothing.
func (c *ZaloClient) knownMessage(ctx context.Context, msgID, cliMsgID model.ID) networkid.MessageID {
	for _, id := range []networkid.MessageID{messageID(msgID, ""), messageID("", cliMsgID)} {
		if id == "" {
			continue
		}
		if found, err := c.connector.Bridge.DB.Message.GetFirstPartByID(ctx, c.login.ID, id); err == nil && found != nil {
			return id
		}
	}
	return ""
}

// newer says whether message a was sent after b. The ids are numbers that only grow.
func newer(a, b model.ID) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}
