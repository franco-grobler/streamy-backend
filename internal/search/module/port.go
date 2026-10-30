package module

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	searchcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/search"
)

// hitReader is what the port needs of the service.
type hitReader interface {
	QueryHits(ctx context.Context, q models.Query) (*models.HitPage, error)
}

// port implements the published contract over the module's own service.
// Failures are gRPC status errors, as every port's are.
type port struct {
	service hitReader
}

var _ searchcontract.Port = port{}

var entityTypes = map[searchcontract.EntityType]models.EntityType{
	searchcontract.EntityType_ENTITY_TYPE_VIDEO:    models.TypeVideo,
	searchcontract.EntityType_ENTITY_TYPE_CHANNEL:  models.TypeChannel,
	searchcontract.EntityType_ENTITY_TYPE_PLAYLIST: models.TypePlaylist,
}

var contractTypes = map[models.EntityType]searchcontract.EntityType{
	models.TypeVideo:    searchcontract.EntityType_ENTITY_TYPE_VIDEO,
	models.TypeChannel:  searchcontract.EntityType_ENTITY_TYPE_CHANNEL,
	models.TypePlaylist: searchcontract.EntityType_ENTITY_TYPE_PLAYLIST,
}

// Query returns text-similar candidates as identifiers and scores, best
// first. Only public documents are indexed, so every hit is one an anonymous
// caller may see; hydrating them is the caller's business.
func (p port) Query(
	ctx context.Context,
	req *searchcontract.QueryRequest,
) (*searchcontract.QueryResponse, error) {
	q := models.Query{Text: req.GetText(), Limit: int(req.GetLimit())}
	for _, t := range req.GetTypes() {
		typ, ok := entityTypes[t]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unknown entity type %v", t)
		}
		q.Types = append(q.Types, typ)
	}
	if raw := req.GetCursor(); raw != "" {
		c, err := services.DecodeCursor(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		q.After = c
	}

	page, err := p.service.QueryHits(ctx, q)
	if errors.Is(err, services.ErrBadCursor) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query: %v", err)
	}

	res := &searchcontract.QueryResponse{Hits: make([]*searchcontract.Hit, len(page.Hits))}
	for i, h := range page.Hits {
		res.Hits[i] = &searchcontract.Hit{
			Type:  contractTypes[h.Type],
			Id:    h.ID.String(),
			Score: h.Score,
		}
	}
	if page.Next != nil {
		res.NextCursor = services.EncodeCursor(page.Next)
	}

	return res, nil
}
