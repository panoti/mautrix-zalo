package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
)

type chat struct {
	Kind model.ThreadType
	ID   model.ID
}

// settings are what the account set for its chats, and how far it read them.
type settings struct {
	Mutes  []mute
	Marked []chat
	// Seen is nil as long as Zalo doesn't answer the question about it.
	Seen []model.LastSeen
}

type mute struct {
	Chat  chat
	Entry api.MuteEntry
}

// setMute has 0 for off. The change is reported, whoever made it.
func (f *fake) setMute(of chat, seconds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Mutes = slices.DeleteFunc(f.Mutes, func(m mute) bool { return m.Chat == of })
	changed := &model.MuteChanged{Type: of.Kind, ThreadID: of.ID, Muted: seconds != 0}
	if changed.Muted {
		entry := api.MuteEntry{ID: of.ID, Duration: model.Int(seconds), SystemTime: model.Timestamp(strconv.FormatInt(time.Now().Unix(), 10))}
		f.Mutes = append(f.Mutes, mute{of, entry})
		changed.Until = entry.Until()
	}
	f.save()
	f.deliver(changed)
}

func (f *fake) setMark(of chat, marked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Marked = slices.DeleteFunc(f.Marked, func(other chat) bool { return other == of })
	changed := &model.UnreadMarkChanged{Marked: marked}
	if marked {
		f.Marked = append(f.Marked, of)
	}
	if of.Kind == model.ThreadGroup {
		changed.Groups = []model.ID{of.ID}
	} else {
		changed.Users = []model.ID{of.ID}
	}
	f.save()
	f.deliver(changed)
}

func (f *fake) GetMute(context.Context) (list api.Mutes, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.Mutes {
		if m.Chat.Kind == model.ThreadGroup {
			list.GroupChatEntries = append(list.GroupChatEntries, m.Entry)
		} else {
			list.ChatEntries = append(list.ChatEntries, m.Entry)
		}
	}
	return list, nil
}

func (f *fake) SetMute(_ context.Context, options api.SetMuteOptions, id model.ID, kind model.ThreadType) error {
	f.called("mute", id, options.Action != api.MuteOff)
	seconds := int(options.Duration)
	if options.Action == api.MuteOff {
		seconds = 0
	}
	f.setMute(chat{kind, id}, seconds)
	return nil
}

func (f *fake) GetUnreadMark(context.Context) (list api.UnreadMarks, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, of := range f.Marked {
		if of.Kind == model.ThreadGroup {
			list.ConvsGroup = append(list.ConvsGroup, api.UnreadMark{ID: of.ID})
		} else {
			list.ConvsUser = append(list.ConvsUser, api.UnreadMark{ID: of.ID})
		}
	}
	return list, nil
}

func (f *fake) AddUnreadMark(_ context.Context, id model.ID, kind model.ThreadType) (model.ID, error) {
	f.called("mark", id, true)
	f.setMark(chat{kind, id}, true)
	return "1", nil
}

func (f *fake) RemoveUnreadMark(_ context.Context, id model.ID, kind model.ThreadType) (model.ID, error) {
	f.called("mark", id, false)
	f.setMark(chat{kind, id}, false)
	return "2", nil
}

func (f *fake) GetLastSeen(_ context.Context, users, groups []model.ID) (list []model.LastSeen, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Seen == nil {
		return nil, &zca.APIError{Code: 114, Message: "made-up refusal"}
	}
	for _, seen := range f.Seen {
		if seen.Type == model.ThreadGroup && slices.Contains(groups, seen.ThreadID) || seen.Type == model.ThreadUser && slices.Contains(users, seen.ThreadID) {
			list = append(list, seen)
		}
	}
	return list, nil
}

func (f *fake) serveSettings() {
	read := func(r *http.Request, value any) {
		if err := json.NewDecoder(r.Body).Decode(value); err != nil {
			panic(err)
		}
	}
	http.HandleFunc("POST /mute", func(_ http.ResponseWriter, r *http.Request) {
		var change struct {
			Chat    chat
			Seconds int
		}
		read(r, &change)
		f.setMute(change.Chat, change.Seconds)
	})
	http.HandleFunc("POST /mark", func(_ http.ResponseWriter, r *http.Request) {
		var change struct {
			Chat   chat
			Marked bool
		}
		read(r, &change)
		f.setMark(change.Chat, change.Marked)
	})
	// How far the chats were read, as the answer to the question or as an event.
	http.HandleFunc("POST /seen", func(_ http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		read(r, &f.Seen)
		f.save()
	})
	http.HandleFunc("POST /read", func(_ http.ResponseWriter, r *http.Request) {
		var event model.ReadElsewhere
		read(r, &event)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.deliver(&event)
	})
}
