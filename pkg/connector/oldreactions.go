package connector

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

const (
	maxReactionPages = 50
	// firstAction is where Zalo Web begins in a new session.
	firstAction model.ID = "1"
)

// reactionTimeout is how long Zalo may take for a page of old reactions. A variable for the tests.
var reactionTimeout = 30 * time.Second

// oldReactions is where the answer to fetchOldReactions goes. The answers for the catching up take the usual way.
type oldReactions struct {
	mu      sync.Mutex
	isGroup bool
	page    chan *model.OldReactions // nil if none is waited for
}

// gotOldReactions returns false if nobody waits for these.
func (c *ZaloClient) gotOldReactions(page *model.OldReactions) bool {
	c.reactions.mu.Lock()
	defer c.reactions.mu.Unlock()
	if c.reactions.page == nil || c.reactions.isGroup != page.IsGroup {
		return false
	}
	c.reactions.page <- page
	c.reactions.page = nil
	return true
}

func (c *ZaloClient) reactionPage(ctx context.Context, account Account, kind model.ThreadType, after model.ID) (*model.OldReactions, error) {
	page := make(chan *model.OldReactions, 1)
	c.reactions.mu.Lock()
	c.reactions.page, c.reactions.isGroup = page, kind == model.ThreadGroup
	c.reactions.mu.Unlock()
	defer func() {
		c.reactions.mu.Lock()
		defer c.reactions.mu.Unlock()
		c.reactions.page = nil
	}()
	if err := account.RequestOldReactions(ctx, kind, after); err != nil {
		return nil, err
	}
	select {
	case got := <-page:
		return got, nil
	case <-time.After(reactionTimeout):
		return nil, errors.New("no answer in time")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchOldReactions gets all reactions that Zalo still has and puts them on the messages that are here. It returns how many
// those are, also when an error ended it early.
func (c *ZaloClient) fetchOldReactions(ctx context.Context, account Account) (count int, err error) {
	var all []*model.Reaction
	for _, kind := range []model.ThreadType{model.ThreadUser, model.ThreadGroup} {
		after, pages, before := firstAction, 0, len(all)
		var failed error
		for pages < maxReactionPages {
			var page *model.OldReactions
			if page, failed = c.reactionPage(ctx, account, kind, after); failed != nil {
				err = failed
				break
			}
			pages++
			all = append(all, page.Reactions...)
			if !page.More || page.LastActionID == "" || page.LastActionID == after {
				break
			}
			after = page.LastActionID
		}
		c.login.Log.Info().Err(failed).Bool("groups", kind == model.ThreadGroup).Int("pages", pages).Int("reactions", len(all)-before).
			Msg("Asked Zalo for old reactions")
	}
	for _, message := range c.foldReactions(all) {
		target := c.knownMessage(ctx, message.id, message.cliID)
		if target == "" {
			continue
		}
		for _, user := range message.users {
			count += len(user.Reactions)
		}
		c.send(&simplevent.ReactionSync{
			EventMeta:     c.existing(bridgev2.RemoteEventReactionSync, message.kind, message.chat, c.ownID(), message.last),
			TargetMessage: target,
			Reactions:     &bridgev2.ReactionSyncData{Users: message.users},
		})
	}
	return count, err
}

// reactedMessage is what the reactions to a message came to in the end.
type reactedMessage struct {
	kind      model.ThreadType
	chat      model.ID
	id, cliID model.ID
	users     map[networkid.UserID]*bridgev2.ReactionSyncUser
	last      time.Time
}

// foldReactions goes through reactions in the order in which they were made.
func (c *ZaloClient) foldReactions(all []*model.Reaction) (messages []*reactedMessage) {
	all = slices.Clone(all)
	slices.SortStableFunc(all, func(a, b *model.Reaction) int { return a.Data.TS.Time().Compare(b.Data.TS.Time()) })
	type key struct {
		kind     model.ThreadType
		chat, id model.ID
	}
	found := map[key]*reactedMessage{}
	for _, r := range all {
		kind, at := model.ThreadUser, r.Data.TS.Time()
		if r.IsGroup {
			kind = model.ThreadGroup
		}
		for _, target := range r.Data.Content.RMsg {
			k := key{kind, r.ThreadID, model.ID(messageID(target.GMsgID, target.CMsgID))}
			if k.id == "" || !isNumber(string(r.Data.UIDFrom)) {
				continue
			}
			message := found[k]
			if message == nil {
				message = &reactedMessage{
					kind: kind, chat: r.ThreadID, id: target.GMsgID, cliID: target.CMsgID,
					users: map[networkid.UserID]*bridgev2.ReactionSyncUser{},
				}
				found[k] = message
				messages = append(messages, message)
			}
			message.last = at
			from := networkid.UserID(r.Data.UIDFrom)
			user := cmp.Or(message.users[from], &bridgev2.ReactionSyncUser{})
			message.users[from] = user
			icon := networkid.EmojiID(r.Data.Content.RIcon)
			if icon == "" {
				// All taken back. Only now it is sure that there are no others from earlier.
				user.Reactions, user.HasAllReactions = nil, true
			} else if !slices.ContainsFunc(user.Reactions, func(other *bridgev2.BackfillReaction) bool { return other.EmojiID == icon }) {
				user.Reactions = append(user.Reactions, &bridgev2.BackfillReaction{
					Timestamp: at, Sender: c.sender(r.Data.UIDFrom), EmojiID: icon, Emoji: msgconv.ReactionToMatrix(string(icon)),
				})
			}
		}
	}
	return messages
}
