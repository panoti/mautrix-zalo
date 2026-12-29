// Command testbridge is the bridge with a pretend Zalo, for the tests in e2e. The tests drive it over HTTP.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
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
)

var people = map[model.ID]string{own: "Chủ", "9991": "An", "9992": "Đường Bình", old: "Cường", cloud: "My Documents"}

var groups = map[model.ID]string{group: "Nhóm thử", oldGroup: "Nhóm cũ"}

type stored struct {
	Kind model.ThreadType
	Data model.MessageData // with "0" for the own account, as Zalo sends it
}

type sent struct {
	Content model.MessageContent
	Chat    model.ID
	Kind    model.ThreadType
}

// fake is Zalo. Its messages are in a file, so that they survive a restart of the bridge.
type fake struct {
	mu       sync.Mutex
	path     string
	Messages []stored
	LastID   int
	sent     []sent
	logins   int
	scanned  chan struct{}
	agreed   chan bool // what the owner says on the phone
	live     chan model.Event
	kick     chan error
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

func (f *fake) Login(_ context.Context, credentials zca.Credentials) (connector.Account, error) {
	if credentials.IMEI != "made-up" {
		return nil, zca.ErrSessionRefused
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
	f.live, f.kick = live, kick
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
	options.OnProgress(api.SyncProgress{DeviceStatus: api.SyncDeviceWaitingConfirm})
	select {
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
			result.LastTS = data.TS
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
	}
	return answer, nil
}

func (f *fake) SendMessage(_ context.Context, content model.MessageContent, chat model.ID, kind model.ThreadType) (api.SendMessageResponse, error) {
	if content.Msg == "refuse" {
		return api.SendMessageResponse{}, &zca.APIError{Code: 114, Message: "made-up refusal"}
	}
	f.mu.Lock()
	f.sent = append(f.sent, sent{content, chat, kind})
	f.mu.Unlock()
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
			answer.GridInfoMap[id] = api.GroupInfoEntry{
				GroupInfo:  model.GroupInfo{GroupID: id, Name: name, TotalMember: 3},
				MemVerList: []string{"9990_1", "9991_1", "9992_1"},
			}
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
	http.HandleFunc("POST /kick", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.kick == nil {
			http.Error(w, "not connected", http.StatusConflict)
			return
		}
		f.kick <- zca.ErrKicked
	})
	http.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		reply(w, map[string]any{"sent": f.sent, "logins": f.logins, "connected": f.live != nil})
	})
	if err := http.ListenAndServe(address, nil); !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "testbridge:", err)
		os.Exit(1)
	}
}

func main() {
	f := &fake{path: os.Getenv("FAKE_STATE"), LastID: 1000, scanned: make(chan struct{}, 1), agreed: make(chan bool, 1)}
	if data, err := os.ReadFile(f.path); err == nil {
		if err := json.Unmarshal(data, f); err != nil {
			panic(err)
		}
	}
	go f.serve(os.Getenv("FAKE_ADDRESS"))
	bridge := mxmain.BridgeMain{
		Name: "testbridge", URL: "https://github.com/panoti/mautrix-zalo", Description: "The bridge with a pretend Zalo.",
		Version: "0.0.0", Connector: &connector.ZaloConnector{Zalo: f},
	}
	bridge.InitVersion("unknown", "unknown", "unknown")
	bridge.Run()
}
