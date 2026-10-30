package recommendations

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the recommendations module's settings, loaded from
// config/recommendations.yaml and overridden by STREAMY_RECOMMENDATIONS_*.
type Config struct {
	// Operators are the user UUIDs allowed on the operator endpoints. auth
	// mints claims and does not interpret them, so each module decides who
	// its operators are.
	Operators []string

	// ActiveProfile is the ranking profile made active when none is: on a
	// fresh database, or after the active one was removed from Profiles.
	// Once a profile has been switched with PUT /recommendations/profiles/active
	// the database holds the choice.
	ActiveProfile string
	// Profiles are the named weight sets. They are configuration so an
	// experiment switches arms with a PUT rather than a rebuild.
	Profiles []Profile

	Ranking      RankingConfig
	Signals      SignalsConfig
	Trending     TrendingConfig
	Covisitation CovisitationConfig
	Jobs         JobsConfig
	Suggest      SuggestConfig

	// Categories are video's fixed categories — constants in its seed
	// migration — with the words that tie a search completion to one. They
	// label affinities and order suggestions; this module holds no other
	// text.
	Categories []Category
}

// Profile is one named set of ranking weights.
type Profile struct {
	Name        string
	Description string
	Weights     Weights
	// CandidatePoolSize is how many candidates each source may contribute
	// before scoring. It is over-generated against the page size so the
	// final filter cannot shrink a page below what was asked for.
	CandidatePoolSize int
}

// Weights are the terms of the scoring pass.
type Weights struct {
	Recency      float64
	Popularity   float64
	Affinity     float64
	Covisitation float64
	// DiversityPenalty is subtracted once per earlier item from the same
	// channel.
	DiversityPenalty float64
}

// RankingConfig tunes the online half.
type RankingConfig struct {
	// DefaultLimit is the page size when a caller asks for zero.
	DefaultLimit int
	// MaxLimit caps the page size.
	MaxLimit int
	// RecencyHalfLife is the age at which the recency term halves.
	RecencyHalfLife time.Duration
	// PopularityCeiling is the engagement at which the popularity term
	// saturates at 1, on a log scale.
	PopularityCeiling int64
	// FreshWindow bounds how old a video the fresh, affinity and
	// subscriptions sources reach for on the home surface.
	FreshWindow time.Duration
	// AffinityTopK is how many of the viewer's strongest categories and
	// channels the affinity source queries.
	AffinityTopK int
}

// SignalsConfig shapes the viewer preference model.
type SignalsConfig struct {
	// HalfLife is how fast an interest fades: a year-old interest stops
	// outranking last week's.
	HalfLife time.Duration
	// MaxCategories and MaxChannels bound the model per viewer, because it
	// is read on every feed request.
	MaxCategories int
	MaxChannels   int
	// The contribution of each interaction to the affinity of the video's
	// category and channel. Dislikes are negative.
	ViewWeight      float64
	LikeWeight      float64
	DislikeWeight   float64
	SubscribeWeight float64
	// MinWeight is the decayed weight below which the decay job forgets an
	// interest.
	MinWeight float64
	// ViewRetention is how long a view is kept: the already-watched filter
	// and the co-visitation rebuild read no further back.
	ViewRetention time.Duration
}

// TrendingConfig shapes the trending snapshot.
type TrendingConfig struct {
	// Window is how far back interactions count.
	Window time.Duration
	// HalfLife decays an interaction within the window, so trending favours
	// what is rising now over what peaked yesterday.
	HalfLife time.Duration
	// LikeWeight is how many views a like is worth.
	LikeWeight float64
	// Size is how many entries each snapshot keeps.
	Size int
	// GlobalRegion names the platform-wide snapshot. Nothing consumed
	// carries a viewer's region yet, so it is the one a request falls back
	// to.
	GlobalRegion string
}

// CovisitationConfig shapes the related-videos rebuild.
type CovisitationConfig struct {
	// Lookback is how far back views are paired.
	Lookback time.Duration
	// Window is how close two views by one viewer must be to count as one
	// session.
	Window time.Duration
	// TopK is how many related videos each video keeps; the rest are
	// dropped at rebuild, since the matrix grows quadratically.
	TopK int
}

// JobsConfig schedules the offline half.
type JobsConfig struct {
	TrendingInterval     time.Duration
	CovisitationInterval time.Duration
	DecayInterval        time.Duration
	// Concurrency is how many jobs this process runs at once.
	Concurrency int
	// PollInterval is how often an idle worker looks for a job.
	PollInterval time.Duration
	// LeaseDuration is how long a lease lasts; a worker that dies is
	// noticed this long after it took the job.
	LeaseDuration time.Duration
	// Retention is how long finished jobs are kept for inspection.
	Retention time.Duration
	// ID names this worker in leases. Empty uses the host name and process.
	ID string `mapstructure:"id"`
}

// SuggestConfig bounds the typeahead path.
type SuggestConfig struct {
	// Budget is the most RankSuggestions spends reading signals before it
	// hands the terms back in their local order.
	Budget time.Duration
}

// Category is one of video's fixed categories.
type Category struct {
	ID       string `mapstructure:"id"`
	Label    string
	Keywords []string
}

// Load reads the configuration from config/recommendations.yaml.
func Load() (Config, error) {
	var c Config
	if err := config.New("recommendations").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("recommendations: load configuration: %w", err)
	}

	c.ApplyDefaults()

	return c, c.Validate()
}

// DefaultProfile is the profile used when the configuration names none.
var DefaultProfile = Profile{
	Name:        "default",
	Description: "Balanced recency, popularity and affinity.",
	Weights: Weights{
		Recency: 1, Popularity: 1, Affinity: 2, Covisitation: 3, DiversityPenalty: 0.3,
	},
	CandidatePoolSize: 200,
}

// ApplyDefaults fills settings left unset.
func (c *Config) ApplyDefaults() {
	if len(c.Profiles) == 0 {
		c.Profiles = []Profile{DefaultProfile}
	}
	setDefault(&c.ActiveProfile, c.Profiles[0].Name)
	for i := range c.Profiles {
		setDefault(&c.Profiles[i].CandidatePoolSize, DefaultProfile.CandidatePoolSize)
	}

	r := &c.Ranking
	setDefault(&r.DefaultLimit, 30)
	setDefault(&r.MaxLimit, 100)
	setDefault(&r.RecencyHalfLife, 48*time.Hour)
	setDefault(&r.PopularityCeiling, 1_000_000)
	setDefault(&r.FreshWindow, 30*24*time.Hour)
	setDefault(&r.AffinityTopK, 5)

	s := &c.Signals
	setDefault(&s.HalfLife, 14*24*time.Hour)
	setDefault(&s.MaxCategories, 20)
	setDefault(&s.MaxChannels, 50)
	setDefault(&s.ViewWeight, 1)
	setDefault(&s.LikeWeight, 2)
	setDefault(&s.DislikeWeight, -1)
	setDefault(&s.SubscribeWeight, 3)
	setDefault(&s.MinWeight, 0.01)
	setDefault(&s.ViewRetention, 30*24*time.Hour)

	t := &c.Trending
	setDefault(&t.Window, 48*time.Hour)
	setDefault(&t.HalfLife, 12*time.Hour)
	setDefault(&t.LikeWeight, 2)
	setDefault(&t.Size, 200)
	setDefault(&t.GlobalRegion, "ZZ")
	t.GlobalRegion = strings.ToUpper(t.GlobalRegion)

	v := &c.Covisitation
	setDefault(&v.Lookback, 7*24*time.Hour)
	setDefault(&v.Window, time.Hour)
	setDefault(&v.TopK, 20)

	j := &c.Jobs
	setDefault(&j.TrendingInterval, 5*time.Minute)
	setDefault(&j.CovisitationInterval, 15*time.Minute)
	setDefault(&j.DecayInterval, time.Hour)
	setDefault(&j.Concurrency, 1)
	setDefault(&j.PollInterval, 2*time.Second)
	setDefault(&j.LeaseDuration, 5*time.Minute)
	setDefault(&j.Retention, 24*time.Hour)
	if j.ID == "" {
		host, _ := os.Hostname()
		j.ID = host + "-" + strconv.Itoa(os.Getpid())
	}

	setDefault(&c.Suggest.Budget, 50*time.Millisecond)
}

var region = regexp.MustCompile(`^[A-Z]{2}$`)

// Validate reports settings the module cannot run with.
func (c Config) Validate() error {
	var errs []error

	seen := map[string]bool{}
	for _, p := range c.Profiles {
		if p.Name == "" || len(p.Name) > 100 || seen[p.Name] {
			errs = append(
				errs,
				fmt.Errorf("profile name %q is empty, too long or repeated", p.Name),
			)
		}
		if p.CandidatePoolSize <= 0 {
			errs = append(errs, fmt.Errorf("profile %s needs a candidate pool", p.Name))
		}
		seen[p.Name] = true
	}
	if !seen[c.ActiveProfile] {
		errs = append(errs, fmt.Errorf("activeProfile %q is not a profile", c.ActiveProfile))
	}
	if c.Ranking.DefaultLimit <= 0 || c.Ranking.MaxLimit < c.Ranking.DefaultLimit {
		errs = append(errs, errors.New("ranking.maxLimit must be at least ranking.defaultLimit"))
	}
	if c.Ranking.RecencyHalfLife <= 0 || c.Signals.HalfLife <= 0 || c.Trending.HalfLife <= 0 {
		errs = append(errs, errors.New("half-lives must be positive"))
	}
	if !region.MatchString(c.Trending.GlobalRegion) {
		errs = append(errs, errors.New("trending.globalRegion must be two letters"))
	}
	if c.Jobs.PollInterval >= c.Jobs.LeaseDuration {
		errs = append(errs, errors.New("jobs.pollInterval must be shorter than jobs.leaseDuration"))
	}
	for _, op := range c.Operators {
		if _, err := uuid.Parse(op); err != nil {
			errs = append(errs, fmt.Errorf("operator %q is not a UUID", op))
		}
	}
	for _, cat := range c.Categories {
		if _, err := uuid.Parse(cat.ID); err != nil {
			errs = append(errs, fmt.Errorf("category %q is not a UUID", cat.ID))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("recommendations: invalid configuration: %w", err)
	}

	return nil
}

// Profile returns the profile named name.
func (c Config) Profile(name string) (Profile, bool) {
	i := slices.IndexFunc(c.Profiles, func(p Profile) bool { return p.Name == name })
	if i < 0 {
		return Profile{}, false
	}

	return c.Profiles[i], true
}

// Category returns the category with the given id.
func (c Config) Category(id uuid.UUID) (Category, bool) {
	i := slices.IndexFunc(c.Categories, func(cat Category) bool {
		return strings.EqualFold(cat.ID, id.String())
	})
	if i < 0 {
		return Category{}, false
	}

	return c.Categories[i], true
}

// IsOperator reports whether id may use the operator endpoints.
func (c Config) IsOperator(id uuid.UUID) bool {
	return slices.Contains(c.Operators, id.String())
}

// Limit clamps a requested page size.
func (c Config) Limit(requested int) int {
	if requested <= 0 {
		return c.Ranking.DefaultLimit
	}

	return min(requested, c.Ranking.MaxLimit)
}

func setDefault[T comparable](dst *T, value T) {
	var zero T
	if *dst == zero {
		*dst = value
	}
}
