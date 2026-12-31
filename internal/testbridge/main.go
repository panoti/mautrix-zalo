// Command testbridge is the bridge with a pretend Zalo, for the tests in e2e. The tests drive it over HTTP.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/connector"
	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
)

const (
	own   = model.ID("9990")
	cloud = model.ID("9995")
	group = model.ID("9999")
	// These two are only on the phone at first.
	old      = model.ID("9993")
	oldGroup = model.ID("9998")
	// These two are older still, and only come along if they are unread.
	older  = model.ID("9981")
	oldest = model.ID("9982")
	// This one is read, but can be pinned.
	quiet = model.ID("9983")
)

var people = map[model.ID]string{own: "Chủ", "9991": "An", "9992": "Đường Bình", "9994": "Dung", old: "Cường", cloud: "My Documents", older: "Hà", oldest: "Khoa", quiet: "Lan", "9984": "Ngọc"}

var groups = map[model.ID]string{group: "Nhóm thử", oldGroup: "Nhóm cũ"}

var stickerSets = map[model.Int]string{99901: "Mèo con", 99902: "Vịt Vàng", 99903: "Gấu", 99904: "Đậu Đỏ"}

const (
	refusedSticker = 999022
	retiredSet     = 99903 // not in the store any more
)

type stored struct {
	Kind model.ThreadType
	Data model.MessageData // with "0" for the own account, as Zalo sends it
}

type sent struct {
	Content model.MessageContent
	Files   []model.AttachmentSource // the content leaves them out of its JSON
	Chat    model.ID
	Kind    model.ThreadType
}

// call is something the bridge asked for that isn't a message with SendMessage.
type call struct {
	Name string
	Chat model.ID
	Args any
}

type reaction struct {
	Kind model.ThreadType
	Data model.ReactionData
}

// fake is Zalo. Its messages are in a file, so that they survive a restart of the bridge.
type fake struct {
	mu       sync.Mutex
	path     string
	Messages []stored
	LastID   int
	// Reactions are asked for after a break, like messages.
	Reactions []reaction
	Installed []model.Int // sets of stickers
	settings
	pins
	sent    []sent
	calls   []call
	files   map[string][]byte
	logins  int
	scanned chan struct{}
	agreed  chan bool // what the owner says on the phone
	live    chan model.Event
	kick    chan error
	down    chan struct{} // closed when the connection drops
	away    chan struct{} // closed when it can come back
}

// deliver sends an event if the bridge is connected. f.mu is held.
func (f *fake) deliver(e model.Event) {
	if f.live != nil {
		f.live <- e
	}
}

func (f *fake) save() {
	data, err := json.Marshal(f)
	if err == nil {
		err = os.WriteFile(f.path, data, 0o600)
	}
	if err != nil {
		panic(err)
	}
}

func (f *fake) add(kind model.ThreadType, data model.MessageData) model.ID {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastID++
	data.MsgID = model.ID(strconv.Itoa(f.LastID))
	if data.CliMsgID == "" {
		data.CliMsgID = "77" + data.MsgID
	}
	if data.MsgType == "" {
		data.MsgType = "webchat"
	}
	if data.TS == "" {
		data.TS = model.Timestamp(strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	data.DName = people[data.UIDFrom]
	if data.UIDFrom == "0" {
		data.DName = people[own]
	}
	f.Messages = append(f.Messages, stored{kind, data})
	f.save()
	if f.live != nil {
		if undo, ok := model.NewUndo(own, data, kind == model.ThreadGroup); ok {
			f.live <- undo
		} else {
			f.live <- model.NewMessage(own, data, kind)
		}
	}
	return data.MsgID
}

func (f *fake) Login(ctx context.Context, credentials zca.Credentials) (connector.Account, error) {
	if credentials.IMEI != "made-up" {
		return nil, zca.ErrSessionRefused
	}
	f.mu.Lock()
	away := f.away
	f.mu.Unlock()
	if away != nil {
		select {
		case <-away:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins++
	return f, nil
}

func (f *fake) LoginQR(ctx context.Context, onEvent func(zca.QREvent)) (connector.Account, error) {
	onEvent(zca.QREvent{Type: zca.QRCodeGenerated, Token: "zaloqr:v2_one+"})
	select {
	case <-f.scanned:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	onEvent(zca.QREvent{Type: zca.QRCodeGenerated, Token: "zaloqr:v2_two+"})
	onEvent(zca.QREvent{Type: zca.QRCodeScanned, DisplayName: people[own]})
	return f, nil
}

func (f *fake) Credentials() zca.Credentials { return zca.Credentials{IMEI: "made-up"} }
func (f *fake) GetOwnID() model.ID           { return own }
func (f *fake) SendToMeID() model.ID         { return cloud }
func (f *fake) Logout(context.Context) error { return nil }

func (f *fake) Listen(ctx context.Context, handler func(model.Event)) error {
	f.mu.Lock()
	live, kick := make(chan model.Event, 1000), make(chan error, 1)
	f.live, f.kick, f.down = live, kick, make(chan struct{})
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.live, f.kick = nil, nil
		f.mu.Unlock()
	}()
	handler(&model.Connected{})
	for {
		select {
		case e := <-live:
			handler(e)
		case err := <-kick:
			var closed *zca.CloseError
			if errors.As(err, &closed) {
				handler(&model.Disconnected{Code: closed.Code})
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (f *fake) RequestOldMessages(_ context.Context, kind model.ThreadType, last model.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	after, _ := strconv.Atoi(string(last))
	old := &model.OldMessages{Type: kind}
	for _, m := range f.Messages {
		if id, _ := strconv.Atoi(string(m.Data.MsgID)); m.Kind == kind && id > after && len(old.Messages) < 3 {
			old.Messages = append(old.Messages, model.NewMessage(own, m.Data, kind))
		}
	}
	f.live <- old
	return nil
}

// SyncMessages has a chat with one person, a group, and a chat that Zalo doesn't know.
func (f *fake) SyncMessages(ctx context.Context, options api.SyncMessagesOptions) (answer api.SyncMessagesResponse, err error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	options.OnProgress(api.SyncProgress{DeviceStatus: api.SyncDeviceWaitingConfirm})
	select {
	case <-down:
		return answer, zca.ErrDisconnected
	case yes := <-f.agreed:
		if !yes {
			return answer, zca.ErrSyncDeclined
		}
	case <-ctx.Done():
		return answer, ctx.Err()
	}
	start := time.Now().Add(-48 * time.Hour)
	chat := func(kind model.ThreadType, id model.ID, list ...model.MessageData) api.SyncedConversation {
		result := api.SyncedConversation{ThreadID: id, Type: kind}
		for i, data := range list {
			data.TS = model.Timestamp(strconv.FormatInt(start.Add(time.Duration(i)*time.Minute).UnixMilli(), 10))
			if data.MsgType == "" {
				data.MsgType = "webchat"
			}
			result.LastTS, result.LastMsgID = data.TS, data.MsgID
			result.Messages = append(result.Messages, api.SyncedMessage{Message: model.Message{
				Type: kind, ThreadID: id, IsSelf: data.UIDFrom == own, Data: data,
			}})
		}
		return result
	}
	text := func(s string) model.Content { return model.Content{Text: s} }
	answer.Conversations = []api.SyncedConversation{
		chat(model.ThreadUser, old,
			model.MessageData{MsgID: "801", CliMsgID: "77801", UIDFrom: old, Content: text("hôm kia hỏi")},
			model.MessageData{MsgID: "802", CliMsgID: "77802", UIDFrom: own, Content: text("hôm kia đáp"), Quote: &model.QuotedMessage{GlobalMsgID: "801", CliMsgID: "77801", OwnerID: old, Msg: "hôm kia hỏi"}},
			model.MessageData{CliMsgID: "77803", UIDFrom: old, Content: text("không có số")},
			model.MessageData{MsgID: "804", UIDFrom: old, MsgType: "phone.35", Content: model.Content{Object: json.RawMessage(`{"title":"Hai bạn đã kết bạn"}`)}}),
		chat(model.ThreadGroup, oldGroup, model.MessageData{MsgID: "805", UIDFrom: "9992", Content: text("nhóm hôm kia")}),
		chat(model.ThreadUser, "", model.MessageData{MsgID: "806", UIDFrom: "9992", Content: text("không rõ ở đâu")}),
		chat(model.ThreadUser, older,
			model.MessageData{MsgID: "811", UIDFrom: older, Content: text("đọc rồi")},
			model.MessageData{MsgID: "812", UIDFrom: older, Content: text("chưa đọc một")},
			model.MessageData{MsgID: "813", UIDFrom: older, Content: text("chưa đọc hai")}),
		chat(model.ThreadUser, oldest, model.MessageData{MsgID: "821", UIDFrom: oldest, Content: text("cũ quá")}),
		chat(model.ThreadUser, quiet, model.MessageData{MsgID: "831", UIDFrom: quiet, Content: text("lâu rồi")}),
	}
	all := slices.Clone(answer.Conversations)
	for i := range all {
		all[i].Messages = nil
	}
	chosen, err := options.Choose(ctx, all)
	answer.Conversations = slices.DeleteFunc(answer.Conversations, func(chat api.SyncedConversation) bool {
		return !slices.ContainsFunc(chosen, func(one api.SyncedConversation) bool { return one.Type == chat.Type && one.ThreadID == chat.ThreadID })
	})
	return answer, err
}

func (f *fake) called(name string, chat model.ID, args any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{name, chat, args})
}

func (f *fake) store(name string, data []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = data
	return "http://" + os.Getenv("FAKE_ADDRESS") + "/file/" + name
}

func object(value any) model.Content {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return model.Content{Object: data}
}

func (f *fake) own(kind model.ThreadType, chat model.ID, msgType string, content any) api.SendMessageResult {
	return api.SendMessageResult{MsgID: f.add(kind, model.MessageData{UIDFrom: "0", IDTo: chat, MsgType: msgType, Content: object(content)})}
}

func (f *fake) UploadAttachment(_ context.Context, sources []model.AttachmentSource, chat model.ID, _ model.ThreadType) (results []api.UploadedAttachment, err error) {
	for _, source := range sources {
		f.called("upload", chat, source.Name)
		address := f.store(fmt.Sprintf("up-%d-%s", time.Now().UnixNano(), source.Name), source.Data)
		results = append(results, api.UploadedAttachment{FileName: source.Name, NormalURL: address, FileURL: address})
	}
	return results, nil
}

func (f *fake) UploadVoice(_ context.Context, source model.AttachmentSource, chat model.ID, _ model.ThreadType) (api.UploadedAttachment, error) {
	f.called("uploadVoice", chat, source.Name)
	return api.UploadedAttachment{FileName: source.Name, FileURL: f.store(fmt.Sprintf("up-%d-%s", time.Now().UnixNano(), source.Name), source.Data)}, nil
}

func (f *fake) SendVoice(_ context.Context, options api.SendVoiceOptions, chat model.ID, kind model.ThreadType) (api.SendMessageResult, error) {
	f.called("voice", chat, options)
	return f.own(kind, chat, "chat.voice", map[string]any{"href": options.VoiceURL, "params": `{"duration":1000}`}), nil
}

func (f *fake) SendVideo(_ context.Context, options api.SendVideoOptions, chat model.ID, kind model.ThreadType) (api.SendMessageResult, error) {
	f.called("video", chat, options)
	return f.own(kind, chat, "chat.video.msg", map[string]any{"href": options.VideoURL, "thumb": options.ThumbnailURL, "title": options.Msg}), nil
}

func (f *fake) react(kind model.ThreadType, data model.ReactionData) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data.TS == "" {
		data.TS = model.Timestamp(strconv.FormatInt(time.Now().UnixMilli(), 10))
	}
	f.Reactions = append(f.Reactions, reaction{kind, data})
	f.save()
	if f.live != nil {
		f.live <- model.NewReaction(own, data, kind == model.ThreadGroup)
	}
}

func (f *fake) AddReaction(_ context.Context, icon model.ReactionIcon, message model.MessageRef, chat model.ID, kind model.ThreadType) ([]model.ID, error) {
	f.called("react", chat, map[string]any{"icon": icon, "message": message})
	f.react(kind, model.ReactionData{UIDFrom: "0", IDTo: chat, Content: model.ReactionContent{
		RIcon: string(icon), RType: model.Int(icon.Type()), RMsg: []model.ReactionTarget{{GMsgID: message.MsgID, CMsgID: message.CliMsgID}},
	}})
	return []model.ID{"1"}, nil
}

// RequestOldReactions sends pages of two when asked from the start. After a break it is asked with the number of a message.
func (f *fake) RequestOldReactions(_ context.Context, kind model.ThreadType, last model.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if from, ok := strings.CutPrefix(string(last), "50000"); ok || last == "1" {
		start, _ := strconv.Atoi(from)
		page := &model.OldReactions{IsGroup: kind == model.ThreadGroup}
		for i, r := range f.Reactions {
			if i < start || r.Kind != kind {
				continue
			}
			if page.More = len(page.Reactions) == 2; page.More {
				break
			}
			page.Reactions = append(page.Reactions, model.NewReaction(own, r.Data, page.IsGroup))
			page.LastActionID = model.ID("50000" + strconv.Itoa(i+1))
		}
		f.live <- page
		return nil
	}
	old := &model.OldReactions{IsGroup: kind == model.ThreadGroup}
	after, _ := strconv.Atoi(string(last))
	for _, r := range f.Reactions {
		if id, _ := strconv.Atoi(string(r.Data.Content.RMsg[0].GMsgID)); r.Kind == kind && id > after {
			old.Reactions = append(old.Reactions, model.NewReaction(own, r.Data, old.IsGroup))
		}
	}
	f.live <- old
	return nil
}

func (f *fake) Undo(_ context.Context, message model.MessageRef, chat model.ID, kind model.ThreadType) error {
	f.called("undo", chat, message)
	f.own(kind, chat, "chat.undo", map[string]any{"globalMsgId": message.MsgID, "cliMsgId": message.CliMsgID, "deleteMsg": 1})
	return nil
}

func (f *fake) DeleteMessage(_ context.Context, message model.MessageRef, _ bool, chat model.ID, _ model.ThreadType) error {
	f.called("delete", chat, message)
	return nil
}

func (f *fake) SendSeenEvent(_ context.Context, messages []model.MessageRef, _ model.ThreadType) error {
	f.called("seen", messages[0].UIDFrom, messages)
	return nil
}

func (f *fake) SendTypingEvent(_ context.Context, chat model.ID, _ model.ThreadType, _ model.DestType) error {
	f.called("typing", chat, nil)
	return nil
}

func (f *fake) ChangeGroupName(_ context.Context, name string, chat model.ID) error {
	f.called("name", chat, name)
	return nil
}

func (f *fake) ChangeGroupAvatar(_ context.Context, source model.AttachmentSource, chat model.ID) error {
	f.called("avatar", chat, source.Name)
	return nil
}

func (f *fake) GetStickersDetail(_ context.Context, ids ...int) (stickers []model.StickerDetail, err error) {
	base := "http://" + os.Getenv("FAKE_ADDRESS") + "/file/"
	for _, id := range ids {
		f.called("sticker", "", id)
		stickers = append(stickers, model.StickerDetail{
			ID: model.Int(id), CateID: 1, Type: 7, Text: "vui", StickerURL: base + "still.png", StickerSpriteURL: base + "sprite.png", TotalFrames: 2, Duration: 100,
		})
	}
	return stickers, nil
}

func (f *fake) GetInstalledStickers(context.Context) (answer api.InstalledStickers, err error) {
	f.called("installed", "", nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	return api.InstalledStickers{CategoryIDs: slices.Clone(f.Installed), Version: 1}, nil
}

func (f *fake) GetStickerStore(context.Context) (sets []model.StickerCategoryInfo, err error) {
	for id, name := range stickerSets {
		if id == retiredSet {
			continue
		}
		sets = append(sets, model.StickerCategoryInfo{ID: id, Name: name})
	}
	return sets, nil
}

func (f *fake) GetStickerCategoryInfo(_ context.Context, id int) (model.StickerCategoryInfo, error) {
	return model.StickerCategoryInfo{ID: model.Int(id), Name: stickerSets[model.Int(id)]}, nil
}

// GetStickerCategoryDetail has two stickers for each set: 999011 and 999012 for 99901.
func (f *fake) GetStickerCategoryDetail(_ context.Context, id int) (stickers []model.StickerDetail, err error) {
	f.called("set", "", id)
	base := "http://" + os.Getenv("FAKE_ADDRESS") + "/file/"
	for i := range 2 {
		stickers = append(stickers, model.StickerDetail{
			ID: model.Int(id*10 + i + 1), CateID: model.Int(id), Type: 7, Text: fmt.Sprintf("hình %d", i+1), StickerURL: base + "still.png",
		})
	}
	return stickers, nil
}

func (f *fake) SendSticker(_ context.Context, sticker, set, stickerType int, chat model.ID, kind model.ThreadType) (api.SendMessageResult, error) {
	f.called("sendsticker", chat, fmt.Sprintf("%d/%d/%d in %d", set, sticker, stickerType, kind))
	if sticker == refusedSticker {
		return api.SendMessageResult{}, &zca.APIError{Code: 114, Message: "made-up refusal"}
	}
	return f.own(kind, chat, "chat.sticker", map[string]any{"id": sticker, "catId": set, "type": stickerType}), nil
}

func (f *fake) FindUser(_ context.Context, phone string, _ model.AvatarSize) (model.UserBasic, error) {
	if phone != "0900000001" {
		return model.UserBasic{}, nil
	}
	return model.UserBasic{UID: "9994", DisplayName: people["9994"]}, nil
}

func (f *fake) SendMessage(_ context.Context, content model.MessageContent, chat model.ID, kind model.ThreadType) (api.SendMessageResponse, error) {
	if content.Msg == "refuse" {
		return api.SendMessageResponse{}, &zca.APIError{Code: 114, Message: "made-up refusal"}
	}
	f.mu.Lock()
	f.sent = append(f.sent, sent{content, content.Attachments, chat, kind})
	f.mu.Unlock()
	if len(content.Attachments) > 0 {
		var answer api.SendMessageResponse
		for _, file := range content.Attachments {
			msgType := "share.file"
			if mime := http.DetectContentType(file.Data); len(mime) > 6 && mime[:6] == "image/" {
				msgType = "chat.photo"
			}
			answer.Attachments = append(answer.Attachments, f.own(kind, chat, msgType, map[string]any{"title": content.Msg, "href": "https://example.com/" + file.Name}))
		}
		return answer, nil
	}
	// The copy comes before the answer, as it sometimes does.
	id := f.add(kind, model.MessageData{UIDFrom: "0", IDTo: chat, Content: model.Content{Text: content.Msg}})
	time.Sleep(200 * time.Millisecond)
	return api.SendMessageResponse{Message: &api.SendMessageResult{MsgID: id}}, nil
}

func (f *fake) GetAllFriends(context.Context, api.GetAllFriendsOptions) ([]model.User, error) {
	return []model.User{{UserID: "9991", DisplayName: people["9991"]}, {UserID: "9992", DisplayName: people["9992"]}}, nil
}

func (f *fake) GetAllGroups(context.Context) (api.GetAllGroupsResponse, error) {
	return api.GetAllGroupsResponse{GridVerMap: map[model.ID]model.ID{group: "1"}}, nil
}

func (f *fake) GetGroupInfo(_ context.Context, ids ...model.ID) (api.GroupInfoResponse, error) {
	answer := api.GroupInfoResponse{GridInfoMap: map[model.ID]api.GroupInfoEntry{}}
	for _, id := range ids {
		if name := groups[id]; name != "" {
			entry := api.GroupInfoEntry{
				GroupInfo:  model.GroupInfo{GroupID: id, Name: name, TotalMember: 3, CreatorID: own, AdminIDs: []model.ID{"9991"}},
				MemVerList: []string{"9990_1", "9991_1", "9992_1"},
			}
			if id == oldGroup {
				entry.Setting.SetTopicOnly = 1
			}
			answer.GridInfoMap[id] = entry
		}
	}
	return answer, nil
}

func (f *fake) GetGroupMembersInfo(_ context.Context, ids ...model.ID) (api.GetGroupMembersInfoResponse, error) {
	answer := api.GetGroupMembersInfoResponse{Profiles: map[model.ID]api.GroupMemberProfile{}}
	for _, id := range ids {
		if name := people[id]; name != "" {
			answer.Profiles[id] = api.GroupMemberProfile{ID: id, DisplayName: name}
		}
	}
	return answer, nil
}

func (f *fake) GetUserInfo(_ context.Context, ids []model.ID, _ model.AvatarSize) (api.UserInfoResponse, error) {
	answer := api.UserInfoResponse{ChangedProfiles: map[string]model.User{}}
	for _, id := range ids {
		if name := people[id]; name != "" {
			answer.ChangedProfiles[string(id)+"_0"] = model.User{UserID: id, DisplayName: name}
		}
	}
	return answer, nil
}

func (f *fake) GetCloudMessage(_ context.Context, id model.ID, options api.GetCloudMessageOptions) (answer api.GetCloudMessageResponse, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	before, _ := strconv.Atoi(string(options.LastMsgID))
	for _, m := range slices.Backward(f.Messages) {
		at, _ := strconv.Atoi(string(m.Data.MsgID))
		if m.Kind != model.ThreadGroup || m.Data.IDTo != id || before != 0 && at >= before {
			continue
		}
		if len(answer.Messages) == 2 {
			answer.HasMore = true
			break
		}
		answer.Messages = append(answer.Messages, model.NewMessage(own, m.Data, model.ThreadGroup))
		answer.LastMsgID = m.Data.MsgID
	}
	return answer, nil
}

func (f *fake) serve(address string) {
	reply := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	}
	http.HandleFunc("POST /scan", func(http.ResponseWriter, *http.Request) { f.scanned <- struct{}{} })
	http.HandleFunc("POST /phone", func(_ http.ResponseWriter, r *http.Request) { f.agreed <- r.URL.Query().Get("say") == "yes" })
	http.HandleFunc("POST /message", func(w http.ResponseWriter, r *http.Request) {
		var m stored
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply(w, f.add(m.Kind, m.Data))
	})
	http.HandleFunc("POST /reaction", func(_ http.ResponseWriter, r *http.Request) {
		var data reaction
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			panic(err)
		}
		f.react(data.Kind, data.Data)
	})
	// The same for some that the bridge doesn't hear of.
	http.HandleFunc("POST /oldreactions", func(_ http.ResponseWriter, r *http.Request) {
		var list []reaction
		if err := json.NewDecoder(r.Body).Decode(&list); err != nil {
			panic(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Reactions = append(f.Reactions, list...)
		f.save()
	})
	f.serveSettings()
	f.servePins()
	http.HandleFunc("POST /stickers", func(_ http.ResponseWriter, r *http.Request) {
		var sets []model.Int
		if err := json.NewDecoder(r.Body).Decode(&sets); err != nil {
			panic(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.Installed = sets
		f.save()
		f.live <- &model.StickersChanged{Version: 2}
	})
	http.HandleFunc("PUT /file/{name}", func(_ http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		f.store(r.PathValue("name"), data)
	})
	http.HandleFunc("GET /file/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		data, ok := f.files[r.PathValue("name")]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	http.HandleFunc("POST /kick", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.kick == nil {
			http.Error(w, "not connected", http.StatusConflict)
			return
		}
		f.kick <- zca.ErrKicked
	})
	// The connection drops, and logins wait until it may come back.
	http.HandleFunc("POST /drop", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.kick == nil {
			http.Error(w, "not connected", http.StatusConflict)
			return
		}
		f.away = make(chan struct{})
		close(f.down)
		f.kick <- &zca.CloseError{Code: 1006}
	})
	http.HandleFunc("POST /back", func(http.ResponseWriter, *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		close(f.away)
		f.away = nil
	})
	http.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reply(w, map[string]any{"sent": f.sent, "calls": f.calls, "logins": f.logins, "connected": f.live != nil})
	})
	if err := http.ListenAndServe(address, nil); !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "testbridge:", err)
		os.Exit(1)
	}
}

func main() {
	f := &fake{path: os.Getenv("FAKE_STATE"), LastID: 1000, Installed: []model.Int{99902, 99901}, files: map[string][]byte{}, scanned: make(chan struct{}, 1), agreed: make(chan bool, 1)}
	if data, err := os.ReadFile(f.path); err == nil {
		if err := json.Unmarshal(data, f); err != nil {
			panic(err)
		}
	}
	connector.HTTP = http.DefaultClient // the real one doesn't come here: no https, no public address
	go f.serve(os.Getenv("FAKE_ADDRESS"))
	bridge := mxmain.BridgeMain{
		Name: "testbridge", URL: "https://github.com/panoti/mautrix-zalo", Description: "The bridge with a pretend Zalo.",
		Version: "0.0.0", Connector: &connector.ZaloConnector{Zalo: f, FirstPause: time.Second},
	}
	bridge.InitVersion("unknown", "unknown", "unknown")
	bridge.Run()
}
