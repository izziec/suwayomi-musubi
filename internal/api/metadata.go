package api

import (
	"context"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

const (
	implementation = "suwayomi-musubi"
	version        = "0.2.0"
)

type metadataService struct{ *API }

// GetServerInfo also checks Suwayomi answers, so a reachable connector in front
// of an unreachable Suwayomi does not look online.
func (s metadataService) GetServerInfo(ctx context.Context, _ *connect.Request[musubiv1.GetServerInfoRequest]) (*connect.Response[musubiv1.GetServerInfoResponse], error) {
	if _, err := suwayomi.AboutServer(ctx, s.gql); err != nil {
		return nil, upstream(err)
	}
	return connect.NewResponse(&musubiv1.GetServerInfoResponse{
		Implementation: proto.String(implementation),
		Version:        proto.String(version),
	}), nil
}
