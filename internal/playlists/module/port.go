package module

import (
	"context"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/services"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
)

// batchReader is what the port needs of the service.
type batchReader interface {
	GetPlaylistsByID(ctx context.Context, ids []uuid.UUID) ([]*models.Playlist, error)
}

// port implements the published contract over the module's own service.
// Failures are gRPC status errors, as every port's are.
type port struct {
	service batchReader
}

var _ playlistscontract.Port = port{}

// parseIDs collapses duplicates and drops malformed identifiers: an id that
// cannot name a playlist is simply not found, so one bad entry cannot fail a
// whole page.
func parseIDs(raw []string) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(raw))
	ids := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(r)
		if err != nil || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}

	return ids
}

func toContract(p *models.Playlist) *playlistscontract.Playlist {
	out := &playlistscontract.Playlist{
		Id:           p.ID.String(),
		OwnerId:      p.OwnerID.String(),
		Title:        p.Title,
		Description:  p.Description,
		Kind:         services.ContractKind(p.Kind),
		Visibility:   services.ContractVisibility(p.Visibility),
		ItemCount:    p.ItemCount,
		ThumbnailUrl: p.ThumbnailURL,
		UpdatedAt:    timestamppb.New(p.UpdatedAt),
	}
	if p.ChannelID != nil && p.Visibility == models.VisibilityPublic {
		out.ChannelId = p.ChannelID.String()
	}

	return out
}

// GetPlaylists hydrates a batch of summaries. Unknown and deleted playlists
// are absent; private ones are present with their visibility, and the caller
// must not show them to anyone but the owner.
func (p port) GetPlaylists(
	ctx context.Context,
	req *playlistscontract.GetPlaylistsRequest,
) (*playlistscontract.GetPlaylistsResponse, error) {
	list, err := p.service.GetPlaylistsByID(ctx, parseIDs(req.GetPlaylistIds()))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get playlists: %v", err)
	}

	res := &playlistscontract.GetPlaylistsResponse{
		Playlists: make(map[string]*playlistscontract.Playlist, len(list)),
	}
	for _, pl := range list {
		res.Playlists[pl.ID.String()] = toContract(pl)
	}

	return res, nil
}
