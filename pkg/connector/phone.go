package connector

import (
	"cmp"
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
		reply, wanted := client.answerSync()
		ce.Reply("%s", reply)
		if wanted {
			client.phone.mu.Lock()
			client.phone.wanted = true
			client.phone.mu.Unlock()
			if client.isUp() {
				client.syncIfWanted()
			}
		}
	},
}

// answerSync says what happens after the command, and whether the phone is to be asked: now, or when there is a connection.
func (c *ZaloClient) answerSync() (reply string, wanted bool) {
	c.phone.mu.Lock()
	running := c.phone.running
	c.phone.mu.Unlock()
	c.mu.Lock()
	up, trying, paused := c.link.up && c.account != nil, c.cancel != nil && c.link.over == nil, c.metadata().Paused
	c.mu.Unlock()
	switch {
	case c.connector.Config.SyncChats == 0:
		return "This is turned off in the settings of the bridge (`network.sync_chats`).", false
	case running:
		return "Your phone is being asked already.", false
	case up:
		return "Asking your phone for its latest chats. Keep Zalo open there.", true
	case trying:
		return "The connection to Zalo is down for a moment. I ask your phone as soon as it is back.", true
	case paused:
		return "Zalo Web was opened somewhere else, so I'm not connected. Close it, send `reconnect`, then `sync`.", false
	}
	return "I'm not logged in to Zalo. Send `login`, then I ask your phone too.", false
}

// syncIfWanted asks the phone if somebody wanted that while there was no connection.
func (c *ZaloClient) syncIfWanted() {
	c.phone.mu.Lock()
	wanted := c.phone.wanted
	c.phone.wanted = false
	c.phone.mu.Unlock()
	if account, err := c.connected(); wanted && err == nil {
		c.startPhoneSync(account)
	}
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

const maxDrops = 3 // of the connection, in one sync

// reconnectTimeout is how long a sync waits for the next connection. A variable for the tests.
var reconnectTimeout = 10 * time.Minute

var errNoConnection = errors.New("no connection")

// askPhone gets the chats, and into seen how far they were read. If the connection drops, it goes on with the next one, which has a new account.
func (c *ZaloClient) askPhone(ctx context.Context, account Account, seen lastSeen, tell func(string)) (api.SyncMessagesResponse, Account, error) {
	log := c.login.Log
	session := &api.SyncSession{}
	for drops := 1; ; drops++ {
		number := c.connectionNumber()
		said := map[api.SyncDeviceStatus]bool{}
		var last api.SyncProgress
		answer, err := account.SyncMessages(ctx, api.SyncMessagesOptions{
			Choose: func(ctx context.Context, all []api.SyncedConversation) ([]api.SyncedConversation, error) {
				seen.ask(ctx, c, account, all)
				isPinned := func(chat networkid.PortalID) bool { pinned, _ := c.isPinnedChat(chat); return pinned }
				chosen := chooseChats(all, isPinned, seen, c.connector.Config.SyncChats, c.connector.Config.SyncUnreadChats)
				log.Info().Int("on_the_phone", len(all)).Int("chosen", len(chosen)).Msg("Chose the chats to get")
				return chosen, nil
			},
			BatchTimeout: time.Minute,
			Session:      session,
			OnProgress: func(p api.SyncProgress) {
				log.Info().Int("device_status", int(p.DeviceStatus)).Int("chats", p.Conversations).Int("done", p.Done).
					Int("messages", p.Messages).Msg("Getting chats from the phone")
				if p.Conversations > 0 {
					last = p
				}
				if said[p.DeviceStatus] {
					return
				}
				said[p.DeviceStatus] = true
				switch p.DeviceStatus {
				case api.SyncDeviceIdle:
					tell("Open Zalo on your phone and stay in it for a minute. It only sends the chats while it is open.")
				case api.SyncDeviceWaitingConfirm:
					tell("Your phone asks whether to sync its messages. Say yes there, then stay in Zalo for a minute.")
				}
			},
		})
		if !errors.Is(err, zca.ErrDisconnected) && !errors.Is(err, zca.ErrNotListening) {
			return answer, account, err
		}
		log.Warn().Err(err).Int("drops", drops).Int("chats", last.Conversations).Int("done", last.Done).
			Msg("The connection dropped while getting chats from the phone")
		if drops == maxDrops {
			return answer, account, err
		}
		if drops == 1 {
			tell("The connection to Zalo dropped. I go on by myself when it is back.")
		}
		waiting, cancel := context.WithTimeoutCause(ctx, reconnectTimeout, errNoConnection)
		next, err := c.waitConnected(waiting, number)
		if err != nil && ctx.Err() == nil {
			err = cmp.Or(context.Cause(waiting), err)
		}
		cancel()
		if err != nil {
			return answer, account, err
		}
		account = next
	}
}

// phoneSync gets the chats and opens their rooms. It returns what to say about it.
func (c *ZaloClient) phoneSync(ctx context.Context, account Account) string {
	log := c.login.Log
	seen := lastSeen{}
	if _, known := c.isPinnedChat(""); !known {
		c.refreshPinnedChats(ctx, account)
	}
	answer, account, err := c.askPhone(ctx, account, seen, func(text string) { c.tell(ctx, text) })
	if err != nil {
		log.Err(err).Msg("Failed to get chats from the phone")
		return phoneError(err)
	}
	log.Info().Int("chats", len(answer.Conversations)).Int("failed_parts", answer.Failed).
		Int("missing", answer.Missing).AnErr("stopped", answer.Stopped).
		Any("shapes", shapes(answer.Conversations)).Msg("Got chats from the phone")
	c.tell(ctx, "Got the latest chats from your phone. Making their rooms now.")
	if !c.mutesKnown() {
		c.refreshMutes(ctx, account)
	}
	rooms, err := c.openSynced(ctx, account, answer.Conversations, seen)
	c.refreshUnreadMarks(ctx, account)
	if err != nil {
		log.Err(err).Msg("Failed to open the chats from the phone")
		return fmt.Sprintf("Failed to make all rooms: %v. %d are done. Send `sync` to go on.", err, rooms.opened)
	}
	reactions, err := c.fetchOldReactions(ctx, account)
	result := fmt.Sprintf("Done: %d chats have their room now, %d of them unread, %d muted, %d pinned.", rooms.opened, rooms.unread, rooms.muted, rooms.pinned)
	if len(seen) == 0 {
		result = fmt.Sprintf("Done: %d chats have their room now, %d of them muted, %d pinned. Zalo didn't say which are unread.", rooms.opened, rooms.muted, rooms.pinned)
	}
	if rooms.kept > 0 {
		result += fmt.Sprintf(" %d had messages here already and stay as they are.", rooms.kept)
	}
	result += fmt.Sprintf(" %d old reactions.", reactions)
	if err != nil {
		result += " Zalo didn't send all of them."
	}
	if answer.Failed > 0 {
		result += " The phone couldn't send some of the messages."
	}
	if answer.Missing > 0 {
		result += fmt.Sprintf(" Your phone stopped sending before the last %d chats. Send `sync` to get them, and stay in Zalo meanwhile.", answer.Missing)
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
	case errors.Is(err, zca.ErrKicked):
		return "I couldn't get the latest chats, because Zalo Web was opened somewhere else. Close it, send `reconnect`, then `sync`."
	case errors.Is(err, zca.ErrSessionRefused), errors.Is(err, zca.ErrLoggedOut):
		return "I couldn't get the latest chats, because the session at Zalo is over. Send `login`, then I ask your phone again."
	case errors.Is(err, zca.ErrDisconnected), errors.Is(err, zca.ErrNotListening):
		why = fmt.Sprintf("The connection to Zalo dropped %d times during the sync.", maxDrops)
	case errors.Is(err, errNoConnection):
		why = "The connection to Zalo didn't come back in time."
	default:
		why = fmt.Sprintf("Failed to get the latest chats from your phone: %v.", err)
	}
	return why + " Send `sync` to try again. Without it, a chat gets its room with its next message."
}

const roomTimeout = 15 * time.Minute // its photos and files are copied too

// syncedRooms counts the rooms of a sync. unread, muted and pinned are among the opened ones.
type syncedRooms struct{ opened, kept, unread, muted, pinned int }

// openSynced makes the rooms. The chat with the newest message comes last, so that it is on top in every app. One room
// after the other: the framework isn't safe when two new rooms have the same person, and Zalo gets fewer calls at once.
func (c *ZaloClient) openSynced(ctx context.Context, account Account, chats []api.SyncedConversation, seen lastSeen) (count syncedRooms, err error) {
	var groups, people []model.ID
	pinnedChats := c.allPinnedChats()
	chats = slices.DeleteFunc(withPinned(chats, pinnedChats), func(chat api.SyncedConversation) bool {
		if !isNumber(string(chat.ThreadID)) {
			return true
		}
		if chat.Type != model.ThreadUser || slices.ContainsFunc(chat.Messages, usable) {
			return false
		}
		// There is nothing to put into it, so only a pinned one gets a room.
		return !pinnedChats[portalID(chat.Type, chat.ThreadID)] || c.hasRoom(chat.Type, chat.ThreadID)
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
			return count, err
		}
		details = answer.GridInfoMap
	}
	names, err := findUsers(ctx, account, people...)
	if err != nil {
		return count, err
	}
	for _, chat := range slices.Backward(chats) {
		key := c.portalKey(chat.Type, chat.ThreadID)
		last, err := c.connector.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, key, time.Now().Add(time.Minute))
		if err != nil {
			return count, err
		}
		if last != nil {
			count.kept++
			if read := seen.of(chat.Type, chat.ThreadID); read != nil {
				c.readElsewhere(*read)
			}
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
		var muted, pinned bool
		if !c.hasRoom(chat.Type, chat.ThreadID) {
			c.setUnreadMark(key.ID, false) // one that an earlier room had
			info.UserLocal = c.localOf(key.ID)
			muted = info.UserLocal != nil && info.UserLocal.MutedUntil != nil && !info.UserLocal.MutedUntil.Equal(bridgev2.Unmuted)
			pinned, _ = c.isPinnedChat(key.ID)
		}
		filling := &syncedChat{messages: chat.Messages, seen: seen.of(chat.Type, chat.ThreadID)}
		made := make(chan bool, 1)
		c.send(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync, PortalKey: key, Sender: c.sender(c.ownID()), CreatePortal: true,
				PostHandleFunc: func(_ context.Context, portal *bridgev2.Portal) {
					ok := portal.MXID != ""
					c.wantPins(pinRoom{portal.PortalKey, portal.MXID})
					go func() { // not in here: the room takes no more events until this is done
						if ok {
							for _, m := range filling.unread {
								c.sendMessage(key, idOf(m), m)
							}
						}
						made <- ok
					}()
				},
			},
			ChatInfo:        info,
			LatestMessageTS: chat.LastTS.Time(),
			CheckNeedsBackfillFunc: func(_ context.Context, latest *database.Message) (bool, error) {
				return latest == nil, nil
			},
			BundledBackfillData: filling,
		})
		select {
		case ok := <-made:
			if ok {
				count.opened++
				if len(filling.unread) > 0 {
					count.unread++
				}
				if muted {
					count.muted++
				}
				if pinned {
					count.pinned++
				}
			}
		case <-time.After(roomTimeout):
			c.login.Log.Warn().Str("portal_id", string(key.ID)).Msg("A room takes long to make, going on with the next one")
		case <-ctx.Done():
			return count, ctx.Err()
		}
	}
	return count, nil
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
