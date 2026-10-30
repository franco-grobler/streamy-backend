package services

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strconv"
	"time"
	"uuid"

	"github.com/valkey-io/valkey-go"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
)

// DefaultLivePrefix is where the Valkey store keeps its keys.
const DefaultLivePrefix = "playback:live:"

//go:embed lua/*.lua
var luaFS embed.FS

// script loads lua/<name>.lua behind the shared prelude. Scripts run with
// EVALSHA, falling back to EVAL once per server when the script is not yet
// cached there.
func script(name string) *valkey.Lua {
	prelude, err := luaFS.ReadFile("lua/prelude.lua")
	if err != nil {
		panic(err)
	}
	body, err := luaFS.ReadFile("lua/" + name + ".lua")
	if err != nil {
		panic(err)
	}

	return valkey.NewLuaScript(string(prelude) + "\n" + string(body))
}

var (
	scriptOpen      = script("open")
	scriptHeartbeat = script("heartbeat")
	scriptEnd       = script("end")
	scriptClaim     = script("claim")
	scriptRestore   = script("restore")
	scriptSweep     = script("sweep")
	scriptEndVideo  = script("end_video")
	scriptForget    = script("forget")
)

// ValkeySessions is the live store in Valkey, shared by every replica. Each
// operation is one Lua script, so it is atomic and costs one round trip.
//
// Keys, under the prefix:
//
//	s:<id>        a session's hash, expiring a TTL after its last change
//	dirty         sorted set of sessions owed a write, scored by when due
//	active        sorted set of open sessions, scored by last heartbeat
//	v:<video id>  sorted set of a video's sessions, for EndVideo and Forget
//	u:<user id>   sorted set of a viewer's sessions, for Forget
//
// The heartbeat script names its video and viewer index keys from the
// session hash, so the store needs one Valkey node (or a single hash slot),
// which is what the deployment runs.
type ValkeySessions struct {
	client valkey.Client
	prefix string
	opts   LiveOptions
}

var _ models.LiveSessions = (*ValkeySessions)(nil)

// NewValkeySessions returns the store over client, keeping its keys under
// prefix (DefaultLivePrefix when empty).
func NewValkeySessions(client valkey.Client, prefix string, opts LiveOptions) *ValkeySessions {
	if prefix == "" {
		prefix = DefaultLivePrefix
	}

	return &ValkeySessions{client: client, prefix: prefix, opts: opts}
}

func (v *ValkeySessions) key(id uuid.UUID) string { return v.prefix + "s:" + id.String() }
func (v *ValkeySessions) dirty() string           { return v.prefix + "dirty" }
func (v *ValkeySessions) active() string          { return v.prefix + "active" }
func (v *ValkeySessions) videoIndex(id uuid.UUID) string {
	return v.prefix + "v:" + id.String()
}

func (v *ValkeySessions) viewerIndex(id uuid.UUID) string {
	return v.prefix + "u:" + id.String()
}

func (v *ValkeySessions) ttl() string { return strconv.FormatInt(v.opts.TTL.Milliseconds(), 10) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func ftoa(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

func flag(b bool) string {
	if b {
		return "1"
	}

	return "0"
}

func optionalID(id *uuid.UUID) string {
	if id == nil {
		return ""
	}

	return id.String()
}

func optionalTime(t *time.Time) string {
	if t == nil {
		return ""
	}

	return itoa(us(*t))
}

// encodeLive is a session's hash, as field/value pairs.
func encodeLive(s models.LiveSession) []string {
	r := s.Record

	return []string{
		"vid", r.VideoID.String(), "ch", optionalID(r.ChannelID), "uid", optionalID(r.ViewerID),
		"cid", r.ClientID, "dev", r.Device, "st", itoa(us(r.StartedAt)),
		"lh", optionalTime(r.LastHeartbeatAt), "en", optionalTime(r.EndedAt),
		"pos", ftoa(r.Position), "w", ftoa(r.Watched), "buf", ftoa(r.Buffering),
		"th", ftoa(r.Threshold), "vr", flag(r.ViewRecorded),
		"pl", flag(s.Playing), "q", s.Quality, "last", itoa(us(s.Last)),
		"sd", flag(s.Dirty), "vp", flag(s.ViewPending), "va", itoa(us(s.ViewAt)),
		"rd", flag(s.ResumeDirty), "ra", itoa(us(s.ResumeAt)), "pt", itoa(us(s.PositionTime)),
	}
}

// decodeLive reads a session's hash, as HGETALL returns it.
func decodeLive(id string, kv []string) (models.LiveSession, error) {
	m := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}

	var (
		s    models.LiveSession
		errs []error
	)
	parseID := func(raw string) uuid.UUID {
		parsed, err := uuid.Parse(raw)
		errs = append(errs, err)
		return parsed
	}
	optID := func(raw string) *uuid.UUID {
		if raw == "" {
			return nil
		}
		parsed := parseID(raw)
		return &parsed
	}
	float := func(field string) float64 {
		if m[field] == "" {
			return 0
		}
		f, err := strconv.ParseFloat(m[field], 64)
		errs = append(errs, err)
		return f
	}
	at := func(field string) time.Time {
		if m[field] == "" {
			return time.Time{}
		}
		n, err := strconv.ParseInt(m[field], 10, 64)
		errs = append(errs, err)
		return fromUS(n)
	}
	optAt := func(field string) *time.Time {
		if m[field] == "" {
			return nil
		}
		t := at(field)
		return &t
	}

	s.Record = models.SessionRecord{
		ID: parseID(id), VideoID: parseID(m["vid"]), ChannelID: optID(m["ch"]),
		ViewerID: optID(m["uid"]), ClientID: m["cid"], Device: m["dev"],
		StartedAt: at("st"), LastHeartbeatAt: optAt("lh"), EndedAt: optAt("en"),
		Position: float("pos"), Watched: float("w"), Buffering: float("buf"),
		Threshold: float("th"), ViewRecorded: m["vr"] == "1",
	}
	s.Playing, s.Quality, s.Last = m["pl"] == "1", m["q"], at("last")
	s.Dirty, s.ViewPending, s.ViewAt = m["sd"] == "1", m["vp"] == "1", at("va")
	s.ResumeDirty, s.ResumeAt, s.PositionTime = m["rd"] == "1", at("ra"), at("pt")

	if err := errors.Join(errs...); err != nil {
		return models.LiveSession{}, fmt.Errorf("playback: decode live session %s: %w", id, err)
	}

	return s, nil
}

func (v *ValkeySessions) exec(
	ctx context.Context,
	s *valkey.Lua,
	keys, args []string,
) valkey.ValkeyResult {
	return s.Exec(ctx, v.client, keys, args)
}

// write runs the open script for Open and Seed.
func (v *ValkeySessions) write(
	ctx context.Context,
	s models.LiveSession,
	now time.Time,
	dirty bool,
) (bool, error) {
	r := s.Record
	keys := []string{v.key(r.ID), v.dirty(), v.active()}
	open := r.EndedAt == nil
	if open {
		keys = append(keys, v.videoIndex(r.VideoID))
		if r.ViewerID != nil {
			keys = append(keys, v.viewerIndex(*r.ViewerID))
		}
	}
	args := append([]string{
		r.ID.String(), itoa(us(s.Last)), itoa(us(now)), v.ttl(),
		itoa(us(now) - v.opts.TTL.Microseconds()), flag(dirty), flag(open),
	}, encodeLive(s)...)

	n, err := v.exec(ctx, scriptOpen, keys, args).AsInt64()
	if err != nil {
		return false, fmt.Errorf("playback: write live session: %w", err)
	}

	return n == 1, nil
}

// Open implements models.LiveSessions.
func (v *ValkeySessions) Open(ctx context.Context, s models.LiveSession) error {
	written, err := v.write(ctx, s, s.Last, s.Dirty)
	if err != nil {
		return err
	}
	if !written {
		return fmt.Errorf("playback: session %s is already open", s.Record.ID)
	}

	return nil
}

// Seed implements models.LiveSessions. The state is written only if no
// other replica has written it first, as SET NX would.
func (v *ValkeySessions) Seed(ctx context.Context, s models.LiveSession) (bool, error) {
	now := s.ResumeAt
	if now.IsZero() {
		now = s.Last
	}

	return v.write(ctx, s, now, s.Dirty)
}

// refusal maps a script's refusal to the store's errors.
func refusal(status string) error {
	switch status {
	case "missing":
		return models.ErrNotLive
	case "removed":
		return models.ErrNotFound
	case "ended":
		return models.ErrEnded
	default:
		return fmt.Errorf("playback: unexpected live script status %q", status)
	}
}

// Heartbeat implements models.LiveSessions.
func (v *ValkeySessions) Heartbeat(
	ctx context.Context,
	id uuid.UUID,
	b models.Beat,
) (models.BeatResult, error) {
	reply, err := v.exec(ctx, scriptHeartbeat, []string{v.key(id), v.dirty(), v.active()}, []string{
		id.String(), itoa(us(b.Now)), ftoa(b.Position), ftoa(b.Rate), b.Quality,
		flag(b.Buffering), flag(b.Paused), ftoa(v.opts.CreditCap), v.ttl(), v.prefix,
	}).ToArray()
	if err != nil {
		return models.BeatResult{}, fmt.Errorf("playback: live heartbeat: %w", err)
	}
	status, err := reply[0].ToString()
	if err != nil {
		return models.BeatResult{}, fmt.Errorf("playback: live heartbeat: %w", err)
	}
	if status != "ok" {
		return models.BeatResult{}, refusal(status)
	}
	if len(reply) != 5 {
		return models.BeatResult{}, fmt.Errorf(
			"playback: live heartbeat: %d values in reply",
			len(reply),
		)
	}

	var res models.BeatResult
	video, _ := reply[1].ToString()
	viewer, _ := reply[2].ToString()
	crossed, _ := reply[3].AsInt64()
	switched, _ := reply[4].AsInt64()
	if res.VideoID, err = uuid.Parse(video); err != nil {
		return models.BeatResult{}, fmt.Errorf("playback: live heartbeat: %w", err)
	}
	if viewer != "" {
		parsed, err := uuid.Parse(viewer)
		if err != nil {
			return models.BeatResult{}, fmt.Errorf("playback: live heartbeat: %w", err)
		}
		res.ViewerID = &parsed
	}
	res.ViewCrossed, res.Switched = crossed == 1, switched == 1

	return res, nil
}

// decodeClaim reads {id, session, view, resume, state}.
func decodeClaim(msg valkey.ValkeyMessage) (models.Claim, error) {
	parts, err := msg.ToArray()
	if err != nil || len(parts) != 5 {
		return models.Claim{}, fmt.Errorf(
			"playback: malformed claim (%d parts): %w",
			len(parts),
			err,
		)
	}
	id, _ := parts[0].ToString()
	session, _ := parts[1].AsInt64()
	view, _ := parts[2].AsInt64()
	resume, _ := parts[3].AsInt64()
	kv, err := parts[4].AsStrSlice()
	if err != nil {
		return models.Claim{}, fmt.Errorf("playback: malformed claim: %w", err)
	}
	state, err := decodeLive(id, kv)
	if err != nil {
		return models.Claim{}, err
	}

	return models.Claim{
		State:   state,
		Session: session == 1,
		View:    view == 1,
		Resume:  resume == 1,
	}, nil
}

// decodeEnded reads {{id, state}, ...}.
func decodeEnded(msgs []valkey.ValkeyMessage) ([]models.SessionRecord, error) {
	out := make([]models.SessionRecord, 0, len(msgs))
	for _, msg := range msgs {
		parts, err := msg.ToArray()
		if err != nil || len(parts) != 2 {
			return nil, fmt.Errorf("playback: malformed ended session: %w", err)
		}
		id, _ := parts[0].ToString()
		kv, err := parts[1].AsStrSlice()
		if err != nil {
			return nil, fmt.Errorf("playback: malformed ended session: %w", err)
		}
		s, err := decodeLive(id, kv)
		if err != nil {
			return nil, err
		}
		out = append(out, s.Record)
	}

	return out, nil
}

// End implements models.LiveSessions.
func (v *ValkeySessions) End(
	ctx context.Context,
	id uuid.UUID,
	now time.Time,
) (models.Claim, error) {
	reply, err := v.exec(ctx, scriptEnd, []string{v.key(id), v.dirty(), v.active()}, []string{
		id.String(), itoa(us(now)), itoa(v.opts.ResumeInterval.Microseconds()), v.ttl(),
	}).ToArray()
	if err != nil {
		return models.Claim{}, fmt.Errorf("playback: live end: %w", err)
	}
	status, _ := reply[0].ToString()
	if status != "ok" {
		return models.Claim{}, refusal(status)
	}
	if len(reply) != 2 {
		return models.Claim{}, errors.New("playback: live end: no claim in reply")
	}

	return decodeClaim(reply[1])
}

// Claim implements models.LiveSessions.
func (v *ValkeySessions) Claim(
	ctx context.Context,
	now time.Time,
	limit int,
) ([]models.Claim, error) {
	reply, err := v.exec(ctx, scriptClaim, []string{v.dirty()}, []string{
		itoa(us(now)), strconv.Itoa(limit), itoa(v.opts.ResumeInterval.Microseconds()), v.prefix,
	}).ToArray()
	if err != nil {
		return nil, fmt.Errorf("playback: live claim: %w", err)
	}
	if len(reply) != 2 {
		return nil, errors.New("playback: live claim: malformed reply")
	}
	claims, err := reply[1].ToArray()
	if err != nil {
		return nil, fmt.Errorf("playback: live claim: %w", err)
	}

	out := make([]models.Claim, 0, len(claims))
	for _, msg := range claims {
		c, err := decodeClaim(msg)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}

	return out, nil
}

// Restore implements models.LiveSessions.
func (v *ValkeySessions) Restore(ctx context.Context, claims []models.Claim, now time.Time) error {
	if len(claims) == 0 {
		return nil
	}
	args := make([]string, 0, 2+4*len(claims))
	args = append(args, itoa(us(now)), v.prefix)
	for _, c := range claims {
		args = append(
			args,
			c.State.Record.ID.String(),
			flag(c.Session),
			flag(c.View),
			flag(c.Resume),
		)
	}
	if err := v.exec(ctx, scriptRestore, []string{v.dirty()}, args).Error(); err != nil {
		return fmt.Errorf("playback: live restore: %w", err)
	}

	return nil
}

// Sweep implements models.LiveSessions.
func (v *ValkeySessions) Sweep(
	ctx context.Context, now, cutoff time.Time, limit int,
) ([]models.SessionRecord, error) {
	reply, err := v.exec(ctx, scriptSweep, []string{v.active(), v.dirty()}, []string{
		itoa(us(now)), itoa(us(cutoff)), strconv.Itoa(limit), v.prefix, v.ttl(),
	}).ToArray()
	if err != nil {
		return nil, fmt.Errorf("playback: live sweep: %w", err)
	}
	if len(reply) != 2 {
		return nil, errors.New("playback: live sweep: malformed reply")
	}
	ended, err := reply[1].ToArray()
	if err != nil {
		return nil, fmt.Errorf("playback: live sweep: %w", err)
	}

	return decodeEnded(ended)
}

// EndVideo implements models.LiveSessions.
func (v *ValkeySessions) EndVideo(
	ctx context.Context, videoID uuid.UUID, now time.Time,
) ([]models.SessionRecord, error) {
	ended, err := v.exec(ctx, scriptEndVideo,
		[]string{v.videoIndex(videoID), v.dirty(), v.active()},
		[]string{itoa(us(now)), v.prefix, v.ttl()}).ToArray()
	if err != nil {
		return nil, fmt.Errorf("playback: live end video: %w", err)
	}

	return decodeEnded(ended)
}

func (v *ValkeySessions) forget(ctx context.Context, index string) (int, error) {
	n, err := v.exec(ctx, scriptForget, []string{index, v.dirty(), v.active()},
		[]string{v.prefix}).AsInt64()
	if err != nil {
		return 0, fmt.Errorf("playback: live forget: %w", err)
	}

	return int(n), nil
}

// ForgetVideo implements models.LiveSessions.
func (v *ValkeySessions) ForgetVideo(ctx context.Context, videoID uuid.UUID) (int, error) {
	return v.forget(ctx, v.videoIndex(videoID))
}

// ForgetViewer implements models.LiveSessions.
func (v *ValkeySessions) ForgetViewer(ctx context.Context, viewerID uuid.UUID) (int, error) {
	return v.forget(ctx, v.viewerIndex(viewerID))
}
