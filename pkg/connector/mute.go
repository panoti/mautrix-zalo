package connector

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
)

// mutes are the chats without notifications in Zalo. What a room was last told is in the framework's database.
type mutes struct {
	changes atomic.Int64 // counts them, to see whether a list is old already
	mu      sync.Mutex
	known   bool                             // the list has come
	until   map[networkid.PortalID]time.Time // the zero time means forever
	timer   *time.Timer                      // for the next one that ends
}

const maxListTries = 3

// latest gets a list again if something changed meanwhile.
func latest[T any](changes *atomic.Int64, get func() (T, error)) (T, error) {
	for tries := 1; ; tries++ {
		before := changes.Load()
		list, err := get()
		if err != nil || changes.Load() == before || tries == maxListTries {
			return list, err
		}
	}
}

// refreshMutes gets the list and tells every room what is new to it.
func (c *ZaloClient) refreshMutes(ctx context.Context, account Account) {
	log := c.login.Log
	list, err := latest(&c.mutes.changes, func() (api.Mutes, error) { return account.GetMute(ctx) })
	if err != nil {
		log.Err(err).Msg("Failed to get the muted chats")
		return
	}
	until := map[networkid.PortalID]time.Time{}
	add := func(kind model.ThreadType, entries []api.MuteEntry) {
		for _, entry := range entries {
			if end := entry.Until(); end.IsZero() || end.After(time.Now()) {
				until[portalID(kind, entry.ID)] = end
			}
		}
	}
	add(model.ThreadUser, list.ChatEntries)
	add(model.ThreadGroup, list.GroupChatEntries)
	c.mutes.mu.Lock()
	c.mutes.known, c.mutes.until = true, until
	c.waitForMuteEnd()
	c.mutes.mu.Unlock()

	portals, err := c.connector.Bridge.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to get the rooms to mute")
		return
	}
	changed := 0
	for _, portal := range portals {
		if portal.Receiver != c.login.ID {
			continue
		}
		_, muted := until[portal.ID]
		if state, err := c.toldMute(ctx, portal.PortalKey); err != nil {
			log.Err(err).Msg("Failed to look up whether a room is muted")
		} else if state != mutedIf(muted) {
			changed++
			c.applyMute(portal.ID, muted)
		}
	}
	log.Info().Int("muted", len(until)).Int("rooms_changed", changed).Msg("Got the muted chats")
}

func (c *ZaloClient) muteChanged(e *model.MuteChanged) {
	chat := portalID(e.Type, e.ThreadID)
	c.setMute(chat, e.Muted, e.Until)
	c.applyMute(chat, e.Muted)
}

func (c *ZaloClient) setMute(chat networkid.PortalID, muted bool, until time.Time) {
	c.mutes.changes.Add(1)
	c.mutes.mu.Lock()
	defer c.mutes.mu.Unlock()
	if c.mutes.until == nil {
		c.mutes.until = map[networkid.PortalID]time.Time{}
	}
	delete(c.mutes.until, chat)
	if muted {
		c.mutes.until[chat] = until
	}
	c.waitForMuteEnd()
}

// waitForMuteEnd sets the timer, since Matrix has no mute that ends. c.mutes.mu is held.
func (c *ZaloClient) waitForMuteEnd() {
	c.stopMuteTimer()
	var next time.Time
	for _, until := range c.mutes.until {
		if !until.IsZero() && (next.IsZero() || until.Before(next)) {
			next = until
		}
	}
	if !next.IsZero() {
		c.mutes.timer = time.AfterFunc(time.Until(next), c.endMutes)
	}
}

func (c *ZaloClient) stopMuteTimer() {
	if c.mutes.timer != nil {
		c.mutes.timer.Stop()
		c.mutes.timer = nil
	}
}

func (c *ZaloClient) endMutes() {
	c.mutes.mu.Lock()
	defer c.mutes.mu.Unlock()
	for chat, until := range c.mutes.until {
		if !until.IsZero() && !until.After(time.Now()) {
			delete(c.mutes.until, chat)
			c.applyMute(chat, false)
		}
	}
	c.waitForMuteEnd()
}

func (c *ZaloClient) mutesKnown() bool {
	c.mutes.mu.Lock()
	defer c.mutes.mu.Unlock()
	return c.mutes.known
}

// muteOf says whether a new room is to be muted. It returns nil if that isn't known.
func (c *ZaloClient) muteOf(chat networkid.PortalID) *bridgev2.UserLocalPortalInfo {
	c.mutes.mu.Lock()
	defer c.mutes.mu.Unlock()
	if !c.mutes.known {
		return nil
	}
	_, muted := c.mutes.until[chat]
	return localMute(muted)
}

// localMute doesn't tell the framework when a mute ends: it would take the room for unmuted then without doing it.
func localMute(muted bool) *bridgev2.UserLocalPortalInfo {
	until := bridgev2.Unmuted
	if muted {
		until = event.MutedForever
	}
	return &bridgev2.UserLocalPortalInfo{MutedUntil: &until}
}

// toldMute is what a room was told last.
type toldMute int

const (
	toldNothing toldMute = iota
	toldUnmuted
	toldMuted
)

func mutedIf(muted bool) toldMute {
	if muted {
		return toldMuted
	}
	return toldUnmuted
}

func (c *ZaloClient) toldMute(ctx context.Context, key networkid.PortalKey) (toldMute, error) {
	state, err := c.connector.Bridge.DB.UserPortal.Get(ctx, c.login.UserLogin, key)
	if err != nil || state == nil || state.MutedUntil.IsZero() {
		return toldNothing, err
	}
	return mutedIf(state.MutedUntil.After(time.Now())), nil
}

func (c *ZaloClient) rememberMute(ctx context.Context, key networkid.PortalKey, muted bool) error {
	state := database.UserPortalFor(c.login.UserLogin, key)
	state.MutedUntil = *localMute(muted).MutedUntil
	return c.connector.Bridge.DB.UserPortal.Put(ctx, state)
}

// applyMute passes the state in Zalo on to a room, if there is one. The framework leaves the room alone if it knows that
// already.
func (c *ZaloClient) applyMute(chat networkid.PortalID, muted bool) {
	kind, id, ok := parsePortalID(chat)
	if !ok {
		return
	}
	c.send(&simplevent.ChatResync{
		EventMeta: c.existing(bridgev2.RemoteEventChatResync, kind, id, c.ownID(), time.Time{}),
		GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			told, err := c.toldMute(ctx, portal.PortalKey)
			if err != nil {
				return nil, err
			}
			if told == toldNothing && muted {
				// The framework only writes down the first thing it hears about a room that is there already.
				if err := c.rememberMute(ctx, portal.PortalKey, false); err != nil {
					return nil, err
				}
			}
			return &bridgev2.ChatInfo{UserLocal: localMute(muted)}, nil
		},
	})
}
