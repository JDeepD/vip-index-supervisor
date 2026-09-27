// Package supervise drives `wp vip-search index` to completion, resuming
// after any interruption (deploy SIGTERM, OOM kill, stall) from the last
// checkpointed object ID.
package supervise

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jdeepd/vip-index-supervisor/internal/notify"
	"github.com/jdeepd/vip-index-supervisor/internal/vipsearch"
)

// Strategy is how the index is (re)built.
type Strategy int

const (
	// StrategyResume continues into the version currently serving search.
	StrategyResume Strategy = iota
	// StrategyNewVersion builds into a new index version and activates it on
	// completion, so search keeps working for the whole rebuild.
	StrategyNewVersion
	// StrategySetup drops and rebuilds the live index in place; search
	// returns nothing until the rebuild finishes.
	StrategySetup
	// StrategyIntoVersion builds into an existing, already-registered version
	// (Config.IntoVersion). Nothing is created and nothing is activated —
	// activation stays a deliberate, separate step.
	StrategyIntoVersion
)

func (s Strategy) String() string {
	switch s {
	case StrategyNewVersion:
		return "new version"
	case StrategySetup:
		return "rebuild in place"
	case StrategyIntoVersion:
		return "into existing version"
	default:
		return "resume in place"
	}
}

// Config is everything one supervised run needs. Zero values are filled in by
// Normalize, so callers only set what they mean.
type Config struct {
	Target     vipsearch.Target
	Indexables []string
	PostTypes  string // comma-separated, post indexable only
	PerPage    int
	Strategy   Strategy
	// IntoVersion is the existing version StrategyIntoVersion builds into.
	IntoVersion int
	// ResumeFrom forces the starting object ID, overriding checkpoints and
	// automatic selection. Only meaningful with a single indexable.
	ResumeFrom int64
	ShowErrors bool

	StateDir      string
	Notifications notify.Config `json:"-"`
	ResumeRunID   string        `json:"-"` // load and revalidate this history entry under the state lock

	MaxRetries       int
	BackoffBase      time.Duration
	BackoffMax       time.Duration
	StallTimeout     time.Duration
	NoProgressAbort  int
	MaxDuration      time.Duration // 0 = unlimited
	MinDocumentRatio float64
	VerifyAttempts   int
	VerifyDelay      time.Duration
	IgnoreLock       bool
	// SharedIndexer says other indexers — a second CLI, a dashboard sync, a
	// cron job — may run against this environment. It switches recovery to
	// proof-based mode: a remote record that still reports indexing blocks the
	// retry, because it might belong to somebody else.
	//
	// Off by default, which is the normal deployment: this supervisor owns the
	// only indexer. ElasticPress routinely leaves its own sync record behind
	// when a worker is killed (an OOM near the PHP memory ceiling is the common
	// case), and that leftover makes `wp vip-search index` refuse to start with
	// "An index is already occurring". Treating that as somebody else's work
	// abandons runs that only needed a restart, which is the whole job.
	SharedIndexer bool
	// AggressiveRecovery explicitly accepts the risk of clearing an apparently
	// frozen CLI sync whose remote process cannot be proven dead. It only has an
	// effect on SharedIndexer runs, since a sole indexer already clears its own
	// leftovers. It is deliberately not a validation error: saved runs written
	// before SharedIndexer existed carry it, and their history must stay
	// readable.
	AggressiveRecovery bool
}

// Normalize fills defaults and derives the state directory from the target,
// so two environments can never share checkpoints.
func (c *Config) Normalize() {
	if len(c.Indexables) == 0 {
		c.Indexables = []string{"post"}
	}
	if c.PerPage <= 0 {
		c.PerPage = 350
	}
	if c.MaxRetries <= 0 {
		c.MaxRetries = 1000
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = 5 * time.Second
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = 5 * time.Minute
	}
	if c.StallTimeout <= 0 {
		c.StallTimeout = 10 * time.Minute
	}
	if c.NoProgressAbort <= 0 {
		c.NoProgressAbort = 5
	}
	if c.MinDocumentRatio <= 0 {
		c.MinDocumentRatio = 0.9
	}
	if c.VerifyAttempts <= 0 {
		c.VerifyAttempts = 3
	}
	if c.VerifyDelay <= 0 {
		c.VerifyDelay = 5 * time.Second
	}
	if c.StateDir == "" {
		label := c.Target.Label()
		if !c.Target.IsVIP() {
			wd, _ := os.Getwd()
			digest := sha256.Sum256([]byte(wd + "\x00" + strings.Join(c.Target.BaseWP(), "\x00")))
			label = fmt.Sprintf("local-%x", digest[:8])
		}
		c.StateDir = defaultStateDir(label)
	}
	if absolute, err := filepath.Abs(c.StateDir); err == nil {
		c.StateDir = absolute
	}
}

func (c Config) Validate() error {
	if c.AggressiveRecovery && c.IgnoreLock {
		return fmt.Errorf("aggressive recovery requires the local state-directory lock")
	}
	if c.ResumeRunID != "" && !validRunID(c.ResumeRunID) {
		return fmt.Errorf("invalid saved run ID")
	}
	if err := c.Target.Validate(); err != nil {
		return err
	}
	if c.Strategy < StrategyResume || c.Strategy > StrategyIntoVersion {
		return fmt.Errorf("unknown indexing strategy")
	}
	if c.Strategy == StrategyIntoVersion && c.IntoVersion <= 0 {
		return fmt.Errorf("an existing version must be positive")
	}
	if c.ResumeFrom < 0 || c.MaxDuration < 0 {
		return fmt.Errorf("resume ID and time budget cannot be negative")
	}
	if c.ResumeFrom > 0 && (len(c.Indexables) != 1 || c.Strategy == StrategySetup) {
		return fmt.Errorf("a forced resume ID requires one indexable and cannot be combined with --setup")
	}
	seen := make(map[string]bool)
	for _, name := range c.Indexables {
		if !regexp.MustCompile(`^[\w-]+$`).MatchString(name) || seen[name] {
			return fmt.Errorf("invalid or duplicate indexable %q", name)
		}
		seen[name] = true
	}
	if c.BackoffBase > c.BackoffMax {
		return fmt.Errorf("initial backoff exceeds maximum backoff")
	}
	if c.MinDocumentRatio > 1 {
		return fmt.Errorf("minimum document ratio cannot exceed 1")
	}
	return nil
}

var reUnsafe = regexp.MustCompile(`[^\w.-]+`)

func stateSlug(label string) string {
	slug := strings.TrimPrefix(label, "@")
	slug = reUnsafe.ReplaceAllString(slug, "-")
	slug = strings.ReplaceAll(slug, ".", "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return "default"
	}
	return slug
}

func defaultStateDir(label string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".vip-reindex", stateSlug(label))
}
