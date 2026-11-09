package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/httpx"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/internal/users/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

// Images is the part of object storage the handlers use: issuing the URL a
// branding image is uploaded to, checking that it arrived as promised,
// removing one that did not, and naming its public URL.
type Images interface {
	PresignPut(ctx context.Context, key, contentType string, ttl time.Duration) (string, error)
	Stat(ctx context.Context, key string) (blob.Object, error)
	Delete(ctx context.Context, key string) error
	PublicURL(key string) string
}

var _ Handler = (*Service)(nil)

// Service implements the generated Handler: the business logic behind each
// operation in cmd/users/api.yaml. Requests reach it decoded and validated.
type Service struct {
	accounts models.Accounts
	profiles models.Profiles
	channels models.Channels
	images   Images
	// auth identifies a caller who presents a token to POST /users, which
	// is otherwise unauthenticated: that is how a credential left without a
	// profile is reconnected.
	auth     Authenticator
	defaults models.Preferences
	// uploadTTL is how long a branding upload URL is valid for.
	uploadTTL time.Duration
}

// NewService returns the handler. defaults are the preferences of a viewer
// who has never saved any; an empty region falls back to their country.
// Options tune the rest.
func NewService(
	accounts models.Accounts,
	profiles models.Profiles,
	channels models.Channels,
	images Images,
	auth Authenticator,
	defaults models.Preferences,
	opts ...Option,
) *Service {
	s := &Service{
		accounts:  accounts,
		profiles:  profiles,
		channels:  channels,
		images:    images,
		auth:      auth,
		defaults:  defaults,
		uploadTTL: DefaultUploadTTL,
	}
	for _, opt := range opts {
		opt(s)
	}

	return s
}

// Register implements Handler.
//
// Without a token it runs the registration saga. With one, the caller has
// signed in to auth with a credential that has no profile here (the state a
// registration whose compensation failed leaves behind), and the profile is
// created for that credential. Signing in is the proof of ownership: auth
// alone can check a password, and its port deliberately cannot.
func (s *Service) Register(ctx context.Context, req RegisterRequest) (*RegisterResponse, error) {
	profile := models.NewProfile{
		DisplayName: req.Body.DisplayName,
		Country:     country(req.Body.Country),
	}

	var (
		p   *models.Profile
		err error
	)
	if token, ok := httpx.BearerToken(req.Raw); ok {
		authed, aerr := s.auth.BearerAuth(ctx, req.Raw, token)
		if aerr != nil {
			return nil, aerr
		}
		caller, _ := authn.FromContext(authed)
		p, err = s.accounts.Reconnect(ctx, caller.UserID, profile)
	} else {
		p, err = s.accounts.Register(ctx, models.Registration{
			Username:   req.Body.Username,
			Password:   req.Body.Password,
			NewProfile: profile,
		})
	}
	if err != nil {
		return nil, registrationProblem(ctx, err)
	}

	return s.profile(p), nil
}

// GetOwnProfile implements Handler.
func (s *Service) GetOwnProfile(
	ctx context.Context,
	_ GetOwnProfileRequest,
) (*RegisterResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	p, err := s.profiles.GetProfile(ctx, caller.UserID)
	if err != nil {
		return nil, notFound(err, "profile", caller.UserID)
	}

	return s.profile(p), nil
}

// UpdateOwnProfile implements Handler.
func (s *Service) UpdateOwnProfile(
	ctx context.Context,
	req UpdateOwnProfileRequest,
) (*RegisterResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	if req.Body.DisplayName.IsNull() {
		return nil, apierr.Validation().Field("body", "displayName").
			Fail("not_nullable", "Input should not be null")
	}

	p, err := s.profiles.UpdateProfile(ctx, caller.UserID, models.ProfileUpdate{
		DisplayName: req.Body.DisplayName.Ptr(),
		Description: field(req.Body.Description, nil),
		Country:     field(req.Body.Country, strings.ToUpper),
	})
	if err != nil {
		return nil, notFound(err, "profile", caller.UserID)
	}

	return s.profile(p), nil
}

// DeleteOwnAccount implements Handler.
func (s *Service) DeleteOwnAccount(
	ctx context.Context,
	_ DeleteOwnAccountRequest,
) (*DeleteOwnAccountResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.accounts.Delete(ctx, caller.UserID); err != nil {
		return nil, err
	}

	return &DeleteOwnAccountResponse{
		Message: "The account is being deleted. Its data is erased from every module shortly.",
	}, nil
}

// GetPreferences implements Handler.
func (s *Service) GetPreferences(
	ctx context.Context,
	_ GetPreferencesRequest,
) (*GetPreferencesResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	prefs, err := s.profiles.GetPreferences(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	if prefs == nil {
		// Nothing saved yet: the defaults, in the viewer's own region when
		// their profile names one.
		p, err := s.profiles.GetProfile(ctx, caller.UserID)
		if err != nil {
			return nil, notFound(err, "profile", caller.UserID)
		}

		defaults := s.defaults
		if p.Country != nil {
			defaults.Region = *p.Country
		}
		prefs = &defaults
	}

	return preferences(prefs), nil
}

// ReplacePreferences implements Handler.
func (s *Service) ReplacePreferences(
	ctx context.Context,
	req ReplacePreferencesRequest,
) (*GetPreferencesResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	var quality *string
	if q, ok := req.Body.DefaultQuality.Get(); ok {
		v := string(q)
		quality = &v
	}

	prefs, err := s.profiles.ReplacePreferences(ctx, caller.UserID, models.Preferences{
		Language:            req.Body.Language,
		Region:              strings.ToUpper(req.Body.Region),
		RestrictedMode:      req.Body.RestrictedMode,
		Autoplay:            req.Body.Autoplay,
		DefaultQuality:      quality,
		DefaultPlaybackRate: req.Body.DefaultPlaybackRate.Ptr(),
	})
	if err != nil {
		return nil, notFound(err, "profile", caller.UserID)
	}

	return preferences(prefs), nil
}

// GetProfile implements Handler.
func (s *Service) GetProfile(
	ctx context.Context,
	req GetProfileRequest,
) (*GetProfileResponse, error) {
	p, err := s.profiles.GetProfile(ctx, req.Path.ID)
	if err != nil {
		return nil, notFound(err, "user", req.Path.ID)
	}

	return &GetProfileResponse{
		Model:       schemas.Model{ID: p.ID},
		DisplayName: p.DisplayName,
		Description: present(p.Description),
		AvatarURL:   s.imageURL(p.Avatar),
	}, nil
}

// CreateChannel implements Handler.
func (s *Service) CreateChannel(
	ctx context.Context,
	req CreateChannelRequest,
) (*CreateChannelResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.channels.CreateChannel(ctx, caller.UserID, models.NewChannel{
		Handle:      req.Body.Handle,
		Title:       req.Body.Title,
		Description: req.Body.Description.Ptr(),
	})

	var unavailable *models.HandleUnavailableError
	switch {
	case errors.As(err, &unavailable):
		return nil, apierr.Conflict("the handle %s is unavailable: %s", unavailable.Handle, unavailable.Reason).
			WithExtra("reason", string(unavailable.Reason))
	case errors.Is(err, models.ErrChannelExists):
		return nil, apierr.Conflict("you already have a channel")
	case err != nil:
		return nil, notFound(err, "profile", caller.UserID)
	}

	return s.channel(c), nil
}

// GetChannel implements Handler.
func (s *Service) GetChannel(
	ctx context.Context,
	req GetChannelRequest,
) (*CreateChannelResponse, error) {
	c, err := s.channels.GetChannel(ctx, req.Path.ID)
	if err != nil {
		return nil, notFound(err, "channel", req.Path.ID)
	}

	return s.channel(c), nil
}

// GetOwnChannel implements Handler. A caller with no channel gets a 404,
// which is how a client knows to offer creating one.
func (s *Service) GetOwnChannel(
	ctx context.Context,
	_ GetOwnChannelRequest,
) (*CreateChannelResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.channels.GetChannelForUser(ctx, caller.UserID)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("", nil).WithDetail("you have no channel")
	}
	if err != nil {
		return nil, err
	}

	return s.channel(c), nil
}

// UpdateChannel implements Handler.
func (s *Service) UpdateChannel(
	ctx context.Context,
	req UpdateChannelRequest,
) (*CreateChannelResponse, error) {
	if _, err := s.ownChannel(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	if req.Body.Title.IsNull() {
		return nil, apierr.Validation().Field("body", "title").
			Fail("not_nullable", "Input should not be null")
	}

	update := models.ChannelUpdate{
		Title:       req.Body.Title.Ptr(),
		Description: field(req.Body.Description, nil),
	}
	// A null list clears it, the same as an empty one.
	if req.Body.Keywords.IsSet() {
		keywords := req.Body.Keywords.Or([]string{})
		update.Keywords = &keywords
	}
	if req.Body.Links.IsSet() {
		items := req.Body.Links.Or(nil)
		links := make([]models.ChannelLink, len(items))
		for i, l := range items {
			links[i] = models.ChannelLink{Title: l.Title, URL: l.URL}
		}
		update.Links = &links
	}

	c, err := s.channels.UpdateChannel(ctx, req.Path.ID, update)
	if err != nil {
		return nil, notFound(err, "channel", req.Path.ID)
	}

	return s.channel(c), nil
}

// ReplaceBranding implements Handler.
//
// The images are uploaded to object storage first, through the URLs
// CreateBrandingUpload issues for the keys blob.Keys.ChannelImage derives
// from the channel; this only accepts those keys, checks that the objects
// are there, are images and are within their size limits, and records them.
// An object that fails the checks is deleted. Keys are never taken from the
// client as names, so one channel cannot point its branding at another's
// objects.
//
// Each image is replaced alone or with the other: an omitted key keeps the
// channel's current image, and only the given keys are checked. A null key
// is refused, since an image can be replaced but not removed.
func (s *Service) ReplaceBranding(
	ctx context.Context,
	req ReplaceBrandingRequest,
) (*CreateChannelResponse, error) {
	if _, err := s.ownChannel(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	id := req.Path.ID.String()
	images := []struct {
		name, kind string
		key        optional.Optional[string]
	}{
		{"avatarKey", "avatar", req.Body.AvatarKey},
		{"bannerKey", "banner", req.Body.BannerKey},
	}

	var problem *apierr.Problem
	fail := func(name, slug, msg string, extra ...any) {
		if problem == nil {
			problem = apierr.Validation()
		}
		problem = problem.Field("body", name).Fail(slug, msg, extra...)
	}

	// The keys to record, by kind; an absent kind is kept.
	replaced := map[string]*string{}
	for _, img := range images {
		if img.key.IsNull() {
			fail(img.name, "not_nullable", "Input should not be null")
			continue
		}
		given, ok := img.key.Get()
		if !ok {
			continue
		}

		wanted := blob.Keys.ChannelImage(id, img.kind)
		if given != wanted {
			fail(img.name, "key_mismatch", "Key should be the channel's own image key",
				"expected", wanted)
			continue
		}

		slug, msg, err := s.checkImage(ctx, img.kind, wanted)
		if err != nil {
			return nil, err
		}
		if slug != "" {
			fail(img.name, slug, msg, "expected", wanted)
			continue
		}

		replaced[img.kind] = &wanted
	}
	if problem != nil {
		return nil, problem
	}
	if len(replaced) == 0 {
		// minProperties counts unknown keys too, so a body can pass it
		// and still name neither image.
		return nil, apierr.Validation().Field("body").
			Fail("missing", "Give avatarKey, bannerKey or both")
	}

	c, err := s.channels.ReplaceBranding(ctx, req.Path.ID, replaced["avatar"], replaced["banner"])
	if err != nil {
		return nil, notFound(err, "channel", req.Path.ID)
	}

	return s.channel(c), nil
}

// GetChannelAbout implements Handler.
func (s *Service) GetChannelAbout(
	ctx context.Context,
	req GetChannelAboutRequest,
) (*GetChannelAboutResponse, error) {
	c, err := s.channels.GetChannel(ctx, req.Path.ID)
	if err != nil {
		return nil, notFound(err, "channel", req.Path.ID)
	}

	return &GetChannelAboutResponse{
		Description: present(c.Description),
		Links:       links(c.Links),
		JoinedAt:    c.CreatedAt,
		Country:     present(c.Country),
	}, nil
}

// GetChannelByHandle implements Handler.
func (s *Service) GetChannelByHandle(
	ctx context.Context,
	req GetChannelByHandleRequest,
) (*CreateChannelResponse, error) {
	c, err := s.channels.GetChannelByHandle(ctx, req.Path.Handle)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("", nil).
			WithDetail("no channel holds the handle %s", req.Path.Handle)
	}
	if err != nil {
		return nil, err
	}

	return s.channel(c), nil
}

// CheckHandle implements Handler.
func (s *Service) CheckHandle(
	ctx context.Context,
	req CheckHandleRequest,
) (*CheckHandleResponse, error) {
	err := s.channels.CheckHandle(ctx, req.Path.Handle)

	var unavailable *models.HandleUnavailableError
	switch {
	case err == nil:
		return &CheckHandleResponse{Handle: req.Path.Handle, Available: true}, nil
	case errors.As(err, &unavailable):
		return &CheckHandleResponse{
			Handle:    req.Path.Handle,
			Available: false,
			Reason:    optional.Some(CheckHandleResponseReason(unavailable.Reason)),
		}, nil
	default:
		return nil, err
	}
}

// ownChannel loads a channel the caller must own.
func (s *Service) ownChannel(ctx context.Context, id uuid.UUID) (*models.Channel, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.channels.GetChannel(ctx, id)
	if err != nil {
		return nil, notFound(err, "channel", id)
	}

	if c.OwnerID != caller.UserID {
		return nil, apierr.Forbidden("you do not own this channel")
	}

	return c, nil
}

func (s *Service) profile(p *models.Profile) *RegisterResponse {
	return &RegisterResponse{
		TimeStampedModel: schemas.TimeStampedModel{
			Model:     schemas.Model{ID: p.ID},
			CreatedAt: p.CreatedAt,
			UpdatedAt: p.UpdatedAt,
		},
		DisplayName: p.DisplayName,
		Description: present(p.Description),
		Country:     present(p.Country),
		AvatarURL:   s.imageURL(p.Avatar),
	}
}

func (s *Service) channel(c *models.Channel) *CreateChannelResponse {
	res := &CreateChannelResponse{
		TimeStampedModel: schemas.TimeStampedModel{
			Model:     schemas.Model{ID: c.ID},
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
		},
		Handle:      c.Handle,
		Title:       c.Title,
		Description: present(c.Description),
		Country:     present(c.Country),
		AvatarURL:   s.imageURL(c.Avatar),
		BannerURL:   s.imageURL(c.Banner),
		Links:       links(c.Links),
	}
	if len(c.Keywords) > 0 {
		res.Keywords = optional.Some(c.Keywords)
	}

	return res
}

func (s *Service) imageURL(img *models.Image) optional.Optional[string] {
	if img == nil {
		return optional.Unset[string]()
	}

	return optional.Some(ImageURL(s.images, img))
}

// ImageURL is the public URL of a branding image. The key never changes, so
// the version is appended to make a replaced image a new URL to every cache
// in front of the store.
func ImageURL(images interface{ PublicURL(key string) string }, img *models.Image) string {
	url := images.PublicURL(img.Key)
	if img.Version.IsZero() {
		return url
	}

	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}

	return url + sep + "v=" + strconv.FormatInt(img.Version.UnixMilli(), 10)
}

func links(in []models.ChannelLink) optional.Optional[[]CreateChannelResponseLinksItem] {
	if len(in) == 0 {
		return optional.Unset[[]CreateChannelResponseLinksItem]()
	}

	out := make([]CreateChannelResponseLinksItem, len(in))
	for i, l := range in {
		out[i] = CreateChannelResponseLinksItem{Title: l.Title, URL: l.URL}
	}

	return optional.Some(out)
}

func preferences(p *models.Preferences) *GetPreferencesResponse {
	res := &GetPreferencesResponse{
		Language:            p.Language,
		Region:              p.Region,
		RestrictedMode:      p.RestrictedMode,
		Autoplay:            p.Autoplay,
		DefaultPlaybackRate: present(p.DefaultPlaybackRate),
	}
	if p.DefaultQuality != nil {
		res.DefaultQuality = optional.Some(GetPreferencesResponseDefaultQuality(*p.DefaultQuality))
	}

	return res
}

// field converts an optional property of a partial update: absent leaves the
// value alone, null clears it.
func field(o optional.Optional[string], normalise func(string) string) models.Field[string] {
	if v, ok := o.Get(); ok {
		if normalise != nil {
			v = normalise(v)
		}
		return models.Set(v)
	}
	if o.IsNull() {
		return models.Cleared[string]()
	}

	return models.Field[string]{}
}

func country(o optional.Optional[string]) *string {
	v, ok := o.Get()
	if !ok {
		return nil
	}

	v = strings.ToUpper(v)
	return &v
}

// notFound turns models.ErrNotFound into a 404 for the named resource and
// passes anything else through.
func notFound(err error, resource string, id any) error {
	if errors.Is(err, models.ErrNotFound) {
		return apierr.NotFound(resource, id)
	}

	return err
}

func serviceUnavailable(detail string) *apierr.Problem {
	return apierr.New(http.StatusServiceUnavailable, "service_unavailable", "Service unavailable").
		WithDetail("%s", detail)
}

// registrationProblem renders the outcome of a failed registration. Each
// detail says what the client can do next, which differs by how far the
// saga got.
func registrationProblem(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, models.ErrUsernameTaken):
		return apierr.Conflict("%s", detailUsernameTaken)
	case errors.Is(err, models.ErrProfileExists):
		return apierr.Conflict("this account is already registered")
	case errors.Is(err, models.ErrAccountErased):
		return apierr.Conflict("this account was deleted and cannot be registered again")
	case errors.Is(err, models.ErrCredentialUnavailable):
		users.Logger.WarnContext(ctx, "registration: credential not created", "error", err)
		return serviceUnavailable(
			"the account could not be created; nothing was kept, so try again",
		)
	case errors.Is(err, models.ErrRegistrationCompensated):
		return serviceUnavailable(
			"the account could not be created; nothing was kept, so try again",
		)
	case errors.Is(err, models.ErrRegistrationIncomplete):
		return serviceUnavailable(detailRegistrationIncomplete)
	default:
		return err
	}
}

// The details a client acts on after a registration fails.
const (
	// detailUsernameTaken also tells the owner of a credential left without
	// a profile how to reconnect to it, since auth cannot say whose it is.
	detailUsernameTaken = "the username is taken; if it is yours from a registration that did not " +
		"finish, sign in with it and repeat this request with the access token"
	detailRegistrationIncomplete = "the account could not be completed; sign in with the same username " +
		"and password and repeat this request with the access token to finish it"
)

// present renders an optional response property: absent when p is nil. The
// runtime's optional.FromPtr renders nil as null, which the response schemas
// do not allow: they declare these properties optional, not nullable, so a
// client that validates responses would refuse the whole body.
func present[T any](p *T) optional.Optional[T] {
	if p == nil {
		return optional.Unset[T]()
	}

	return optional.Some(*p)
}
