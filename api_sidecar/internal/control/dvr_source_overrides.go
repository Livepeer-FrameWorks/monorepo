package control

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// dvrSourceOverride is the source of one recording as Foghorn sent it with the
// start. It is stored, so it never shows which addresses may be used now.
type dvrSourceOverride struct {
	url     string
	dvrHash string
}

// dvrSourceAnswer is Foghorn's last decision for one override. It is only kept
// in memory, and only counts for the override it was asked for.
type dvrSourceAnswer struct {
	override dvrSourceOverride
	url      string
	until    time.Time
}

var (
	dvrSourceOverrides = struct {
		sync.RWMutex
		byStream map[string]dvrSourceOverride
		answers  map[string]dvrSourceAnswer
	}{
		byStream: map[string]dvrSourceOverride{},
		answers:  map[string]dvrSourceAnswer{},
	}

	// dvrSourceWait is how long Mist's request waits for Foghorn.
	dvrSourceWait = 2 * time.Second
	dvrSourceDTSC = noderelay.NewDTSC()
	// dvrSourceRequests runs one request per override at a time, so that an
	// older answer cannot replace a newer one.
	dvrSourceRequests singleflight.Group

	dvrSourceResponses sync.Map // request ID to chan *ipcpb.DVRSourceResponse

	errNoDVRSourceDecision = errors.New("no decision about the recording's source")
)

func RegisterDVRSourceOverride(streamName, sourceURL, dvrHash string) {
	streamName = strings.TrimSpace(streamName)
	sourceURL = strings.TrimSpace(sourceURL)
	if streamName == "" || sourceURL == "" {
		return
	}
	dvrSourceOverrides.Lock()
	dvrSourceOverrides.byStream[streamName] = dvrSourceOverride{url: sourceURL, dvrHash: dvrHash}
	dvrSourceOverrides.Unlock()
}

func GetDVRSourceOverride(streamName string) (string, bool) {
	override, ok := dvrSourceOverrideFor(streamName)
	return override.url, ok
}

func dvrSourceOverrideFor(streamName string) (dvrSourceOverride, bool) {
	streamName = strings.TrimSpace(streamName)
	if streamName == "" {
		return dvrSourceOverride{}, false
	}
	dvrSourceOverrides.RLock()
	override, ok := dvrSourceOverrides.byStream[streamName]
	dvrSourceOverrides.RUnlock()
	return override, ok
}

func ClearDVRSourceOverride(streamName string) {
	streamName = strings.TrimSpace(streamName)
	if streamName == "" {
		return
	}
	dvrSourceOverrides.Lock()
	delete(dvrSourceOverrides.byStream, streamName)
	delete(dvrSourceOverrides.answers, streamName)
	dvrSourceOverrides.Unlock()
}

// ResolveDVRSource returns the source to give Mist for streamName, and false
// when it is not the source of a recording that this node writes. Foghorn
// decides on every call. While it does not answer, its last answer counts until
// it expires. Without one, only a public address of the stored source may be
// used, and the error says that there is none.
func ResolveDVRSource(ctx context.Context, streamName string) (string, bool, error) {
	streamName = strings.TrimSpace(streamName)
	override, ok := dvrSourceOverrideFor(streamName)
	if !ok {
		return "", false, nil
	}
	url, err, _ := dvrSourceRequests.Do(streamName+"\x00"+override.url+"\x00"+override.dvrHash, func() (any, error) {
		return decidedDVRSource(streamName, override)
	})
	if decided, isURL := url.(string); err == nil && isURL {
		return decided, true, nil
	}
	public, err := dvrSourceDTSC.SourceURL(ctx, override.url, noderelay.DTSCOptions{})
	return public, true, err
}

func decidedDVRSource(streamName string, override dvrSourceOverride) (string, error) {
	// The request is shared, so it does not end with one caller.
	ctx, cancel := context.WithTimeout(context.Background(), dvrSourceWait)
	defer cancel()
	response, err := requestDVRSource(ctx, &ipcpb.DVRSourceRequest{
		RequestId: uuid.NewString(), SourceRuntimeName: streamName, DvrHash: override.dvrHash,
	})
	dvrSourceOverrides.Lock()
	defer dvrSourceOverrides.Unlock()
	if err != nil {
		answer := dvrSourceOverrides.answers[streamName]
		if answer.override == override && time.Now().Before(answer.until) {
			return answer.url, nil
		}
		return "", err
	}
	delete(dvrSourceOverrides.answers, streamName)
	if response.GetSourceUrl() == "" {
		return "", errNoDVRSourceDecision
	}
	if valid := response.GetValidSeconds(); valid > 0 && dvrSourceOverrides.byStream[streamName] == override {
		dvrSourceOverrides.answers[streamName] = dvrSourceAnswer{
			override: override, url: response.GetSourceUrl(), until: time.Now().Add(time.Duration(valid) * time.Second),
		}
	}
	return response.GetSourceUrl(), nil
}

func requestDVRSource(ctx context.Context, request *ipcpb.DVRSourceRequest) (*ipcpb.DVRSourceResponse, error) {
	stream := getStream()
	if stream == nil {
		return nil, errors.New("control stream is not connected")
	}
	responses := make(chan *ipcpb.DVRSourceResponse, 1)
	dvrSourceResponses.Store(request.GetRequestId(), responses)
	defer dvrSourceResponses.Delete(request.GetRequestId())
	sent := make(chan error, 1)
	go func() {
		sent <- stream.Send(&ipcpb.ControlMessage{
			RequestId: request.GetRequestId(),
			SentAt:    timestamppb.Now(),
			Payload:   &ipcpb.ControlMessage_DvrSourceRequest{DvrSourceRequest: request},
		})
	}()
	for {
		select {
		case response := <-responses:
			return response, nil
		case err := <-sent:
			if err != nil {
				return nil, err
			}
			sent = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func handleDVRSourceResponse(response *ipcpb.DVRSourceResponse) {
	if responses, ok := dvrSourceResponses.Load(response.GetRequestId()); ok {
		if waiting, isChan := responses.(chan *ipcpb.DVRSourceResponse); isChan {
			offerResponse(waiting, response)
		}
	}
}
