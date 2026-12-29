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

// FetchMessages fills a new group room with its latest messages. Zalo has no such history for chats with one person,
// and what is missed later comes with the catching up.
func (c *ZaloClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	nothing := &bridgev2.FetchMessagesResponse{Forward: params.Forward}
	kind, chat, ok := parsePortalID(params.Portal.ID)
	if !ok || kind != model.ThreadGroup || !params.Forward || params.AnchorMessage != nil {
		return nothing, nil
	}
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	var messages []*model.Message
	recalled, seen := map[model.ID]bool{}, map[model.ID]bool{}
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
			} else if m.Data.MsgID != "" && !seen[m.Data.MsgID] {
				seen[m.Data.MsgID] = true
				messages = append(messages, m)
			}
		}
		if len(messages) >= params.Count || !page.HasMore || page.LastMsgID == "" || page.LastMsgID == options.LastMsgID ||
			page.IsFiltered && len(page.Messages) == 0 {
			break
		}
		options.LastMsgID, options.IsOld = page.LastMsgID, page.IsOld
	}
	messages = slices.DeleteFunc(messages, func(m *model.Message) bool { return recalled[m.Data.MsgID] })
	slices.SortFunc(messages, func(a, b *model.Message) int {
		switch {
		case a.Data.MsgID == b.Data.MsgID:
			return 0
		case newer(a.Data.MsgID, b.Data.MsgID):
			return 1
		}
		return -1
	})
	messages = messages[max(0, len(messages)-params.Count):]
	result := &bridgev2.FetchMessagesResponse{Forward: true, MarkRead: true}
	for _, m := range messages {
		result.Messages = append(result.Messages, &bridgev2.BackfillMessage{
			ConvertedMessage: c.convert(ctx, m, seen),
			Sender:           c.sender(m.Data.UIDFrom),
			ID:               networkid.MessageID(m.Data.MsgID),
			Timestamp:        m.Data.TS.Time(),
		})
	}
	return result, nil
}
