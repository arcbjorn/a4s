package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
	a4snode "github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/obs"
)

// errServerClosed reports a session the server ended normally, for example by
// shutting down.
var errServerClosed = errors.New("server closed the session")

func (c *cli) runNode(args []string) error {
	flags := c.flagSet("node")
	nodeID := flags.String("node-id", "", "identity of this node")
	keyID := flags.String("key-id", "", "trusted server signing key id")
	publicKeyPath := flags.String("public-key", "", "path to base64 Ed25519 public key")
	ledgerPath := flags.String("ledger", "/var/lib/a4s/node-ledger.jsonl", "durable idempotency ledger")
	desiredPath := flags.String("desired-state", "/var/lib/a4s/desired-state.jsonl", "durable desired allocation state")
	superviseInterval := flags.Duration("supervise-interval", 10*time.Second, "local reconciliation interval (0 disables)")
	containerdAddress := flags.String("containerd", "/run/containerd/containerd.sock", "containerd socket")
	containerdNamespace := flags.String("namespace", "a4s", "containerd namespace")
	snapshotter := flags.String("snapshotter", "", "containerd snapshotter override")
	logDir := flags.String("log-dir", "/var/log/a4s/allocations", "allocation log directory")
	logBytes := flags.Int64("log-max-bytes", a4snode.DefaultLogBytes, "size at which an allocation log is rotated (0 disables)")
	logKeep := flags.Int("log-keep", a4snode.DefaultLogKeep, "rotated logs kept for each allocation")
	fileRoot := flags.String("file-root", "/run/a4s/files", "directory for files bound into containers")
	scratchDir := flags.String("scratch-dir", "/var/lib/a4s/scratch",
		"directory for scratch that the containers of a copy share; it goes with the copy")
	nameservers := flags.String("nameservers", "", "comma-separated name servers for names outside a4s (empty uses the host's)")
	registryLogins := flags.String("registry-logins", "", "file naming the sealed login for each private registry")
	seccomp := flags.Bool("seccomp", true, "apply the runtime's default seccomp profile")
	apparmor := flags.String("apparmor", "", "AppArmor profile to confine containers with")
	runAsUser := flags.String("run-as", "", "run containers as uid[:gid] instead of the image default")
	readOnlyRoot := flags.Bool("read-only-root", false, "mount container root filesystems read-only")
	userNamespace := flags.Bool("user-namespace", false,
		"map container uids into an unprivileged host range")
	hostUIDBase := flags.Uint("host-uid-base", 100000, "first host uid of the mapped range")
	uidMapSize := flags.Uint("uid-map-size", 65536, "size of the mapped uid range")
	cniBinDir := flags.String("cni-bin", "/opt/cni/bin", "directory holding CNI plugin binaries")
	cniConfDir := flags.String("cni-conf", "/etc/cni/net.d", "directory holding CNI network configuration")
	cniNetwork := flags.String("cni-network", "a4s0", "CNI network name")
	allocationSubnet := flags.String("subnet", "10.42.0.0/24", "node-local allocation subnet")
	netnsDir := flags.String("netns-dir", "/var/run/a4s/netns", "allocation network namespace directory")
	cniCache := flags.String("cni-cache", "/var/run/a4s/cni", "kept CNI results; must not survive a reboot")
	volumeRoot := flags.String("volume-root", "/var/lib/a4s/volumes", "directory holding durable volumes")
	volumeState := flags.String("volume-state", "/var/lib/a4s/volume-state.jsonl", "durable volume ownership state")
	backupRoot := flags.String("backup-root", "", "off-host path for snapshot backups (empty disables backup)")
	secretDir := flags.String("secret-dir", "/var/lib/a4s/secrets", "directory of sealed secrets for this node")
	secretRoot := flags.String("secret-root", "/run/a4s/secrets", "tmpfs directory for decrypted material")
	sopsCommand := flags.String("sops", "sops", "sops program, which opens encrypted secret files")
	ageKey := flags.String("age-key", "/var/lib/a4s/age-key.txt", "age key that secret files are encrypted for; made if it is missing")
	gatewayAdmin := flags.String("gateway-admin", "", "Caddy admin API address (empty disables the gateway)")
	routeState := flags.String("route-state", "/var/lib/a4s/routes.json", "published routes kept across a restart")
	gatewayUpstreams := flags.String("gateway-upstreams", "", "directory for the addresses of copies, readable by Caddy 2.8 or later, so that replacing a copy does not reload it (empty keeps them in its configuration)")
	gatewayConfig := flags.String("gateway-config", "/var/lib/a4s/gateway.json", "path for the applied gateway config")
	trustedProxies := flags.String("gateway-trusted-proxies", "", "address ranges of a proxy in front of the gateway, separated by commas, whose word is taken for a visitor's address")
	clientHeader := flags.String("gateway-client-header", "X-Forwarded-For", "header in which that proxy names the visitor, such as CF-Connecting-IP")
	accessLog := flags.Bool("gateway-access-log", true, "have the gateway log every request, where it logs everything else")
	accessLogFile := flags.String("gateway-access-log-file", "", "file for that log, which the gateway writes and rotates (empty keeps it with everything else)")
	acmeEmail := flags.String("acme-email", "", "contact address for certificate issuance")
	tlsInternal := flags.Bool("tls-internal", false, "issue internal certificates instead of using ACME")
	serverAddress := flags.String("server", "", "server address to connect to (empty reads stdin)")
	identityKeyPath := flags.String("identity-key", "", "path to this node's base64 Ed25519 private key")
	keysetPath := flags.String("keyset", "", "controller keyset to trust (supersedes --public-key)")
	dnsListen := flags.String("dns", "", "address to answer a4s service names on (empty disables it)")
	dnsState := flags.String("dns-state", "/var/lib/a4s/service-zone.json", "service names kept across a restart")
	nftCommand := flags.String("nft", "nft", "nft binary for network policy (empty disables enforcement)")
	nftDryRun := flags.Bool("nft-dry-run", false, "accept network policy without enforcing it")
	hostPorts := flags.String("host-ports", "/etc/a4s/host-ports", "file with TCP ports of this host, one in each line, that --open-host-firewall lets containers reach at the address of the bridge, if their network policy allows it")
	openHostFirewall := flags.Bool("open-host-firewall", false, "let containers through a host firewall that denies by default: to each other, to their name servers, to services on other nodes, and to the internet")
	models := flags.String("models", modelsBesideNames, "address of the model gateway, which containers call language models through ("+modelsBesideNames+": the address of --dns with port 7470; empty disables it)")
	modelUsage := flags.String("model-usage", "/var/lib/a4s/model-usage.json", "what workloads used of language models, kept across a restart")
	policyHosts := flags.String("policy-hosts", "/var/lib/a4s/network-policy-hosts.json", "addresses of the hosts in network policy, kept across a restart")
	policyState := flags.String("policy-state", "/var/lib/a4s/network-policy.json", "network policy kept across a restart")
	serviceSubnet := flags.String("service-subnet", "10.43.0.0/24", "where services on other nodes get an address on this one (empty disables them)")
	serviceState := flags.String("service-state", "/var/lib/a4s/service-addresses.json", "those addresses, kept across a restart")
	initJournal := flags.String("init-journal", "/var/lib/a4s/init-journal.jsonl", "attempts at init steps, kept so that none is made twice")
	gpus := flags.String("gpus", "", "GPUs that containers of this node may get, by the `names` that `a4s gpus` lists, with commas between them; empty hands out none")
	containerCeiling := flags.String("container-ceiling", "", "file that says what this node lets containers have at most: root, capabilities, host paths (empty allows nothing)")
	controllerState := flags.String("controller-state", "/var/lib/a4s/controller.json", "remembers the latest controller this node has served, so that one that was replaced cannot come back")
	metricsListen := flags.String("metrics", "", "loopback, private or tailnet address to serve /metrics about the copies on this node, without a signature (empty disables it)")
	logLevel := flags.String("log-level", "info", "log verbosity: debug, info, warn, or error")
	logFormat := flags.String("log-format", "text", "log format: text or json")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *nodeID == "" {
		return fmt.Errorf("node-id is required")
	}
	if *metricsListen != "" {
		if err := metricsAddress(*metricsListen); err != nil {
			return err
		}
	}
	if *keysetPath == "" && (*keyID == "" || *publicKeyPath == "") {
		return fmt.Errorf("either keyset, or key-id and public-key, are required")
	}
	logger, err := obs.New(obs.Config{
		Level: *logLevel, Format: obs.Format(*logFormat), Component: "node",
	})
	if err != nil {
		return err
	}
	logger = logger.With(slog.String("node_id", *nodeID))
	// With a keyset the single public key is unused, so requiring it would make
	// the rotation-capable path harder to run than the one it replaces.
	var publicKey ed25519.PublicKey
	if *publicKeyPath != "" {
		loaded, err := loadPublicKey(*publicKeyPath)
		if err != nil {
			return err
		}
		publicKey = loaded
	}

	// The node runs as a supervised service, so SIGTERM must unwind the dispatch
	// loop and supervisor rather than killing the process mid-action. Workloads
	// keep running either way: stopping the node does not stop containerd.
	ctx, cancel := signalContext()
	defer cancel()

	// One identity key per node rather than several that can drift. It proves
	// identity at enrollment, signs the evidence this node reports, and opens
	// the secrets sealed to it, the registry logins among them.
	var identityKey ed25519.PrivateKey
	var broker a4snode.SecretBroker
	if *identityKeyPath != "" {
		identityKey, err = loadPrivateKey(*identityKeyPath)
		if err != nil {
			return err
		}
		files, err := a4snode.NewFileBroker(*secretDir, *nodeID, identityKey)
		if err != nil {
			return err
		}
		files.Sops = &a4snode.SopsFiles{
			Files: secretfile.Store{Dir: *secretDir}, Command: *sopsCommand, KeyFile: *ageKey,
		}
		made, err := a4snode.EnsureAgeKey(*ageKey)
		if err != nil {
			return err
		}
		if made {
			logger.Info("made an age key; its public key is in the file, for encrypting secrets for this node",
				slog.String("file", *ageKey))
		}
		broker = files
	} else if *registryLogins != "" {
		return fmt.Errorf("registry-logins needs identity-key, which opens the sealed logins")
	}
	names, err := nameserversFor(*nameservers, *dnsListen, a4snode.HostNameservers)
	if err != nil {
		return err
	}

	runtime, err := a4snode.OpenContainerd(ctx, a4snode.ContainerdConfig{
		Address:     *containerdAddress,
		Namespace:   *containerdNamespace,
		Snapshotter: *snapshotter,
		LogDir:      *logDir,
		Logins:      &a4snode.RegistryLogins{Path: *registryLogins, Broker: broker},
	})
	if err != nil {
		return err
	}
	defer runtime.Close()
	runtime.FileRoot, runtime.ScratchRoot, runtime.NodeID = *fileRoot, *scratchDir, *nodeID
	if runtime.Starter, err = a4snode.FindStarter(); err != nil {
		logger.Warn("containers cannot get secrets as environment variables", slog.Any("error", err))
	}
	runtime.Nameservers = names.containers
	modelsAt, err := modelsAddress(*models, names.own)
	if err != nil {
		return err
	}
	if broker == nil {
		// A key comes out of a secret.
		modelsAt = netip.AddrPort{}
	}
	runtime.ModelsURL = modelsURL(modelsAt, names.own != "")
	if len(names.upstream) == 0 {
		logger.Warn("containers cannot look up names outside a4s: the host has no name server for them")
	}

	// Confinement is host configuration, not workload configuration: an
	// authorized action cannot ask to be sandboxed less than this.
	runtime.Sandbox = a4snode.SandboxProfile{
		Seccomp:       *seccomp,
		AppArmor:      *apparmor,
		User:          *runAsUser,
		ReadOnlyRoot:  *readOnlyRoot,
		UserNamespace: *userNamespace,
		HostUIDBase:   uint32(*hostUIDBase),
		UIDMapSize:    uint32(*uidMapSize),
	}

	if runtime.Ceiling, err = loadCeiling(*containerCeiling); err != nil {
		return err
	}
	// Whoever could read these would be this node, and whoever could write them would be root.
	runtime.Ceiling = runtime.Ceiling.Protecting(*identityKeyPath, *ageKey, *registryLogins, *secretDir, *secretRoot,
		*containerdAddress, *containerCeiling, *keysetPath, *publicKeyPath, *desiredPath, *ledgerPath, *initJournal,
		*volumeRoot, *volumeState, *policyState, *fileRoot, *scratchDir, *netnsDir)

	// Each allocation gets its own namespace and address, so replicas of one
	// workload can share this node without contending for a host port.
	network, err := a4snode.OpenCNI(a4snode.CNIConfig{
		BinDir: *cniBinDir, ConfDir: *cniConfDir, NetworkName: *cniNetwork,
		Subnet: *allocationSubnet, NamespaceDir: *netnsDir, CacheDir: *cniCache,
	})
	if err != nil {
		return err
	}
	defer network.Close()
	runtime.Namespaces = func(allocation string) string {
		attachment, err := network.Attachment(ctx, allocation)
		if err != nil {
			return ""
		}
		return attachment.Namespace
	}
	runtime.NetworkFault = func(allocation string) error {
		_, err := network.Attachment(ctx, allocation)
		return err
	}

	ledger, err := a4snode.OpenFileLedger(*ledgerPath)
	if err != nil {
		return err
	}
	defer ledger.Close()
	desired, err := a4snode.OpenDesiredState(*desiredPath)
	if err != nil {
		return err
	}
	runtime.Record, runtime.Records = desired.Get, desired.List
	if runtime.GPUs, err = openGPUs(logger, *gpus); err != nil {
		return err
	}
	journal, err := a4snode.OpenStepJournal(*initJournal)
	if err != nil {
		return err
	}
	steps := &a4snode.InitSteps{Runtime: runtime, Desired: desired, Journal: journal, Now: time.Now}
	// Volume ownership is durable, so a restarted node still knows which
	// allocation holds each volume and refuses a second writer.
	volumes, err := a4snode.OpenVolumes(*volumeRoot, *volumeState)
	if err != nil {
		return err
	}
	defer volumes.Close()
	if *backupRoot != "" {
		// The store must live outside the volume root, or a host loss takes the
		// data and its backups together.
		store, err := a4snode.NewDirectoryBackupStore(*backupRoot, *volumeRoot)
		if err != nil {
			return err
		}
		volumes.WithBackupStore(store)
	}
	runtime.VolumeMountsFor = func(allocation string) []a4snode.VolumeMountSpec {
		return volumes.Mounts(allocation, volumeRefsFor(allocation, desired))
	}
	runtime.VolumePath = volumes.Path
	if *userNamespace {
		volumes.OwnerBase = int(*hostUIDBase)
	}

	var secrets *a4snode.Secrets
	if broker != nil {
		secrets, err = a4snode.NewSecrets(broker, *secretRoot)
		if err != nil {
			return err
		}
		defer secrets.Close()
		runtime.SecretMountsFor = func(allocation string) []a4snode.SecretMountSpec {
			return secretMountSpecs(secrets.Mounts(allocation))
		}
		runtime.DealSecrets = secrets.Deal
	}

	// The gateway is optional: only a node that fronts public traffic needs one.
	var router *a4snode.Router
	gatewaySockets := cmp.Or(*gatewayUpstreams, a4snode.DefaultGatewaySockets)
	if *gatewayAdmin != "" {
		proxies, err := addressRanges(*trustedProxies)
		if err != nil {
			return fmt.Errorf("--gateway-trusted-proxies: %w", err)
		}
		gateway, err := a4snode.NewCaddyGateway(a4snode.CaddyConfig{
			AdminAddress: *gatewayAdmin, ConfigPath: *gatewayConfig, UpstreamDir: *gatewayUpstreams,
			ACMEEmail: *acmeEmail, TLSInternal: *tlsInternal, TrustedProxies: proxies, ClientHeader: *clientHeader, AccessLog: *accessLog, AccessLogFile: *accessLogFile,
			NodeID: *nodeID, SocketDir: gatewaySockets, Secrets: broker,
		})
		if err != nil {
			return err
		}
		router = a4snode.NewRouter(gateway)
		router.StatePath = *routeState
		if err := router.Restore(); err != nil {
			// The server sends the current routes once it is connected.
			logger.Warn("starting without published routes", slog.Any("error", err))
		}
		// The server says which copies are ready. This is what it is checked
		// against: the ones this node runs, at the addresses it gave them.
		router.Endpoints = func(workload string) []control.Endpoint {
			var endpoints []control.Endpoint
			for _, entry := range desired.List() {
				if entry.Workload != workload || !entry.Running {
					continue
				}
				attachment, err := network.Attachment(ctx, entry.ID)
				if err != nil || attachment.Address == "" {
					continue
				}
				endpoints = append(endpoints, control.Endpoint{
					Allocation: entry.ID, Node: *nodeID,
					Address: attachment.Address, Port: entry.Probe.Port,
				})
			}
			return endpoints
		}
	}

	// A node without nft says so, and gets no workload that has a policy.
	nft, err := findNft(*nftCommand)
	if err != nil {
		logger.Warn("this node cannot enforce network policy", slog.Any("error", err))
	}
	allocations := func() []a4snode.FilteredAllocation {
		entries := desired.List()
		allocations := make([]a4snode.FilteredAllocation, 0, len(entries))
		for _, entry := range entries {
			allocations = append(allocations, a4snode.FilteredAllocation{
				ID: entry.ID, Workload: entry.Workload, Address: entry.Address, Port: entry.Probe.Port,
				Namespace: network.Namespace(entry.ID), Models: entry.Group != nil && entry.Group.Models != nil,
			})
		}
		return allocations
	}
	filter := a4snode.FirewallConfig{
		Command: nft, DryRun: *nftDryRun, Absent: nft == "",
		StatePath: *policyState, Resolvers: names.reachable(), OwnResolver: names.own, Allocations: allocations,
		Models: modelsAt, HostsPath: *policyHosts,
	}
	// The firewall opens the way to services on other nodes, and they ask it
	// about callers. Each needs the other, so one is told about it afterwards.
	var services *a4snode.Services
	filter.Services = func(workload string) []netip.AddrPort {
		if services == nil {
			return nil
		}
		return services.Addresses(workload)
	}
	firewall := a4snode.NewFirewall(filter)
	defer firewall.Close()
	if err := firewall.Restore(*nodeID); err != nil {
		logger.Error("starting without network policy, and starting no workload before the server is back",
			slog.Any("error", err))
	} else {
		logger.Info("network policy", slog.Int("workloads", firewall.Policed()),
			slog.String("nft", nft), slog.Bool("dry_run", *nftDryRun))
	}

	// The resolver is what makes a service name mean the same thing from this
	// node as from any other. A name in the a4s zone that it does not know fails
	// rather than escaping to public DNS. All others it passes on.
	var resolver *a4snode.Resolver
	if *dnsListen != "" {
		resolver = a4snode.NewResolver(*nodeID)
		resolver.StatePath, resolver.Logger = *dnsState, logger
		resolver.Upstreams = names.upstreams()
		if resolver.Clients, err = netip.ParsePrefix(*allocationSubnet); err != nil {
			return fmt.Errorf("subnet: %w", err)
		}
		// The host itself asks from the address that the name server has.
		here, _ := netip.ParseAddrPort(*dnsListen)
		resolver.Outside = func(client netip.Addr, name string) a4snode.Verdict {
			if client == here.Addr() {
				return a4snode.LookupAll
			}
			return firewall.Asks(client, name)
		}
		resolver.Learn, resolver.Models = firewall.Learn, modelsAt.Addr()
		if err := resolver.Restore(); err != nil {
			// The server sends the current names once it is connected.
			logger.Warn("starting without service names", slog.Any("error", err))
		}
		if *serviceSubnet != "" && identityKey != nil {
			if services, err = openServices(*serviceSubnet, *allocationSubnet, a4snode.ServicesConfig{
				NodeID: *nodeID, Identity: identityKey, StatePath: *serviceState,
				Allocations: allocations, Admits: firewall.Admits, Logger: logger,
			}); err != nil {
				return err
			}
			defer services.Close()
			resolver.Services = services.Address
			if err := services.Apply(resolver.Zone()); err != nil {
				logger.Warn("starting without services on other nodes", slog.Any("error", err))
			}
			go services.Maintain(ctx)
			if router != nil {
				if router.Forwarder, err = a4snode.NewForwarder(services, gatewaySockets); err != nil {
					return err
				}
				defer router.Forwarder.Close()
			}
		}
		go serveNames(ctx, logger, resolver, *dnsListen)
		defer resolver.Close()
	}

	hostFirewall := a4snode.HostFirewallConfig{
		Open: *openHostFirewall, Bridge: *cniNetwork, Nameservers: names.reachable(), Models: modelsAt, PortsPath: *hostPorts,
	}
	if hostFirewall.Subnet, err = netip.ParsePrefix(*allocationSubnet); err != nil {
		return fmt.Errorf("subnet: %w", err)
	}
	if services != nil {
		hostFirewall.Services, _ = netip.ParsePrefix(*serviceSubnet)
	}
	if err := keepHostFirewall(ctx, logger, hostFirewall); err != nil {
		return err
	}

	// A keyset lets this node trust several controller keys at once, which is
	// what makes rotation possible without restarting the fleet. The single
	// --public-key form remains supported for a one-key deployment.
	trustedKeys := map[string]ed25519.PublicKey{}
	if publicKey != nil {
		trustedKeys[*keyID] = publicKey
	}
	if *keysetPath != "" {
		set, err := readKeySet(*keysetPath)
		if err != nil {
			return err
		}
		trusted, err := set.TrustMap()
		if err != nil {
			return err
		}
		trustedKeys = trusted
		logger.Info("loaded controller keyset",
			slog.String("keyset", *keysetPath), slog.Int("trusted_keys", len(trusted)))
	}

	composite := &a4snode.CompositeRuntime{
		Containers: runtime,
		Networks:   network,
		Routes:     router,
		Secrets:    secrets,
		Volumes:    volumes,
		Resolver:   resolver,
		Services:   services,
		Firewall:   firewall,
		Init:       steps,
	}
	// A workload listens on its own address, so a probe has to ask the network
	// where that is. Without it no service with a port ever becomes ready.
	observer := a4snode.NewRuntimeObserver(runtime)
	observer.Network = network
	// What kept running while the node was away is filtered before anything else
	// happens. What fails here is tried again with every pass of the supervisor.
	if err := composite.SyncFirewall(ctx); err != nil {
		logger.Warn("network policy is not in force everywhere", slog.Any("error", err))
	}
	jobs := a4snode.NewJobs(runtime, desired)

	var meter *a4snode.ModelMeter
	if modelsAt.IsValid() {
		if meter, err = a4snode.OpenModelMeter(*modelUsage); err != nil {
			return err
		}
		config := a4snode.ModelGatewayConfig{Meter: meter, Key: secrets.Read, Caller: desired.At, Logger: logger}
		for _, subnet := range []string{*allocationSubnet, *serviceSubnet} {
			if network, err := netip.ParsePrefix(subnet); err == nil {
				config.Inside = append(config.Inside, network)
			}
		}
		if services != nil {
			config.Dial = services.Dial
		}
		gateway := a4snode.NewModelGateway(config)
		go serveModels(ctx, logger, gateway, meter, modelsAt.String())
		defer gateway.Close()
	}

	dispatcher := a4snode.Dispatcher{
		NodeID:  *nodeID,
		Keys:    trustedKeys,
		Runtime: composite,
		// Readiness is measured here because here is where the workload runs.
		// The observer routes each probe kind to the capability that owns it,
		// so a database is asked whether it accepts connections rather than
		// whether its port is open.
		Observer:    &a4snode.CompositeObserver{Runtime: observer, Routes: router, Jobs: jobs, Init: steps},
		Images:      &a4snode.RegistryImages{Logins: &a4snode.RegistryLogins{Path: *registryLogins, Broker: broker}},
		Ledger:      ledger,
		Desired:     desired,
		Jobs:        jobs,
		Files:       &secretfile.Store{Dir: *secretDir},
		Now:         time.Now,
		IdentityKey: identityKey,
	}

	// Supervision runs alongside the action stream so a crashed workload is
	// restarted even while the server is unreachable.
	supervisor := a4snode.NewSupervisor(runtime, desired)
	supervisor.NodeID = *nodeID
	supervisor.IdentityKey = identityKey
	supervisor.Jobs = jobs
	supervisor.Init = steps
	// A restart goes the way of a first start, so after a reboot the network and
	// the secrets come back before the process that needs them.
	supervisor.Resume = func(ctx context.Context, allocation string) (control.Evidence, error) {
		return composite.Resume(ctx, desired, allocation)
	}
	logs := a4snode.LogRotator{Dir: *logDir, MaxBytes: *logBytes, Keep: *logKeep}
	supervisorCtx, stopSupervisor := context.WithCancel(ctx)
	defer stopSupervisor()
	go superviseLoop(supervisorCtx, logger, composite, supervisor, logs, *superviseInterval)

	if *metricsListen != "" {
		metrics := obs.NewMetrics()
		metrics.SetGauges("a4s_node_build_info", "version", map[string]int64{buildVersion(): 1})
		usage := a4snode.NewUsageReader(runtime, desired)
		go recordUsage(ctx, logger, metrics, usage)
		if meter != nil {
			go recordModels(ctx, metrics, meter, desired)
		}
		handler := http.NewServeMux()
		handler.HandleFunc("GET /metrics", func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			_, _ = io.WriteString(writer, metrics.Text())
		})
		go serveMetrics(ctx, logger, handler, *metricsListen, 5*time.Second)
	}

	if router != nil {
		go reassertRoutes(supervisorCtx, logger, router)
		go obtainCertificates(supervisorCtx, logger, router)
	}

	if *serverAddress == "" {
		// Without a server address the node reads a local stream, which remains
		// useful for offline testing against a real containerd.
		return a4snode.Serve(ctx, &dispatcher, c.stdin, c.stdout)
	}
	if identityKey == nil {
		return fmt.Errorf("identity-key is required to connect to a server")
	}
	epochs, err := a4snode.OpenControllerEpochs(*controllerState)
	if err != nil {
		return err
	}
	logger.Info("connecting to server", slog.String("addr", *serverAddress))
	return a4snode.MaintainSession(ctx, a4snode.SessionConfig{
		Network: "tcp", Address: *serverAddress, NodeID: *nodeID,
		NodeKey: identityKey, Dispatcher: &dispatcher, Epochs: epochs, Build: buildVersion(),
		OnConnect: func(serverKeyID string) {
			logger.Info("enrolled with server", slog.String("server_key_id", serverKeyID))
		},
		OnDisconnect: func(err error, retryIn time.Duration) {
			// Local supervision continues in the meantime, so this is worth a
			// warning rather than an exit.
			if err == nil {
				err = errServerClosed
			}
			logger.Warn("not connected to server",
				slog.Any("error", err), slog.Duration("retry_in", retryIn))
		},
	})
}

// recordUsage keeps the numbers about the copies on this node up to date.
func recordUsage(ctx context.Context, logger *slog.Logger, metrics *obs.Metrics, usage *a4snode.UsageReader) {
	ticker := time.NewTicker(usageInterval)
	defer ticker.Stop()
	var reported string
	for {
		used, err := usage.Read(ctx)
		if err != nil && err.Error() != reported && ctx.Err() == nil {
			logger.Warn("cannot tell what every copy uses", slog.Any("error", err))
			reported = err.Error()
		}
		memory, limits := make(map[string]int64), make(map[string]int64)
		kills, restarts := make(map[string]int64), make(map[string]int64)
		for id, each := range used {
			restarts[id] = int64(each.Restarts)
			if !each.Measured {
				continue
			}
			memory[id], kills[id] = each.MemoryBytes, each.OOMKills
			if each.LimitBytes > 0 {
				limits[id] = each.LimitBytes
			}
		}
		metrics.SetGauges("a4s_allocation_memory_bytes", "allocation", memory)
		metrics.SetGauges("a4s_allocation_memory_limit_bytes", "allocation", limits)
		metrics.SetGauges("a4s_allocation_oom_kills", "allocation", kills)
		metrics.SetGauges("a4s_allocation_restarts", "allocation", restarts)
		metrics.SetGauge("a4s_node_reboot_required", rebootRequired(rebootRequiredFile))
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rebootRequiredFile is what Debian and Ubuntu leave when an update, of the kernel as a
// rule, takes effect only after a restart. It is gone with that restart.
const rebootRequiredFile = "/run/reboot-required"

// rebootRequired is 1 while the host waits for a restart. A container cannot see that, and a
// host that nobody restarts keeps running what its updates were meant to replace.
func rebootRequired(file string) int64 {
	if _, err := os.Stat(file); err != nil {
		return 0
	}
	return 1
}

// usageInterval is shorter than a scraper's as a rule.
const usageInterval = 15 * time.Second

// secretMountSpecs binds each mounted secret into the container.
//
// The destination is the path the goal declared, not the node's tmpfs
// location: a workload looks for its secret where its own configuration says,
// and binding it at the host path left that location empty.
func secretMountSpecs(mounts []a4snode.SecretMount) []a4snode.SecretMountSpec {
	specs := make([]a4snode.SecretMountSpec, 0, len(mounts))
	for _, mount := range mounts {
		specs = append(specs, a4snode.SecretMountSpec{
			Source: mount.Path, Destination: mount.MountPath,
		})
	}
	return specs
}

// volumeRefsFor reports the volumes an allocation was authorized to mount,
// taken from the node's record of server intent rather than invented locally.
func volumeRefsFor(allocation string, desired *a4snode.DesiredState) []control.VolumeRef {
	entry, ok := desired.Get(allocation)
	if !ok {
		return nil
	}
	return entry.Volumes
}

func openServices(subnet, allocations string, config a4snode.ServicesConfig) (*a4snode.Services, error) {
	var err error
	if config.Subnet, err = netip.ParsePrefix(subnet); err != nil {
		return nil, fmt.Errorf("service-subnet: %w", err)
	}
	if own, err := netip.ParsePrefix(allocations); err == nil && own.Overlaps(config.Subnet) {
		return nil, fmt.Errorf("service-subnet %s overlaps the subnet of the allocations, %s", config.Subnet, own)
	}
	return a4snode.NewServices(config)
}

// findNft returns the path of nft, or nothing and the reason.
func findNft(command string) (string, error) {
	if command == "" {
		return "", fmt.Errorf("--nft is empty")
	}
	return exec.LookPath(command)
}

// nameservers is who looks names up for whom.
type nameservers struct {
	// containers is what containers are given.
	containers []string
	// upstream is who knows the names outside a4s.
	upstream []string
	// own is the DNS server of this node, if containers can reach it.
	own string
}

// reachable are the servers a container has to get through to. Those of the host stay
// among them, because a container that was built before this node had a resolver of its
// own goes on asking them.
func (n nameservers) reachable() []string {
	servers := slices.Clone(n.containers)
	for _, server := range n.upstream {
		if address, err := netip.ParseAddr(server); err == nil && !address.IsLoopback() && !slices.Contains(servers, server) {
			servers = append(servers, server)
		}
	}
	return servers
}

func (n nameservers) upstreams() []netip.AddrPort {
	var servers []netip.AddrPort
	for _, server := range n.upstream {
		if address, err := netip.ParseAddr(server); err == nil {
			servers = append(servers, netip.AddrPortFrom(address, a4snode.DNSPort))
		}
	}
	return servers
}

// nameserversFor decides what containers use to look up names. That is this node's own
// resolver and nothing beside it, where it has an address a container can reach. It asks
// the others itself.
func nameserversFor(configured, dnsListen string, host func() []string) (nameservers, error) {
	var found nameservers
	own, err := netip.ParseAddrPort(dnsListen)
	serves := err == nil && own.Port() == a4snode.DNSPort && !own.Addr().IsUnspecified() && !own.Addr().IsLoopback()
	if configured == "" {
		found.upstream = host()
	} else {
		for _, entry := range strings.Split(configured, ",") {
			address, err := netip.ParseAddr(strings.TrimSpace(entry))
			if err != nil {
				return nameservers{}, fmt.Errorf("nameservers: %w", err)
			}
			if address.IsUnspecified() || address.IsLoopback() && !serves {
				return nameservers{}, fmt.Errorf("nameservers: %s means the container itself, not this host", address)
			}
			found.upstream = append(found.upstream, address.String())
		}
	}
	// A resolver that passes names on to itself never ends.
	found.upstream = slices.DeleteFunc(found.upstream, func(server string) bool {
		return serves && server == own.Addr().String()
	})
	found.containers = found.upstream
	if serves {
		found.own = own.Addr().String()
		found.containers = []string{found.own}
	}
	return found, nil
}

// serveNames keeps the resolver listening. Containers have no other one, so what keeps it
// from listening is said at once, and it is tried again soon.
func serveNames(ctx context.Context, logger *slog.Logger, resolver *a4snode.Resolver, address string) {
	logger.Info("serving service names", slog.String("addr", address))
	var reported string
	for {
		err := resolver.ListenAndServe(address)
		if err == nil {
			return
		}
		if message := err.Error(); message != reported {
			logger.Warn("not looking up names for containers, will keep trying", slog.Any("error", err))
			reported = message
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// keepHostFirewall puts the rules in the host's firewall before the first workload needs
// them, and again when something else has thrown them out. Without the option it takes away
// what an earlier start left there, and does not come back.
func keepHostFirewall(ctx context.Context, logger *slog.Logger, config a4snode.HostFirewallConfig) error {
	firewall, err := a4snode.NewHostFirewall(config)
	if err != nil {
		if !config.Open {
			return nil
		}
		return err
	}
	var reported string
	sync := func() {
		changed, err := firewall.Sync(ctx)
		message := ""
		switch {
		case err != nil:
			message = err.Error()
			// A host without iptables has nothing to take away.
			if config.Open && message != reported && ctx.Err() == nil {
				logger.Warn("the host's firewall may keep containers from each other and the internet",
					slog.Any("error", err))
			}
		case changed && config.Open:
			logger.Info("opened the host's firewall for containers", slog.String("subnet", config.Subnet.String()))
		case changed:
			logger.Info("took the rules for containers out of the host's firewall")
		}
		reported = message
	}
	sync()
	if !config.Open {
		return nil
	}
	go func() {
		ticker := time.NewTicker(hostFirewallInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sync()
			}
		}
	}()
	return nil
}

// hostFirewallInterval is how long containers may be cut off after something else has
// replaced the host's rules.
const hostFirewallInterval = 30 * time.Second

// reassertRoutes keeps the gateway serving this node's routes: at the start,
// and whenever something else took their place, which is what a restarted
// gateway looks like.
func reassertRoutes(ctx context.Context, logger *slog.Logger, router *a4snode.Router) {
	var reported string
	for {
		restored, err := router.Reassert(ctx)
		message := ""
		if err != nil {
			message = err.Error()
		}
		if message != "" && message != reported {
			logger.Warn("cannot tell whether the gateway serves the routes", slog.Any("error", err))
		}
		reported = message
		if restored && err == nil {
			logger.Info("gave the gateway its routes again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gatewayCheckInterval):
		}
	}
}

// gatewayCheckInterval bounds how long a restarted gateway serves nothing.
const gatewayCheckInterval = 10 * time.Second

// obtainCertificates makes the gateway ask again for certificates that it gave
// up on.
func obtainCertificates(ctx context.Context, logger *slog.Logger, router *a4snode.Router) {
	ticker := time.NewTicker(certificateCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		hosts, err := router.ObtainCertificates(ctx, time.Now())
		switch {
		case err != nil:
			logger.Warn("cannot make the gateway ask for certificates again",
				slog.Any("hosts", hosts), slog.Any("error", err))
		case len(hosts) > 0:
			logger.Warn("made the gateway ask for certificates again", slog.Any("hosts", hosts))
		}
	}
}

// certificateCheckInterval separates the looks at which certificates the
// gateway lacks. How often it is made to ask is up to the router.
const certificateCheckInterval = time.Minute

// superviseLoop reconciles observed local state toward the node's last
// server-authorized desired state, once at the start and then periodically.
// After a reboot nothing runs, so the first pass does not wait for a tick.
func superviseLoop(ctx context.Context, logger *slog.Logger, composite *a4snode.CompositeRuntime,
	supervisor *a4snode.Supervisor, logs a4snode.LogRotator, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := composite.SyncFirewall(ctx); err != nil {
			logger.Warn("network policy is not in force everywhere", slog.Any("error", err))
		}
		// A pass that failed for one allocation still reports what it did for
		// the others, so the observations are logged either way.
		observations, err := supervisor.Reconcile(ctx)
		if err != nil {
			logger.Warn("supervision failed", slog.Any("error", err))
		}
		for _, evidence := range observations {
			// Local supervision acts during a control-plane outage, so this is
			// often the only record that a workload was restarted.
			logger.Info("supervised allocation",
				slog.String("kind", string(evidence.Kind)),
				slog.String("target", evidence.Target),
				slog.Any("observed", evidence.Observed))
		}
		if err := logs.Rotate(); err != nil {
			logger.Warn("log rotation failed", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// addressRanges reads a list with commas between its parts. Empty is none.
func addressRanges(list string) ([]netip.Prefix, error) {
	var ranges []netip.Prefix
	for part := range strings.SplitSeq(list, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		one, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, one.Masked())
	}
	return ranges, nil
}
