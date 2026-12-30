package connector

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

var cmdReconnect = &commands.FullHandler{
	Name: "reconnect",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionAuth,
		Description: "Connect to Zalo again, after Zalo Web was open or when the connection is stuck",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		for _, login := range ce.User.GetUserLogins() {
			client := login.Client.(*ZaloClient)
			client.Disconnect()
			client.setPaused(false)
			client.start(nil)
			ce.Reply("Connecting %s to Zalo again.", login.RemoteName)
		}
	},
}

const maxMatches = 15

var cmdOpen = &commands.FullHandler{
	Name: "open",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Open the room of a friend or a group. Accents don't matter.",
		Args:        "<_part of the name_>",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		if strings.TrimSpace(ce.RawArgs) == "" {
			ce.Reply("Usage: `$cmdprefix open <part of the name>`")
			return
		}
		login := ce.User.GetDefaultLogin()
		client := login.Client.(*ZaloClient)
		matches, err := client.find(ce.Ctx, ce.RawArgs)
		switch {
		case err != nil:
			ce.Reply("Failed to ask Zalo: %v", err)
		case len(matches) == 0:
			ce.Reply("No friend or group has that in its name.")
		case len(matches) > 1:
			lines := []string{"More than one fits. Send `$cmdprefix open` with more of the name, or with the code:", ""}
			for _, m := range matches[:min(len(matches), maxMatches)] {
				lines = append(lines, fmt.Sprintf("* %s: `%s`", m.name, m.id))
			}
			if more := len(matches) - maxMatches; more > 0 {
				lines = append(lines, fmt.Sprintf("* and %d more", more))
			}
			ce.Reply("%s", strings.ReplaceAll(strings.Join(lines, "\n"), "$cmdprefix", ce.Bridge.Config.CommandPrefix))
		default:
			client.openRoom(ce, matches[0])
		}
	},
}

const newestSets = 10

var cmdStickers = &commands.FullHandler{
	Name: "stickers",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "List your sets of stickers, find more of them, and add them here without changing Zalo.",
		Args:        "[find|add|remove <_name or number_>]",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		client := ce.User.GetDefaultLogin().Client.(*ZaloClient)
		account, err := client.connected()
		if err != nil {
			ce.Reply("There is no connection to Zalo right now.")
			return
		}
		store, err := client.stickerStore(ce.Ctx, account)
		if err != nil {
			ce.Reply("Failed to ask Zalo for its stickers: %v", err)
			return
		}
		installed, all, err := client.wantedSets(ce.Ctx, account)
		if err != nil {
			ce.Reply("Failed to ask Zalo for your stickers: %v", err)
			return
		}
		known := client.withNames(ce.Ctx, account, store, all)
		action, words, _ := strings.Cut(strings.TrimSpace(ce.RawArgs), " ")
		words = strings.TrimSpace(words)
		if action == "" {
			ce.Reply("%s", client.describeSets(store, known, installed, all))
			return
		}
		if words == "" || !slices.Contains([]string{"find", "add", "remove"}, action) {
			ce.Reply("Usage: `%s stickers [find|add|remove <name or number>]`", ce.Bridge.Config.CommandPrefix)
			return
		}
		from := store
		if action == "remove" {
			from = nil
			for _, set := range all {
				from = append(from, model.StickerCategoryInfo{ID: model.Int(set), Name: nameOf(known, set)})
			}
		}
		matches := findSets(from, words)
		switch {
		case len(matches) == 0:
			ce.Reply("No set of stickers has that in its name.")
		case action == "find" || len(matches) > 1:
			lines := []string{"These fit. The number works too:", ""}
			for _, m := range matches[:min(len(matches), maxMatches)] {
				lines = append(lines, fmt.Sprintf("* %s: `%s`", m.name, m.id))
			}
			if more := len(matches) - maxMatches; more > 0 {
				lines = append(lines, fmt.Sprintf("* and %d more", more))
			}
			ce.Reply("%s", strings.Join(lines, "\n"))
		default:
			client.changeExtra(ce, action == "add", matches[0], installed, all)
		}
	},
}

// describeSets lists the sets that are here, and new ones from the store.
func (c *ZaloClient) describeSets(store, known []model.StickerCategoryInfo, installed, all []int) string {
	meta := c.stickerMetadata()
	lines := []string{fmt.Sprintf("**%d sets installed in Zalo, %d more only here:**", len(installed), len(all)-len(installed)), ""}
	for i, set := range all {
		line := fmt.Sprintf("%d. %s", i+1, nameOf(known, set))
		switch {
		case i >= maxSets:
			line += fmt.Sprintf(" (left out, %d is the most)", maxSets)
		case !slices.Contains(meta.Sets, set):
			line += " (not copied yet)"
		case i >= len(installed):
			line += " (only here)"
		}
		lines = append(lines, line)
	}
	var others []model.StickerCategoryInfo
	for _, set := range store {
		if !slices.Contains(all, int(set.ID)) {
			others = append(others, set)
		}
	}
	slices.SortFunc(others, func(a, b model.StickerCategoryInfo) int { return cmp.Compare(b.ID, a.ID) })
	if len(others) > 0 {
		lines = append(lines, "", "**New in the store:**", "")
		for _, set := range others[:min(len(others), newestSets)] {
			lines = append(lines, fmt.Sprintf("* %s: `%d`", nameOf(store, int(set.ID)), set.ID))
		}
	}
	return strings.Join(lines, "\n")
}

// changeExtra adds a set here or takes it out again. Zalo's own list stays as it is.
func (c *ZaloClient) changeExtra(ce *commands.Event, add bool, m match, installed, all []int) {
	set, err := strconv.Atoi(string(m.id))
	switch {
	case err != nil:
		ce.Reply("That set has no usable number.")
		return
	case slices.Contains(installed, set) && add:
		ce.Reply("%s is installed in Zalo, so it is here already.", m.name)
		return
	case slices.Contains(installed, set):
		ce.Reply("%s is installed in Zalo. Remove it there, and it goes here too.", m.name)
		return
	case add && slices.Contains(all, set):
		ce.Reply("%s is here already.", m.name)
		return
	case add && len(all) >= maxSets:
		ce.Reply("There are %d sets already, and that is the most.", len(all))
		return
	}
	done := "removed"
	if add {
		done = "added"
		ce.Reply("Adding %s…", m.name)
	}
	c.changeMetadata(func(meta *UserLoginMetadata) {
		meta.Stickers.Extra = slices.DeleteFunc(slices.Clone(meta.Stickers.Extra), func(each int) bool { return each == set })
		if add {
			meta.Stickers.Extra = append(meta.Stickers.Extra, set)
		}
	})
	c.refreshStickers(func(err error) {
		text := fmt.Sprintf("%s is %s.", m.name, done)
		if there := slices.Contains(c.stickerMetadata().Sets, set); there != add {
			text = fmt.Sprintf("%s couldn't be %s yet, I try again later: %v", m.name, done, err)
		}
		c.tell(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx), text)
	})
}

type match struct {
	id   networkid.PortalID
	name string
}

// find looks for friends and groups by name, or for one of them by the id of its room.
func (c *ZaloClient) find(ctx context.Context, query string) ([]match, error) {
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	all := []match{}
	if cloud := account.SendToMeID(); cloud != "" {
		if found, err := findUser(ctx, account, cloud); err == nil {
			all = append(all, match{portalID(model.ThreadUser, cloud), found.name})
		}
	}
	friends, err := account.GetAllFriends(ctx, api.GetAllFriendsOptions{})
	if err != nil {
		return nil, err
	}
	for _, friend := range friends {
		all = append(all, match{portalID(model.ThreadUser, friend.UserID), strings.TrimSpace(friend.DisplayName)})
	}
	groups, err := account.GetAllGroups(ctx)
	if err != nil {
		return nil, err
	}
	var ids []model.ID
	for id := range groups.GridVerMap {
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		details, err := account.GetGroupInfo(ctx, ids...)
		if err != nil {
			return nil, err
		}
		for id, group := range details.GridInfoMap {
			all = append(all, match{portalID(model.ThreadGroup, id), strings.TrimSpace(group.Name)})
		}
	}
	return pick(all, query), nil
}

func pick(all []match, query string) []match {
	query = strings.TrimSpace(query)
	wanted := simplify(query)
	var exact, partly []match
	for _, m := range all {
		switch name := simplify(m.name); {
		case string(m.id) == query:
			return []match{m}
		case name == wanted:
			exact = append(exact, m)
		case strings.Contains(name, wanted):
			partly = append(partly, m)
		}
	}
	if len(exact) == 1 {
		return exact
	}
	slices.SortFunc(partly, func(a, b match) int { return strings.Compare(simplify(a.name), simplify(b.name)) })
	return append(exact, partly...)
}

// simplify drops capitals and accents, so that "duong" finds "Đường".
func simplify(name string) string {
	plain, _, err := transform.String(transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC), strings.ToLower(name))
	if err != nil {
		plain = strings.ToLower(name)
	}
	return strings.ReplaceAll(plain, "đ", "d")
}

func (c *ZaloClient) openRoom(ce *commands.Event, m match) {
	portal, err := ce.Bridge.GetPortalByKey(ce.Ctx, networkid.PortalKey{ID: m.id, Receiver: c.login.ID})
	if err != nil {
		ce.Reply("Failed to open the room: %v", err)
		return
	}
	if portal.MXID != "" {
		ce.Reply("%s has a room already: %s", m.name, portal.MXID.URI().MatrixToURL())
		return
	}
	info, err := c.GetChatInfo(ce.Ctx, portal)
	if err == nil {
		err = portal.CreateMatrixRoom(ce.Ctx, c.login, info)
	}
	if err != nil {
		ce.Reply("Failed to open the room: %v", err)
		return
	}
	ce.Reply("Opened %s: %s", m.name, portal.MXID.URI().MatrixToURL())
}

var _ bridgev2.NetworkAPI = (*ZaloClient)(nil)
