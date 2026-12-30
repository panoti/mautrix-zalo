package connector

import (
	"context"
	"time"

	"github.com/panoti/zca-go/api"
	"maunium.net/go/mautrix/bridgev2"
)

var (
	_ bridgev2.MuteHandlingNetworkAPI         = (*ZaloClient)(nil)
	_ bridgev2.MarkedUnreadHandlingNetworkAPI = (*ZaloClient)(nil)
)

// HandleMute turns the notifications of a chat off or on in Zalo. What Zalo told us itself comes back here too, so only a
// difference to that is passed on.
func (c *ZaloClient) HandleMute(ctx context.Context, msg *bridgev2.MatrixMute) error {
	muted, key := msg.Content.IsMuted(), msg.Portal.PortalKey
	told, err := c.toldMute(ctx, key)
	if err != nil || told == mutedIf(muted) {
		return err
	}
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return err
	}
	options := api.SetMuteOptions{Duration: api.MuteForever, Action: api.MuteOn}
	if !muted {
		options.Action = api.MuteOff
	}
	c.sending.Lock()
	defer c.sending.Unlock()
	if err := account.SetMute(ctx, options, chat, kind); err != nil {
		return sendError(err)
	}
	c.login.Log.Info().Str("portal_id", string(key.ID)).Bool("muted", muted).Msg("Changed the mute of a chat in Zalo")
	c.setMute(key.ID, muted, time.Time{})
	return c.rememberMute(ctx, key, muted)
}

// HandleMarkedUnread marks a chat as unread in Zalo, or takes the mark away.
func (c *ZaloClient) HandleMarkedUnread(ctx context.Context, msg *bridgev2.MatrixMarkedUnread) error {
	marked, id := msg.Content.Unread, msg.Portal.ID
	if c.hasUnreadMark(id) == marked {
		return nil
	}
	kind, chat, account, err := c.reach(msg.Portal)
	if err != nil {
		return err
	}
	c.sending.Lock()
	defer c.sending.Unlock()
	// Before the call, since Zalo reports the change to us as well.
	c.unreadMarks.changes.Add(1)
	c.setUnreadMark(id, marked)
	change := account.RemoveUnreadMark
	if marked {
		change = account.AddUnreadMark
	}
	if _, err := change(ctx, chat, kind); err != nil {
		c.setUnreadMark(id, !marked)
		return sendError(err)
	}
	c.login.Log.Info().Str("portal_id", string(id)).Bool("marked", marked).Msg("Changed the unread mark of a chat in Zalo")
	return nil
}
