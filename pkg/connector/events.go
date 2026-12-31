package connector

import (
	"cmp"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
)

var (
	// catchUpTimeout is how long live events wait for the missed ones.
	catchUpTimeout = time.Minute
	// overlap is asked for again after a break. Chats are handled side by side, so a message can be in the database
	// while an earlier one of another chat was lost with the bridge. What is known already is not posted again.
	overlap = 10 * time.Minute
)

const maxOldPages = 200

// catchUp collects what was missed. Live events wait meanwhile, so that each chat stays in order.
type catchUp struct {
	mu      sync.Mutex
	pending map[model.ThreadType]bool
	asked   map[model.ThreadType]model.ID
	first   map[model.ThreadType]model.ID // where each of them began
	pages   int
	held    []model.Event
	timer   *time.Timer
	round   int
}

// handleEvent gets every event of the live connection, one after the other.
func (c *ZaloClient) handleEvent(ctx context.Context, account Account, e model.Event) {
	switch e := e.(type) {
	case *model.Connected:
		c.setUp(true)
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		c.startCatchUp(ctx, account)
		c.refreshStickers(nil)
		go func() {
			c.refreshMutes(ctx, account)
			c.refreshUnreadMarks(ctx, account)
			c.refreshPinnedChats(ctx, account)
			c.wantFirstPins(ctx)
		}()
		c.syncIfWanted()
		return
	case *model.Disconnected:
		lasted := c.setUp(false)
		c.login.Log.Info().Int("code", e.Code).Stringer("lasted", lasted.Round(time.Second)).Msg("The live connection is down")
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: stateOffline})
		c.finishCatchUp()
		return
	case *model.OldMessages:
		c.oldMessages(ctx, account, e)
		return
	case *model.StickersChanged:
		c.refreshStickers(nil)
		return
	case *model.OldReactions:
		if c.gotOldReactions(e) {
			return
		}
	case *model.MuteChanged:
		c.muteChanged(e)
		return
	case *model.UnreadMarkChanged:
		c.unreadMarkChanged(e)
		return
	case *model.PinnedChatsChanged:
		c.pinnedChatsChanged(e)
		return
	case *model.SyncEvent:
		c.login.Log.Info().Str("act", e.Act).Strs("fields", signalFields(e.Data)).Msg("Signal from the phone")
		return
	}
	c.catchUp.mu.Lock()
	defer c.catchUp.mu.Unlock()
	if len(c.catchUp.pending) > 0 {
		c.catchUp.held = append(c.catchUp.held, e)
		return
	}
	c.queue(e)
}

func (c *ZaloClient) startCatchUp(ctx context.Context, account Account) {
	c.catchUp.mu.Lock()
	defer c.catchUp.mu.Unlock()
	c.catchUp.round++
	c.catchUp.pages = 0
	c.catchUp.pending, c.catchUp.asked = map[model.ThreadType]bool{}, map[model.ThreadType]model.ID{}
	c.catchUp.first = map[model.ThreadType]model.ID{}
	for _, kind := range []model.ThreadType{model.ThreadUser, model.ThreadGroup} {
		last, err := c.lastKnown(ctx, kind)
		if err != nil {
			c.login.Log.Err(err).Msg("Failed to look up the last known message")
		}
		if err := account.RequestOldMessages(ctx, kind, last); err != nil {
			c.login.Log.Err(err).Msg("Failed to ask for missed messages")
			continue
		}
		c.catchUp.pending[kind], c.catchUp.asked[kind], c.catchUp.first[kind] = true, last, last
	}
	round := c.catchUp.round
	c.catchUp.timer = time.AfterFunc(catchUpTimeout, func() {
		c.catchUp.mu.Lock()
		defer c.catchUp.mu.Unlock()
		if c.catchUp.round == round && len(c.catchUp.pending) > 0 {
			c.login.Log.Warn().Msg("Zalo didn't send all missed messages in time")
			c.release()
		}
	})
	if len(c.catchUp.pending) == 0 {
		c.release()
	}
}

func (c *ZaloClient) finishCatchUp() {
	c.catchUp.mu.Lock()
	defer c.catchUp.mu.Unlock()
	c.release()
}

// release ends the catching up and passes on what waited for it.
func (c *ZaloClient) release() {
	if c.catchUp.timer != nil {
		c.catchUp.timer.Stop()
	}
	held := c.catchUp.held
	c.catchUp.held, c.catchUp.pending = nil, nil
	for _, e := range held {
		c.queue(e)
	}
}

func (c *ZaloClient) oldMessages(ctx context.Context, account Account, old *model.OldMessages) {
	c.catchUp.mu.Lock()
	defer c.catchUp.mu.Unlock()
	// A recalled message is in the list twice: as it was, and as a recall.
	recalled := map[model.ID]bool{}
	for _, m := range old.Messages {
		if undo, ok := readUndo(m); ok {
			recalled[undo.Target.GlobalMsgID] = true
		}
	}
	last := c.catchUp.asked[old.Type]
	for _, m := range old.Messages {
		if newer(m.Data.MsgID, last) {
			last = m.Data.MsgID
		}
		if undo, ok := readUndo(m); ok {
			c.queue(undo)
		} else if !recalled[m.Data.MsgID] {
			c.queue(m)
		}
	}
	if !c.catchUp.pending[old.Type] {
		return
	}
	c.catchUp.pages++
	// Zalo sends what came after the message we name, so go on until nothing newer comes.
	if len(old.Messages) > 0 && last != c.catchUp.asked[old.Type] && c.catchUp.pages < maxOldPages {
		c.catchUp.asked[old.Type] = last
		err := account.RequestOldMessages(ctx, old.Type, last)
		if err == nil {
			return
		}
		c.login.Log.Err(err).Msg("Failed to ask for more missed messages")
	}
	delete(c.catchUp.pending, old.Type)
	if first := c.catchUp.first[old.Type]; first != "" {
		if err := account.RequestOldReactions(ctx, old.Type, first); err != nil {
			c.login.Log.Err(err).Msg("Failed to ask for missed reactions")
		}
	}
	if len(c.catchUp.pending) == 0 {
		c.release()
	}
}

func readUndo(m *model.Message) (*model.Undo, bool) {
	undo, ok := model.NewUndo("", m.Data, m.Type == model.ThreadGroup)
	if ok {
		undo.ThreadID, undo.IsSelf = m.ThreadID, m.IsSelf
	}
	return undo, ok
}

// lastKnown is the message to catch up from: the newest one that is older than the overlap.
func (c *ZaloClient) lastKnown(ctx context.Context, kind model.ThreadType) (model.ID, error) {
	db := c.connector.Bridge.DB
	var id model.ID
	rows, err := db.Query(ctx, `
		SELECT id FROM message
		WHERE bridge_id=$1 AND room_receiver=$2 AND room_id LIKE $3 AND id NOT LIKE $5 AND timestamp <= (
			SELECT MAX(timestamp) FROM message WHERE bridge_id=$1 AND room_receiver=$2 AND room_id LIKE $3
		) - $4
		ORDER BY timestamp DESC LIMIT 1`,
		c.connector.Bridge.ID, c.login.ID, string(portalID(kind, ""))+"%", overlap.Nanoseconds(), phonePrefix+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if rows.Next() {
		err = rows.Scan(&id)
	}
	if err == nil {
		err = rows.Err()
	}
	return id, err
}

// queue hands an event to the framework.
func (c *ZaloClient) queue(e model.Event) {
	switch e := e.(type) {
	case *model.Message:
		if text, isText := msgconv.ReadText(e.Data); isText && e.IsSelf && c.echoes.seen(echoOfText(e.Type, e.ThreadID, text.Text)) {
			return // the words of a file, which are in Matrix along with it
		}
		if !c.waitForPhone(e) {
			c.queueMessage(e)
		}
	case *model.Undo:
		kind := model.ThreadUser
		if e.IsGroup {
			kind = model.ThreadGroup
		}
		if !c.wasRecalled(e.Target.GlobalMsgID) {
			c.changeMetadata(func(meta *UserLoginMetadata) { meta.addRecalled(e.Target.GlobalMsgID) })
		}
		c.send(&simplevent.MessageRemove{
			EventMeta:     c.existing(bridgev2.RemoteEventMessageRemove, kind, e.ThreadID, e.Data.UIDFrom, e.Data.TS.Time()),
			TargetMessage: cmp.Or(c.knownMessage(c.connector.Bridge.BackgroundCtx, e.Target.GlobalMsgID, e.Target.CliMsgID), networkid.MessageID(e.Target.GlobalMsgID)),
		})
	case *model.Reaction:
		c.queueReaction(e)
	case *model.OldReactions:
		for _, reaction := range e.Reactions {
			c.queueReaction(reaction)
		}
	case *model.DeliveredMessages:
		for _, delivered := range e.Messages {
			if delivered.Type == model.ThreadUser && delivered.Data.Seen == 1 && delivered.ThreadID != "" {
				c.send(&simplevent.Receipt{
					EventMeta:  c.existing(bridgev2.RemoteEventReadReceipt, delivered.Type, delivered.ThreadID, delivered.ThreadID, time.Time{}),
					LastTarget: networkid.MessageID(delivered.Data.MsgID),
				})
			}
		}
	case *model.Typing:
		c.send(&simplevent.Typing{
			EventMeta: c.existing(bridgev2.RemoteEventTyping, e.Type, e.ThreadID, e.Data.UID, time.Time{}),
			Timeout:   6 * time.Second,
		})
	case *model.SeenMessages:
		for _, seen := range e.Messages {
			readers := seen.Data.SeenUIDs
			if seen.Type == model.ThreadUser {
				readers = []model.ID{seen.ThreadID}
			}
			for _, reader := range readers {
				c.send(&simplevent.Receipt{
					EventMeta:  c.existing(bridgev2.RemoteEventReadReceipt, seen.Type, seen.ThreadID, reader, time.Time{}),
					LastTarget: networkid.MessageID(seen.Data.MsgID),
				})
			}
		}
	case *model.ReadElsewhere:
		for _, seen := range e.Chats {
			c.readElsewhere(seen)
		}
	case *model.FriendEvent:
		c.friendEvent(e)
	case *model.GroupEvent:
		switch e.Type {
		case model.GroupNewPinTopic, model.GroupUnpinTopic, model.GroupUpdatePinTopic, model.GroupReorderPinTopic,
			model.GroupUpdateBoard, model.GroupRemoveBoard, model.GroupUpdateTopic, model.GroupRemoveTopic:
			c.pinsChanged(model.ThreadGroup, e.ThreadID, false)
			return
		}
		c.send(&simplevent.ChatResync{
			EventMeta:       c.existing(bridgev2.RemoteEventChatResync, model.ThreadGroup, e.ThreadID, c.ownID(), time.Time{}),
			GetChatInfoFunc: c.GetChatInfo,
		})
	}
}

func (c *ZaloClient) send(event bridgev2.RemoteEvent) {
	c.connector.Bridge.QueueRemoteEvent(c.login, event)
}

// existing describes an event that never opens a room.
func (c *ZaloClient) existing(kind bridgev2.RemoteEventType, thread model.ThreadType, chat, from model.ID, at time.Time) simplevent.EventMeta {
	return simplevent.EventMeta{
		Type: kind, PortalKey: c.portalKey(thread, chat), Sender: c.sender(from), Timestamp: at, OnlyExisting: true,
	}
}

func (c *ZaloClient) queueMessage(m *model.Message) {
	if m.Data.MsgID == "" || m.ThreadID == "" || c.wasRecalled(m.Data.MsgID) {
		return
	}
	if strings.HasPrefix(string(c.knownMessage(c.connector.Bridge.BackgroundCtx, "", m.Data.CliMsgID)), phonePrefix) {
		return // it came from the phone, without Zalo's number
	}
	c.sendMessage(c.portalKey(m.Type, m.ThreadID), networkid.MessageID(m.Data.MsgID), m)
}

func (c *ZaloClient) sendMessage(chat networkid.PortalKey, id networkid.MessageID, m *model.Message) {
	c.send(&simplevent.Message[*model.Message]{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessageUpsert,
			PortalKey:    chat,
			Sender:       c.sender(m.Data.UIDFrom),
			Timestamp:    m.Data.TS.Time(),
			CreatePortal: true,
			LogContext: func(l zerolog.Context) zerolog.Context {
				return l.Str("message_id", string(m.Data.MsgID)).Str("message_type", m.Data.MsgType)
			},
			PostHandleFunc: func(_ context.Context, portal *bridgev2.Portal) { c.wantPins(pinRoom{portal.PortalKey, portal.MXID}) },
		},
		ID:                 id,
		Data:               m,
		ConvertMessageFunc: c.convertMessage,
		HandleExistingFunc: func(_ context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, existing []*database.Message, m *model.Message) (bridgev2.UpsertResult, error) {
			// The copy of a message that was sent from Matrix. Only the copy has what replies to it need.
			if meta, ok := existing[0].Metadata.(*MessageMetadata); ok && meta.CliMsgID == "" {
				*meta = *messageMetadata(m)
				return bridgev2.UpsertResult{SaveParts: true}, nil
			}
			return bridgev2.UpsertResult{}, nil
		},
	})
}
