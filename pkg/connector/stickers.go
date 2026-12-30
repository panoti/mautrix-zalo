package connector

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2/commands"
)

// stickerSets are the sets of stickers of an account.
type stickerSets struct {
	mu     sync.Mutex
	store  []model.StickerCategoryInfo
	stored time.Time
	told   bool
}

// storeAge is how long the list of the store is kept.
const storeAge = 24 * time.Hour

// stickerStore returns all sets that Zalo offers.
func (c *ZaloClient) stickerStore(ctx context.Context, account Account) ([]model.StickerCategoryInfo, error) {
	c.sets.mu.Lock()
	defer c.sets.mu.Unlock()
	if len(c.sets.store) > 0 && time.Since(c.sets.stored) < storeAge {
		return c.sets.store, nil
	}
	sets, err := account.GetStickerStore(ctx)
	if err == nil {
		c.sets.store, c.sets.stored = sets, time.Now()
	}
	return sets, err
}

// installedNames returns the names of the sets in the owner's picker, in its order.
func (c *ZaloClient) installedNames(ctx context.Context, account Account) ([]string, error) {
	installed, err := account.GetInstalledStickers(ctx)
	if err != nil {
		return nil, err
	}
	store, err := c.stickerStore(ctx, account)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to get the list of all sets of stickers")
	}
	names := make([]string, len(installed.CategoryIDs))
	for i, id := range installed.CategoryIDs {
		if at := slices.IndexFunc(store, func(set model.StickerCategoryInfo) bool { return set.ID == id }); at >= 0 {
			names[i] = strings.TrimSpace(store[at].Name)
		}
		names[i] = cmp.Or(names[i], fmt.Sprintf("set %d", id))
	}
	c.login.Log.Info().Int("count", len(names)).Any("sets", installed.CategoryIDs).Int64("version", int64(installed.Version)).
		Msg("Got the list of sticker sets")
	return names, nil
}

func listNames(names []string) string {
	lines := []string{fmt.Sprintf("%d sets of stickers are installed in your Zalo:", len(names)), ""}
	for i, name := range names {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, name))
	}
	return strings.Join(lines, "\n")
}

var cmdStickers = &commands.FullHandler{
	Name: "stickers",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "List the sets of stickers that are installed in Zalo",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		client := ce.User.GetDefaultLogin().Client.(*ZaloClient)
		account, err := client.connected()
		if err != nil {
			ce.Reply("There is no connection to Zalo right now.")
			return
		}
		names, err := client.installedNames(ce.Ctx, account)
		if err != nil {
			ce.Reply("Failed to ask Zalo: %v", err)
			return
		}
		ce.Reply("%s", listNames(names))
	},
}

// tellStickers writes the list to the owner once, to compare it with the phone.
func (c *ZaloClient) tellStickers(account Account) {
	c.sets.mu.Lock()
	told := c.sets.told
	c.sets.told = true
	c.sets.mu.Unlock()
	if told {
		return
	}
	ctx, cancel := context.WithTimeout(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx), 2*time.Minute)
	defer cancel()
	names, err := c.installedNames(ctx, account)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to get the list of sticker sets")
		c.tell(ctx, "Failed to get the list of your sticker sets from Zalo.")
		return
	}
	c.tell(ctx, listNames(names)+"\n\nPlease compare them with your phone.")
}
