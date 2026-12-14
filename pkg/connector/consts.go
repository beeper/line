package connector

// OperationType values from LINE SSE operations.
type OperationType int

const (
	OpSendMessage            OperationType = 25
	OpReceiveMessage         OperationType = 26
	OpSendChatChecked        OperationType = 40
	OpSendChatRemoved        OperationType = 41
	OpSendContent            OperationType = 43
	OpContactUpdate          OperationType = 49
	OpNotifiedReceivedCall   OperationType = 50
	OpReadReceipt            OperationType = 55
	OpNotifiedJoinChat       OperationType = 60
	OpNotifiedLeaveChat      OperationType = 61
	OpUnsendLocal            OperationType = 64
	OpUnsendRemote           OperationType = 65
	OpChatUpdate             OperationType = 121
	OpChatUpdate2            OperationType = 122
	OpInviteIntoChat         OperationType = 123
	OpNotifiedInviteIntoChat OperationType = 124
	OpCancelInvitation       OperationType = 126
	OpDeleteSelfFromChat     OperationType = 127
	OpDeleteOtherFromChat    OperationType = 132
	OpPredefinedReaction     OperationType = 139
	OpReaction               OperationType = 140
	OpBlockContact           OperationType = 6
	OpUnblockContact         OperationType = 7
)

const OpNotifiedDeleteOtherFromChat OperationType = 133

const OpUpdateProfile OperationType = 1

const OpNotifiedUpdateProfile OperationType = 2

const (
	OpAcceptChatInvitation OperationType = 129
	OpRejectChatInvitation OperationType = 131
)

// ContentType values for LINE messages.
type ContentType int

const (
	ContentText             ContentType = 0
	ContentImage            ContentType = 1
	ContentVideo            ContentType = 2
	ContentAudio            ContentType = 3
	ContentHTML             ContentType = 4
	ContentCall             ContentType = 6
	ContentSticker          ContentType = 7
	ContentPresence         ContentType = 8
	ContentContact          ContentType = 13
	ContentFile             ContentType = 14
	ContentLocation         ContentType = 15
	ContentPostNotification ContentType = 16
	ContentSystem           ContentType = 18
	ContentFlex             ContentType = 22
)

// ToType values for LINE message destinations.
type ToType int

const (
	ToUser  ToType = 0
	ToRoom  ToType = 1
	ToGroup ToType = 2
)
