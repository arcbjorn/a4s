// Command a4s-kube puts a4s behind an original Kubernetes API, so that kubectl, Helm and what
// else talks to Kubernetes can be used with it. See docs/kubernetes-api.md.
//
// It is a program of its own, like a4s-convert, and for the same reason: nothing of Kubernetes
// is linked into a4s, which runs as root on every node.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/arcbjorn/a4s/cluster"
	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/operator"
	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/node"
)

// version is set when a release is built.
var version = "0.8.0-dev"

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "a4s-kube:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("a4s-kube", flag.ContinueOnError)
	kubeconfig := flags.String("kubeconfig", "", "how to reach the Kubernetes API, with the rights of a cluster admin")
	address := flags.String("server", "http://127.0.0.1:7480", "operator API of a4s")
	keyID := flags.String("key-id", "kube", "operator key id that a4s trusts")
	keyPath := flags.String("operator-key", "", "file with the operator private key")
	nodeID := flags.String("node", "", "node of a4s that everything runs on")
	network := flags.String("network", "172.30.42.0/24", "addresses of the containers on that node")
	state := flags.String("state", "/var/lib/a4s-kube", "directory for what was sealed and looked up")
	sops := flags.String("sops", "/opt/a4s/bin/sops", "the sops program, which encrypts secrets for the node")
	sealTo := flags.String("seal-to", "", "age public key of the node; several are separated by commas")
	logs := flags.String("logs", "/var/log/a4s/allocations", "directory with the output of the containers")
	pods := flags.String("api-for-containers", "", "address and port of this node, on the bridge of the containers, where apps with a service account reach the Kubernetes API; empty gives nobody access")
	listen := flags.String("listen", "127.0.0.1:10250", "where the Kubernetes API asks for logs")
	certificate := flags.String("tls-cert", "", "certificate to show there")
	key := flags.String("tls-key", "", "its private key")
	clientCA := flags.String("client-ca", "", "authority of the certificate that the Kubernetes API shows")
	requestCPU := flags.Int("default-cpu-request", 50, "millicores for a container that asks for none")
	requestMemory := flags.Int("default-memory-request", 128, "MiB for a container that asks for none")
	limitMemory := flags.Int("default-memory-limit", 512, "MiB for a container that names no limit, or twice what it asks for if that is more")
	logFormat := flags.String("log-format", "text", "text or json")
	newStore := flags.Bool("new-store", false, "take this for the Kubernetes API from now on, and end the goals of the one before")
	takeAway := flags.Bool("take-away", false, "end every goal that came from a Kubernetes API, and nothing else")
	showVersion := flags.Bool("version", false, "print the version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if *takeAway {
		signer, err := privateKey(*keyPath)
		if err != nil {
			return err
		}
		return cluster.TakeAway(cluster.Remote{Client: operator.New(*address, *keyID, *keyID, signer)}, os.Stdout)
	}
	for name, value := range map[string]string{
		"kubeconfig": *kubeconfig, "operator-key": *keyPath, "node": *nodeID, "tls-cert": *certificate, "tls-key": *key, "client-ca": *clientCA, "seal-to": *sealTo,
	} {
		if value == "" {
			return fmt.Errorf("--%s is required", name)
		}
	}
	host, portText, err := net.SplitHostPort(*listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	port, err := strconv.ParseInt(portText, 10, 32)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	var handler slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *logFormat == "json" {
		handler = slog.NewJSONHandler(os.Stderr, nil)
	}
	log := slog.New(handler)
	signer, err := privateKey(*keyPath)
	if err != nil {
		return err
	}
	config, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
	if err != nil {
		return fmt.Errorf("kubeconfig: %w", err)
	}
	config.UserAgent, config.QPS, config.Burst = "a4s-kube/"+version, 50, 100
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	watcher, err := cluster.NewWatcher(ctx, client)
	if err != nil {
		return err
	}
	images := &cluster.Images{Path: filepath.Join(*state, "images.json"), Lookup: (&node.RegistryImages{}).Inspect, Log: log, Told: watcher.Notice}
	plane := cluster.Remote{Client: operator.New(*address, *keyID, *keyID, signer)}
	same, err := cluster.SameStore(ctx, client, plane, filepath.Join(*state, "store"), *newStore)
	if err != nil {
		return err
	}
	controller := &cluster.Controller{
		Kube: client, Server: plane, Keep: !same,
		Options: kube.Cluster{
			Network: *network, Nodes: []string{*nodeID}, Image: images.Facts,
			Requests: control.Resources{CPUMillis: *requestCPU, MemoryMB: *requestMemory}, Limits: control.Resources{MemoryMB: *limitMemory},
			API: *pods, Accounts: watcher.Accounts,
		},
		Authority: string(config.CAData),
		Seal:      &cluster.Sealer{Command: *sops, Recipients: strings.Split(*sealTo, ","), Path: filepath.Join(*state, "sealed.json")},
		Names:     &cluster.Names{Path: filepath.Join(*state, "names.json"), Logs: *logs},
		Node:      *nodeID, NodeAddress: host, KubeletPort: int32(port), Log: log,
	}
	if *pods != "" {
		api, err := url.Parse(config.Host)
		if err != nil || api.Port() == "" || len(config.CAData) == 0 {
			return errors.New("the kubeconfig has to name the API with its port, and to hold its authority")
		}
		go func() {
			// Whatever the reason is, the apps that do not use the API go on without it.
			if err := cluster.Forward(ctx, *pods, api.Host, log); err != nil {
				log.Error("no app reaches the Kubernetes API", slog.Any("error", err))
			}
		}()
	}
	ended := make(chan error, 2)
	go func() {
		ended <- (&cluster.Logs{Dir: *logs, Controller: controller, Log: log}).Serve(ctx, *listen, *certificate, *key, *clientCA)
	}()
	go func() { ended <- controller.Run(ctx, watcher) }()
	log.Info("a4s is behind this Kubernetes API", slog.String("api", config.Host), slog.String("node", *nodeID), slog.String("version", version))
	err = <-ended
	stop()
	return errors.Join(err, <-ended)
}

func privateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("operator key: %w", err)
	}
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(string(raw)), "="))
	if err != nil || len(decoded) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%s is not a private key of a4s keygen", path)
	}
	return ed25519.PrivateKey(decoded), nil
}
