package connector

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

// lastSeen is how far each chat was read in Zalo.
type lastSeen map[networkid.PortalID]model.LastSeen

func (s lastSeen) add(list []model.LastSeen) {
	for _, seen := range list {
		s[portalID(seen.Type, seen.ThreadID)] = seen
	}
}

func (s lastSeen) of(kind model.ThreadType, chat model.ID) *model.LastSeen {
	if seen, ok := s[portalID(kind, chat)]; ok {
		return &seen
	}
	return nil
}

// ask gets it for these chats. Zalo Web can do without the answer, so this is no reason to stop.
func (s lastSeen) ask(ctx context.Context, c *ZaloClient, account Account, chats []api.SyncedConversation) {
	var people, groups []model.ID
	for _, chat := range chats {
		if !isNumber(string(chat.ThreadID)) {
			continue
		}
		if chat.Type == model.ThreadGroup {
			groups = append(groups, chat.ThreadID)
		} else {
			people = append(people, chat.ThreadID)
		}
	}
	list, err := account.GetLastSeen(ctx, people, groups)
	s.add(list)
	log := c.login.Log.Info()
	if err != nil {
		log = c.login.Log.Warn().Err(err)
	}
	log.Int("asked", len(people)+len(groups)).Int("answers", len(list)).Msg("Asked Zalo how far the chats were read")
}

// chooseChats picks the latest chats, and of the older ones those with something unread.
func chooseChats(all []api.SyncedConversation, seen lastSeen, most, mostUnread int) []api.SyncedConversation {
	all = slices.DeleteFunc(slices.Clone(all), func(chat api.SyncedConversation) bool { return !isNumber(string(chat.ThreadID)) })
	most = min(most, len(all))
	chosen := slices.Clone(all[:most])
	for _, chat := range all[most:] {
		if len(chosen) == most+mostUnread {
			break
		}
		// The last message of a chat has no number if the phone doesn't know it, mostly for own ones.
		read := seen.of(chat.Type, chat.ThreadID)
		if read != nil && messageID(chat.LastMsgID, "") != "" && newer(chat.LastMsgID, read.MsgID) {
			chosen = append(chosen, chat)
		}
	}
	return chosen
}

// readUntil says how far messages, the oldest first, were read: all of them, or up to a time. The zero time means none.
func readUntil(messages []*model.Message, seen *model.LastSeen) (all bool, until time.Time) {
	if seen == nil {
		return true, time.Time{}
	}
	for _, m := range slices.Backward(messages) {
		// Who writes has read what came before.
		read := m.IsSelf || seen.CliMsgID != "" && m.Data.CliMsgID == seen.CliMsgID ||
			messageID(m.Data.MsgID, "") != "" && !newer(m.Data.MsgID, seen.MsgID)
		if read {
			return m == messages[len(messages)-1], m.Data.TS.Time()
		}
	}
	return len(messages) == 0, time.Time{}
}

// readElsewhere marks a room as read up to a message, because it was read on another device.
func (c *ZaloClient) readElsewhere(seen model.LastSeen) {
	c.send(&ownReceipt{
		Receipt: simplevent.Receipt{
			EventMeta: c.existing(bridgev2.RemoteEventReadReceipt, seen.Type, seen.ThreadID, c.ownID(), time.Time{}),
		},
		find: func() networkid.MessageID {
			target, err := c.newlyRead(c.connector.Bridge.BackgroundCtx, seen)
			if err != nil {
				c.login.Log.Err(err).Msg("Failed to look up what was read on another device")
			}
			return target
		},
	})
}

// ownReceipt looks for its message when its turn comes. Before that, the message may not be in the database yet.
type ownReceipt struct {
	simplevent.Receipt
	find func() networkid.MessageID
}

func (r *ownReceipt) GetLastReceiptTarget() networkid.MessageID { return r.find() }

// newlyRead returns the last message up to the one that was read, or nothing if Matrix is that far already.
func (c *ZaloClient) newlyRead(ctx context.Context, seen model.LastSeen) (networkid.MessageID, error) {
	key, db := c.portalKey(seen.Type, seen.ThreadID), c.connector.Bridge.DB
	target := c.knownMessage(ctx, seen.MsgID, seen.CliMsgID)
	if target == "" {
		// The message itself isn't here, like one that was taken back. The numbers only grow.
		rows, err := db.Query(ctx, `
			SELECT id FROM message
			WHERE bridge_id=$1 AND room_receiver=$2 AND room_id=$3 AND id NOT LIKE $4
				AND (LENGTH(id) < LENGTH($5) OR LENGTH(id) = LENGTH($5) AND id <= $5)
			ORDER BY LENGTH(id) DESC, id DESC LIMIT 1`,
			c.connector.Bridge.ID, key.Receiver, key.ID, phonePrefix+"%", string(seen.MsgID))
		if err != nil {
			return "", err
		}
		defer rows.Close()
		if rows.Next() {
			err = rows.Scan(&target)
		}
		if err = errors.Join(err, rows.Err()); err != nil || target == "" {
			return "", err
		}
	}
	message, err := db.Message.GetLastPartByID(ctx, key.Receiver, target)
	if err != nil || message == nil {
		return "", err
	}
	state, err := db.UserPortal.Get(ctx, c.login.UserLogin, key)
	if err != nil {
		return "", err
	}
	if state != nil && !message.Timestamp.After(state.LastRead) {
		return "", nil
	}
	return target, nil
}

// unreadMarks counts their changes, to see whether a list is old already. The marks are in the metadata of the login.
type unreadMarks struct{ changes atomic.Int64 }

func (c *ZaloClient) hasUnreadMark(chat networkid.PortalID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.metadata().UnreadMarks, chat)
}

// setUnreadMark remembers that a room has the mark. It returns false if that was known.
func (c *ZaloClient) setUnreadMark(chat networkid.PortalID, marked bool) bool {
	if c.hasUnreadMark(chat) == marked {
		return false
	}
	c.changeMetadata(func(meta *UserLoginMetadata) {
		meta.UnreadMarks = slices.DeleteFunc(slices.Clone(meta.UnreadMarks), func(other networkid.PortalID) bool { return other == chat })
		if marked {
			meta.UnreadMarks = append(meta.UnreadMarks, chat)
		}
	})
	return true
}

// markUnread passes a mark, or that it is gone, on to a room.
func (c *ZaloClient) markUnread(chat networkid.PortalID, marked bool) {
	kind, id, ok := parsePortalID(chat)
	if !ok || !c.hasRoom(kind, id) || !c.setUnreadMark(chat, marked) {
		return
	}
	c.send(&simplevent.MarkUnread{
		EventMeta: c.existing(bridgev2.RemoteEventMarkUnread, kind, id, c.ownID(), time.Time{}),
		Unread:    marked,
	})
}

func (c *ZaloClient) unreadMarkChanged(e *model.UnreadMarkChanged) {
	c.unreadMarks.changes.Add(1)
	for _, id := range e.Users {
		c.markUnread(portalID(model.ThreadUser, id), e.Marked)
	}
	for _, id := range e.Groups {
		c.markUnread(portalID(model.ThreadGroup, id), e.Marked)
	}
}

// refreshUnreadMarks gets the list and passes on what is new.
func (c *ZaloClient) refreshUnreadMarks(ctx context.Context, account Account) {
	list, err := latest(&c.unreadMarks.changes, func() (api.UnreadMarks, error) { return account.GetUnreadMark(ctx) })
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to get the chats that are marked as unread")
		return
	}
	marked := map[networkid.PortalID]bool{}
	for _, mark := range list.ConvsUser {
		marked[portalID(model.ThreadUser, mark.ID)] = true
	}
	for _, mark := range list.ConvsGroup {
		marked[portalID(model.ThreadGroup, mark.ID)] = true
	}
	c.mu.Lock()
	known := slices.Clone(c.metadata().UnreadMarks)
	c.mu.Unlock()
	for _, chat := range known {
		if !marked[chat] {
			c.markUnread(chat, false)
		}
	}
	for chat := range marked {
		c.markUnread(chat, true)
	}
	c.login.Log.Info().Int("marked", len(marked)).Msg("Got the chats that are marked as unread")
}
