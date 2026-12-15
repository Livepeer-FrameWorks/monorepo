package graph

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// The MediaViewerProtocol enum is a copy of the format registry's GraphQL
// values plus the deprecated MEWS_WEBM, which names no format.
func TestMediaViewerProtocolEnumEqualsFormatRegistry(t *testing.T) {
	want := []string{"MEWS_WEBM"}
	for _, format := range mist.Formats() {
		want = append(want, format.GraphQLValues...)
	}
	var got []string
	for _, value := range model.AllMediaViewerProtocol {
		got = append(got, string(value))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("MediaViewerProtocol = %v\nregistry = %v", got, want)
	}
}

func TestPlacementAPIViewerGraphFieldPreservesEveryProtocol(t *testing.T) {
	for _, protocol := range model.AllMediaViewerProtocol {
		t.Run(string(protocol), func(t *testing.T) {
			format, known := mist.FormatForGraphQLValue(string(protocol))
			fake := &clientstest.FakeCommodore{ResolveViewerFn: func(_ context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
				if content, got := req.GetContentId(), req.GetProtocol(); content != "public" || got != string(format.ID) {
					t.Fatalf("GraphQL changed requested format %s: %s", protocol, got)
				}
				return &sharedpb.ViewerEndpointResponse{}, nil
			}}
			r := &queryResolver{&Resolver{Resolver: &resolvers.Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(fake))}}}
			_, err := r.ResolveViewerEndpoint(t.Context(), "public", &protocol)
			if !known {
				if err == nil || fake.Calls != 0 {
					t.Fatalf("%s names no format but reached Foghorn: %v, calls=%d", protocol, err, fake.Calls)
				}
				return
			}
			if err != nil || fake.Calls != 1 {
				t.Fatalf("format forwarding failed: %v, calls=%d", err, fake.Calls)
			}
		})
	}
}

func TestPlacementAPIViewerCanonicalOperationPreservesDemoFormat(t *testing.T) {
	server := newPlaygroundTestServer()
	query := readFile(t, filepath.Join(findRepoRoot(t), "pkg/graphql/operations/queries/ResolveViewerDestination.gql"))
	for _, protocol := range []string{"HLS", "WHEP"} {
		response := executeGraphQL(t, server, query, map[string]any{"contentId": "demo_live_stream_001", "protocol": protocol})
		if len(response.Errors) != 0 {
			t.Fatalf("typed operation failed: %+v", response.Errors)
		}
		var data struct {
			ResolveViewerEndpoint struct {
				Primary struct {
					Protocol string
					URL      string
					Outputs  map[string]json.RawMessage
				}
			}
		}
		if err := json.Unmarshal(response.Data, &data); err != nil {
			t.Fatal(err)
		}
		primary := data.ResolveViewerEndpoint.Primary
		if primary.Protocol != strings.ToLower(protocol) || primary.URL == "" || len(primary.Outputs) != 1 || primary.Outputs[protocol] == nil {
			t.Fatalf("typed operation changed requested format: %s", response.Data)
		}
	}
}

func TestViewerEndpointFormatsFieldDescribesRegistryOutputs(t *testing.T) {
	server := newPlaygroundTestServer()
	query := `query($contentId: String!) { resolveViewerEndpoint(contentId: $contentId) { primary { formats { outputKey protocol format url mimeType transport kind } } } }`
	response := executeGraphQL(t, server, query, map[string]any{"contentId": "demo_live_stream_001"})
	if len(response.Errors) != 0 {
		t.Fatalf("formats field failed: %+v", response.Errors)
	}
	var data struct {
		ResolveViewerEndpoint struct {
			Primary struct {
				Formats []map[string]any
			}
		}
	}
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	formats := data.ResolveViewerEndpoint.Primary.Formats
	if len(formats) == 0 {
		t.Fatalf("demo primary lists no formats: %s", response.Data)
	}
	for _, format := range formats {
		if format["outputKey"] == "" || format["url"] == "" || format["transport"] == "" || format["kind"] == "" {
			t.Fatalf("incomplete format entry: %v", format)
		}
	}
}
