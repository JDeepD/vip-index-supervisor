package supervise

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jdeepd/vip-index-supervisor/internal/notify"
	"github.com/jdeepd/vip-index-supervisor/internal/vipsearch"
)

// soleSupervisor is the default deployment: one supervised indexer per
// environment, so a remote record that still says "indexing" can only be the
// attempt that just died.
func soleSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	s := testSupervisor(t)
	s.cfg.SharedIndexer = false
	return s
}

func TestSoleIndexerRetriesThroughPersistentInProgressFlag(t *testing.T) {
	s := soleSupervisor(t)
	f := s.client.(*fakeSearch)
	// The platform never stops claiming an index is running — the exact false
	// flag ElasticPress leaves behind when a worker is OOM-killed.
	f.statuses = []*vipsearch.IndexingStatus{frozenCLI()}
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		if attempts == 4 {
			return attemptOutcome{success: true}
		}
		return attemptOutcome{lockError: true}
	}
	if !s.runPhase(context.Background(), "post") {
		t.Fatalf("phase abandoned over a stale in-progress record after %d attempts", attempts)
	}
	if attempts != 4 {
		t.Fatalf("attempts=%d, want 4", attempts)
	}
	if f.clears == 0 {
		t.Fatal("stale lock was never cleared")
	}
}

func TestSoleIndexerRetriesWhenRemoteStatusCannotBeRead(t *testing.T) {
	s := soleSupervisor(t)
	s.client.(*fakeSearch).statuses = nil // every status read fails
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		if attempts == 3 {
			return attemptOutcome{success: true}
		}
		return attemptOutcome{exitErr: errors.New("signal: killed")}
	}
	if !s.runPhase(context.Background(), "post") || attempts != 3 {
		t.Fatalf("unreadable status stopped the run: attempts=%d", attempts)
	}
}

func TestSoleIndexerRetriesWhenVersionListCannotBeRead(t *testing.T) {
	s := soleSupervisor(t)
	f := s.client.(*fakeSearch)
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		f.rows = nil // a transient CLI failure, not a deleted version
		if attempts == 2 {
			return attemptOutcome{success: true}
		}
		return attemptOutcome{lockError: true}
	}
	if !s.runPhase(context.Background(), "post") || attempts != 2 {
		t.Fatalf("unreadable version list stopped the run: attempts=%d", attempts)
	}
}

func TestSoleIndexerStartsRetryWhileStatusStillReportsIndexing(t *testing.T) {
	s := soleSupervisor(t)
	s.client.(*fakeSearch).statuses = []*vipsearch.IndexingStatus{frozenCLI()}
	if !s.retryReadyNow(context.Background(), "post", 1) {
		t.Fatal("retry blocked by the dead attempt's own sync record")
	}
}

func TestSoleIndexerNeverExhaustsARecoveryBudget(t *testing.T) {
	s := soleSupervisor(t)
	s.client.(*fakeSearch).statuses = []*vipsearch.IndexingStatus{frozenCLI()}
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		if attempts == maxRecoveryCycles+4 {
			return attemptOutcome{success: true}
		}
		return attemptOutcome{lockError: true}
	}
	if !s.runPhase(context.Background(), "post") {
		t.Fatalf("recovery budget aborted a sole-indexer run: attempts=%d", attempts)
	}
}

// The permissive mode must not become a licence to loop forever or to ignore
// the signals that really do mean "stop".
func TestSoleIndexerStillHonoursFatalStopAndNoProgress(t *testing.T) {
	for _, scenario := range []string{"fatal", "stop", "no progress", "max retries"} {
		t.Run(scenario, func(t *testing.T) {
			s := soleSupervisor(t)
			s.client.(*fakeSearch).statuses = []*vipsearch.IndexingStatus{frozenCLI()}
			if scenario == "max retries" {
				s.cfg.MaxRetries = 3
			}
			attempts := 0
			s.attempt = func(context.Context, string, int, []string) attemptOutcome {
				attempts++
				switch scenario {
				case "fatal":
					return attemptOutcome{fatal: "authorization"}
				case "stop":
					s.RequestStop(false)
					return attemptOutcome{exitErr: errors.New("interrupted")}
				case "max retries":
					return attemptOutcome{lockError: true}
				}
				return attemptOutcome{exitErr: errors.New("crashed")}
			}
			if s.runPhase(context.Background(), "post") {
				t.Fatal("unexpected completion")
			}
			switch scenario {
			case "no progress":
				if attempts != s.cfg.NoProgressAbort {
					t.Fatalf("attempts=%d, want %d", attempts, s.cfg.NoProgressAbort)
				}
			case "max retries":
				if attempts != s.cfg.MaxRetries {
					t.Fatalf("attempts=%d, want %d", attempts, s.cfg.MaxRetries)
				}
			default:
				if attempts != 1 {
					t.Fatalf("attempts=%d, want 1", attempts)
				}
			}
		})
	}
}

// Repeated lock refusals must not hammer delete-transient every BackoffBase.
func TestSoleIndexerBacksOffBetweenLockRefusals(t *testing.T) {
	s := soleSupervisor(t)
	s.client.(*fakeSearch).statuses = []*vipsearch.IndexingStatus{frozenCLI()}
	var waits []time.Duration
	s.wait = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return ctx.Err() == nil && !s.stopRequested()
	}
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		if attempts == 4 {
			return attemptOutcome{success: true}
		}
		return attemptOutcome{lockError: true}
	}
	if !s.runPhase(context.Background(), "post") {
		t.Fatal("phase did not complete")
	}
	var grew bool
	for _, d := range waits {
		if d > s.cfg.BackoffBase {
			grew = true
		}
	}
	if !grew {
		t.Fatalf("backoff never grew across lock refusals: %v", waits)
	}
}

// Sharing an environment is still supported, and still refuses to touch state
// it cannot prove is dead.
func TestSharedIndexerKeepsProofBasedRecovery(t *testing.T) {
	s := testSupervisor(t)
	s.cfg.SharedIndexer = true
	f := s.client.(*fakeSearch)
	f.statuses = []*vipsearch.IndexingStatus{frozenCLI()}
	attempts := 0
	s.attempt = func(context.Context, string, int, []string) attemptOutcome {
		attempts++
		return attemptOutcome{lockError: true}
	}
	if s.runPhase(context.Background(), "post") {
		t.Fatal("unproven remote state was treated as recoverable")
	}
	if f.clears != 0 || f.syncClears != 0 {
		t.Fatalf("shared mode mutated remote state: %d/%d", f.clears, f.syncClears)
	}
}

func TestSoleIndexerIsTheDefault(t *testing.T) {
	cfg := Config{Target: vipsearch.Target{WPCommand: "wp"}, StateDir: t.TempDir()}
	cfg.Normalize()
	if cfg.SharedIndexer {
		t.Fatal("a shared environment must be opted into, not assumed")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSoleIndexerResumeIsNotBlockedByStaleInProgressRecord(t *testing.T) {
	_, r := failedSavedRun(t, StrategyResume)
	r.Config.SharedIndexer = false
	client := localRecoveryClient()
	client.statuses = []*vipsearch.IndexingStatus{{Indexing: true}}
	report := InspectRecovery(context.Background(), r, client)
	if !report.CanResume {
		t.Fatalf("resume blocked by the dead run's own record: %+v", report.Reasons)
	}
	if strings.Contains(report.Verdict, "wait") {
		t.Fatalf("verdict still tells the operator to wait: %q", report.Verdict)
	}
}

// Runs saved before SharedIndexer existed carry AggressiveRecovery with no
// shared flag. Their history must stay loadable; the flag is simply inert.
func TestSavedRunFromBeforeSharedIndexerStaysReadable(t *testing.T) {
	_, r := failedSavedRun(t, StrategyResume)
	r.Config.SharedIndexer = false
	r.Config.AggressiveRecovery = true
	if err := saveRun(r); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadRun(r.Config.StateDir, r.ID)
	if err != nil {
		t.Fatalf("legacy saved run became unreadable: %v", err)
	}
	if _, err := ResumeConfig(loaded, notify.Config{}); err != nil {
		t.Fatalf("legacy saved run cannot be resumed: %v", err)
	}
}
