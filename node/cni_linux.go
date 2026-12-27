//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/containernetworking/cni/libcni"
	"github.com/containernetworking/cni/pkg/invoke"
	types100 "github.com/containernetworking/cni/pkg/types/100"
)

// CNIConfig describes how the node invokes CNI plugins.
type CNIConfig struct {
	// BinDir holds the plugin executables, conventionally /opt/cni/bin.
	BinDir string
	// ConfDir holds network configuration, conventionally /etc/cni/net.d.
	ConfDir string
	// NetworkName selects which configured network to attach to.
	NetworkName string
	// Subnet is the node-local allocation CIDR.
	Subnet string
	// NamespaceDir is where allocation network namespaces are bound.
	NamespaceDir string
	// CacheDir is where the result of each attach is kept. It must be on a
	// filesystem that a reboot empties, as NamespaceDir is, because a result
	// describes a namespace that a reboot destroys.
	CacheDir string
	// Timeout bounds the plugins of a single operation, so a hung plugin cannot
	// stall the control loop.
	Timeout time.Duration
}

const (
	defaultCNITimeout = 30 * time.Second
	cniInterface      = "eth0"
)

// cniBackend attaches allocations through standard CNI plugins.
//
// a4s does not implement networking, and it does not implement the calling
// convention either. libcni is the reference caller: it runs a chain of plugins
// in order, hands each the result of the one before, and keeps the final result
// for the check and the teardown, which the specification requires.
//
// The backend holds no state of its own. What is attached is answered by the
// namespace and that kept result, so a restarted node finds the attachments of
// containers that kept running without it.
type cniBackend struct {
	config     CNIConfig
	cni        *libcni.CNIConfig
	namespaces namespaceStore
	// mu serializes attach and detach: a half-made attachment must never be
	// read as a finished one.
	mu sync.Mutex
}

// namespaceStore makes and removes named network namespaces. It is an interface
// so everything around it is tested without privileges.
type namespaceStore interface {
	// Create makes an empty namespace with a working loopback, bound at path.
	Create(path string) error
	// Alive reports whether a namespace is bound at path.
	Alive(path string) bool
	// Remove releases the namespace. Removing one that is gone succeeds.
	Remove(path string) error
}

// OpenCNI prepares the node's network capability.
func OpenCNI(config CNIConfig) (*Network, error) {
	return openCNI(config, linuxNamespaces{}, nil)
}

func openCNI(config CNIConfig, namespaces namespaceStore, exec invoke.Exec) (*Network, error) {
	config = defaultCNIConfig(config)
	for name, path := range map[string]string{
		"bin": config.BinDir, "namespace": config.NamespaceDir, "cache": config.CacheDir,
	} {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("cni %s directory must be an absolute path", name)
		}
	}
	if err := os.MkdirAll(config.NamespaceDir, 0o750); err != nil {
		return nil, fmt.Errorf("create namespace directory: %w", err)
	}
	// Parsed here so a wrong subnet is refused when the node starts rather than
	// at the first attach.
	if _, err := NewBridgeIPAM(config.Subnet); err != nil {
		return nil, err
	}
	if exec == nil {
		exec = defaultExec()
	}
	return NewNetwork(&cniBackend{
		config: config, namespaces: namespaces,
		cni: libcni.NewCNIConfigWithCacheDir([]string{config.BinDir}, config.CacheDir, checkExec{exec}),
	}), nil
}

func defaultCNIConfig(config CNIConfig) CNIConfig {
	if config.BinDir == "" {
		config.BinDir = "/opt/cni/bin"
	}
	if config.ConfDir == "" {
		config.ConfDir = "/etc/cni/net.d"
	}
	if config.NetworkName == "" {
		config.NetworkName = "a4s0"
	}
	if config.Subnet == "" {
		config.Subnet = "10.42.0.0/24"
	}
	if config.NamespaceDir == "" {
		config.NamespaceDir = "/var/run/a4s/netns"
	}
	if config.CacheDir == "" {
		config.CacheDir = filepath.Join(filepath.Dir(config.NamespaceDir), "cni")
	}
	if config.Timeout <= 0 {
		config.Timeout = defaultCNITimeout
	}
	return config
}

func (b *cniBackend) Attach(ctx context.Context, request NetworkRequest) (NetworkAttachment, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, b.config.Timeout)
	defer cancel()

	list, err := b.network()
	if err != nil {
		return NetworkAttachment{}, err
	}
	conf := b.runtimeConf(request.Allocation)
	if existing, ok, err := b.current(list, conf); err != nil {
		return NetworkAttachment{}, err
	} else if ok {
		// A replayed attach returns the existing namespace rather than creating
		// a second one, which would strand the first.
		existing.AlreadyAttached = true
		return existing, nil
	}

	// Whatever an interrupted attach or the previous boot left is released
	// first. The plugin's record of addresses is on disk and outlives a reboot,
	// and it refuses to give one container a second address.
	if err := b.release(ctx, list, conf); err != nil {
		return NetworkAttachment{}, fmt.Errorf("clear an earlier attachment: %w", err)
	}
	if err := b.namespaces.Create(conf.NetNS); err != nil {
		return NetworkAttachment{}, err
	}
	if request.Address != "" {
		conf.Args = append(conf.Args, [2]string{"IP", request.Address})
	}
	attachment, err := b.add(ctx, list, conf)
	if err == nil && request.Address != "" && attachment.Address != request.Address {
		err = fmt.Errorf("the network gave address %s instead of %s", attachment.Address, request.Address)
	}
	if err != nil {
		// Leave nothing half made. The attach is retried, and it would find a
		// namespace without a way out.
		return NetworkAttachment{}, errors.Join(err, b.release(ctx, list, conf))
	}
	return attachment, nil
}

func (b *cniBackend) add(ctx context.Context, list *libcni.NetworkConfigList, conf *libcni.RuntimeConf) (NetworkAttachment, error) {
	result, err := b.cni.AddNetworkList(ctx, list, conf)
	if err != nil {
		return NetworkAttachment{}, fmt.Errorf("cni add: %w", err)
	}
	current, err := types100.NewResultFromResult(result)
	if err != nil {
		return NetworkAttachment{}, fmt.Errorf("read cni result: %w", err)
	}
	return attachmentFrom(current, conf.NetNS)
}

func (b *cniBackend) Detach(ctx context.Context, allocation string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, b.config.Timeout)
	defer cancel()

	list, err := b.network()
	if err != nil {
		return false, err
	}
	conf := b.runtimeConf(allocation)
	_, attached, err := b.current(list, conf)
	attached = attached || err != nil || b.namespaces.Alive(conf.NetNS)
	// Released even with no sign of an attachment, because an address taken
	// before a reboot shows none. Failing then is not an error: an allocation
	// that never had a network can be deleted on a node without plugins.
	if err := b.release(ctx, list, conf); err != nil && attached {
		return false, err
	}
	return attached, nil
}

func (b *cniBackend) Check(ctx context.Context, allocation string) (NetworkAttachment, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, b.config.Timeout)
	defer cancel()

	list, err := b.network()
	if err != nil {
		return NetworkAttachment{}, err
	}
	conf := b.runtimeConf(allocation)
	attachment, ok, err := b.current(list, conf)
	if err != nil {
		return NetworkAttachment{}, err
	}
	if !ok {
		return NetworkAttachment{}, fmt.Errorf("allocation %q has no network attachment", allocation)
	}
	if err := b.cni.CheckNetworkList(ctx, list, conf); err != nil {
		return NetworkAttachment{}, fmt.Errorf("network check for %q: %w", allocation, err)
	}
	attachment.AlreadyAttached = true
	return attachment, nil
}

func (b *cniBackend) Namespace(allocation string) string {
	if path := b.runtimeConf(allocation).NetNS; b.namespaces.Alive(path) {
		return path
	}
	return ""
}

func (b *cniBackend) Close() error { return nil }

// current returns the attachment an allocation has now. Both halves are needed:
// a result without its namespace is from before a reboot, and a namespace
// without a result was never finished.
func (b *cniBackend) current(list *libcni.NetworkConfigList, conf *libcni.RuntimeConf) (NetworkAttachment, bool, error) {
	if !b.namespaces.Alive(conf.NetNS) {
		return NetworkAttachment{}, false, nil
	}
	cached, err := b.cni.GetNetworkListCachedResult(list, conf)
	if err != nil {
		return NetworkAttachment{}, false, fmt.Errorf("read kept cni result: %w", err)
	}
	if cached == nil {
		return NetworkAttachment{}, false, nil
	}
	result, err := types100.NewResultFromResult(cached)
	if err != nil {
		return NetworkAttachment{}, false, fmt.Errorf("read kept cni result: %w", err)
	}
	attachment, err := attachmentFrom(result, conf.NetNS)
	return attachment, err == nil, err
}

// release runs the plugins' teardown and removes the namespace. The plugins are
// required to accept a teardown of something that is already gone.
func (b *cniBackend) release(ctx context.Context, list *libcni.NetworkConfigList, conf *libcni.RuntimeConf) error {
	target := *conf
	if !b.namespaces.Alive(conf.NetNS) {
		// No namespace to enter. The plugins still give back the address.
		target.NetNS = ""
	}
	if err := b.cni.DelNetworkList(ctx, list, &target); err != nil {
		return fmt.Errorf("cni del: %w", err)
	}
	return b.namespaces.Remove(conf.NetNS)
}

func (b *cniBackend) runtimeConf(allocation string) *libcni.RuntimeConf {
	return &libcni.RuntimeConf{
		ContainerID: allocation, IfName: cniInterface,
		NetNS: filepath.Join(b.config.NamespaceDir, allocation),
		// Plugins refuse an argument they do not know unless told otherwise.
		Args: [][2]string{{"IgnoreUnknown", "1"}},
	}
}

// network loads the configured network definition, falling back to a minimal
// bridge so a node works without hand-written CNI files.
func (b *cniBackend) network() (*libcni.NetworkConfigList, error) {
	base := filepath.Join(b.config.ConfDir, b.config.NetworkName)
	if raw, err := os.ReadFile(base + ".conflist"); err == nil {
		list, err := libcni.NetworkConfFromBytes(raw)
		if err != nil {
			return nil, fmt.Errorf("read network %q: %w", b.config.NetworkName, err)
		}
		return list, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read network %q: %w", b.config.NetworkName, err)
	}
	if raw, err := os.ReadFile(base + ".conf"); err == nil {
		single, err := libcni.NetworkPluginConfFromBytes(raw)
		if err != nil {
			return nil, fmt.Errorf("read network %q: %w", b.config.NetworkName, err)
		}
		//lint:ignore SA1019 a host may still have a network in the old form
		return libcni.ConfListFromConf(single)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read network %q: %w", b.config.NetworkName, err)
	}
	// The default keeps allocations on a node-local bridge with host-local IPAM
	// and outbound NAT, which is the minimum a workload needs to be reachable
	// from its own node's gateway.
	raw, err := json.Marshal(map[string]any{
		"cniVersion": "1.0.0",
		"name":       b.config.NetworkName,
		"plugins": []map[string]any{{
			"type":      "bridge",
			"bridge":    b.config.NetworkName,
			"isGateway": true,
			"ipMasq":    true,
			"ipam": map[string]any{
				"type":   "host-local",
				"subnet": b.config.Subnet,
				"routes": []map[string]string{{"dst": "0.0.0.0/0"}},
			},
		}},
	})
	if err != nil {
		return nil, err
	}
	return libcni.NetworkConfFromBytes(raw)
}

// attachmentFrom reads what the node needs out of a CNI result.
func attachmentFrom(result *types100.Result, namespace string) (NetworkAttachment, error) {
	attachment := NetworkAttachment{Namespace: namespace, Interface: cniInterface}
	for _, ip := range result.IPs {
		// Allocations are addressed by IPv4 throughout.
		if v4 := ip.Address.IP.To4(); v4 != nil {
			attachment.Address = v4.String()
			break
		}
	}
	if attachment.Address == "" {
		return NetworkAttachment{}, fmt.Errorf("the network assigned no IPv4 address")
	}
	for _, iface := range result.Interfaces {
		if iface.Sandbox != "" {
			attachment.Interface = iface.Name
			break
		}
	}
	return attachment, nil
}
