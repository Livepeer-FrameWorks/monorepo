package control

import (
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SendMediaIndexBuilt reports an index Mist wrote on this node for the media at mediaPath. The media
// itself may only be in storage. replacesIndex reports that the index replaced a different local index
// of the same media, which MistServer rejected.
func SendMediaIndexBuilt(assetType, assetHash, mediaPath string, version int64, replacesIndex bool) error {
	return sendControlMessage(&ipcpb.ControlMessage{
		SentAt: timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_MediaIndexBuilt{MediaIndexBuilt: &ipcpb.MediaIndexBuilt{
			AssetType: assetType, AssetHash: assetHash, LocalPath: mediaPath, IndexVersion: version,
			ReplacesIndex: replacesIndex,
		}},
	})
}
