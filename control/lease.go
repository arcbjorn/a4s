package control

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// DefaultLeaseTTL bounds how long a proposal may hold its targets. A holder
// that dies mid-execution must not block those targets forever, so leases
// expire rather than requiring explicit release.
const DefaultLeaseTTL = 5 * time.Minute

// Lease records exclusive intent to mutate one target.
type Lease struct {
	Target     string    `json:"target"`
	ProposalID string    `json:"proposal_id"`
	GoalID     string    `json:"goal_id"`
	ID         string    `json:"id"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// LeaseManager grants exclusive, expiring claims on mutation targets.
//
// Revision binding alone does not prevent conflict: two proposals built against
// the same revision are both non-stale, and the second would still be executing
// against state the first has already begun changing. Leases close that window
// by making concurrent mutation of one target impossible rather than merely
// unlikely.
type LeaseManager struct {
	mu     sync.Mutex
	leases map[string]Lease
	ttl    time.Duration
	now    func() time.Time
	// issued numbers leases, so two acquired at the same clock reading still
	// get distinct ids and releasing one never drops the other.
	issued uint64
}

func NewLeaseManager() *LeaseManager {
	return &LeaseManager{leases: make(map[string]Lease), ttl: DefaultLeaseTTL, now: time.Now}
}

// WithClock replaces the lease clock, which keeps expiry behavior testable.
func (m *LeaseManager) WithClock(now func() time.Time) *LeaseManager {
	m.now = now
	return m
}

func (m *LeaseManager) WithTTL(ttl time.Duration) *LeaseManager {
	m.ttl = ttl
	return m
}

// Acquire claims every target a proposal intends to mutate, or nothing at all.
// Partial acquisition would let two proposals each hold part of a plan and
// deadlock or interleave, so acquisition is all-or-nothing.
func (m *LeaseManager) Acquire(goalID, proposalID string, targets []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()

	// Sorting makes acquisition order deterministic, so concurrent proposals
	// contend predictably instead of racing in map order.
	ordered := append([]string(nil), targets...)
	sort.Strings(ordered)

	for _, target := range ordered {
		existing, held := m.leases[target]
		if !held || !now.Before(existing.ExpiresAt) {
			continue
		}
		// Re-acquiring one's own lease is a retry, not a conflict. Both ids
		// must match: proposal ids are derived from an agent and a revision,
		// so two goals reconciled at the same revision produce the same one,
		// and matching on it alone would let the second goal take over a
		// target the first is still mutating.
		if existing.ProposalID == proposalID && existing.GoalID == goalID {
			continue
		}
		return "", fmt.Errorf("target %q is leased by proposal %q of goal %q until %s",
			target, existing.ProposalID, existing.GoalID,
			existing.ExpiresAt.UTC().Format(time.RFC3339))
	}

	m.issued++
	leaseID := fmt.Sprintf("lease-%s-%s-%d-%d", goalID, proposalID, now.UnixNano(), m.issued)
	expiry := now.Add(m.ttl)
	for _, target := range ordered {
		m.leases[target] = Lease{
			Target: target, ProposalID: proposalID, GoalID: goalID,
			ID: leaseID, ExpiresAt: expiry,
		}
	}
	return leaseID, nil
}

// Renew keeps a plan's claim on its targets for another full lease time.
//
// Pulling an image can take longer than a lease lasts. A claim that ran out is
// taken up again if nobody else has made one since. If somebody has, this plan
// no longer owns what it was about to change.
func (m *LeaseManager) Renew(leaseID, goalID, proposalID string, targets []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	for _, target := range targets {
		if held, ok := m.leases[target]; ok && held.ID != leaseID && now.Before(held.ExpiresAt) {
			return fmt.Errorf("target %q is now leased by proposal %q of goal %q",
				target, held.ProposalID, held.GoalID)
		}
	}
	for _, target := range targets {
		m.leases[target] = Lease{
			Target: target, ProposalID: proposalID, GoalID: goalID,
			ID: leaseID, ExpiresAt: now.Add(m.ttl),
		}
	}
	return nil
}

// Release drops every lease held under a lease ID. Releasing is best effort:
// expiry is the authoritative bound, so a missed release only delays reuse.
func (m *LeaseManager) Release(leaseID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for target, lease := range m.leases {
		if lease.ID == leaseID {
			delete(m.leases, target)
		}
	}
}

// Holder reports the live lease on a target, if any.
func (m *LeaseManager) Holder(target string) (Lease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, held := m.leases[target]
	if !held || !m.clock().Before(lease.ExpiresAt) {
		return Lease{}, false
	}
	return lease, true
}

func (m *LeaseManager) clock() time.Time {
	if m.now == nil {
		return time.Now()
	}
	return m.now()
}

// LeaseTargets returns the distinct targets a proposal will mutate. Read-only
// actions do not need exclusivity, so only mutating kinds are claimed.
func LeaseTargets(proposal Proposal) []string {
	seen := make(map[string]bool)
	var targets []string
	for _, action := range proposal.Actions {
		switch action.Kind {
		case ActionCreateAllocation, ActionStartAllocation,
			ActionStopAllocation, ActionDeleteAllocation, ActionBeginInit, ActionStartInit,
			ActionPublishRoute, ActionRemoveRoute,
			ActionAbandonAllocation, ActionReclaimAllocation, ActionRemoveAbandoned:
		default:
			// Pulling an image mutates a node's content store, not a target
			// another proposal could conflict with.
			continue
		}
		if action.Target == "" || seen[action.Target] {
			continue
		}
		seen[action.Target] = true
		targets = append(targets, action.Target)
	}
	sort.Strings(targets)
	return targets
}
