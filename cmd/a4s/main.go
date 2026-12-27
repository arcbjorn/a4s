package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	a4snode "github.com/arcbjorn/a4s/node"
)

// cli is the process boundary every command reads and writes through.
//
// Commands take it rather than reaching for os.Stdout directly, so a test can
// drive the real command code with buffers and assert on exactly what an
// operator would see. Results go to stdout, where they can be piped; usage and
// diagnostics go to stderr, so they never contaminate a result.
type cli struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func main() {
	c := &cli{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}
	os.Exit(c.exitCode(c.run(os.Args[1:])))
}

// exitCode maps a command's outcome to a process status, reporting any error.
//
// A help request is a successful run: the flag package has already printed the
// command's usage, and exiting non-zero would make "a4s validate -h" look like
// a failure to every script and service manager that checks it.
func (c *cli) exitCode(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if !errors.Is(err, errReported) {
		fmt.Fprintln(c.stderr, "a4s:", err)
	}
	return 1
}

// flagSet returns a flag set whose usage and parse errors go to this cli's
// stderr rather than the process's.
func (c *cli) flagSet(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(c.stderr)
	return flags
}

func (c *cli) run(args []string) error {
	if len(args) == 0 {
		c.usage()
		return fmt.Errorf("command is required")
	}
	switch args[0] {
	case "validate":
		return c.validate(args[1:])
	case "simulate":
		return c.simulate(args[1:])
	case "node":
		return c.runNode(args[1:])
	case "server":
		return c.runServer(args[1:])
	case "keygen":
		return c.keygen(args[1:])
	case "keys":
		return c.keys(args[1:])
	case "seal":
		return c.seal(args[1:])
	case "secret":
		return c.secret(args[1:])
	case a4snode.StartWithSecrets:
		return a4snode.StartProcess(args[1:])
	case "attest":
		return c.attest(args[1:])
	case "explain":
		return c.explain(args[1:])
	case "plan":
		return c.plan(args[1:])
	case "diagnose":
		return c.diagnose(args[1:])
	case "approve":
		return c.approve(args[1:])
	case "history":
		return c.history(args[1:])
	case "backup":
		return c.backup(args[1:])
	case "restore":
		return c.restore(args[1:])
	case "recovery":
		return c.recovery(args[1:])
	case "takeover":
		return c.takeover(args[1:])
	case "convert":
		return c.companion("a4s-convert", args[1:])
	case "check":
		return c.check(args[1:])
	case "releases":
		return c.releases(args[1:])
	case "accept-commit":
		return c.acceptCommit(args[1:])
	case "submit":
		return c.submit(args[1:])
	case "withdraw":
		return c.withdraw(args[1:])
	case "remove":
		return c.remove(args[1:])
	case "status":
		return c.status(args[1:])
	case "events":
		return c.remoteEvents(args[1:])
	case "cordon":
		return c.cordon(args[1:])
	case "standby":
		return c.standby(args[1:])
	case "update":
		return c.update(args[1:])
	case "version":
		return c.showVersion(args[1:])
	case "help", "-h", "--help":
		c.usage()
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// signalContext cancels on interrupt or SIGTERM so a daemon shuts down cleanly
// rather than leaving node connections half-open or a dispatch half-applied.
// Both daemons use it, because both run under a service manager that stops them
// with SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func (c *cli) usage() {
	fmt.Fprintln(c.stderr, `a4s - control plane for containers, with agents that propose and a kernel that decides

Usage:
  a4s validate --file scenario.json
  a4s simulate --file scenario.json [--json] [--event-log /path] [--max-rounds N]
  a4s node --node-id ID --key-id ID --public-key /path [runtime flags]
           [--seccomp] [--apparmor PROFILE] [--run-as UID[:GID]]
           [--read-only-root] [--user-namespace]
           [--dns 10.42.0.1:53] [--service-subnet 10.43.0.0/24]
           [--service-state FILE] [--keyset /path/keyset.json]
           [--nft /usr/sbin/nft] [--nft-dry-run] [--policy-state FILE]
           [--gateway-admin 127.0.0.1:2019 --acme-email you@example.com]
           [--sops /usr/local/bin/sops] [--age-key FILE]
           [--controller-state FILE] [--metrics 100.64.0.7:7482]
           [--init-journal FILE] [--container-ceiling FILE]
  a4s server --event-log /path [--file scenario.json] [--status]
             [--listen host:port --signing-key /path --node-keys /dir]
             [--api host:port --operator-keys /dir] [--require-encryption]
             [--require-attestation] [--anchor /path/anchor.jsonl]
             [--git-remote URL --git-mirror /path [--git-ref main]
              [--git-path goals] [--git-interval 30s] [--git-ssh-key /path]]
             [--metrics 100.64.0.7:7481] [--secret-files /dir] [--log-level info] [--log-format text|json]
             --environment production|test [--workload-policy FILE]
             [--repair-workers 4] [--deploy-workers 2] [--goal-deadline 15m]
             [--recovery-status FILE] [--release-manifest FILE]
  a4s check --goals DIR --inventory FILE [--environment production]
            [--against DIR] [--workload-policy FILE] [--copies NAME,NAME]
            [--allow-disruptive] [--json]
  a4s convert --to goals --file PATH|- [--out DIR] [--secret NAME=VERSION]
            [--namespace NS] [--id NS/NAME=ID] [--skip KIND,KIND]
            [--scratch-size 64Mi] [--route-node NODE] [--onto GOALS]
            [--plain] [--strict] [--replace] [--json]
  a4s convert --to kubernetes --file PATH|- [--out DIR] [--namespace NS]
            [--without-route] [--ingress-class NAME] [--ingress-namespace NS]
            [--storage 10Gi] [--onto MANIFESTS] [--plain] [--strict]
            [--replace] [--json]
  a4s keygen --out /path
  a4s keys init --keyset /path/keyset.json --key-id control-1 --out /path/key
  a4s keys rotate --keyset /path/keyset.json --key-id control-2 --out /path/key2
  a4s keys retire --keyset /path/keyset.json --key-id control-1
  a4s keys list --keyset /path/keyset.json [--json]
  a4s seal --secret NAME --version V --node ID --node-key /path --in /path --out /dir
  a4s attest --image REF --builder NAME --key /path --key-id ID
             [--lifetime 720h] [--out /path]
  a4s plan --file scenario.json [--event-log /path] [--json]
  a4s explain --event-log /path --target ID [--json]
  a4s diagnose --event-log /path --goal ID [--file scenario.json] [--json]
             [--deterministic] [--model ID]
  a4s approve (--server http://host:8443 | --event-log /path)
              --goal ID --scope SCOPE --key /path --key-id ID [--operator NAME]
              [--reason TEXT] [--lifetime 1h] [--revoke]
              [--scope rollback --workload NAME [--from IMAGE] [--to IMAGE]]
              [--scope resolve-init-step --subject COPY/STEP/ATTEMPT --decision succeeded|retry]
  a4s approve --scopes
  a4s history --event-log /path [--goal ID] [--target ID] [--kind KIND]
              [--since 1h] [--until 10m] [--limit N] [--json]
  a4s backup --event-log /path --out /path/backup.log [--json]
  a4s backup --verify /path/backup.log [--json]
  a4s restore --from /path/backup.log --event-log /path [--json]
  a4s takeover --event-log /path --anchor /path --reason TEXT [--accept-loss]
  a4s recovery create [--config /etc/a4s/recovery.json] [--send] [--json]
  a4s recovery send [--config /etc/a4s/recovery.json]
  a4s recovery receive --dir /path [--keep 144] [--keep-days 30]
             [--max-file-mb 1024] [--max-total-mb 20480]
  a4s recovery fetch --host HOST --user USER --identity-file KEY
             --known-hosts FILE [--port 22] [--name NAME] [--out DIR]
  a4s recovery verify --from ARCHIVE --identity AGEKEY --public-key FILE [--binaries DIR] [--json]
  a4s recovery restore --from ARCHIVE --identity AGEKEY --public-key FILE
             [--root /] [--only PATH,PATH] [--binaries DIR] [--replace]
             [--reason TEXT] [--json]

Remote commands speak to a running server's operator API. Each request is
signed with the operator key, so authority originates with a person rather
than with possession of the network path:

  a4s submit --file scenario.json --server http://host:8443
             --key-id ID --operator-key /path [--operator NAME]
  a4s secret --file web.enc.yaml --server http://host:8443
             --key-id ID --operator-key /path [--operator NAME]
  a4s releases --server http://host:8443 --key-id ID --operator-key /path [--json]
  a4s accept-commit --commit ID --reason TEXT --server http://host:8443
               --key-id ID --operator-key /path
  a4s withdraw --goal ID --server http://host:8443 --key-id ID
               --operator-key /path [--reason TEXT]
  a4s remove --goal ID --server http://host:8443 --key-id ID
             --operator-key /path [--reason TEXT]
  a4s status --server http://host:8443 --key-id ID --operator-key /path [--goal ID] [--json]
  a4s events --server http://host:8443 --key-id ID --operator-key /path
             [--goal ID] [--target ID] [--kind KIND] [--since 1h]
             [--until 10m] [--limit N]
  a4s cordon --node ID --server http://host:8443 --key-id ID
             --operator-key /path [--reason TEXT] [--undo] [--json]
  a4s standby --event-log /path --anchor /path --file scenario.json
              --server http://host:8443 --key-id ID --operator-key /path
              --public-key FILE [--public-key-id control-1] | --keyset FILE
              [--interval 5s] [--once]

  a4s version [--json] [--short]`)
}
