package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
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
	requireEncryption := flags.Bool("require-encryption", false,
		"refuse nodes that do not negotiate an encrypted channel")
	requireAttestation := flags.Bool("require-attestation", false,
		"refuse evidence a node did not sign with its identity key")
	anchorPath := flags.String("anchor", "",
		"absolute path to the external chain-head anchor (empty disables it)")
	imageSignerDir := flags.String("image-signers", "",
		"directory of <key-id>.pub build signer keys for image provenance")
	requireSignedImages := flags.Bool("require-signed-images", false,
		"refuse any image without a valid provenance attestation")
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
		"file that says which workloads may run as root, add capabilities, or mount directories of the node (empty grants nothing)")
	apiListen := flags.String("api", "", "address to serve the operator API on (empty disables it)")
	metricsListen := flags.String("metrics", "",
		"loopback, private or tailnet address to serve /metrics on without a signature, for a scraper (empty disables it)")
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
	if *requireSignedImages && len(imageSigners) == 0 {
		return fmt.Errorf("image-signers is required to require signed images")
	}

	nodeKeys := map[string]ed25519.PublicKey{}
	if *nodeKeyDir != "" {
		loaded, err := loadNodeKeys(*nodeKeyDir)
		if err != nil {
			return fmt.Errorf("load node keys: %w", err)
		}
		nodeKeys = loaded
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
		NodeKeys: nodeKeys, ServerKeyID: *keyID,
		RequireEncryption: *requireEncryption,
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
	api := server.NewAPI(instance, server.APIConfig{Logger: logger, Metrics: metrics})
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
			gitcmd.NewSource(git, mirror, *gitRemote, *gitRef), *gitPath, gitSubmitter{instance})
		// Both are there from the start, so that a repository which is never read shows.
		metrics.SetGauge("a4s_git_read_timestamp_seconds", time.Now().Unix())
		metrics.SetGauge("a4s_git_rejected_files", 0)
		go watchGitSource(ctx, logger, repository, *gitInterval, metrics)
	}

	executor := a4snode.NewRegistryExecutor(registry, *keyID, signingKey)
	// Evidence is the only input that advances the world, so the executor
	// verifies each node's signature over what it reports rather than trusting
	// the authenticated channel to stand behind the claim.
	executor.NodeKeys = nodeKeys
	executor.RequireAttestation = *requireAttestation
	executor.Files = instance.SecretFiles()

	// Readiness is measured on the node holding each allocation, on the same
	// terms. Without this the control plane observes readiness once, when an
	// allocation is created, and then lets it expire with nothing to refresh
	// it: goals stop being satisfied and routes lose their endpoints for want
	// of a measurement nobody was taking.
	observer := a4snode.NewRegistryObserver(registry, *keyID, signingKey)
	observer.NodeKeys = nodeKeys
	observer.RequireAttestation = *requireAttestation
	if err := reconcileLoop(ctx, logger, instance, executor, observer, registry, metrics, base, *updateInterval); err != nil {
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

func (g gitSubmitter) AddSecretFile(content []byte) (string, error) {
	return g.instance.AddSecretFile(content)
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
	repository *source.Repository, interval time.Duration, metrics *obs.Metrics) {

	// A commit is read again while something of it is not done, and that is told once.
	var told string
	_ = repository.Watch(ctx, interval, func(result source.Result, err error) {
		recordGitSync(metrics, time.Now(), result, err)
		now := fmt.Sprint(result.Commit, result.Leaving, result.Rejected, err)
		if result.Changed && now == told {
			return
		}
		told = now
		if err != nil {
			logger.Warn("git source sync failed", slog.Any("error", err))
			return
		}
		if !result.Changed {
			return
		}
		logger.Info("applied goals from git",
			slog.String("commit", result.Commit),
			slog.String("message", result.Message),
			slog.Int("goals", len(result.Goals)))
		if len(result.Leaving) > 0 {
			logger.Warn("files of goals are gone from git, so their routes and copies are taken away",
				slog.String("goals", strings.Join(result.Leaving, ", ")))
		}
		for file, reason := range result.Rejected {
			// A rejected goal is the operator's problem to fix, so name the file.
			logger.Warn("git source rejected a goal",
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

// reconcileLoop drives accepted goals whenever nodes are connected. A goal that
// cannot converge is reported and retried rather than terminating the server,
// because the cause is usually a node that has not connected yet.
func reconcileLoop(ctx context.Context, logger *slog.Logger, instance *server.Server,
	executor *a4snode.RegistryExecutor, observer *a4snode.RegistryObserver,
	registry *a4snode.Registry, metrics *obs.Metrics, inventory control.World, updates time.Duration) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	started, settled := time.Now(), false
	// The prober is rebuilt per goal because its target set is the engine's,
	// and the engine is rebuilt per reconciliation. The observer underneath
	// keeps its node connections.
	prober := func() control.Prober {
		return control.NewMeasuredProber(observer, map[string]control.ProbeTarget{})
	}
	outcomes := outcomeLog{logger: logger, last: make(map[string]string)}
	lookups := outcomeLog{logger: logger, last: make(map[string]string)}
	changed := func(change *server.ImageChange, err error) {
		switch {
		case err != nil:
			logger.Warn("change the image of a goal", slog.Any("error", err))
		case change != nil && change.Kind == server.ImageUndone:
			logger.Warn(change.String(), slog.String("goal", change.GoalID))
		case change != nil:
			logger.Info(change.String(), slog.String("goal", change.GoalID))
		}
	}
	states := newGoalStates(metrics)
	// Nothing was checked yet. That is worth a call once it has gone on for a while.
	metrics.SetGauge("a4s_goals_checked_timestamp_seconds", started.Unix())
	for {
		select {
		case <-ctx.Done():
			logger.Info("shutting down")
			return nil
		case <-ticker.C:
			// A tick and a shutdown can be ready together. The sessions are
			// being closed by then, and recording that as every node having
			// stopped answering would date an outage that never happened.
			if ctx.Err() != nil {
				continue
			}
			connected := registry.Nodes()
			metrics.SetGauge("a4s_connected_nodes", int64(len(connected)))
			metrics.SetGauges("a4s_node_connected", "node", nodeStates(inventory, connected))
			if !settled && settling(time.Since(started), instance.World(), connected) {
				continue
			}
			// Reachability is recorded before reconciling, so this round's
			// placement decisions are made against what the control plane can
			// actually talk to rather than against last tick's belief.
			if err := instance.ObserveSessions(registry.Sessions()); err != nil {
				logger.Warn("record node reachability", slog.Any("error", err))
			}
			if len(connected) == 0 {
				continue
			}
			if !settled {
				settled = true
				if err := instance.Measure(prober); err != nil {
					logger.Warn("measure running workloads", slog.Any("error", err))
				}
			}
			goals := instance.Goals()
			states.begin(goals, instance.SuspendedGoals())
			ended := make(map[string]error, len(goals))
			for _, goal := range goals {
				metrics.Count("a4s_reconciliations_total")
				leaving := instance.Leaving(goal.ID)
				err := instance.Reconcile(goal.ID, executor, prober())
				ended[goal.ID] = err
				changed(instance.JudgeImage(goal.ID, err))
				states.record(goal.ID, err, instance.ImageStates()[goal.ID].Trying)
				if err != nil {
					// A goal held back by a safeguard is not a failure. Counting
					// it as one would make a working governor indistinguishable
					// from a broken cluster on every dashboard watching this.
					var pacing control.Pacing
					if errors.As(err, &pacing) {
						metrics.Count("a4s_reconciliations_paced_total")
						outcomes.report(goal.ID, slog.LevelInfo, "goal paced by a safeguard",
							slog.String("reason", pacing.Reason),
							slog.Time("until", pacing.Until))
						continue
					}
					var step *control.InitStepRunning
					if errors.As(err, &step) {
						metrics.Count("a4s_reconciliations_paced_total")
						outcomes.report(goal.ID, slog.LevelInfo, step.Error())
						continue
					}
					// Nor is one that an operator changed in the meantime.
					var changed *control.GoalChanged
					if errors.As(err, &changed) {
						outcomes.report(goal.ID, slog.LevelInfo, changed.Error())
						continue
					}
					metrics.Count("a4s_reconcile_failures_total")
					outcomes.report(goal.ID, slog.LevelWarn, "reconcile failed",
						slog.Any("error", err))
					continue
				}
				if leaving {
					outcomes.report(goal.ID, slog.LevelInfo, "goal removed, nothing of it is left but its volumes")
					continue
				}
				status := instance.Status()
				outcomes.report(goal.ID, slog.LevelInfo, "goal converged",
					slog.Uint64("revision", status.Revision),
					slog.Int("allocations", status.Allocations),
					slog.Int("routes", status.Routes))
			}
			if updates > 0 {
				id, change, err := instance.FollowImage(ended, observer, updates)
				if err != nil {
					lookups.report(id, slog.LevelWarn, "the image of a goal is not updated", slog.Any("error", err))
				} else if id != "" {
					lookups.report(id, slog.LevelInfo, "the registry of a goal with an update answers")
					changed(change, nil)
				}
				recordImages(metrics, instance.ImageStates())
			}
			recordJobs(metrics, goals, instance.View())
			// What the goals are reported as is as old as this.
			metrics.SetGauge("a4s_goals_checked_timestamp_seconds", time.Now().Unix())
		}
	}
}
