package connector

import (
	"context"
	"errors"
	"slices"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

const (
	codeNoMoreHistory = -69
	maxHistoryPages   = 10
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
	if synced, ok := params.BundledData.([]api.SyncedMessage); ok {
		messages = syncedMessages(synced)
	}
	if len(messages) == 0 && kind == model.ThreadGroup {
		var err error
		if messages, err = c.groupHistory(ctx, chat, params.Count); err != nil {
			return nil, err
		}
	}
	return c.backfill(ctx, messages, params.Count), nil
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

// backfill puts messages in order and turns the latest of them into Matrix's form.
func (c *ZaloClient) backfill(ctx context.Context, messages []*model.Message, count int) *bridgev2.FetchMessagesResponse {
	messages = slices.DeleteFunc(messages, func(m *model.Message) bool { return c.wasRecalled(m.Data.MsgID) })
	slices.SortFunc(messages, func(a, b *model.Message) int {
		switch {
		case a.Data.MsgID == b.Data.MsgID:
			return 0
		case newer(a.Data.MsgID, b.Data.MsgID):
			return 1
		}
		return -1
	})
	messages = slices.CompactFunc(messages, func(a, b *model.Message) bool { return a.Data.MsgID == b.Data.MsgID })
	messages = messages[max(0, len(messages)-count):]
	together := map[model.ID]bool{}
	for _, m := range messages {
		together[m.Data.MsgID] = true
	}
	result := &bridgev2.FetchMessagesResponse{Forward: true, MarkRead: true}
	for _, m := range messages {
		result.Messages = append(result.Messages, &bridgev2.BackfillMessage{
			ConvertedMessage: c.convert(ctx, m, together),
			Sender:           c.sender(m.Data.UIDFrom),
			ID:               networkid.MessageID(m.Data.MsgID),
			Timestamp:        m.Data.TS.Time(),
		})
	}
	return result
}
