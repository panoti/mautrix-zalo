package connector

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

const (
	codeNoMoreHistory = -69
	maxHistoryPages   = 10
	// copiesAtOnce is for the photos and files of old messages.
	copiesAtOnce = 4
)

// FetchMessages fills a new room with its latest messages: those from the phone if it was asked, else what Zalo has.
// That is nothing for chats with one person. What is missed later comes with the catching up.
func (c *ZaloClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	nothing := &bridgev2.FetchMessagesResponse{Forward: params.Forward}
	kind, chat, ok := parsePortalID(params.Portal.ID)
	if !ok || !params.Forward || params.AnchorMessage != nil {
		return nothing, nil
	}
	var messages []*model.Message
	synced, _ := params.BundledData.(*syncedChat)
	if synced != nil {
		messages = syncedMessages(synced.messages)
	}
	if len(messages) == 0 && kind == model.ThreadGroup {
		var err error
		if messages, err = c.groupHistory(ctx, chat, params.Count); err != nil {
			return nil, err
		}
	}
	result, messages := c.backfill(ctx, room{c.connector.Bridge.Bot, params.Portal.MXID}, messages, params.Count)
	if synced != nil {
		result.MarkRead, result.ReadUpTo = readUntil(messages, synced.seen)
		synced.unread = !result.MarkRead
	}
	return result, nil
}

// syncedChat goes along with the order to make a room.
type syncedChat struct {
	messages []api.SyncedMessage
	seen     *model.LastSeen // nil if it isn't known
	unread   bool            // set when the room is filled
}

// groupHistory gets the latest messages of a group from Zalo.
func (c *ZaloClient) groupHistory(ctx context.Context, chat model.ID, count int) ([]*model.Message, error) {
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	var messages []*model.Message
	recalled := map[model.ID]bool{}
	var options api.GetCloudMessageOptions
	for range maxHistoryPages {
		page, err := account.GetCloudMessage(ctx, chat, options)
		var refused *zca.APIError
		if errors.As(err, &refused) && refused.Code == codeNoMoreHistory {
			break
		}
		if err != nil {
			if len(messages) == 0 {
				return nil, err
			}
			c.login.Log.Err(err).Msg("Failed to get more of a group's history")
			break
		}
		for _, m := range page.Messages {
			if undo, ok := readUndo(m); ok {
				recalled[undo.Target.GlobalMsgID] = true
			} else if m.Data.MsgID != "" {
				messages = append(messages, m)
			}
		}
		if len(messages) >= count || !page.HasMore || page.LastMsgID == "" || page.LastMsgID == options.LastMsgID ||
			page.IsFiltered && len(page.Messages) == 0 {
			break
		}
		options.LastMsgID, options.IsOld = page.LastMsgID, page.IsOld
	}
	return slices.DeleteFunc(messages, func(m *model.Message) bool { return recalled[m.Data.MsgID] }), nil
}

// backfill puts messages in order and turns the latest of them into Matrix's form. It also returns which ones those are.
func (c *ZaloClient) backfill(ctx context.Context, to room, messages []*model.Message, count int) (*bridgev2.FetchMessagesResponse, []*model.Message) {
	messages = slices.DeleteFunc(messages, func(m *model.Message) bool { return c.wasRecalled(m.Data.MsgID) })
	id := func(m *model.Message) networkid.MessageID { return messageID(m.Data.MsgID, m.Data.CliMsgID) }
	slices.SortStableFunc(messages, func(a, b *model.Message) int {
		return cmp.Or(a.Data.TS.Time().Compare(b.Data.TS.Time()), len(id(a))-len(id(b)), cmp.Compare(id(a), id(b)))
	})
	messages = slices.CompactFunc(messages, func(a, b *model.Message) bool { return id(a) == id(b) })
	messages = messages[max(0, len(messages)-count):]
	together := map[networkid.MessageID]bool{}
	for _, m := range messages {
		together[id(m)] = true
	}
	result := &bridgev2.FetchMessagesResponse{Forward: true, MarkRead: true}
	result.Messages = make([]*bridgev2.BackfillMessage, len(messages))
	var copies sync.WaitGroup
	free := make(chan struct{}, copiesAtOnce)
	for i, m := range messages {
		free <- struct{}{}
		copies.Go(func() {
			defer func() { <-free }()
			result.Messages[i] = &bridgev2.BackfillMessage{
				ConvertedMessage: c.convert(ctx, to, m, together),
				Sender:           c.sender(m.Data.UIDFrom),
				ID:               id(m),
				Timestamp:        m.Data.TS.Time(),
			}
		})
	}
	copies.Wait()
	return result, messages
}
