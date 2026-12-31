package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
)

// pins are the chats at the top of the list, and what is at the top of each chat.
type pins struct {
	PinnedChats []chat
	Pinned      []pinned // the top one first
	PinVersion  int
	// Hurry makes the next change come too late, as if someone else had been faster.
	Hurry bool
}

type pinned struct {
	Chat   chat
	ID     int
	Type   model.Int
	Params string
}

const (
	mostChats = 2
	mostPins  = 3
)

func refuse(code int) error { return &zca.APIError{Code: code, Message: "made-up refusal"} }

func (f *fake) pinChat(of chat, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PinnedChats = slices.DeleteFunc(f.PinnedChats, func(other chat) bool { return other == of })
	changed := &model.PinnedChatsChanged{Pinned: on}
	if on {
		f.PinnedChats = append(f.PinnedChats, of)
	}
	if of.Kind == model.ThreadGroup {
		changed.Groups = []model.ID{of.ID}
	} else {
		changed.Users = []model.ID{of.ID}
	}
	f.save()
	f.deliver(changed)
}

func (f *fake) GetPinConversations(context.Context) (list api.PinnedConversations, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, of := range f.PinnedChats {
		list.Conversations = append(list.Conversations, map[bool]string{true: "g", false: "u"}[of.Kind == model.ThreadGroup]+string(of.ID))
	}
	return list, nil
}

func (f *fake) SetPinnedConversations(_ context.Context, on bool, ids []model.ID, kind model.ThreadType) error {
	f.called("pinchat", ids[0], on)
	f.mu.Lock()
	full := len(f.PinnedChats) >= mostChats
	f.mu.Unlock()
	if on && full {
		return refuse(114)
	}
	f.pinChat(chat{kind, ids[0]}, on)
	return nil
}

// change pins something, or unpins it if there are no Params. f.mu is held.
func (f *fake) change(p pinned) {
	f.PinVersion++
	if p.Params == "" {
		f.Pinned = slices.DeleteFunc(f.Pinned, func(other pinned) bool { return other.Chat == p.Chat && other.ID == p.ID })
	} else {
		if p.ID == 0 {
			p.ID = 990000 + f.PinVersion
		}
		f.Pinned = slices.Insert(f.Pinned, 0, p)
	}
	f.save()
	switch {
	case p.Chat.Kind == model.ThreadUser && p.Params == "":
		f.deliver(&model.FriendEvent{Type: model.FriendPinUnpin, ThreadID: p.Chat.ID})
	case p.Chat.Kind == model.ThreadUser:
		f.deliver(&model.FriendEvent{Type: model.FriendPinCreate, ThreadID: p.Chat.ID})
	case p.Params == "":
		f.deliver(&model.GroupEvent{Type: model.GroupUnpinTopic, ThreadID: p.Chat.ID})
	default:
		f.deliver(&model.GroupEvent{Type: model.GroupNewPinTopic, ThreadID: p.Chat.ID})
	}
}

// GetPinnedMessages refuses for the person who is only on the phone at first, as for someone who is not a friend.
func (f *fake) GetPinnedMessages(_ context.Context, id model.ID, kind model.ThreadType) (list api.PinnedMessages, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id == old {
		return list, refuse(api.CodeNotFriends)
	}
	list.Version = model.Int(f.PinVersion)
	if kind == model.ThreadGroup {
		list.Limit = mostPins
	}
	for _, p := range f.Pinned {
		if p.Chat == (chat{kind, id}) {
			list.Items = append(list.Items, model.GroupTopic{ID: model.ID(strconv.Itoa(p.ID)), Type: p.Type, Params: model.JSONText(p.Params)})
		}
	}
	return list, nil
}

// fits checks the version that a change was made for. f.mu is held.
func (f *fake) fits(version model.Int) error {
	if f.Hurry {
		f.Hurry = false
		f.PinVersion++
	}
	if int(version) != f.PinVersion {
		return refuse(api.CodePinsChanged)
	}
	return nil
}

func (f *fake) PinMessage(_ context.Context, message model.PinnedContent, version model.Int, id model.ID, kind model.ThreadType) error {
	f.called("pin", id, string(message.GlobalMsgID)+" "+message.SenderName+": "+message.Title)
	params, err := json.Marshal(message)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fits(version); err != nil {
		return err
	}
	f.change(pinned{Chat: chat{kind, id}, Type: model.Int(model.GroupTopicMessage), Params: string(params)})
	return nil
}

func (f *fake) UnpinMessage(_ context.Context, item model.PinnedTopicRef, version model.Int, id model.ID, kind model.ThreadType) error {
	f.called("unpin", id, string(item.TopicID))
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fits(version); err != nil {
		return err
	}
	number, _ := strconv.Atoi(string(item.TopicID))
	f.change(pinned{Chat: chat{kind, id}, ID: number})
	return nil
}

func (f *fake) servePins() {
	http.HandleFunc("POST /pinchat", func(_ http.ResponseWriter, r *http.Request) {
		var change struct {
			Chat   chat
			Pinned bool
		}
		if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
			panic(err)
		}
		f.pinChat(change.Chat, change.Pinned)
	})
	http.HandleFunc("POST /pin", func(_ http.ResponseWriter, r *http.Request) {
		var p pinned
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			panic(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.change(p)
	})
	http.HandleFunc("POST /hurry", func(http.ResponseWriter, *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Hurry = true
	})
}
