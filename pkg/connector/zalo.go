package connector

import (
	"context"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
)

// Zalo opens accounts. Tests replace it.
type Zalo interface {
	Login(ctx context.Context, credentials zca.Credentials) (Account, error)
	LoginQR(ctx context.Context, onEvent func(zca.QREvent)) (Account, error)
}

// Account is what the bridge uses of *zca.Client.
type Account interface {
	Credentials() zca.Credentials
	GetOwnID() model.ID
	SendToMeID() model.ID
	Logout(ctx context.Context) error

	Listen(ctx context.Context, handler func(model.Event)) error
	RequestOldMessages(ctx context.Context, threadType model.ThreadType, lastMsgID model.ID) error
	SyncMessages(ctx context.Context, options api.SyncMessagesOptions) (api.SyncMessagesResponse, error)
	SendMessage(ctx context.Context, content model.MessageContent, threadID model.ID, threadType model.ThreadType) (api.SendMessageResponse, error)

	GetAllFriends(ctx context.Context, options api.GetAllFriendsOptions) ([]model.User, error)
	GetAllGroups(ctx context.Context) (api.GetAllGroupsResponse, error)
	GetGroupInfo(ctx context.Context, groupIDs ...model.ID) (api.GroupInfoResponse, error)
	GetGroupMembersInfo(ctx context.Context, memberIDs ...model.ID) (api.GetGroupMembersInfoResponse, error)
	GetUserInfo(ctx context.Context, userIDs []model.ID, avatarSize model.AvatarSize) (api.UserInfoResponse, error)
	GetCloudMessage(ctx context.Context, groupID model.ID, options api.GetCloudMessageOptions) (api.GetCloudMessageResponse, error)
}

type realZalo struct{ options zca.Options }

func (z realZalo) Login(ctx context.Context, credentials zca.Credentials) (Account, error) {
	client, err := zca.Login(ctx, credentials, z.options)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func (z realZalo) LoginQR(ctx context.Context, onEvent func(zca.QREvent)) (Account, error) {
	client, err := zca.LoginQR(ctx, z.options, onEvent)
	if err != nil {
		return nil, err
	}
	return client, nil
}
