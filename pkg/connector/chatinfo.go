package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

type person struct{ name, avatar string }

func (p person) info() *bridgev2.UserInfo {
	info := &bridgev2.UserInfo{Avatar: avatar(p.avatar)}
	if p.name != "" {
		info.Name = &p.name
	}
	return info
}

var errUserNotFound = errors.New("Zalo doesn't know this user")

// findUser looks up someone, a friend or not.
func findUser(ctx context.Context, account Account, id model.ID) (person, error) {
	found, err := findUsers(ctx, account, id)
	if err != nil {
		return person{}, err
	}
	if p, ok := found[id]; ok {
		return p, nil
	}
	return person{}, errUserNotFound
}

const usersPerCall = 50

func findUsers(ctx context.Context, account Account, ids ...model.ID) (map[model.ID]person, error) {
	found := map[model.ID]person{}
	for some := range slices.Chunk(ids, usersPerCall) {
		answer, err := account.GetUserInfo(ctx, some, model.AvatarLarge)
		if err != nil {
			return found, err
		}
		for key, user := range answer.ChangedProfiles {
			p := person{cmp.Or(user.DisplayName, user.ZaloName), user.Avatar}
			found[model.ID(strings.TrimSuffix(key, "_0"))] = p
			if user.UserID != "" {
				found[user.UserID] = p
			}
		}
	}
	return found, nil
}

// GetUserInfo returns the name and the picture of someone.
func (c *ZaloClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	id := model.ID(ghost.ID)
	found, err := findUser(ctx, account, id)
	if err == nil && found.name != "" {
		return found.info(), nil
	}
	members, memberErr := findMembers(ctx, account, []model.ID{id})
	if member, ok := members[id]; ok {
		return member.info(), nil
	}
	return nil, cmp.Or(err, memberErr, errUserNotFound)
}

const membersPerCall = 50

func findMembers(ctx context.Context, account Account, ids []model.ID) (map[model.ID]person, error) {
	found := map[model.ID]person{}
	for some := range slices.Chunk(ids, membersPerCall) {
		answer, err := account.GetGroupMembersInfo(ctx, some...)
		if err != nil {
			return found, err
		}
		for key, p := range answer.Profiles {
			id := cmp.Or(p.ID, model.ID(strings.TrimSuffix(string(key), "_0")))
			found[id] = person{cmp.Or(p.DisplayName, p.ZaloName), p.Avatar}
		}
	}
	return found, nil
}

// GetChatInfo returns the name, the picture and the members of a chat.
func (c *ZaloClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	kind, chat, ok := parsePortalID(portal.ID)
	if !ok {
		return nil, fmt.Errorf("not a Zalo chat: %s", portal.ID)
	}
	var local *bridgev2.UserLocalPortalInfo
	if portal.MXID == "" { // the others are told in mute.go and pinnedchats.go
		local = c.localOf(portal.ID)
	}
	if kind == model.ThreadUser {
		info := c.directChat(chat)
		info.UserLocal = local
		return info, nil
	}
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	answer, err := account.GetGroupInfo(ctx, chat)
	if err != nil {
		return nil, err
	}
	group, ok := answer.GridInfoMap[chat]
	if !ok {
		return nil, errors.New("Zalo doesn't know this group, or you are not in it any more")
	}
	info := c.groupChat(ctx, account, group)
	info.UserLocal = local
	return info, nil
}

func (c *ZaloClient) directChat(other model.ID) *bridgev2.ChatInfo {
	members := bridgev2.ChatMemberMap{}
	members.Set(bridgev2.ChatMember{EventSender: c.sender(c.ownID())})
	members.Set(bridgev2.ChatMember{EventSender: c.sender(other)})
	kind := database.RoomTypeDM
	return &bridgev2.ChatInfo{
		Type: &kind,
		Members: &bridgev2.ChatMemberList{
			IsFull: true, OtherUserID: networkid.UserID(other), MemberMap: members,
			PowerLevels: &bridgev2.PowerLevelOverrides{Events: map[event.Type]int{event.StatePinnedEvents: 0}},
		},
		// Only the phone has old messages of these, see phone.go.
		CanBackfill: true,
	}
}

func (c *ZaloClient) groupChat(ctx context.Context, account Account, group api.GroupInfoEntry) *bridgev2.ChatInfo {
	ids := slices.Clone(group.MemberIDs)
	for _, versioned := range group.MemVerList {
		id, _, _ := strings.Cut(versioned, "_")
		ids = append(ids, model.ID(id))
	}
	slices.Sort(ids)
	ids = slices.DeleteFunc(slices.Compact(ids), func(id model.ID) bool { return !isNumber(string(id)) || id == c.ownID() })
	total := max(len(ids)+1, int(group.TotalMember))
	ids = ids[:min(len(ids), c.connector.Config.MaxGroupMembers)]

	profiles, err := findMembers(ctx, account, ids)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to get the names of a group's members")
	}
	members := bridgev2.ChatMemberMap{}
	members.Set(bridgev2.ChatMember{EventSender: c.sender(c.ownID()), PowerLevel: powerLevel(group, c.ownID())})
	var names []string
	for _, id := range ids {
		member := bridgev2.ChatMember{EventSender: c.sender(id), PowerLevel: powerLevel(group, id)}
		if profile, ok := profiles[id]; ok {
			member.UserInfo = profile.info()
			names = append(names, profile.name)
		}
		members.Set(member)
	}
	name := strings.TrimSpace(group.Name)
	if name == "" {
		name = strings.Join(names[:min(len(names), 3)], ", ")
	}
	kind := database.RoomTypeDefault
	// Whether everyone may change the name and the picture, and whether they may pin, are settings of the group.
	change, pin := 0, 0
	if group.Setting.BlockName != 0 {
		change = deputyLevel
	}
	if group.Setting.SetTopicOnly != 0 {
		pin = deputyLevel
	}
	return &bridgev2.ChatInfo{
		Name:   &name,
		Topic:  &group.Desc,
		Avatar: avatar(cmp.Or(group.FullAvt, group.Avt)),
		Type:   &kind,
		Members: &bridgev2.ChatMemberList{
			IsFull: total == len(ids)+1, TotalMemberCount: total, MemberMap: members, ExcludeChangesFromTimeline: true,
			PowerLevels: &bridgev2.PowerLevelOverrides{Events: map[event.Type]int{
				event.StateRoomName: change, event.StateRoomAvatar: change, event.StatePinnedEvents: pin,
			}},
		},
		CanBackfill: true,
	}
}

const (
	creatorLevel = 95
	deputyLevel  = 50 // Matrix lets these delete the messages of others
)

// powerLevel is what someone may do in a group.
func powerLevel(group api.GroupInfoEntry, id model.ID) *int {
	level := 0
	if id == group.CreatorID {
		level = creatorLevel
	} else if slices.Contains(group.AdminIDs, id) {
		level = deputyLevel
	}
	return &level
}

// avatar describes a picture by its address. It returns nil, for "no change", if there is none.
func avatar(address string) *bridgev2.Avatar {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil
	}
	return &bridgev2.Avatar{
		// Without the query, which can change while the picture stays the same.
		ID: networkid.AvatarID(parsed.Host + parsed.Path),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := fetch(ctx, address, maxPicture)
			return data, err
		},
	}
}
