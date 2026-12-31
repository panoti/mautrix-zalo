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
	RequestOldReactions(ctx context.Context, threadType model.ThreadType, lastActionID model.ID) error
	SendMessage(ctx context.Context, content model.MessageContent, threadID model.ID, threadType model.ThreadType) (api.SendMessageResponse, error)
	UploadAttachment(ctx context.Context, sources []model.AttachmentSource, threadID model.ID, threadType model.ThreadType) ([]api.UploadedAttachment, error)
	UploadVoice(ctx context.Context, source model.AttachmentSource, threadID model.ID, threadType model.ThreadType) (api.UploadedAttachment, error)
	SendVoice(ctx context.Context, options api.SendVoiceOptions, threadID model.ID, threadType model.ThreadType) (api.SendMessageResult, error)
	SendVideo(ctx context.Context, options api.SendVideoOptions, threadID model.ID, threadType model.ThreadType) (api.SendMessageResult, error)
	AddReaction(ctx context.Context, icon model.ReactionIcon, message model.MessageRef, threadID model.ID, threadType model.ThreadType) ([]model.ID, error)
	Undo(ctx context.Context, message model.MessageRef, threadID model.ID, threadType model.ThreadType) error
	DeleteMessage(ctx context.Context, message model.MessageRef, onlyMe bool, threadID model.ID, threadType model.ThreadType) error
	SendSeenEvent(ctx context.Context, messages []model.MessageRef, threadType model.ThreadType) error
	SendTypingEvent(ctx context.Context, threadID model.ID, threadType model.ThreadType, destType model.DestType) error
	ChangeGroupName(ctx context.Context, name string, groupID model.ID) error
	ChangeGroupAvatar(ctx context.Context, source model.AttachmentSource, groupID model.ID) error

	GetInstalledStickers(ctx context.Context) (api.InstalledStickers, error)
	GetStickerStore(ctx context.Context) ([]model.StickerCategoryInfo, error)
	GetStickerCategoryInfo(ctx context.Context, categoryID int) (model.StickerCategoryInfo, error)
	GetStickerCategoryDetail(ctx context.Context, categoryID int) ([]model.StickerDetail, error)
	SendSticker(ctx context.Context, stickerID, categoryID, stickerType int, threadID model.ID, threadType model.ThreadType) (api.SendMessageResult, error)
	GetStickersDetail(ctx context.Context, stickerIDs ...int) ([]model.StickerDetail, error)
	FindUser(ctx context.Context, phoneNumber string, avatarSize model.AvatarSize) (model.UserBasic, error)
	GetAllFriends(ctx context.Context, options api.GetAllFriendsOptions) ([]model.User, error)
	GetAllGroups(ctx context.Context) (api.GetAllGroupsResponse, error)
	GetGroupInfo(ctx context.Context, groupIDs ...model.ID) (api.GroupInfoResponse, error)
	GetGroupMembersInfo(ctx context.Context, memberIDs ...model.ID) (api.GetGroupMembersInfoResponse, error)
	GetUserInfo(ctx context.Context, userIDs []model.ID, avatarSize model.AvatarSize) (api.UserInfoResponse, error)
	GetLastSeen(ctx context.Context, users, groups []model.ID) ([]model.LastSeen, error)
	GetMute(ctx context.Context) (api.Mutes, error)
	SetMute(ctx context.Context, options api.SetMuteOptions, threadID model.ID, threadType model.ThreadType) error
	GetUnreadMark(ctx context.Context) (api.UnreadMarks, error)
	AddUnreadMark(ctx context.Context, threadID model.ID, threadType model.ThreadType) (updateID model.ID, err error)
	RemoveUnreadMark(ctx context.Context, threadID model.ID, threadType model.ThreadType) (updateID model.ID, err error)
	GetPinConversations(ctx context.Context) (api.PinnedConversations, error)
	SetPinnedConversations(ctx context.Context, pinned bool, threadIDs []model.ID, threadType model.ThreadType) error
	GetPinnedMessages(ctx context.Context, threadID model.ID, threadType model.ThreadType) (api.PinnedMessages, error)
	PinMessage(ctx context.Context, message model.PinnedContent, version model.Int, threadID model.ID, threadType model.ThreadType) error
	UnpinMessage(ctx context.Context, item model.PinnedTopicRef, version model.Int, threadID model.ID, threadType model.ThreadType) error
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
