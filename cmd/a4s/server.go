package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/agentic-git/pkg/gitcmd"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	a4snode "github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
)

// runServer starts the control plane against a durable event log and reports
// the world it recovered. Recovery is the normal startup path, so the same code
// runs whether the log is empty or holds a full history.
func (c *cli) runServer(args []string) error {
	flags := c.flagSet("server")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	file := flags.String("file", "", "optional file with the node inventory and approvals, and a first goal if it has one")
	statusOnly := flags.Bool("status", false, "report recovered state and exit")
	listen := flags.String("listen", "", "address to accept enrolled node connections on")
	keyID := flags.String("key-id", "control-1", "identifier for this server signing key")
	signingKeyPath := flags.String("signing-key", "", "path to the base64 Ed25519 private signing key")
	nodeKeyDir := flags.String("node-keys", "", "directory of <node-id>.pub enrolled node keys")
	operatorKeyDir := flags.String("operator-keys", "", "directory of <key-id>.pub operator keys")
	readerKeyDir := flags.String("reader-keys", "",
		"directory of <key-id>.pub keys that may read the view of this control plane on --metrics and --api, and nothing else (empty allows only operators to)")
	requireEncryption := flags.Bool("require-encryption", true,
		"refuse nodes that do not negotiate an encrypted channel, which only ones of a very old version do not")
	requireAttestation := flags.Bool("require-attestation", false,
		"refuse evidence a node did not sign with its identity key")
	anchorPath := flags.String("anchor", "",
		"absolute path to the external chain-head anchor (empty disables it)")
	imageSignerDir := flags.String("image-signers", "",
		"directory of <key-id>.pub build signer keys for image provenance")
	requireSignedImages := flags.Bool("require-signed-images", true,
		"refuse any image without a valid provenance attestation; in a test environment only if it is given")
	maxCPU := flags.Int("cluster-cpu", 0,
		"cluster-wide cpu ceiling in millis; zero means no ceiling")
	maxMemory := flags.Int("cluster-memory", 0,
		"cluster-wide memory ceiling in MB; zero means no ceiling")
	maxAllocations := flags.Int("cluster-allocations", 0,
		"cluster-wide allocation ceiling; zero means no ceiling")
	maxTokens := flags.Int("cluster-tokens", 0,
		"cluster-wide agent token ceiling; zero means no ceiling")
	maxCost := flags.Int("cluster-cost-millis", 0,
		"cluster-wide agent cost ceiling in millis; zero means no ceiling")
	gitRemote := flags.String("git-remote", "",
		"repository to read goals from (empty disables the git source)")
	gitRef := flags.String("git-ref", "main", "branch or tag to track")
	gitPath := flags.String("git-path", "goals", "directory of goal documents in the repository")
	gitMirror := flags.String("git-mirror", "", "absolute path for the local bare mirror")
	gitInterval := flags.Duration("git-interval", source.DefaultPollInterval,
		"how often to poll the tracked ref")
	gitSSHKey := flags.String("git-ssh-key", "", "SSH identity for the repository")
	updateInterval := flags.Duration("update-interval", 10*time.Minute,
		"how often to ask the registry for each goal with an update (0 looks for none)")
	secretFiles := flags.String("secret-files", "",
		"directory for the encrypted secret files that goals name (default: secret-files next to the event log)")
	workloadPolicy := flags.String("workload-policy", "",
		"file that says which workloads may run as root, add capabilities, mount directories of the node, or have copies with data replaced (empty grants nothing)")
	apiListen := flags.String("api", "", "address to serve the operator API on (empty disables it)")
	metricsListen := flags.String("metrics", "",
		"loopback, private or tailnet address to serve /metrics on without a signature, for a scraper, and the view for reader keys (empty disables it)")
	environmentName := flags.String("environment", "",
		"what this control plane is for, which has to be said to serve: production refuses goals that leave their network policy, user or node open, unsigned images, and to end a goal because its file is gone; test does not")
	repairWorkers := flags.Int("repair-workers", 4, "how many goals are repaired, measured or due at a time")
	deployWorkers := flags.Int("deploy-workers", 2, "how many goals are brought to another version at a time")
	goalDeadline := flags.Duration("goal-deadline", 15*time.Minute,
		"how long one goal may be driven before it has to make room and start over")
	recoveryStatus := flags.String("recovery-status", "",
		"status file of a4s recovery, to report how old the backups of this controller are (empty reports nothing)")
	gitRelease := flags.String("git-release", "",
		"file in the repository that says which release of a4s this host should run, for a4s-update.service (empty leaves that to an operator)")
	updateStatus := flags.String("update-status", "",
		"status file of a4s update, to report whether this host runs the release it should (empty reports nothing)")
	releaseManifest := flags.String("release-manifest", "",
		"file to keep the accepted image of every goal in (empty keeps none)")
	logLevel := flags.String("log-level", "info", "log verbosity: debug, info, warn, or error")
	logFormat := flags.String("log-format", "text", "log format: text or json")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventLog == "" {
		return fmt.Errorf("event-log is required")
	}
	if *updateInterval < 0 {
		return fmt.Errorf("update-interval cannot be negative")
	}
	if *repairWorkers < 1 || *deployWorkers < 1 || *goalDeadline < time.Minute {
		return fmt.Errorf("repair-workers and deploy-workers must be at least 1, and goal-deadline at least a minute")
	}
	// Nobody gets either by not knowing about it. Production by default would hold up the
	// goals of a server that is only updated, and test by default would leave the rules
	// out where they were meant.
	environment, err := control.ParseEnvironment(*environmentName)
	if err != nil && !*statusOnly {
		return fmt.Errorf("--environment has to be given: %w", err)
	}
	signedSaid := false
	flags.Visit(func(given *flag.Flag) { signedSaid = signedSaid || given.Name == "require-signed-images" })
	if environment != control.Production && !signedSaid {
		*requireSignedImages = false
	}
	// Everything a serving run needs is checked before the event log is
	// opened. Discovering a missing flag after recovery, a listener, and an
	// API had already started meant failing halfway through bringing up a
	// control plane, which is the worst moment to find out.
	if !*statusOnly {
		if *listen == "" {
			return fmt.Errorf("listen is required to serve; use --status to inspect recovered state")
		}
		if *signingKeyPath == "" || *nodeKeyDir == "" {
			return fmt.Errorf("signing-key and node-keys are required to serve")
		}
		if *gitRemote != "" && *gitMirror == "" {
			return fmt.Errorf("git-mirror is required with git-remote")
		}
		if *metricsListen != "" {
			if err := metricsAddress(*metricsListen); err != nil {
				return err
			}
		}
	}
	logger, err := obs.New(obs.Config{
		Level: *logLevel, Format: obs.Format(*logFormat), Component: "server",
	})
	if err != nil {
		return err
	}

	base := control.World{}
	var goal *control.Goal
	if *file != "" {
		var err error
		if base, goal, err = loadInventory(*file); err != nil {
			return err
		}
	}

	// Operator keys are what let the server accept an approval or an API call.
	// Without them the control plane still reconciles, but no new authority can
	// enter it, which is the correct posture for a server nobody has told who
	// its operators are.
	operatorKeys := map[string]ed25519.PublicKey{}
	if *operatorKeyDir != "" {
		loaded, err := loadNodeKeys(*operatorKeyDir)
		if err != nil {
			return fmt.Errorf("load operator keys: %w", err)
		}
		operatorKeys = loaded
	}
	if *apiListen != "" && len(operatorKeys) == 0 {
		return fmt.Errorf("operator-keys is required to serve the API")
	}

	var readerKeys map[string]ed25519.PublicKey
	if *readerKeyDir != "" {
		if readerKeys, err = loadReaderKeys(*readerKeyDir, operatorKeys); err != nil {
			return fmt.Errorf("load reader keys: %w", err)
		}
	}

	imageSigners := map[string]ed25519.PublicKey{}
	if *imageSignerDir != "" {
		loaded, err := loadNodeKeys(*imageSignerDir)
		if err != nil {
			return fmt.Errorf("load image signer keys: %w", err)
		}
		imageSigners = loaded
	}
	// Requiring provenance with nobody trusted to attest would refuse every
	// image, so the contradiction is reported at startup rather than as an
	// unexplained denial on the first goal.
	if *requireSignedImages && len(imageSigners) == 0 && !*statusOnly {
		return fmt.Errorf("image-signers is required to require signed images, which production does unless --require-signed-images=false is given")
	}

	nodeKeys := map[string]ed25519.PublicKey{}
	if *nodeKeyDir != "" {
		loaded, err := loadNodeKeys(*nodeKeyDir)
		if err != nil {
			return fmt.Errorf("load node keys: %w", err)
		}
		nodeKeys = loaded
	}

	if !*statusOnly {
		if err := eventlog.CheckNotReplica(*eventLog); err != nil {
			return err
		}
	}
	workloads, err := loadWorkloadPolicy(*workloadPolicy)
	if err != nil {
		return err
	}

	instance, openErr := server.Open(server.Config{
		EventLog: *eventLog, Base: base, OperatorKeys: operatorKeys, NodeKeys: nodeKeys,
		Anchor: *anchorPath, ImageSigners: imageSigners,
		SecretFiles:         cmp.Or(*secretFiles, defaultSecretFiles(*eventLog)),
		RequireSignedImages: *requireSignedImages,
		Environment:         environment,
		ClusterCeiling: control.Resources{
			CPUMillis: *maxCPU, MemoryMB: *maxMemory,
		},
		MaxAllocations: *maxAllocations, Workloads: workloads,
		ClusterBudget: control.Budget{
			Tokens: *maxTokens, CostMillis: *maxCost,
		},
	}, control.RemediationAgent{}, control.RolloutAgent{},
		control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if openErr != nil {
		return openErr
	}
	defer instance.Close()

	// --status answers a question, so it must not record the file's goal.
	if goal != nil && !*statusOnly {
		applied, err := instance.SubmitFile(*goal)
		if err != nil {
			return err
		}
		if !applied {
			logger.Info("scenario goal is unchanged since it was last applied; history decides what is driven",
				slog.String("goal", goal.ID))
		}
	}
	status := instance.Status()
	if *statusOnly {
		// --status is an operator query, so its answer goes to stdout where it
		// can be read or piped, not into the log stream.
		fmt.Fprintf(c.stdout, "recovered revision %d from %d events: %d nodes, %d allocations, %d routes, %d goals\n",
			status.Revision, status.Events, status.Nodes, status.Allocations, status.Routes, status.Goals)
		if absent := absentNodes(instance.World(), base); len(absent) > 0 {
			fmt.Fprintf(c.stdout, "not in the inventory, but in history: %s\n", strings.Join(absent, ", "))
		}
		suspended := instance.SuspendedGoals()
		for _, id := range slices.Sorted(maps.Keys(suspended)) {
			fmt.Fprintf(c.stdout, "suspended goal %s: %s\n", id, suspended[id])
		}
		return nil
	}
	logger.Info("recovered world from event log",
		slog.Uint64("revision", status.Revision),
		slog.Uint64("events", status.Events),
		slog.Int("nodes", status.Nodes),
		slog.Int("allocations", status.Allocations),
		slog.Int("routes", status.Routes),
		slog.Int("goals", status.Goals))
	for _, id := range absentNodes(instance.World(), base) {
		logger.Warn("history mentions a node that is not in the inventory; nothing will be placed on it",
			slog.String("node", id))
	}
	for id, reason := range instance.SuspendedGoals() {
		logger.Warn("a recorded goal is no longer valid and is not being driven; its workloads are left as they are",
			slog.String("goal", id), slog.String("reason", reason))
	}
	signingKey, err := loadPrivateKey(*signingKeyPath)
	if err != nil {
		return err
	}

	registry := a4snode.NewRegistry()
	defer registry.CloseAll()
	listener, err := a4snode.Listen("tcp", *listen, registry, a4snode.ListenerConfig{
		NodeKeys: nodeKeys, ServerKeyID: *keyID, ServerKey: signingKey, Epoch: instance.Epoch(),
		RequireEncryption: *requireEncryption,
		OnSuperseded: func(superseded *a4snode.SupersededError) {
			// Whoever took over is in charge now. This one stays up to say so, and
			// does nothing any more.
			instance.StandDown(superseded)
			logger.Error("another controller has taken over; this one acts no more. If it is the one that should, stop it and run a4s takeover on its event log",
				slog.String("node", superseded.NodeID), slog.String("epoch", superseded.Epoch),
				slog.String("own_epoch", superseded.Own))
		},
		OnError: func(err error) {
			// A rejected enrollment is a security-relevant event, not noise:
			// it is what an unenrolled or misconfigured peer looks like.
			logger.Warn("enrollment rejected", slog.Any("error", err))
		},
		OnConnect: func(nodeID string) {
			logger.Info("node connected", slog.String("node", nodeID))
		},
		OnDisconnect: func(nodeID string, cause error) {
			logger.Warn("node disconnected",
				slog.String("node", nodeID), slog.Any("cause", cause))
		},
	})
	if err != nil {
		return err
	}
	defer listener.Close()

	signals, stopSignals := signalContext()
	defer stopSignals()
	// A component that stops unexpectedly ends the whole daemon with its
	// cause, rather than leaving a control plane that reconciles but accepts
	// no nodes, or serves no API, and looks healthy to its service manager.
	ctx, fail := context.WithCancelCause(signals)
	defer fail(nil)
	go func() {
		if err := listener.Serve(ctx); err != nil {
			fail(fmt.Errorf("node listener stopped: %w", err))
		}
	}()
	logger.Info("accepting enrolled nodes",
		slog.String("addr", listener.Addr().String()),
		slog.String("key_id", *keyID))

	metrics := obs.NewMetrics()
	recordController(metrics, environment, instance.Epoch())
	go watchController(ctx, logger, metrics, instance, *recoveryStatus, *updateStatus)
	apiConfig := server.APIConfig{
		Logger: logger, Metrics: metrics, Signer: &server.Signer{KeyID: *keyID, Key: signingKey}, Connected: registry.Nodes,
		Readers: readerKeys, Version: buildVersion(), Environment: environment,
	}
	var seen *sourceView
	if *gitRemote != "" {
		seen = newSourceView(*gitRemote, *gitRef)
		apiConfig.Source = seen.source
	}
	api := server.NewAPI(instance, apiConfig)
	if *metricsListen != "" {
		go serveMetrics(ctx, logger, api.MetricsHandler(), *metricsListen, 5*time.Second)
	}
	if *apiListen != "" {
		httpServer := &http.Server{
			Addr:    *apiListen,
			Handler: api.Handler(),
			// Timeouts bound how long one caller can hold a connection, so a
			// slow or stalled client cannot accumulate against the control
			// plane until it runs out of file descriptors.
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       2 * time.Minute,
		}
		// Bound before serving, so an address already in use fails startup
		// instead of being logged from a goroutine while the daemon carries on
		// with no operator API.
		apiListener, err := net.Listen("tcp", *apiListen)
		if err != nil {
			return fmt.Errorf("listen for the operator API: %w", err)
		}
		go func() {
			logger.Info("serving operator API", slog.String("addr", apiListener.Addr().String()))
			if err := httpServer.Serve(apiListener); err != nil &&
				!errors.Is(err, http.ErrServerClosed) {
				fail(fmt.Errorf("operator API stopped: %w", err))
			}
		}()
		defer func() {
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelShutdown()
			_ = httpServer.Shutdown(shutdownCtx)
		}()
	}

	// Goals may also arrive from a versioned repository. The adapter submits
	// through the same admission path as the operator API, so a repository is a
	// transport rather than a privileged channel.
	if *gitRemote != "" {
		mirror := *gitMirror
		git := &gitcmd.Runner{SSHKey: *gitSSHKey}
		if err := git.Available(); err != nil {
			return err
		}
		repository := source.NewRepository(
			git, gitcmd.NewSource(git, mirror, *gitRemote, *gitRef), *gitPath, gitSubmitter{instance})
		var wanted *wantedRelease
		if *gitRelease != "" {
			repository.Release = *gitRelease
			wanted = &wantedRelease{path: *gitRelease, file: defaultWantedRelease(*eventLog), logger: logger}
		}
		// Both are there from the start, so that a repository which is never read shows.
		metrics.SetGauge("a4s_git_read_timestamp_seconds", time.Now().Unix())
		metrics.SetGauge("a4s_git_rejected_files", 0)
		go watchGitSource(ctx, logger, repository, *gitInterval, metrics, wanted, seen)
	}

	executor := a4snode.NewRegistryExecutor(registry, *keyID, signingKey)
	// Evidence is the only input that advances the world, so the executor
	// verifies each node's signature over what it reports rather than trusting
	// the authenticated channel to stand behind the claim.
	executor.NodeKeys = nodeKeys
	executor.RequireAttestation = *requireAttestation
	executor.Files = instance.SecretFiles()
	executor.Epoch = instance.Epoch()

	// Readiness is measured on the node holding each allocation, on the same
	// terms. Without this the control plane observes readiness once, when an
	// allocation is created, and then lets it expire with nothing to refresh
	// it: goals stop being satisfied and routes lose their endpoints for want
	// of a measurement nobody was taking.
	observer := a4snode.NewRegistryObserver(registry, *keyID, signingKey)
	observer.NodeKeys = nodeKeys
	observer.RequireAttestation = *requireAttestation
	driver := newReconciler(reconcilerConfig{
		Repairs: *repairWorkers, Deployments: *deployWorkers, Deadline: *goalDeadline,
		Updates: *updateInterval, Releases: *releaseManifest,
	}, logger, instance, executor, observer, registry, metrics, base)
	if err := driver.loop(ctx); err != nil {
		return err
	}
	return shutdownCause(ctx)
}

// shutdownCause reports why a daemon's context ended: nil for an operator's
// interrupt or SIGTERM, or the failure of the component that ended it.
func shutdownCause(ctx context.Context) error {
	cause := context.Cause(ctx)
	if cause == nil || errors.Is(cause, context.Canceled) {
		return nil
	}
	return cause
}

// gitSubmitter attributes the goals a repository supplies to it, so history can
// tell them from what an operator submitted.
type gitSubmitter struct{ instance *server.Server }

func (g gitSubmitter) Submit(goal control.Goal) error {
	return g.instance.SubmitAs(server.SourceGit, goal)
}

func (g gitSubmitter) Keep(present []string) ([]string, error) {
	return g.instance.KeepFromGit(present)
}

func (g gitSubmitter) Held() []string { return g.instance.Held() }

func (g gitSubmitter) AppliedCommit() string { return g.instance.AppliedCommit() }

func (g gitSubmitter) AcceptsCommit(commit string) bool { return g.instance.AcceptsCommit(commit) }

func (g gitSubmitter) RecordCommit(commit string) error { return g.instance.RecordCommit(commit) }

func (g gitSubmitter) AddSecretFile(content []byte) (string, error) {
	return g.instance.AddSecretFile(content)
}

// splitList reads a comma-separated option.
func splitList(value string) []string {
	var entries []string
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

// defaultSecretFiles is where a server and its standby keep encrypted secret files.
func defaultSecretFiles(eventLog string) string {
	return filepath.Join(filepath.Dir(eventLog), "secret-files")
}

// watchGitSource tracks a repository, logging what each sync applied.
//
// A failed sync is logged and retried rather than fatal: an unreachable remote
// is a network problem, and a control plane that stopped tracking its repository
// over a blip would need manual intervention to resume.
func watchGitSource(ctx context.Context, logger *slog.Logger,
	repository *source.Repository, interval time.Duration, metrics *obs.Metrics, wanted *wantedRelease, seen *sourceView) {

	// A commit is read again while something of it is not done, and that is told once.
	var told string
	_ = repository.Watch(ctx, interval, func(result source.Result, err error) {
		wanted.take(&result)
		recordGitSync(metrics, time.Now(), result, err)
		seen.record(result, err, time.Now())
		now := fmt.Sprint(result.Commit, result.Leaving, result.Held, result.Rejected, err)
		news := now != told
		told = now
		if err != nil {
			if news || !result.Changed {
				logger.Warn("git source sync failed", slog.Any("error", err))
			}
			return
		}
		if !news {
			return
		}
		// Without a new commit there can still be news about the goals that were held.
		if result.Changed {
			logger.Info("applied goals from git",
				slog.String("commit", result.Commit),
				slog.String("message", result.Message),
				slog.Int("goals", len(result.Goals)))
		}
		if len(result.Leaving) > 0 {
			logger.Warn("files of goals are gone from git, so their routes and copies are taken away",
				slog.String("goals", strings.Join(result.Leaving, ", ")))
		}
		if len(result.Held) > 0 {
			logger.Warn("files of goals are gone from git, and what they asked for goes on until an operator approves their end with the scope remove-goal",
				slog.String("goals", strings.Join(result.Held, ", ")))
		}
		for file, reason := range result.Rejected {
			// A rejected file is the operator's problem to fix, so name it.
			logger.Warn("git source rejected a file",
				slog.String("file", file), slog.String("reason", reason))
		}
	})
}

// nodeSettlePeriod is how long a starting server waits for the nodes it already
// knows to come back. It is longer than a node's longest reconnect delay.
const nodeSettlePeriod = 45 * time.Second

// absentNodes lists nodes that recovery stood in for because the inventory the
// server was started with does not describe them.
func absentNodes(recovered, inventory control.World) []string {
	var absent []string
	for id := range recovered.Nodes {
		if inventory.Nodes[id] == nil {
			absent = append(absent, id)
		}
	}
	slices.Sort(absent)
	return absent
}

// settling reports whether a server that has just started should keep waiting
// for its nodes rather than judge the ones that are missing.
//
// While the server was down nobody was watching, so an outage recorded before it
// stopped has aged without being observed. Acting on that age at the first tick
// would replace the work of a node that was seconds from reconnecting.
func settling(sinceStart time.Duration, world control.World, connected []string) bool {
	if sinceStart >= nodeSettlePeriod {
		return false
	}
	present := make(map[string]bool, len(connected))
	for _, id := range connected {
		present[id] = true
	}
	occupied := make(map[string]bool)
	for _, allocation := range world.Allocations {
		occupied[allocation.Node] = true
	}
	for id, node := range world.Nodes {
		// A cordoned node that holds nothing is out of service already, so there
		// is nothing about it left to misjudge.
		if !present[id] && (!node.Cordoned || occupied[id]) {
			return true
		}
	}
	return false
}

// outcomeLog logs how each goal's reconciliation ended when that changes.
//
// Every goal is driven every few seconds, so logging each outcome buries the
// one line that says something went wrong under thousands that say nothing did.
// The metrics still count every run.
type outcomeLog struct {
	logger *slog.Logger
	last   map[string]string
}

func (o outcomeLog) report(goalID string, level slog.Level, message string, attrs ...slog.Attr) {
	outcome := message
	for _, attr := range attrs {
		outcome += " " + attr.String()
	}
	if o.last[goalID] == outcome {
		return
	}
	o.last[goalID] = outcome
	o.logger.LogAttrs(context.Background(), level, message,
		append([]slog.Attr{slog.String("goal", goalID)}, attrs...)...)
}
