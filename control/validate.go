package control

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	digestPattern = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)
)

func (s *Scenario) NormalizeAndValidate() error {
	s.World.normalize()
	if s.Goal.APIVersion != APIVersion {
		return fmt.Errorf("api_version must be %q", APIVersion)
	}
	if !namePattern.MatchString(s.Goal.ID) {
		return fmt.Errorf("goal id must be lowercase DNS-style text")
	}
	if strings.TrimSpace(s.Goal.Objective) == "" {
		return fmt.Errorf("goal objective is required")
	}
	if !namePattern.MatchString(s.Goal.Workload.Name) {
		return fmt.Errorf("workload name must be lowercase DNS-style text")
	}
	if s.Goal.namesFiles() {
		return fmt.Errorf("the goal names a file beside it (from), and only a git source or a4s submit can read that")
	}
	if err := validateForms(s.Goal.Workload); err != nil {
		return err
	}
	if err := validateGroup(s.Goal.Workload); err != nil {
		return err
	}
	if err := validateGPUs(s.Goal.Workload); err != nil {
		return err
	}
	// The rest is asked of both forms alike. The goal itself stays as it was written.
	effective := s.Goal.Effective()
	w := effective.Workload
	if !digestPattern.MatchString(w.Image) {
		return fmt.Errorf("workload image must be pinned by sha256 digest")
	}
	if w.Replicas < 1 {
		return fmt.Errorf("workload replicas must be positive")
	}
	// An agent workload may have no inbound network at all: it reaches the world
	// outbound through granted tools. A scheduled job usually serves nothing
	// either. Requiring a listening port would force both to expose a surface
	// they do not need.
	if (w.Runtime == nil && w.Schedule == nil && !w.Grouped()) || w.Port != 0 {
		if w.Port < 1 || w.Port > 65535 {
			return fmt.Errorf("workload port must be between 1 and 65535")
		}
	}
	if w.Resources.CPUMillis < 1 || w.Resources.MemoryMB < 1 {
		return fmt.Errorf("workload resources must be positive")
	}
	if w.Privileged {
		return fmt.Errorf("privileged workloads are outside the v1alpha1 safety policy")
	}
	if err := validateVolumes(w); err != nil {
		return err
	}
	if err := validateEngine(w); err != nil {
		return err
	}
	if err := validateRuntime(w); err != nil {
		return err
	}
	if err := validateSchedule(w); err != nil {
		return err
	}
	if err := validateNodeLoss(w); err != nil {
		return err
	}
	if err := validateReplace(w); err != nil {
		return err
	}
	if err := validateCanary(effective); err != nil {
		return err
	}
	if err := validateUpdate(effective); err != nil {
		return err
	}
	if err := validateJobRoute(effective); err != nil {
		return err
	}
	if err := validateSpread(effective, s.World); err != nil {
		return err
	}
	if err := validateQueues(effective, &s.World); err != nil {
		return err
	}
	if err := validateSecrets(w); err != nil {
		return err
	}
	if err := w.Health.validate(); err != nil {
		return err
	}
	if err := validateLaunch(w.LaunchSpec); err != nil {
		return err
	}
	if err := validateSecretEnv(w); err != nil {
		return err
	}
	if err := validateMountPaths(w); err != nil {
		return err
	}
	if err := validateNetworkPolicy(&s.Goal); err != nil {
		return err
	}
	if err := s.Goal.Kubernetes.validate(); err != nil {
		return err
	}
	if s.Goal.Route != nil {
		if w.Grouped() && w.Port == 0 {
			return fmt.Errorf("a route leads to the first port of the first container, which has none")
		}
		if strings.TrimSpace(s.Goal.Route.Host) == "" {
			return fmt.Errorf("route host is required")
		}
		if err := s.Goal.Route.validatePath(); err != nil {
			return err
		}
		if err := s.Goal.Route.validateAliases(); err != nil {
			return err
		}
		if err := s.Goal.Route.validateExpect(); err != nil {
			return err
		}
		if s.Goal.Route.MaxBodyKB < 0 || s.Goal.Route.MaxBodyKB > maxBodyKB {
			return fmt.Errorf("route max_body_kb must be between 1 and %d", maxBodyKB)
		}
		if s.Goal.Route.Port < 1 || s.Goal.Route.Port > 65535 {
			return fmt.Errorf("route port must be between 1 and 65535")
		}
		switch s.Goal.Route.Exposure {
		case "tailnet", "public":
		default:
			return fmt.Errorf("route exposure must be tailnet or public")
		}
		if node := s.Goal.Route.Node; node != "" && !namePattern.MatchString(node) {
			return fmt.Errorf("route node %q is not a valid node id", node)
		}
		if err := validateRouteRules(s.Goal.Route.Block, s.Goal.Route.Path); err != nil {
			return err
		}
		if hsts := s.Goal.Route.HSTS; hsts != nil {
			if err := hsts.validate(s.Goal.Route.Port); err != nil {
				return err
			}
		}
		if login := s.Goal.Route.Login; login != nil {
			if err := login.validate(s.Goal.Route.Port, s.Goal.Route.Path); err != nil {
				return err
			}
		}
	}
	return s.World.validate()
}

// NormalizeAndValidate checks a world that comes without a goal, which is what a
// server's inventory is before anything runs on it.
func (w *World) NormalizeAndValidate() error {
	w.normalize()
	return w.validate()
}

func (w *World) validate() error {
	if len(w.Nodes) == 0 {
		return fmt.Errorf("world must contain at least one node")
	}
	for id, node := range w.Nodes {
		if node == nil || node.ID != id || !namePattern.MatchString(id) {
			return fmt.Errorf("node map key %q must match a valid node id", id)
		}
		if node.Absent {
			// Stood in for from history, and without capacity so that nothing is
			// placed on it. Retiring a machine must not invalidate every goal.
			continue
		}
		if node.Capacity.CPUMillis < 1 || node.Capacity.MemoryMB < 1 {
			return fmt.Errorf("node %q capacity must be positive", id)
		}
		if err := validateNodeGPUs(*node); err != nil {
			return err
		}
	}
	// Approvals are checked for shape only. One belonging to another goal is
	// inert here, because hasApproval matches on goal id, and refusing it would
	// mean the first approval granted to any goal blocked admission of every
	// other goal validated against the same live world.
	for id, approval := range w.Approvals {
		if approval == nil || approval.ID != id || approval.GoalID == "" ||
			approval.Scope == "" || approval.IssuedBy == "" {
			return fmt.Errorf("approval %q is malformed", id)
		}
	}
	return nil
}

func (w *World) normalize() {
	if w.Nodes == nil {
		w.Nodes = make(map[string]*Node)
	}
	if w.Volumes == nil {
		w.Volumes = make(map[string]*Volume)
	}
	if w.Allocations == nil {
		w.Allocations = make(map[string]*Allocation)
	}
	if w.Routes == nil {
		w.Routes = make(map[string]*Route)
	}
	if w.Queues == nil {
		w.Queues = make(map[string]*Queue)
	}
	if w.Approvals == nil {
		w.Approvals = make(map[string]*Approval)
	}
	if w.KnownGood == nil {
		w.KnownGood = make(map[string]string)
	}
	if w.Backoff == nil {
		w.Backoff = make(map[string]*Backoff)
	}
	for _, node := range w.Nodes {
		// A null node entry is left for validation to refuse by name rather
		// than dereferenced here.
		if node == nil {
			continue
		}
		if node.Labels == nil {
			node.Labels = make(map[string]string)
		}
		if node.Images == nil {
			node.Images = make(map[string]bool)
		}
	}
}

// hasApproval reports whether a live operator grant covers this goal and scope.
//
// Expiry is checked against the world's own observation time rather than the
// wall clock, so authorization is evaluated deterministically against the same
// snapshot every other policy check reads.
//
// It has to be for this version of the goal. An approval is somebody's judgement of what
// they saw, and it must not carry over to whatever the goal says next.
func hasApproval(world World, goal Goal, scope string) bool {
	now := world.Now()
	for _, approval := range world.Approvals {
		if approval.covers(goal) && approval.Scope == scope && approval.Valid(now) {
			return true
		}
	}
	return false
}

// secretNamePattern keeps secret names to opaque handles. A name that looked
// like a path or carried arbitrary text would invite operators to smuggle
// material into a field that gets logged.
var secretNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)

// maxSecretVersionLength bounds a version string. A version is an identifier,
// and anything long enough to hold a key is not one.
const maxSecretVersionLength = 64

// validateSecrets enforces that only references, never material, reach a goal.
//
// The struct has no field for a value, so this guards the remaining risk: an
// operator encoding material into a name, a version, or a mount path, any of
// which are recorded in the durable log.
//
// A workload with containers names each secret once and says in its containers where that
// goes, which validateGroup has checked.
func validateSecrets(w WorkloadSpec) error {
	refs := w.Secrets
	seenNames := make(map[string]bool, len(refs))
	seenPaths := make(map[string]bool, len(refs))
	for _, ref := range refs {
		check := validateSecretRef
		if w.Grouped() {
			check = validateSecretName
		}
		if err := check(ref); err != nil {
			return err
		}
		if seenNames[ref.Name] {
			return fmt.Errorf("secret %q is referenced twice", ref.Name)
		}
		seenNames[ref.Name] = true
		if len(ref.Env) > 0 || w.Grouped() {
			continue
		}
		if !strings.HasPrefix(ref.MountPath, "/") {
			return fmt.Errorf("secret %q mount path must be absolute", ref.Name)
		}
		// A relative element could escape the mount directory and place secret
		// material somewhere the workload does not expect.
		if strings.Contains(ref.MountPath, "..") {
			return fmt.Errorf("secret %q mount path must not contain %q", ref.Name, "..")
		}
		if seenPaths[ref.MountPath] {
			return fmt.Errorf("two secrets share mount path %q", ref.MountPath)
		}
		seenPaths[ref.MountPath] = true
	}
	return nil
}

// validateSecretRef enforces what a reference says about the material, wherever that goes.
func validateSecretRef(ref SecretRef) error {
	if err := validateSecretFile(ref); err != nil {
		return err
	}
	return validateSecretName(ref)
}

// validateSecretName enforces what every reference has, whatever is taken from the secret.
func validateSecretName(ref SecretRef) error {
	if !secretNamePattern.MatchString(ref.Name) {
		return fmt.Errorf("secret name %q must be a short lowercase handle", ref.Name)
	}
	if ref.Version == "" || len(ref.Version) > maxSecretVersionLength && !IsSecretFile(ref.Version) {
		return fmt.Errorf("secret %q needs a version of at most %d characters",
			ref.Name, maxSecretVersionLength)
	}
	if strings.ContainsAny(ref.Version, "\n\r\t ") {
		return fmt.Errorf("secret %q version must not contain whitespace", ref.Name)
	}
	return nil
}

const (
	maxVolumeName = 63
	// maxReplicaNumber is the longest number that has to fit into the name of a volume.
	maxReplicaNumber = 9999
)

// validateVolumes enforces what a stateful workload may declare.
//
// A volume is single-writer by construction: more than one replica writing the
// same local volume is data corruption, not a scaling strategy. Refusing it here
// is far cheaper than detecting it later. Several replicas have one volume each.
func validateVolumes(w WorkloadSpec) error {
	if len(w.Volumes) == 0 {
		if w.Stateful {
			return fmt.Errorf("a stateful workload must declare its volumes")
		}
		return nil
	}
	several := w.Replicas != 1 || w.Placement != nil && w.Placement.EveryNode
	seenNames := make(map[string]bool, len(w.Volumes))
	seenPaths := make(map[string]bool, len(w.Volumes))
	for index, ref := range w.Volumes {
		if !namePattern.MatchString(ref.Name) {
			return fmt.Errorf("volume name %q must be lowercase DNS-style text", ref.Name)
		}
		if err := validateReaders(ref); err != nil {
			return err
		}
		if !w.Grouped() && !strings.HasPrefix(ref.MountPath, "/") {
			return fmt.Errorf("volume %q mount path must be absolute", ref.Name)
		}
		if strings.Contains(ref.MountPath, "..") {
			return fmt.Errorf("volume %q mount path must not contain %q", ref.Name, "..")
		}
		if seenNames[ref.Name] {
			return fmt.Errorf("volume %q is referenced twice", ref.Name)
		}
		for _, other := range w.Volumes[:index] {
			if sameVolume(other, ref) {
				return fmt.Errorf("volumes %q and %q would have a name in common for two replicas; rename one of them", other.Name, ref.Name)
			}
		}
		if !w.Grouped() && seenPaths[ref.MountPath] {
			return fmt.Errorf("two volumes share mount path %q", ref.MountPath)
		}
		switch {
		case ref.As != "":
			return fmt.Errorf("volume %q has as, which is for the control plane alone", ref.Name)
		case ref.Each && ref.Shared:
			return fmt.Errorf("volume %q belongs to another workload, so it is not one for each replica", ref.Name)
		case several && !ref.Each:
			return fmt.Errorf("several replicas cannot have volume %q together; set each, which gives every replica its own", ref.Name)
		case several && len(ref.Volume(maxReplicaNumber)) > maxVolumeName:
			return fmt.Errorf("volume name %q is too long for one with the number of a replica behind it", ref.Name)
		}
		if ref.Shared && !ref.ReadOnly {
			return fmt.Errorf("volume %q is shared, so it has to be read_only: only its owner writes it", ref.Name)
		}
		if ref.Shared && w.Schedule == nil && !w.Grouped() {
			return fmt.Errorf("volume %q is shared, which is only for a workload with a schedule or with containers", ref.Name)
		}
		seenNames[ref.Name] = true
		seenPaths[ref.MountPath] = true
	}
	return nil
}

// validateReaders checks who a workload lets read one of its volumes.
func validateReaders(ref VolumeRef) error {
	if len(ref.Readers) == 0 {
		return nil
	}
	if ref.Shared {
		return fmt.Errorf("volume %q belongs to another workload, which says who may read it", ref.Name)
	}
	if len(ref.Readers) > maxReaders {
		return fmt.Errorf("volume %q has more than %d readers", ref.Name, maxReaders)
	}
	seen := make(map[string]bool, len(ref.Readers))
	for _, reader := range ref.Readers {
		if !namePattern.MatchString(reader) || seen[reader] {
			return fmt.Errorf("volume %q reader %q must be the name of a workload, and named once", ref.Name, reader)
		}
		seen[reader] = true
	}
	return nil
}

// supportedEngines are the database engines the agents know how to back up
// consistently. An unknown engine would be backed up as a generic volume, which
// for a running database means an inconsistent copy.
var supportedEngines = map[string]bool{
	"postgres": true,
}

// validateEngine enforces what a database workload may declare.
//
// A database is single-writer by nature and keeps its data on a volume, so it
// inherits the stateful constraints and adds one: the engine must be one the
// agents can back up with the database's own tooling.
func validateEngine(w WorkloadSpec) error {
	if w.Engine == "" {
		return nil
	}
	if !supportedEngines[w.Engine] {
		return fmt.Errorf("database engine %q is not supported", w.Engine)
	}
	if len(w.Volumes) == 0 {
		return fmt.Errorf("a database workload must declare a volume for its data")
	}
	if w.Replicas != 1 {
		return fmt.Errorf("a database workload must have exactly one replica, not %d", w.Replicas)
	}
	return nil
}

// supportedRuntimes are the agent runtime contracts the node knows how to bound.
// An unknown runtime would be started as a generic container, which means its
// budget ceilings and tool envelope would go unenforced.
var supportedRuntimes = map[string]bool{
	"a4s.agent/v1": true,
}

// maxToolGrants bounds an agent's tool envelope. An agent granted an unbounded
// number of tools has an unbounded blast radius, and the point of the envelope
// is that a human can read it before approving.
const maxToolGrants = 32

// validateRuntime enforces what an agent workload may declare.
//
// The rules here exist because an agent's failure modes are not a container's.
// A container with a bad config crashes; an agent with no ceiling runs a loop
// that costs money until someone notices. Every field checked below is one an
// operator would otherwise discover was missing from an invoice.
func validateRuntime(w WorkloadSpec) error {
	if w.Runtime == nil {
		return nil
	}
	r := w.Runtime
	if !supportedRuntimes[r.Name] {
		return fmt.Errorf("agent runtime %q is not supported", r.Name)
	}
	// An agent is a workload kind, and a database is another. One container
	// cannot be both, and declaring both would leave the kernel with two
	// contradictory sets of rules for backing it up and probing it.
	if w.Engine != "" {
		return fmt.Errorf("a workload cannot be both a %s database and an agent", w.Engine)
	}
	if !namePattern.MatchString(r.Provider) {
		return fmt.Errorf("agent provider must be lowercase DNS-style text")
	}
	// A model alias that a provider can repoint is the same hazard as a floating
	// image tag: the workload changes under the operator without a goal change.
	if strings.TrimSpace(r.Model) == "" {
		return fmt.Errorf("agent model must be pinned")
	}
	if err := validateBudget(r.Budget); err != nil {
		return err
	}
	if err := validateToolGrants(r.Tools); err != nil {
		return err
	}
	if r.Queue != "" && !namePattern.MatchString(r.Queue) {
		return fmt.Errorf("agent queue name %q must be lowercase DNS-style text", r.Queue)
	}
	return nil
}

// validateBudget requires every ceiling to be present and positive.
//
// A zero ceiling is rejected rather than treated as unlimited. Unlimited is a
// decision an operator should have to write down somewhere other than by
// omission, and the common case of a forgotten field must not be the case that
// grants infinite spend.
func validateBudget(b Budget) error {
	if b.Tokens < 1 {
		return fmt.Errorf("agent budget must set a positive token ceiling")
	}
	if b.CostMillis < 1 {
		return fmt.Errorf("agent budget must set a positive cost ceiling")
	}
	if b.WallSeconds < 1 {
		return fmt.Errorf("agent budget must set a positive wall-clock ceiling")
	}
	if b.ToolCalls < 1 {
		return fmt.Errorf("agent budget must set a positive tool-call ceiling")
	}
	return nil
}

// toolNamePattern keeps tool names to opaque handles for the same reason secret
// names are constrained: the name reaches the durable log.
var toolNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)

// validateToolGrants enforces that an agent's blast radius is explicit.
func validateToolGrants(grants []ToolGrant) error {
	if len(grants) > maxToolGrants {
		return fmt.Errorf("agent declares %d tools, above the limit of %d", len(grants), maxToolGrants)
	}
	seen := make(map[string]bool, len(grants))
	for _, grant := range grants {
		if !toolNamePattern.MatchString(grant.Name) {
			return fmt.Errorf("tool name %q must be a short lowercase handle", grant.Name)
		}
		// An unscoped tool is granted whatever its credential allows, which makes
		// the declared envelope a description of nothing.
		if strings.TrimSpace(grant.Scope) == "" {
			return fmt.Errorf("tool %q must declare a scope", grant.Name)
		}
		if seen[grant.Name] {
			return fmt.Errorf("tool %q is granted twice", grant.Name)
		}
		seen[grant.Name] = true
	}
	return nil
}

// validateQueues enforces that a declared queue is coherent with its workload.
func validateQueues(goal Goal, world *World) error {
	for name, queue := range world.Queues {
		if queue == nil || queue.Name != name || !namePattern.MatchString(name) {
			return fmt.Errorf("queue map key %q must match a valid queue name", name)
		}
		if queue.Depth < 0 || queue.InFlight < 0 {
			return fmt.Errorf("queue %q cannot have negative depth or in-flight count", name)
		}
		// Scaling without a ceiling turns a queue spike into unbounded spend, so
		// a queue that no worker count can bound is refused outright.
		if queue.MaxWorkers < 1 {
			return fmt.Errorf("queue %q must cap workers at one or more", name)
		}
	}
	runtime := goal.Workload.Runtime
	if runtime == nil || runtime.Queue == "" {
		return nil
	}
	queue, ok := world.Queues[runtime.Queue]
	if !ok {
		return fmt.Errorf("agent workload references queue %q, which does not exist", runtime.Queue)
	}
	// A queue serving a different workload would let one workload's demand scale
	// another's replicas.
	if queue.Workload != goal.Workload.Name {
		return fmt.Errorf("queue %q serves workload %q, not %q",
			runtime.Queue, queue.Workload, goal.Workload.Name)
	}
	return nil
}

// validateSchedule checks a scheduled workload declares a usable schedule and
// does not also claim to be a kind that contradicts it.
func validateSchedule(w WorkloadSpec) error {
	if w.Schedule == nil {
		return nil
	}
	if w.Schedule.After == w.Name {
		return fmt.Errorf("job %q cannot follow itself", w.Name)
	}
	named := make([]string, 0, len(w.Env))
	for _, variable := range w.Env {
		named = append(named, variable.Name)
	}
	for _, container := range w.Containers {
		for _, variable := range container.Env {
			named = append(named, variable.Name)
		}
	}
	if slices.Contains(named, GenerationVariable) {
		return fmt.Errorf("env %q is set by a4s for every run", GenerationVariable)
	}
	if err := w.Schedule.Validate(); err != nil {
		return err
	}
	// A scheduled run exits when its work is done. A database is expected to keep
	// running and is backed up while it does, so the two sets of rules for
	// readiness and completion directly contradict each other.
	if w.Engine != "" {
		return fmt.Errorf("a %s database cannot be a scheduled workload", w.Engine)
	}
	// An agent workload drains before stopping and is retired on budget
	// exhaustion, which is a different lifecycle from running to completion.
	if w.Runtime != nil {
		return fmt.Errorf("an agent workload cannot be a scheduled workload")
	}
	// Each copy exits once per run, so more completions than replicas could never
	// be reached. Fewer would leave open which copies have to succeed.
	if w.Schedule.RequiredCompletions() != w.Replicas {
		return fmt.Errorf(
			"schedule requires %d completions but the workload runs %d replicas; "+
				"every copy of a job has to succeed once, so the two must be equal",
			w.Schedule.RequiredCompletions(), w.Replicas)
	}
	return nil
}

// validateJobRoute refuses a route to a workload that is not there most of the
// time.
func validateJobRoute(goal Goal) error {
	if goal.Workload.Schedule != nil && goal.Route != nil {
		return fmt.Errorf("a scheduled workload cannot have a route; it runs only when it is due")
	}
	return nil
}

// validateCanary checks a canary is usable and applies to a workload that can
// actually receive split traffic.
func validateCanary(goal Goal) error {
	if goal.Canary == nil {
		return nil
	}
	if err := goal.Canary.Validate(); err != nil {
		return err
	}
	// Splitting traffic requires a route to split. Without one there is nothing
	// for a weight to apply to, and the canary would silently do nothing.
	if goal.Route == nil {
		return fmt.Errorf("a canary requires a route to shift traffic across")
	}
	// One replica cannot serve two versions at once, so a canary on it would jump
	// straight from 0% to 100% and provide none of the protection it implies.
	if goal.Workload.Replicas < 2 {
		return fmt.Errorf("a canary needs at least two replicas, got %d", goal.Workload.Replicas)
	}
	// A run-to-completion job has no steady traffic to shift.
	if goal.Workload.Schedule != nil {
		return fmt.Errorf("a scheduled workload cannot use a canary")
	}
	return nil
}

// validateNetworkPolicy refuses a policy that cannot be compiled, at admission.
//
// The network agent compiles a goal's policy every round, and a compile error
// there can only be skipped: the workload would then run with no firewall at
// all while appearing to have declared one. Refusing the goal up front is the
// only place the error can surface to the operator who wrote it.
//
// A policy names the workload it governs, and it may only govern the goal's
// own workload. An omitted name means the goal's workload and is filled in, so
// what is stored says exactly what it applies to.
func validateNetworkPolicy(goal *Goal) error {
	policy := goal.Workload.Policy
	if policy == nil {
		return nil
	}
	if policy.Workload == "" {
		policy.Workload = goal.Workload.Name
	}
	if policy.Workload != goal.Workload.Name {
		return fmt.Errorf("network policy names workload %q, but the goal runs %q",
			policy.Workload, goal.Workload.Name)
	}
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("network policy: %w", err)
	}
	// What cannot be compiled later is refused now. The workload would start,
	// and stay without the rules it was declared with.
	for index, rule := range policy.Ingress {
		if rule.Port == 0 && goal.Workload.effective().Port == 0 {
			return fmt.Errorf("network policy: ingress rule %d names no port, and workload %q declares none",
				index, goal.Workload.Name)
		}
	}
	return nil
}
