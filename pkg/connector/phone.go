package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
)

// phone is the state of getting the latest chats from the phone. Old messages can't be put before newer ones, so new
// messages of chats that have no room yet wait until the phone is done.
type phone struct {
	mu      sync.Mutex
	wanted  bool // ask the phone as soon as there is a connection
	running bool
	waiting []*model.Message
}

var cmdSync = &commands.FullHandler{
	Name: "sync",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Get the latest chats and their messages from your phone. Chats that have messages here stay as they are.",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		client := ce.User.GetDefaultLogin().Client.(*ZaloClient)
		account, err := client.connected()
		switch {
		case client.connector.Config.SyncChats == 0:
			ce.Reply("This is turned off in the settings of the bridge (`network.sync_chats`).")
		case err != nil:
			ce.Reply("There is no connection to Zalo right now.")
		case !client.startPhoneSync(account):
			ce.Reply("Your phone is being asked already.")
		default:
			ce.Reply("Asking your phone for its latest chats. Keep Zalo open there.")
		}
	},
}

// startPhoneSync runs in the background. It returns false if it runs already.
func (c *ZaloClient) startPhoneSync(account Account) bool {
	c.phone.mu.Lock()
	defer c.phone.mu.Unlock()
	if c.phone.running {
		return false
	}
	c.phone.running = true
	go func() {
		ctx, cancel := context.WithTimeout(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx), 2*time.Hour)
		defer cancel()
		said := c.phoneSync(ctx, account)
		c.releaseWaiting()
		c.tell(ctx, said)
	}()
	return true
}

func (c *ZaloClient) releaseWaiting() {
	c.phone.mu.Lock()
	defer c.phone.mu.Unlock()
	waiting := c.phone.waiting
	c.phone.running, c.phone.waiting = false, nil
	for _, m := range waiting {
		c.queueMessage(m)
	}
}

// waitForPhone keeps a message back if its chat may get older messages from the phone soon.
func (c *ZaloClient) waitForPhone(m *model.Message) bool {
	c.phone.mu.Lock()
	defer c.phone.mu.Unlock()
	if !c.phone.running {
		return false
	}
	sameChat := func(other *model.Message) bool { return other.Type == m.Type && other.ThreadID == m.ThreadID }
	if !slices.ContainsFunc(c.phone.waiting, sameChat) && c.hasRoom(m.Type, m.ThreadID) {
		return false
	}
	c.phone.waiting = append(c.phone.waiting, m)
	return true
}

func (c *ZaloClient) hasRoom(kind model.ThreadType, chat model.ID) bool {
	portal, err := c.connector.Bridge.GetExistingPortalByKey(c.connector.Bridge.BackgroundCtx, c.portalKey(kind, chat))
	return err == nil && portal != nil && portal.MXID != ""
}

// tell writes to the owner in the room where they talk to the bridge.
func (c *ZaloClient) tell(ctx context.Context, text string) {
	room, err := c.login.User.GetManagementRoom(ctx)
	if err == nil {
		content := format.RenderMarkdown(text, true, false)
		content.MsgType = event.MsgNotice
		_, err = c.connector.Bridge.Bot.SendMessage(ctx, room, event.EventMessage, &event.Content{Parsed: content}, nil)
	}
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to write to the owner")
	}
}

// phoneSync gets the chats and opens their rooms. It returns what to say about it.
func (c *ZaloClient) phoneSync(ctx context.Context, account Account) string {
	log := c.login.Log
	said := map[api.SyncDeviceStatus]bool{}
	answer, err := account.SyncMessages(ctx, api.SyncMessagesOptions{
		MaxConversations: c.connector.Config.SyncChats,
		BatchTimeout:     time.Minute,
		OnProgress: func(p api.SyncProgress) {
			log.Info().Int("device_status", int(p.DeviceStatus)).Int("chats", p.Conversations).Int("done", p.Done).
				Int("messages", p.Messages).Msg("Getting chats from the phone")
			if said[p.DeviceStatus] {
				return
			}
			said[p.DeviceStatus] = true
			switch p.DeviceStatus {
			case api.SyncDeviceIdle:
				c.tell(ctx, "Open Zalo on your phone, it has to send the chats.")
			case api.SyncDeviceWaitingConfirm:
				c.tell(ctx, "Your phone asks whether to sync its messages. Say yes there.")
			}
		},
	})
	if err != nil {
		log.Err(err).Msg("Failed to get chats from the phone")
		return phoneError(err)
	}
	log.Info().Int("chats", len(answer.Conversations)).Int("failed_parts", answer.Failed).
		Any("shapes", shapes(answer.Conversations)).Msg("Got chats from the phone")
	c.tell(ctx, "Got the latest chats from your phone. Making their rooms now.")
	opened, kept, err := c.openSynced(ctx, account, answer.Conversations)
	if err != nil {
		log.Err(err).Msg("Failed to open the chats from the phone")
		return fmt.Sprintf("Failed to make all rooms: %v. %d are done. Send `sync` to go on.", err, opened)
	}
	result := fmt.Sprintf("Done: %d chats have their room now.", opened)
	if kept > 0 {
		result += fmt.Sprintf(" %d had messages here already and stay as they are.", kept)
	}
	if answer.Failed > 0 {
		result += " The phone couldn't send some of the messages."
	}
	return result
}

func phoneError(err error) string {
	var why string
	switch {
	case errors.Is(err, zca.ErrSyncDeclined):
		why = "The sync was declined on your phone."
	case errors.Is(err, zca.ErrSyncNotConfirmed):
		why = "Nobody said yes on your phone in time."
	case errors.Is(err, zca.ErrSyncNoAnswer):
		why = "Your phone didn't answer. Open Zalo there."
	default:
		why = fmt.Sprintf("Failed to get the latest chats from your phone: %v.", err)
	}
	return why + " Send `sync` to try again. Without it, a chat gets its room with its next message."
}

const roomTimeout = 15 * time.Minute // its photos and files are copied too

// openSynced makes the rooms. The chat with the newest message comes last, so that it is on top in every app. One room
// after the other: the framework isn't safe when two new rooms have the same person, and Zalo gets fewer calls at once.
func (c *ZaloClient) openSynced(ctx context.Context, account Account, chats []api.SyncedConversation) (opened, kept int, err error) {
	var groups, people []model.ID
	chats = slices.DeleteFunc(slices.Clone(chats), func(chat api.SyncedConversation) bool {
		return !isNumber(string(chat.ThreadID)) || chat.Type == model.ThreadUser && !slices.ContainsFunc(chat.Messages, usable)
	})
	for _, chat := range chats {
		if chat.Type == model.ThreadGroup {
			groups = append(groups, chat.ThreadID)
		} else {
			people = append(people, chat.ThreadID)
		}
	}
	details := map[model.ID]api.GroupInfoEntry{}
	if len(groups) > 0 {
		answer, err := account.GetGroupInfo(ctx, groups...)
		if err != nil {
			return 0, 0, err
		}
		details = answer.GridInfoMap
	}
	names, err := findUsers(ctx, account, people...)
	if err != nil {
		return 0, 0, err
	}
	for _, chat := range slices.Backward(chats) {
		key := c.portalKey(chat.Type, chat.ThreadID)
		last, err := c.connector.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, key, time.Now().Add(time.Minute))
		if err != nil {
			return opened, kept, err
		}
		if last != nil {
			kept++
			continue
		}
		var info *bridgev2.ChatInfo
		if chat.Type == model.ThreadGroup {
			group, ok := details[chat.ThreadID]
			if !ok {
				continue // not in it any more
			}
			info = c.groupChat(ctx, account, group)
		} else {
			info = c.directChat(chat.ThreadID)
			if found, ok := names[chat.ThreadID]; ok {
				other := info.Members.MemberMap[networkid.UserID(chat.ThreadID)]
				other.UserInfo = found.info()
				info.Members.MemberMap.Set(other)
			}
		}
		made := make(chan bool, 1)
		c.send(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync, PortalKey: key, Sender: c.sender(c.ownID()), CreatePortal: true,
				PostHandleFunc: func(_ context.Context, portal *bridgev2.Portal) { made <- portal.MXID != "" },
			},
			ChatInfo:        info,
			LatestMessageTS: chat.LastTS.Time(),
			CheckNeedsBackfillFunc: func(_ context.Context, latest *database.Message) (bool, error) {
				return latest == nil, nil
			},
			BundledBackfillData: chat.Messages,
		})
		select {
		case ok := <-made:
			if ok {
				opened++
			}
		case <-time.After(roomTimeout):
			c.login.Log.Warn().Str("portal_id", string(key.ID)).Msg("A room takes long to make, going on with the next one")
		case <-ctx.Done():
			return opened, kept, ctx.Err()
		}
	}
	return opened, kept, nil
}

// usable says whether a message can get a place here. One of a person that Zalo doesn't know has no sender.
func usable(m api.SyncedMessage) bool {
	return !m.Recalled && messageID(m.Data.MsgID, m.Data.CliMsgID) != "" && isNumber(string(m.Data.UIDFrom))
}

// shapes counts the kinds of messages, for the log. It has names of fields, never what is in them.
func shapes(chats []api.SyncedConversation) map[string]int {
	count := map[string]int{}
	for _, chat := range chats {
		if !isNumber(string(chat.ThreadID)) {
			count["chat without id"]++
		}
		for _, m := range chat.Messages {
			shape := m.Data.MsgType
			if content, ok := m.Data.Content.Attachment(); ok {
				shape += " object " + content.Action + " params(" + strings.Join(fieldNames(content.Params), ",") + ")"
				if content.Href != "" {
					shape += " href"
				}
			} else if m.Data.Content.Text == "" {
				shape += " empty"
			}
			if m.Data.MsgID == "" || m.Data.MsgID == "0" {
				shape += " no-id"
				if m.IsSelf {
					shape += " self"
				}
			}
			if m.Data.UIDFrom == "" {
				shape += " no-sender"
			}
			count[shape]++
		}
	}
	return count
}

// signalFields describes a signal of the phone for the log: the names of its fields, and the values of those that are
// only codes and counters.
func signalFields(data model.JSONText) []string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return []string{"not an object"}
	}
	var found []string
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		value := string(fields[name])
		switch name {
		case "idx", "isLast", "err", "errorCode", "batchType", "status", "user_action":
			value = value[:min(len(value), 12)]
		default:
			switch value[0] {
			case '"':
				value = "text"
			case '{':
				value = "object"
			case '[':
				value = "list"
			default:
				value = "value"
			}
		}
		found = append(found, name+"="+value)
	}
	return found
}

func syncedMessages(list []api.SyncedMessage) (messages []*model.Message) {
	for i := range list {
		if usable(list[i]) {
			messages = append(messages, &list[i].Message)
		}
	}
	return messages
}

func fieldNames(object string) []string {
	var fields map[string]any
	if json.Unmarshal([]byte(object), &fields) != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(fields))
}
