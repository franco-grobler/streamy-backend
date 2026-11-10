package services

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// MaxLimit caps a page of hits, for callers of the port that ask for more.
const MaxLimit = 50

// sortKeys maps each sort onto the expression over a hit it orders by and
// that expression's type, for the keyset cursor. Every key is a number, so a
// cursor can be checked before it reaches the database.
var sortKeys = map[models.Sort][2]string{
	models.SortRelevance: {"h.score", "real"},
	models.SortDate:      {"extract(epoch from h.published_at)", "numeric"},
	models.SortViews:     {"h.views", "bigint"},
	models.SortRating:    {"h.likes", "bigint"},
}

// validKey reports whether a cursor's key can be cast to the sort's type.
func validKey(key, typ string) bool {
	if typ == "bigint" {
		_, err := strconv.ParseInt(key, 10, 64)
		return err == nil
	}

	f, err := strconv.ParseFloat(key, 64)

	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// queryHits runs a query against the index and returns one page, best first.
// Ranking is ts_rank_cd over the weighted document; ties, and every other
// sort, break on the entity id so the keyset cursor is total.
func (s *Service) queryHits(ctx context.Context, q models.Query) (*models.HitPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = s.config.Pages.DefaultLimit
	}
	limit = min(limit, MaxLimit)

	sort := q.Sort
	if _, ok := sortKeys[sort]; !ok {
		sort = models.SortRelevance
	}
	key, keyType := sortKeys[sort][0], sortKeys[sort][1]

	args := []any{q.Text}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	where := []string{"d.document @@ q.q"}
	if len(q.Types) > 0 {
		types := make([]string, len(q.Types))
		for i, t := range q.Types {
			types[i] = string(t)
		}
		where = append(where, "d.type = any("+arg(pq.StringArray(types))+"::text[])")
	}
	if q.VideoFiltered() {
		where = append(where, "d.type = 'video'")
	}
	if q.UploadedAfter != nil {
		where = append(where, "d.published_at >= "+arg(*q.UploadedAfter))
	}
	if q.UploadedBefore != nil {
		where = append(where, "d.published_at < "+arg(*q.UploadedBefore))
	}
	if q.MinDuration != nil {
		where = append(where, "d.duration_seconds >= "+arg(*q.MinDuration))
	}
	if q.MaxDuration != nil {
		where = append(where, "d.duration_seconds <= "+arg(*q.MaxDuration))
	}
	if q.HasCaptions != nil {
		if *q.HasCaptions {
			where = append(where, "d.has_captions")
		} else {
			where = append(where, "d.has_captions is not true")
		}
	}
	if q.MinResolution != nil {
		where = append(where, "d.max_resolution >= "+arg(*q.MinResolution))
	}
	if q.Restricted {
		where = append(where, "(not d.age_restricted or d.channel_id = "+
			arg(pg.Nullable(q.OwnChannel))+"::uuid)")
	}

	after := ""
	if q.After != nil {
		if !validKey(q.After.Key, keyType) {
			return nil, ErrBadCursor
		}
		after = fmt.Sprintf("where (%s, h.entity_id) < (%s::%s, %s::uuid)",
			key, arg(q.After.Key), keyType, arg(q.After.ID))
	}

	query := fmt.Sprintf(`select h.entity_id, h.type, h.score, h.title, h.description,
			h.channel_id, h.published_at, h.age_restricted, (%[1]s)::text
		from (
			select d.entity_id, d.type, ts_rank_cd(d.document, q.q) as score, d.title,
				d.description, d.channel_id, d.published_at, d.views, d.likes,
				d.age_restricted
			from search.documents d, websearch_to_tsquery('english', $1) as q(q)
			where %[2]s
		) h %[3]s
		order by %[1]s desc, h.entity_id desc
		limit %[4]s`, key, strings.Join(where, " and "), after, arg(limit+1))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search: query index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := &models.HitPage{}
	for rows.Next() {
		var (
			h   models.Hit
			typ string
		)
		if err := rows.Scan(pg.UUID(&h.ID), &typ, &h.Score, &h.Title, &h.Description,
			pg.NullUUID(&h.ChannelID), &h.PublishedAt, &h.AgeRestricted, &h.Key); err != nil {
			return nil, fmt.Errorf("search: scan hit: %w", err)
		}
		h.Type = models.EntityType(typ)
		h.PublishedAt = h.PublishedAt.UTC()
		page.Hits = append(page.Hits, &h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: query index: %w", err)
	}

	if len(page.Hits) > limit {
		page.Hits = page.Hits[:limit]
		last := page.Hits[limit-1]
		page.Next = &models.Cursor{Key: last.Key, ID: last.ID.String()}
	}

	return page, nil
}

// QueryHits is the index query alone, without hydration, for the published
// port: identifiers and scores of public documents. It names no viewer, so
// restricted mode does not apply, as for an anonymous search.
func (s *Service) QueryHits(ctx context.Context, q models.Query) (*models.HitPage, error) {
	q.Sort = models.SortRelevance
	return s.queryHits(ctx, q)
}

// Normalise is how a query is keyed in the log: lower-cased, with runs of
// whitespace collapsed.
func Normalise(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(text)), " ")
}

// resultBucket groups a result count for the query duration's attributes,
// keeping their cardinality small.
func resultBucket(n int) string {
	switch {
	case n == 0:
		return "0"
	case n < 10:
		return "1-9"
	}

	return "10+"
}

func typeLabel(types []models.EntityType) string {
	if len(types) != 1 {
		return "all"
	}

	return string(types[0])
}

// Search implements models.SearchService. Only public documents are
// indexed, so results are the same for everyone, except that a signed-in
// viewer whose restricted mode is on gets no age-restricted video but those
// on their own channel. users is asked only when a page holds one, and the
// page is then read again without them, so that it is still full.
func (s *Service) Search(
	ctx context.Context,
	q models.Query,
	viewer *uuid.UUID,
) (*models.Results, error) {
	start := time.Now()
	page, err := s.queryHits(ctx, q)
	if err == nil && viewer != nil && slices.ContainsFunc(page.Hits, func(h *models.Hit) bool {
		return h.AgeRestricted
	}) && s.restrictedMode(ctx, *viewer) {
		q.Restricted, q.OwnChannel = true, s.channelOf(ctx, *viewer)
		page, err = s.queryHits(ctx, q)
	}
	if err != nil {
		return nil, err
	}

	if q.After == nil {
		page.Hits = s.byHandle(ctx, q, page.Hits)
		s.recordQuery(ctx, q.Text, len(page.Hits))
	}

	s.metrics.queryDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("search.results", resultBucket(len(page.Hits))),
		attribute.String("search.type", typeLabel(q.Types)),
	))
	s.metrics.results.Record(ctx, int64(len(page.Hits)))

	results := s.hydrate(ctx, page.Hits)
	results.Next = page.Next

	return results, nil
}

// byHandle puts the channel holding a handle first when the query is a
// handle, such as "@cats": someone typing a handle wants that channel, which
// text ranking may not put first. The channel must itself be indexed, so a
// handle cannot surface anything the index does not already offer. When users
// cannot answer, the ranked hits are served as they are.
func (s *Service) byHandle(ctx context.Context, q models.Query, hits []*models.Hit) []*models.Hit {
	text := strings.TrimSpace(q.Text)
	if !strings.HasPrefix(text, "@") || strings.ContainsAny(text, " \t") || len(text) < 2 ||
		q.VideoFiltered() ||
		(len(q.Types) > 0 && !slices.Contains(q.Types, models.TypeChannel)) {
		return hits
	}

	res, err := s.ports.Users.GetChannelByHandle(ctx,
		&userscontract.GetChannelByHandleRequest{Handle: text})
	if err != nil {
		s.degrade(ctx, "users", "GetChannelByHandle", err)
		return hits
	}

	id, ok := parseID(res.GetChannel().GetId())
	if !ok {
		return hits
	}

	for i, h := range hits {
		if h.ID == id {
			return append([]*models.Hit{h}, append(hits[:i:i], hits[i+1:]...)...)
		}
	}

	d, err := s.GetDocument(ctx, id)
	if err != nil || d.Type != models.TypeChannel {
		return hits
	}

	score := float32(1)
	if len(hits) > 0 {
		score = max(score, hits[0].Score)
	}

	return append([]*models.Hit{{
		ID: d.EntityID, Type: d.Type, Score: score, Title: d.Title,
		Description: d.Description, PublishedAt: d.PublishedAt,
	}}, hits...)
}

// recordQuery adds a search to the query log that suggestions complete from.
// It is not attributed to a viewer, and failing to record it does not fail
// the search.
func (s *Service) recordQuery(ctx context.Context, text string, results int) {
	query := Normalise(text)
	if query == "" {
		return
	}

	if _, err := s.db.ExecContext(ctx, `insert into search.query_log (query, searches, results,
		last_searched_at) values ($1, 1, $2, $3)
		on conflict (query) do update set searches = search.query_log.searches + 1,
			results = excluded.results, last_searched_at = excluded.last_searched_at`,
		query, results, s.clock()); err != nil {
		s.logger.WarnContext(ctx, "could not record a query", "error", err)
	}
}

// hydrated is what the four hydration calls returned.
type hydrated struct {
	videos    map[string]*videocontract.Video
	channels  map[string]*userscontract.Channel
	playlists map[string]*playlistscontract.Playlist
	stats     map[string]*engagementcontract.VideoStats
	failed    map[string]bool
}

// hydrate fills a page of hits from the owning modules: four batched calls
// at most, made concurrently, whatever the page holds. A call that fails is
// reported in Degraded and its data left out. Query-time visibility is a
// second layer behind removal from the index: a video, channel or playlist
// that its owner says is gone or not public is dropped.
func (s *Service) hydrate(ctx context.Context, hits []*models.Hit) *models.Results {
	start := time.Now()
	defer func() {
		s.metrics.hydrationDuration.Record(ctx, time.Since(start).Seconds())
	}()

	var videos, channels, playlists []string
	for _, h := range hits {
		switch h.Type {
		case models.TypeVideo:
			videos = append(videos, h.ID.String())
		case models.TypeChannel:
			channels = append(channels, h.ID.String())
		case models.TypePlaylist:
			playlists = append(playlists, h.ID.String())
		}
		if h.ChannelID != nil {
			channels = append(channels, h.ChannelID.String())
		}
	}

	got := s.fetch(ctx, videos, channels, playlists)

	results := &models.Results{Items: make([]*models.Result, 0, len(hits))}
	for _, h := range hits {
		r := &models.Result{Hit: h}
		if h.ChannelID != nil {
			r.ChannelTitle = got.channels[h.ChannelID.String()].GetTitle()
		}

		switch h.Type {
		case models.TypeVideo:
			r.Video = got.videos[h.ID.String()]
			if !got.failed["video"] && !publicVideo(r.Video) {
				continue
			}
			r.Stats = got.stats[h.ID.String()]
		case models.TypeChannel:
			r.Channel = got.channels[h.ID.String()]
			if !got.failed["users"] && r.Channel == nil {
				continue
			}
		case models.TypePlaylist:
			r.Playlist = got.playlists[h.ID.String()]
			if !got.failed["playlists"] && (r.Playlist == nil ||
				r.Playlist.GetVisibility() != playlistscontract.Visibility_VISIBILITY_PUBLIC) {
				continue
			}
		}

		results.Items = append(results.Items, r)
	}

	for _, provider := range []string{"video", "users", "playlists", "engagement"} {
		if got.failed[provider] {
			results.Degraded = append(results.Degraded, provider)
		}
	}

	return results
}

// publicVideo reports whether a video may appear in search: published and
// public. Unlisted videos are listed nowhere.
func publicVideo(v *videocontract.Video) bool {
	return v.GetStatus() == videocontract.Status_STATUS_PUBLISHED &&
		v.GetVisibility() == videocontract.Visibility_VISIBILITY_PUBLIC
}

// fetch makes the hydration calls concurrently, skipping any with nothing to
// ask for.
func (s *Service) fetch(ctx context.Context, videos, channels, playlists []string) *hydrated {
	got := &hydrated{failed: map[string]bool{}}

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	call := func(provider, operation string, ids []string, fn func() error) {
		if len(ids) == 0 {
			return
		}
		wg.Go(func() {
			if err := fn(); err != nil {
				s.degrade(ctx, provider, operation, err)
				mu.Lock()
				got.failed[provider] = true
				mu.Unlock()
			}
		})
	}

	call("video", "GetVideos", videos, func() error {
		res, err := s.ports.Video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: videos})
		got.videos = res.GetVideos()
		return err
	})
	call("users", "GetChannels", channels, func() error {
		res, err := s.ports.Users.GetChannels(ctx,
			&userscontract.GetChannelsRequest{ChannelIds: dedupe(channels)})
		got.channels = res.GetChannels()
		return err
	})
	call("playlists", "GetPlaylists", playlists, func() error {
		res, err := s.ports.Playlists.GetPlaylists(ctx,
			&playlistscontract.GetPlaylistsRequest{PlaylistIds: playlists})
		got.playlists = res.GetPlaylists()
		return err
	})
	call("engagement", "GetVideoStats", videos, func() error {
		res, err := s.ports.Engagement.GetVideoStats(ctx,
			&engagementcontract.GetVideoStatsRequest{VideoIds: videos})
		got.stats = res.GetStats()
		return err
	})

	wg.Wait()

	return got
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}

	return out
}

// likePattern escapes a prefix for LIKE.
func likePattern(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix) + "%"
}

// Suggest implements models.SearchService.
//
// The prefix is matched locally, over the query log, and only queries that
// found something are offered. For a signed-in caller recommendations is then
// asked to reorder them, on a deadline shorter than this endpoint's own: if
// it is late, fails, or answers with anything but the same terms, the local
// order is served and the fallback counted.
func (s *Service) Suggest(
	ctx context.Context,
	prefix string,
	limit int,
	viewer *uuid.UUID,
) (*models.Suggestions, error) {
	start := time.Now()
	defer func() {
		s.metrics.suggestDuration.Record(ctx, time.Since(start).Seconds())
	}()

	if limit <= 0 {
		limit = s.config.Suggest.DefaultLimit
	}

	out := &models.Suggestions{Terms: []string{}}
	normal := Normalise(prefix)
	if normal == "" {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, `select query from search.query_log
		where query like $1 escape '\' and results > 0
		order by searches desc, last_searched_at desc, query
		limit $2`, likePattern(normal), limit)
	if err != nil {
		return nil, fmt.Errorf("search: read query log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, fmt.Errorf("search: scan suggestion: %w", err)
		}
		out.Terms = append(out.Terms, term)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: read query log: %w", err)
	}

	if viewer == nil || len(out.Terms) < 2 {
		return out, nil
	}

	if ranked, ok := s.rank(ctx, *viewer, out.Terms); ok {
		out.Terms, out.Personalised = ranked, true
	}

	return out, nil
}

// rank asks recommendations to reorder terms for viewer, within the
// configured deadline.
func (s *Service) rank(ctx context.Context, viewer uuid.UUID, terms []string) ([]string, bool) {
	ctx, cancel := context.WithTimeout(ctx, s.config.Suggest.RankTimeout)
	defer cancel()

	res, err := s.ports.Recommendations.RankSuggestions(ctx,
		&recommendationscontract.RankSuggestionsRequest{ViewerId: viewer.String(), Terms: terms})
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && !samePermutation(terms, res.GetTerms()) {
		err = fmt.Errorf("search: RankSuggestions answered with different terms")
	}
	if err != nil {
		s.logger.WarnContext(ctx, "serving completions in local order", "error", err)
		s.metrics.suggestFallbacks.Add(ctx, 1)
		return nil, false
	}

	return res.GetTerms(), true
}

// samePermutation reports whether b holds exactly the terms of a.
func samePermutation(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)

	return slices.Equal(x, y)
}
