package connector

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// pinnedMessages decides when to compare the pinned messages of a room with those in Zalo. What a room has is in the
// database, see roomPins.
type pinnedMessages struct {
	mu      sync.Mutex
	rooms   map[networkid.PortalID]*sync.Mutex // one comparison at a time for each room
	checked map[networkid.PortalID]time.Time
	waiting []pinRoom
	running bool
}

type pinRoom struct {
	key  networkid.PortalKey
	room id.RoomID
}

const (
	// pinPause is between two rooms that wait for their turn.
	pinPause = 2 * time.Second
	// pinsLast is how long to trust that every change was heard of.
	pinsLast = 24 * time.Hour
	// pinLag is how long an app may take to show a pin from Zalo. If the owner changes the pins before that, the new one
	// is missing in what the app sends, but it isn't meant to go.
	pinLag = 5 * time.Second
)

// roomPins is what is pinned in a room, saved for each one.
type roomPins struct {
	// Room tells an earlier room of the same chat apart.
	Room id.RoomID `json:"room"`
	// Known is false if Zalo never told.
	Known bool  `json:"known,omitempty"`
	Pins  []pin `json:"pins,omitempty"` // the top one first
}

type pin struct {
	ID    model.ID   `json:"id"`
	Type  model.Int  `json:"type"`
	Event id.EventID `json:"event"`
	// StandIn is set if the event was only made to be pinned. It stands for the text, to see when that changes.
	StandIn string `json:"stand_in,omitempty"`
	// At is when it came from Zalo.
	At time.Time `json:"at,omitzero"`
}

func (p pin) is(topic model.GroupTopic) bool { return p.ID == topic.ID && p.Type == topic.Type }

// events returns them as Matrix wants them. Apps show the last one first.
func (r roomPins) events() []id.EventID {
	list := []id.EventID{}
	for _, p := range slices.Backward(r.Pins) {
		if p.Event != "" && !slices.Contains(list, p.Event) {
			list = append(list, p.Event)
		}
	}
	return list
}

func pinsKey(key networkid.PortalKey) database.Key {
	return database.Key("zalo_pins/" + string(key.Receiver) + "/" + string(key.ID))
}

// loadPins returns ok false if the pins of this room were never asked for.
func (c *ZaloClient) loadPins(ctx context.Context, r pinRoom) (state roomPins, ok bool, err error) {
	text, err := c.connector.Bridge.DB.KV.GetWithError(ctx, pinsKey(r.key))
	if err == nil && text != "" {
		err = json.Unmarshal([]byte(text), &state)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if state.Room != r.room {
		return roomPins{Room: r.room}, false, err
	}
	return state, true, err
}

func (c *ZaloClient) savePins(ctx context.Context, r pinRoom, state roomPins) {
	text, err := json.Marshal(state)
	if err == nil {
		err = c.connector.Bridge.DB.KV.SetWithError(ctx, pinsKey(r.key), string(text))
	}
	if err != nil {
		c.login.Log.Err(err).Str("portal_id", string(r.key.ID)).Msg("Failed to save the pinned messages of a room")
	}
}

// pinsDue says whether a change could have been missed since the last check.
func pinsDue(checked, connected, now time.Time) bool {
	return checked.IsZero() || checked.Before(connected) || now.Sub(checked) > pinsLast
}

// wantPins checks a room soon, if it is time for that.
func (c *ZaloClient) wantPins(r pinRoom) {
	c.mu.Lock()
	connected := c.link.since
	c.mu.Unlock()
	c.pins.mu.Lock()
	defer c.pins.mu.Unlock()
	if r.room == "" || !pinsDue(c.pins.checked[r.key.ID], connected, time.Now()) || slices.Contains(c.pins.waiting, r) {
		return
	}
	c.pins.waiting = append(c.pins.waiting, r)
	if !c.pins.running {
		c.pins.running = true
		go c.checkWaitingPins(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx))
	}
}

func (c *ZaloClient) checkWaitingPins(ctx context.Context) {
	for {
		select {
		case <-time.After(pinPause):
		case <-ctx.Done():
		}
		up := c.isUp() && ctx.Err() == nil
		c.pins.mu.Lock()
		if !up {
			c.pins.waiting = nil // after the next connection it is time again
		}
		if len(c.pins.waiting) == 0 {
			c.pins.running = false
			c.pins.mu.Unlock()
			return
		}
		next := c.pins.waiting[0]
		c.pins.waiting = c.pins.waiting[1:]
		c.pins.mu.Unlock()
		c.matchPins(ctx, next, false)
	}
}

// wantFirstPins checks the rooms that were never checked. The others wait for their next message.
func (c *ZaloClient) wantFirstPins(ctx context.Context) {
	portals, err := c.connector.Bridge.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to get the rooms to check for pinned messages")
		return
	}
	for _, portal := range portals {
		r := pinRoom{portal.PortalKey, portal.MXID}
		if portal.Receiver != c.login.ID {
			continue
		}
		if _, ok, err := c.loadPins(ctx, r); err != nil {
			c.login.Log.Err(err).Str("portal_id", string(portal.ID)).Msg("Failed to look up the pinned messages of a room")
		} else if !ok {
			c.wantPins(r)
		}
	}
}

// pinsChanged checks a room after what came before was handled there, since that can be the pinned message. asked is true
// if its owner made the change.
func (c *ZaloClient) pinsChanged(kind model.ThreadType, chat model.ID, asked bool) {
	meta := c.existing(bridgev2.RemoteEventChatResync, kind, chat, c.ownID(), time.Time{})
	meta.PostHandleFunc = func(_ context.Context, portal *bridgev2.Portal) {
		if r := (pinRoom{portal.PortalKey, portal.MXID}); r.room != "" {
			go c.matchPins(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx), r, asked)
		}
	}
	c.send(&simplevent.ChatResync{EventMeta: meta})
}

func (c *ZaloClient) friendEvent(e *model.FriendEvent) {
	switch e.Type {
	case model.FriendPinCreate, model.FriendPinUnpin, model.FriendPinReorder:
		c.pinsChanged(model.ThreadUser, e.ThreadID, false)
	case model.FriendPinForceSync:
		for _, chat := range e.Data.ConversationIDs {
			c.pinsChanged(model.ThreadUser, chat, false)
		}
		if len(e.Data.ConversationIDs) == 0 {
			c.pins.mu.Lock()
			clear(c.pins.checked) // all of them, with their next message
			c.pins.mu.Unlock()
		}
	}
}

// listenForPins is needed because the framework doesn't pass this event on.
func (zc *ZaloConnector) listenForPins() {
	if server, ok := zc.Bridge.Matrix.(*matrix.Connector); ok && server.EventProcessor != nil {
		server.EventProcessor.On(event.StatePinnedEvents, zc.handleMatrixPins)
	}
}

func (zc *ZaloConnector) handleMatrixPins(_ context.Context, e *event.Event) {
	if e.Sender == zc.Bridge.Bot.GetMXID() || zc.Bridge.IsGhostMXID(e.Sender) || e.GetStateKey() != "" {
		return
	}
	go func() { // not in here: this holds up every other event
		ctx := zc.Bridge.Log.WithContext(zc.Bridge.BackgroundCtx)
		portal, err := zc.Bridge.GetPortalByMXID(ctx, e.RoomID)
		if err != nil || portal == nil {
			return
		}
		login, err := zc.Bridge.GetExistingUserLoginByID(ctx, portal.Receiver)
		if err != nil || login == nil || login.UserMXID != e.Sender {
			return
		}
		client, isZalo := login.Client.(*ZaloClient)
		if kind, chat, ok := parsePortalID(portal.ID); ok && isZalo {
			client.pinsChanged(kind, chat, true)
		}
	}()
}

func (c *ZaloClient) lockPins(chat networkid.PortalID) (unlock func()) {
	c.pins.mu.Lock()
	if c.pins.rooms == nil {
		c.pins.rooms = map[networkid.PortalID]*sync.Mutex{}
	}
	if c.pins.rooms[chat] == nil {
		c.pins.rooms[chat] = &sync.Mutex{}
	}
	room := c.pins.rooms[chat]
	c.pins.mu.Unlock()
	room.Lock()
	return room.Unlock
}

var (
	errFirstPins   = errors.New("what is pinned in this chat was only now read from Zalo, please try again")
	errNotInZalo   = errors.New("Zalo doesn't have this message")
	errTooManyPins = errors.New("this chat has as many pins as Zalo allows. Unpin one first")
)

// matchPins makes a room and its chat have the same pins. What its owner changed in the room since the last time goes to
// Zalo, and then the room gets what Zalo has. asked is true if the owner just changed something.
func (c *ZaloClient) matchPins(ctx context.Context, r pinRoom, asked bool) {
	defer c.lockPins(r.key.ID)()
	log := c.login.Log.With().Str("portal_id", string(r.key.ID)).Logger()
	kind, chat, ok := parsePortalID(r.key.ID)
	if !ok {
		return
	}
	state, _, err := c.loadPins(ctx, r)
	if err != nil {
		log.Err(err).Msg("Failed to look up the pinned messages of a room")
		return
	}
	shown, byOwner, when, err := c.shownPins(ctx, r.room)
	if err != nil {
		log.Err(err).Msg("Failed to read the pinned messages of a room")
		return
	}
	changed := byOwner && !slices.Equal(shown, state.events())
	account, err := c.connected()
	var list api.PinnedMessages
	if err == nil {
		list, err = account.GetPinnedMessages(ctx, chat, kind)
	}
	if err != nil {
		log.Err(err).Msg("Failed to get the pinned messages of a chat")
		if changed && asked {
			c.showPins(ctx, r.room, state.events())
			c.saySame(ctx, r.room, err)
		}
		if _, refused := errors.AsType[*zca.APIError](err); refused {
			c.pinsChecked(r.key.ID)
			c.savePins(ctx, r, state)
		}
		return
	}
	if !state.Known {
		c.letPin(ctx, r)
	}
	var problem error
	if changed && state.Known {
		list, problem = c.passOnPins(ctx, account, r, state, shown, when, list)
	} else if changed && asked {
		problem = errFirstPins
	}
	next := roomPins{Room: r.room, Known: true, Pins: c.placePins(ctx, r, state, shown, list)}
	if !slices.Equal(shown, next.events()) && !c.showPins(ctx, r.room, next.events()) {
		return // not saved, or what is missing in the room would look as if its owner had taken it away
	}
	c.savePins(ctx, r, next)
	if problem != nil {
		log.Err(problem).Msg("Failed to change the pinned messages of a chat in Zalo")
		c.saySame(ctx, r.room, problem)
	}
	for _, old := range state.Pins {
		if old.StandIn != "" && !slices.Contains(next.events(), old.Event) {
			c.takeAway(ctx, r.room, old.Event)
		}
	}
	c.pinsChecked(r.key.ID)
	if len(list.Items) > 0 || len(state.Pins) > 0 || len(shown) > 0 {
		kinds, fields := []int{}, []string{}
		standIns := 0
		for i, topic := range list.Items {
			kinds = append(kinds, int(topic.Type))
			fields = append(fields, strings.Join(fieldNames(string(topic.Params)), ","))
			if next.Pins[i].StandIn != "" {
				standIns++
			}
		}
		log.Info().Ints("kinds", kinds).Strs("fields", slices.Compact(fields)).Int("stand_ins", standIns).Int("before", len(shown)).
			Int("version", int(list.Version)).Int("limit", int(list.Limit)).Msg("Matched the pinned messages of a room")
	}
}

func (c *ZaloClient) pinsChecked(chat networkid.PortalID) {
	c.pins.mu.Lock()
	defer c.pins.mu.Unlock()
	if c.pins.checked == nil {
		c.pins.checked = map[networkid.PortalID]time.Time{}
	}
	c.pins.checked[chat] = time.Now()
}

// shownPins returns what is pinned in the room, and whether its owner was the last to change that, and when.
func (c *ZaloClient) shownPins(ctx context.Context, room id.RoomID) (events []id.EventID, byOwner bool, when time.Time, err error) {
	server, ok := c.connector.Bridge.Matrix.(bridgev2.MatrixConnectorWithArbitraryRoomState)
	if !ok {
		return nil, false, when, errors.New("the state of rooms can't be read")
	}
	state, err := server.GetStateEvent(ctx, room, event.StatePinnedEvents, "")
	if errors.Is(err, mautrix.MNotFound) || err == nil && state == nil {
		return nil, false, when, nil
	} else if err != nil {
		return nil, false, when, err
	}
	if content, ok := state.Content.Parsed.(*event.PinnedEventsEventContent); ok {
		events = content.Pinned
	}
	return events, state.Sender == c.login.UserMXID, time.UnixMilli(state.Timestamp), nil
}

func (c *ZaloClient) showPins(ctx context.Context, room id.RoomID, events []id.EventID) (ok bool) {
	content := &event.Content{Parsed: &event.PinnedEventsEventContent{Pinned: events}}
	_, err := c.connector.Bridge.Bot.SendState(ctx, room, event.StatePinnedEvents, "", content, time.Now())
	if err != nil {
		c.login.Log.Err(err).Stringer("room_id", room).Msg("Failed to pin messages in a room")
	}
	return err == nil
}

// saySame says why a change by the owner is undone.
func (c *ZaloClient) saySame(ctx context.Context, room id.RoomID, why error) {
	_, _ = c.note(ctx, room, "⚠️ That didn't work in Zalo, so the pins here are the same as there again: "+reason(why), time.Now())
}

func (c *ZaloClient) note(ctx context.Context, room id.RoomID, text string, at time.Time) (id.EventID, error) {
	content := &event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgNotice, Body: text, Mentions: &event.Mentions{}}}
	sent, err := c.connector.Bridge.Bot.SendMessage(ctx, room, event.EventMessage, content, &bridgev2.MatrixSendExtra{Timestamp: at})
	if err != nil {
		c.login.Log.Err(err).Stringer("room_id", room).Msg("Failed to write a notice about pinned messages")
		return "", err
	}
	return sent.EventID, nil
}

func (c *ZaloClient) takeAway(ctx context.Context, room id.RoomID, target id.EventID) {
	content := &event.Content{Parsed: &event.RedactionEventContent{Redacts: target}}
	if _, err := c.connector.Bridge.Bot.SendMessage(ctx, room, event.EventRedaction, content, &bridgev2.MatrixSendExtra{Timestamp: time.Now()}); err != nil {
		c.login.Log.Err(err).Stringer("room_id", room).Msg("Failed to take away what stood for a pin")
	}
}

// letPin sets who may pin in a room from before this was possible.
func (c *ZaloClient) letPin(ctx context.Context, r pinRoom) {
	levels, err := c.connector.Bridge.Matrix.GetPowerLevels(ctx, r.room)
	if err != nil {
		c.login.Log.Err(err).Stringer("room_id", r.room).Msg("Failed to look up who may pin in a room")
		return
	}
	if _, ok := levels.Events[event.StatePinnedEvents.Type]; ok {
		return
	}
	if kind, chat, ok := parsePortalID(r.key.ID); ok {
		c.send(&simplevent.ChatResync{
			EventMeta:       c.existing(bridgev2.RemoteEventChatResync, kind, chat, c.ownID(), time.Time{}),
			GetChatInfoFunc: c.GetChatInfo,
		})
	}
}

// changedPins compares what is shown in a room with what it had, both in the order of Matrix. when is the time of
// the change.
func changedPins(state roomPins, shown []id.EventID, when time.Time) (removed []pin, added []id.EventID) {
	for _, p := range state.Pins {
		if p.Event != "" && !slices.Contains(shown, p.Event) && when.Sub(p.At) > pinLag {
			removed = append(removed, p)
		}
	}
	had := state.events()
	for _, e := range shown {
		if !slices.Contains(had, e) {
			added = append(added, e)
		}
	}
	return removed, added
}

// passOnPins does in Zalo what the owner did in the room. It returns what Zalo has then.
func (c *ZaloClient) passOnPins(ctx context.Context, account Account, r pinRoom, state roomPins, shown []id.EventID, when time.Time, list api.PinnedMessages) (api.PinnedMessages, error) {
	c.sending.Lock()
	defer c.sending.Unlock()
	kind, chat, _ := parsePortalID(r.key.ID)
	// do makes a change that has to name the version of the list, and gets the new list.
	do := func(change func(version model.Int) error) error {
		err := change(list.Version)
		if isCode(err, api.CodePinsChanged) {
			if list, err = refreshed(list)(account.GetPinnedMessages(ctx, chat, kind)); err == nil {
				err = change(list.Version)
			}
		}
		if err != nil {
			return err
		}
		list, err = refreshed(list)(account.GetPinnedMessages(ctx, chat, kind))
		return err
	}
	removed, added := changedPins(state, shown, when)
	log := c.login.Log.With().Str("portal_id", string(r.key.ID)).Logger()
	var problems []error
	for _, p := range removed {
		if !slices.ContainsFunc(list.Items, p.is) {
			continue // somebody else was faster
		}
		ref := model.PinnedTopicRef{TopicID: p.ID, TopicType: p.Type}
		err := do(func(version model.Int) error { return account.UnpinMessage(ctx, ref, version, chat, kind) })
		log.Info().Err(err).Int("kind", int(p.Type)).Msg("Unpinned in Zalo")
		problems = append(problems, err)
	}
	for _, e := range added {
		message, err := c.connector.Bridge.DB.Message.GetPartByMXID(ctx, e)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if message == nil || message.Room != r.key {
			problems = append(problems, errNotInZalo)
			continue
		}
		if slices.ContainsFunc(list.Items, func(topic model.GroupTopic) bool {
			content, ok := topic.Pinned()
			return ok && topic.Type == model.Int(model.GroupTopicMessage) && messageID(content.GlobalMsgID, "") == message.ID
		}) {
			continue
		}
		if list.Limit > 0 && len(list.Items) >= int(list.Limit) {
			problems = append(problems, errTooManyPins)
			continue
		}
		content, err := c.pinContent(ctx, r.room, message)
		if err == nil {
			err = do(func(version model.Int) error { return account.PinMessage(ctx, content, version, chat, kind) })
			log.Info().Err(err).Int("message_kind", int(content.MsgType)).Msg("Pinned in Zalo")
		}
		problems = append(problems, err)
	}
	return list, errors.Join(problems...)
}

// refreshed keeps the old list if there is no new one.
func refreshed(old api.PinnedMessages) func(api.PinnedMessages, error) (api.PinnedMessages, error) {
	return func(list api.PinnedMessages, err error) (api.PinnedMessages, error) {
		if err != nil {
			return old, err
		}
		return list, nil
	}
}

// pinContent describes a message to pin the way Zalo Web does.
func (c *ZaloClient) pinContent(ctx context.Context, room id.RoomID, message *database.Message) (content model.PinnedContent, err error) {
	original, err := c.quote(ctx, room, message)
	if err != nil {
		return content, err
	}
	content = model.PinnedContent{
		ClientMsgID: original.CliMsgID, GlobalMsgID: original.MsgID, SenderUID: original.UIDFrom,
		MsgType: model.MessageRef{MsgType: original.MsgType}.PinType(),
	}
	if original.UIDFrom == c.ownID() {
		content.SenderName = c.login.RemoteName
	} else if ghost, err := c.connector.Bridge.GetExistingGhostByID(ctx, message.SenderID); err == nil && ghost != nil {
		content.SenderName = ghost.Name
	}
	return describePin(content, original), nil
}

func describePin(content model.PinnedContent, original *model.Quote) model.PinnedContent {
	attachment, ok := original.Content.Attachment()
	if !ok {
		content.Title = original.Content.Text
		return content
	}
	switch original.MsgType {
	case "chat.photo", "chat.gif", "chat.video.msg", "chat.doodle":
		content.Thumb, content.Title = cmp.Or(attachment.Thumb, attachment.Href), attachment.Title
	case "share.file":
		content.Title, content.Extra = attachment.Title, jsonOrNothing(attachment.Params)
	case "chat.sticker":
		content.Extra = model.JSONText(original.Content.Object)
	case "chat.location.new":
		content.Title = cmp.Or(attachment.Description, attachment.Title)
	case "chat.voice":
	default:
		content.Href, content.Thumb, content.Title = attachment.Href, attachment.Thumb, attachment.Title
		extra, _ := json.Marshal(map[string]string{"action": attachment.Action, "params": attachment.Params})
		content.Extra = extra
	}
	return content
}

func jsonOrNothing(text string) model.JSONText {
	if !json.Valid([]byte(text)) {
		return nil
	}
	return model.JSONText(text)
}

// placePins finds an event in the room for everything that is pinned in Zalo, or makes one.
func (c *ZaloClient) placePins(ctx context.Context, r pinRoom, state roomPins, shown []id.EventID, list api.PinnedMessages) []pin {
	pins := []pin{}
	for _, topic := range list.Items {
		placed := pin{ID: topic.ID, Type: topic.Type}
		var before pin
		if i := slices.IndexFunc(state.Pins, func(p pin) bool { return p.is(topic) }); i >= 0 {
			before = state.Pins[i]
		}
		if before.Event != "" && before.StandIn == "" {
			placed = before
		} else if placed.Event = c.pinnedEvent(ctx, topic, shown); placed.Event == "" {
			placed = c.standIn(ctx, r, topic, before)
		} else if !slices.Contains(shown, placed.Event) {
			placed.At = time.Now()
		}
		pins = append(pins, placed)
	}
	return pins
}

// pinnedEvent returns the event of a pinned message that is in the room.
func (c *ZaloClient) pinnedEvent(ctx context.Context, topic model.GroupTopic, shown []id.EventID) id.EventID {
	content, ok := topic.Pinned()
	if !ok || topic.Type != model.Int(model.GroupTopicMessage) {
		return ""
	}
	known := c.knownMessage(ctx, content.GlobalMsgID, content.ClientMsgID)
	if known == "" {
		return ""
	}
	db := c.connector.Bridge.DB.Message
	for _, e := range shown { // the owner may have chosen another part of it
		if part, err := db.GetPartByMXID(ctx, e); err == nil && part != nil && part.ID == known {
			return e
		}
	}
	if part, err := db.GetFirstPartByID(ctx, c.login.ID, known); err == nil && part != nil && !part.HasFakeMXID() {
		return part.MXID
	}
	return ""
}

// standIn writes a notice to pin in place of something that isn't in the room, unless that was done before.
func (c *ZaloClient) standIn(ctx context.Context, r pinRoom, topic model.GroupTopic, before pin) pin {
	text := standInText(topic)
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(text))
	placed := pin{ID: topic.ID, Type: topic.Type, StandIn: fmt.Sprintf("%x", hash.Sum64()), At: time.Now()}
	if before.StandIn == placed.StandIn {
		return before
	}
	at := time.Now()
	// With the time of the last message, so that the room keeps its place in the list.
	if last, err := c.connector.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, r.key, at.Add(time.Minute)); err == nil && last != nil {
		at = last.Timestamp
	}
	var err error
	if placed.Event, err = c.note(ctx, r.room, text, at); err != nil {
		return before
	}
	return placed
}

var pinLabels = map[model.Int]string{
	31: "🎤 Voice message", 32: "📷 Photo", 36: "😀 Sticker", 37: "🎨 Drawing", 38: "🔗 Link", 43: "📍 Location", 44: "🎬 Video",
	46: "📄 File", 49: "🎞️ GIF",
}

const longestStandIn = 500

func standInText(topic model.GroupTopic) string {
	content, _ := topic.Pinned()
	text := strings.TrimSpace(msgconv.WithEmoji(content.Title))
	var label string
	switch model.GroupTopicType(topic.Type) {
	case model.GroupTopicMessage:
		label = pinLabels[content.MsgType]
	case model.GroupTopicLink:
		label = "🔗 Link"
	case model.GroupTopicPoll:
		label, text = "📊 Poll", cmp.Or(strings.TrimSpace(content.Question), text)
	case model.GroupTopicReminder:
		label = "☑️ Reminder"
	default:
		label = "📝 Note"
	}
	if long := []rune(text); len(long) > longestStandIn {
		text = string(long[:longestStandIn]) + "…"
	}
	if strings.HasPrefix(content.Href, "https://") && !strings.Contains(text, content.Href) {
		text = strings.TrimSpace(text + "\n" + content.Href)
	}
	parts := []string{"📌 Pinned in Zalo"}
	for _, part := range []string{strings.TrimSpace(content.SenderName), label, text} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts, ": ")
}

// reason says in words why Zalo didn't do something about pins.
func reason(err error) string {
	switch {
	case isCode(err, api.CodePinsChanged), isCode(err, codePinnedChatsChanged):
		return "they were changed somewhere else at the same time. Please try again."
	case isCode(err, api.CodeNotFriends):
		return "Zalo allows this only between friends."
	case errors.Is(err, bridgev2.ErrNotLoggedIn):
		return "I'm not connected to Zalo right now."
	}
	return strings.ReplaceAll(err.Error(), "\n", "; ") + "."
}
