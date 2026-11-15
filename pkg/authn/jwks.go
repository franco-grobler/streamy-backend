package authn

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// JWKSOptions configure a JWKS verifier.
type JWKSOptions struct {
	// URL is auth's published key set, e.g.
	// http://auth:8080/auth/.well-known/jwks.json.
	URL string
	// Refresh is how often Run fetches the set. Default five minutes.
	Refresh time.Duration
	// MinRefetch is the least time between fetches a token naming an unknown
	// key may cause, so a flood of forged key IDs cannot become a flood of
	// requests to auth. Default ten seconds.
	MinRefetch time.Duration
	// Client fetches the set. Default: a client with a five second timeout.
	Client *http.Client
	// Logger reports failed fetches. Default slog.Default().
	Logger *slog.Logger
}

// ErrKeysUnavailable is the verifier saying it cannot tell a good token from
// a bad one: it holds no key set, or the token names a key it lacks and the
// set could not be fetched to check. The caller gets a 503 to retry, not a
// 401 that would tell a client its token is bad.
var ErrKeysUnavailable = errors.New("authn: the published key set is unavailable")

// requestFetchTimeout bounds a fetch a request causes, which the request
// waits for.
const requestFetchTimeout = 2 * time.Second

// maxKeySetBytes bounds the response read, so a misbehaving endpoint cannot
// exhaust memory.
const maxKeySetBytes = 1 << 20

// JWKS verifies tokens against the key set auth publishes. It is the
// Verifier of every service in the micro-services build, where the keys auth
// signs with are in another process: the monolith hands New auth's own
// JwtService instead. Either way no module calls auth on the request path.
//
// Run keeps the set fresh. A token naming a key the set does not hold causes
// one more fetch, at most once every MinRefetch, so a key auth rotates in is
// honoured from its first token. A failed fetch keeps the last good set.
type JWKS struct {
	opts JWKSOptions

	set atomic.Pointer[keySet]

	fetching    sync.Mutex
	lastAttempt time.Time // guarded by fetching
	// lastFailed is whether the latest fetch failed, for the whole verifier
	// rather than per key ID: until a fetch succeeds again, every token
	// naming a key the set lacks gets ErrKeysUnavailable (a 503), a forged
	// or mistyped kid included, since the verifier cannot tell those from a
	// key it failed to fetch.
	lastFailed atomic.Bool
}

type keySet struct {
	byID map[string]*ecdsa.PublicKey
	all  gojwt.VerificationKeySet
}

var _ Verifier = (*JWKS)(nil)

// NewJWKS returns a verifier for the set at opts.URL. It holds no keys until
// the first fetch, made by Run or by the first token verified.
func NewJWKS(opts JWKSOptions) *JWKS {
	if opts.Refresh <= 0 {
		opts.Refresh = 5 * time.Minute
	}
	if opts.MinRefetch <= 0 {
		opts.MinRefetch = 10 * time.Second
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	return &JWKS{opts: opts}
}

// firstRetry and maxRetry bound the backoff between fetches while the
// verifier holds no key set, so a service that starts before auth is ready
// moments after auth is, rather than a whole Refresh later.
const (
	firstRetry = 250 * time.Millisecond
	maxRetry   = 10 * time.Second
)

// Run fetches the set now and then every Refresh, until ctx ends. Until the
// first fetch succeeds it retries sooner, backing off from a quarter second
// to ten seconds.
func (j *JWKS) Run(ctx context.Context) error {
	retry := firstRetry

	for {
		j.fetchNow(ctx)

		wait := j.opts.Refresh
		if !j.Ready() {
			wait = min(retry, j.opts.Refresh)
			retry = min(2*retry, maxRetry)
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// Ready reports whether the verifier holds a key set, for a readiness check.
func (j *JWKS) Ready() bool {
	return j.set.Load() != nil
}

// VerifyToken checks token's signature against the published keys and its
// registered claims; Authenticator checks the rest.
func (j *JWKS) VerifyToken(token string) (*jwt.Claims, error) {
	return jwt.VerifyToken(token, j.key)
}

// key is the jwt.Keyfunc: the published key the token names, or, for a
// token naming none, every published key. A token without a kid is checked
// against each key in turn, as the monolith's verifier does, so while a
// rotation leaves several keys published it costs up to one ECDSA
// verification per key. auth always sets a kid.
func (j *JWKS) key(token *gojwt.Token) (any, error) {
	keyID, _ := token.Header["kid"].(string)

	if key, ok := j.lookup(keyID); ok {
		return key, nil
	}

	// A key ID the set lacks may be a key auth has just rotated in.
	j.fetchIfDue()
	if key, ok := j.lookup(keyID); ok {
		return key, nil
	}

	if j.set.Load() == nil || j.lastFailed.Load() {
		return nil, fmt.Errorf("%w: %w", ErrKeysUnavailable, jwt.ErrNoKeys)
	}

	return nil, fmt.Errorf("%w: %s", jwt.ErrUnknownKeyID, keyID)
}

func (j *JWKS) lookup(keyID string) (any, bool) {
	set := j.set.Load()
	if set == nil {
		return nil, false
	}
	if keyID == "" {
		return set.all, true
	}
	key, ok := set.byID[keyID]

	return key, ok
}

// fetchIfDue fetches unless a fetch was attempted within MinRefetch, or one
// is running now: a request never waits behind another fetch, and answers
// from the set in hand.
func (j *JWKS) fetchIfDue() {
	if !j.fetching.TryLock() {
		return
	}
	defer j.fetching.Unlock()

	if time.Since(j.lastAttempt) < j.opts.MinRefetch {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), requestFetchTimeout)
	defer cancel()
	j.fetchLocked(ctx)
}

func (j *JWKS) fetchNow(ctx context.Context) {
	j.fetching.Lock()
	defer j.fetching.Unlock()

	j.fetchLocked(ctx)
}

func (j *JWKS) fetchLocked(ctx context.Context) {
	j.lastAttempt = time.Now()

	set, err := j.fetch(ctx)
	j.lastFailed.Store(err != nil)
	if err != nil {
		if ctx.Err() == nil {
			j.opts.Logger.Warn("authn: fetching the key set failed; keeping the last one",
				"url", j.opts.URL, "error", err)
		}
		return
	}

	j.set.Store(set)
}

func (j *JWKS) fetch(ctx context.Context) (*keySet, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.opts.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	res, err := j.opts.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("key set answered %s", res.Status)
	}

	var body struct {
		Keys []jwt.JSONWebKey `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxKeySetBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode key set: %w", err)
	}

	set := &keySet{byID: make(map[string]*ecdsa.PublicKey, len(body.Keys))}
	for _, k := range body.Keys {
		key, err := jwt.ParseJSONWebKey(k)
		if err != nil {
			j.opts.Logger.Warn("authn: skipping a published key", "kid", k.KeyID, "error", err)
			continue
		}
		set.byID[k.KeyID] = key
		set.all.Keys = append(set.all.Keys, key)
	}
	if len(set.all.Keys) == 0 {
		return nil, errors.New("key set holds no usable key")
	}

	return set, nil
}
