package federation

import (
	"encoding/json"
	"errors"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"google.golang.org/protobuf/proto"
)

const maxPlacementOutputsJSON = 1 << 20

func encodePlacementOutputs(outputs map[string]any) (string, error) {
	if len(outputs) == 0 {
		return "", errors.New("selected destination has no Mist output advertisement")
	}
	encoded, err := json.Marshal(outputs)
	if err != nil || len(encoded) > maxPlacementOutputsJSON {
		return "", errors.New("selected destination has an invalid Mist output advertisement")
	}
	return string(encoded), nil
}

// placementFormats is the playback format catalog a receipt carries next to
// the outputs map: the destination node's catalog as this cell resolved it,
// so a coordinator advertises exactly what this cell placed against.
func placementFormats(formats mist.PlaybackFormatCatalog) *commonpb.PlaybackFormatCatalog {
	return formats.Proto()
}

// samePlacementFormats reports whether a receipt still carries the node's
// current catalog.
func samePlacementFormats(receipt *commonpb.PlaybackFormatCatalog, formats mist.PlaybackFormatCatalog) bool {
	return proto.Equal(receipt, placementFormats(formats))
}
