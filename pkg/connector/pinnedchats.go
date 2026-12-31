package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
)

// pinnedChats are the chats at the top of the list in Zalo. In Matrix they have the tag for favourites. What a room was
// last told is in the framework's database.
type pinnedChats struct {
	changes atomic.Int64 // counts them, to see whether a list is old already
	mu      sync.Mutex
	known   bool // the list has come
	pinned  map[networkid.PortalID]bool
}

var _ bridgev2.TagHandlingNetworkAPI = (*ZaloClient)(nil)

// readPinnedChats reads ids that have "u" in front for a person and "g" for a group.
func readPinnedChats(list []string) map[networkid.PortalID]bool {
	pinned := map[networkid.PortalID]bool{}
	for _, chat := range list {
		if len(chat) < 2 || !isNumber(chat[1:]) {
			continue
		}
		switch chat[0] {
		case 'u':
			pinned[portalID(model.ThreadUser, model.ID(chat[1:]))] = true
		case 'g':
			pinned[portalID(model.ThreadGroup, model.ID(chat[1:]))] = true
		}
	}
	return pinned
}

// refreshPinnedChats gets the list and tells every room what is new to it.
func (c *ZaloClient) refreshPinnedChats(ctx context.Context, account Account) {
	log := c.login.Log
	list, err := latest(&c.pinnedChats.changes, func() (api.PinnedConversations, error) { return account.GetPinConversations(ctx) })
	if err != nil {
		log.Err(err).Msg("Failed to get the pinned chats")
		return
	}
	pinned := readPinnedChats(list.Conversations)
	c.pinnedChats.mu.Lock()
	c.pinnedChats.known, c.pinnedChats.pinned = true, pinned
	c.pinnedChats.mu.Unlock()

	portals, err := c.connector.Bridge.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to get the rooms to pin")
		return
	}
	changed := 0
	for _, portal := range portals {
		if portal.Receiver != c.login.ID {
			continue
		}
		if told, err := c.toldTag(ctx, portal.PortalKey); err != nil {
			log.Err(err).Msg("Failed to look up whether a room is pinned")
		} else if told == nil || *told != tagIf(pinned[portal.ID]) {
			changed++
			c.applyTag(portal.ID, pinned[portal.ID])
		}
	}
	log.Info().Int("listed", len(list.Conversations)).Int("pinned", len(pinned)).Int("rooms_changed", changed).Msg("Got the pinned chats")
}

func (c *ZaloClient) pinnedChatsChanged(e *model.PinnedChatsChanged) {
	c.login.Log.Info().Bool("pinned", e.Pinned).Int("people", len(e.Users)).Int("groups", len(e.Groups)).Msg("Pinned chats changed in Zalo")
	for kind, ids := range map[model.ThreadType][]model.ID{model.ThreadUser: e.Users, model.ThreadGroup: e.Groups} {
		for _, id := range ids {
			c.setPinnedChat(portalID(kind, id), e.Pinned)
			c.applyTag(portalID(kind, id), e.Pinned)
		}
	}
}

func (c *ZaloClient) setPinnedChat(chat networkid.PortalID, pinned bool) {
	c.pinnedChats.changes.Add(1)
	c.pinnedChats.mu.Lock()
	defer c.pinnedChats.mu.Unlock()
	if c.pinnedChats.pinned == nil {
		c.pinnedChats.pinned = map[networkid.PortalID]bool{}
	}
	delete(c.pinnedChats.pinned, chat)
	if pinned {
		c.pinnedChats.pinned[chat] = true
	}
}

// isPinnedChat has known false as long as the list hasn't come.
func (c *ZaloClient) isPinnedChat(chat networkid.PortalID) (pinned, known bool) {
	c.pinnedChats.mu.Lock()
	defer c.pinnedChats.mu.Unlock()
	return c.pinnedChats.pinned[chat], c.pinnedChats.known
}

// withPinned adds the pinned chats that the phone left out. It only has messages of the last two weeks, and an older chat
// can still be at the top of the list. They come last, like the oldest ones.
func withPinned(chats []api.SyncedConversation, pinned map[networkid.PortalID]bool) []api.SyncedConversation {
	chats = slices.Clone(chats)
	for _, id := range slices.Sorted(maps.Keys(pinned)) {
		kind, chat, ok := parsePortalID(id)
		if ok && !slices.ContainsFunc(chats, func(c api.SyncedConversation) bool { return c.Type == kind && c.ThreadID == chat }) {
			chats = append(chats, api.SyncedConversation{Type: kind, ThreadID: chat})
		}
	}
	return chats
}

func (c *ZaloClient) allPinnedChats() map[networkid.PortalID]bool {
	c.pinnedChats.mu.Lock()
	defer c.pinnedChats.mu.Unlock()
	return maps.Clone(c.pinnedChats.pinned)
}

// localOf says whether a new room is to be muted and pinned, as far as that is known.
func (c *ZaloClient) localOf(chat networkid.PortalID) *bridgev2.UserLocalPortalInfo {
	info := c.muteOf(chat)
	if pinned, known := c.isPinnedChat(chat); known {
		if info == nil {
			info = &bridgev2.UserLocalPortalInfo{}
		}
		info.Tag = new(tagIf(pinned))
	}
	return info
}

func tagIf(pinned bool) event.RoomTag {
	if pinned {
		return event.RoomTagFavourite
	}
	return ""
}

// toldTag returns the tag that a room was told last, or nil if it never was.
func (c *ZaloClient) toldTag(ctx context.Context, key networkid.PortalKey) (*event.RoomTag, error) {
	state, err := c.connector.Bridge.DB.UserPortal.Get(ctx, c.login.UserLogin, key)
	if err != nil || state == nil {
		return nil, err
	}
	return state.Tag, nil
}

func (c *ZaloClient) rememberTag(ctx context.Context, key networkid.PortalKey, pinned bool) error {
	state := database.UserPortalFor(c.login.UserLogin, key)
	state.Tag = new(tagIf(pinned))
	return c.connector.Bridge.DB.UserPortal.Put(ctx, state)
}

// applyTag passes the state in Zalo on to a room, if there is one, like applyMute.
func (c *ZaloClient) applyTag(chat networkid.PortalID, pinned bool) {
	kind, id, ok := parsePortalID(chat)
	if !ok {
		return
	}
	c.send(&simplevent.ChatResync{
		EventMeta: c.existing(bridgev2.RemoteEventChatResync, kind, id, c.ownID(), time.Time{}),
		GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			told, err := c.toldTag(ctx, portal.PortalKey)
			if err != nil {
				return nil, err
			}
			if told == nil && pinned {
				// The framework only writes down the first thing it hears about a room that is there already.
				if err := c.rememberTag(ctx, portal.PortalKey, false); err != nil {
					return nil, err
				}
			}
			return &bridgev2.ChatInfo{UserLocal: &bridgev2.UserLocalPortalInfo{Tag: new(tagIf(pinned))}}, nil
		},
	})
}

// HandleRoomTag pins a chat to the top of the list in Zalo, or lets it go. What Zalo told us itself comes back here too, so
// only a difference to that is passed on.
func (c *ZaloClient) HandleRoomTag(ctx context.Context, msg *bridgev2.MatrixRoomTag) error {
	_, pinned := msg.Content.Tags[event.RoomTagFavourite]
	key := msg.Portal.PortalKey
	told, err := c.toldTag(ctx, key)
	if err != nil || told == nil && !pinned || told != nil && *told == tagIf(pinned) {
		return err
	}
	kind, chat, account, err := c.reach(msg.Portal)
	if err == nil {
		c.sending.Lock()
		err = account.SetPinnedConversations(ctx, pinned, []model.ID{chat}, kind)
		c.sending.Unlock()
	}
	log := c.login.Log.With().Str("portal_id", string(key.ID)).Bool("pinned", pinned).Logger()
	if saveErr := c.rememberTag(ctx, key, pinned); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	if err != nil {
		log.Err(err).Msg("Failed to change a pinned chat in Zalo")
		c.applyTag(key.ID, !pinned)
		what := "pin"
		if !pinned {
			what = "unpin"
		}
		// Not in here: nobody else would hear of it, and the room takes no more events until this is done.
		text := fmt.Sprintf("I couldn't %s %s in Zalo, so it is as before here too: %s", what, c.chatName(ctx, msg.Portal), reason(err))
		go func() {
			ctx := c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx)
			c.tell(ctx, text)
			if isCode(err, codePinnedChatsChanged) {
				c.refreshPinnedChats(ctx, account)
			}
		}()
		return nil
	}
	log.Info().Msg("Changed a pinned chat in Zalo")
	c.setPinnedChat(key.ID, pinned)
	return nil
}

func (c *ZaloClient) chatName(ctx context.Context, portal *bridgev2.Portal) string {
	name := portal.Name
	if ghost, err := c.connector.Bridge.GetExistingGhostByID(ctx, portal.OtherUserID); name == "" && err == nil && ghost != nil {
		name = ghost.Name
	}
	return cmp.Or(name, "a chat")
}

// codePinnedChatsChanged is the error code when the list here is not the one Zalo has.
const codePinnedChatsChanged = 160

func isCode(err error, code int) bool {
	refusal, ok := errors.AsType[*zca.APIError](err)
	return ok && refusal.Code == code
}
