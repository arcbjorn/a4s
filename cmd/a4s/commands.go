package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	a4snode "github.com/arcbjorn/a4s/node"
)

// command is one word after a4s. What it needs is told by its flags, so the usage here has
// only what somebody has to know before those.
type command struct {
	name, summary, usage string
	run                  func(*cli, []string) error
}

// group keeps commands together that are used by the same person at the same time.
type group struct {
	title    string
	commands []command
}

// groups are all commands, in the order in which somebody meets them.
func groups() []group {
	return []group{
		{"Apps", []command{
			{"new", "write a goal for an image", "a4s new NAME --image IMAGE[:TAG] [--port N] [--to WORKLOAD:PORT] [--internet] [-- ARGUMENT...] > NAME.json", (*cli).newGoal},
			{"submit", "hand a goal to the server", "a4s submit FILE [--wait]", (*cli).submit},
			{"status", "what runs, and what does not", "a4s status [GOAL]", (*cli).status},
			{"logs", "what an app on this host printed", "a4s logs GOAL [--lines N] [--follow]", (*cli).logs},
			{"diagnose", "why a goal is not met", "a4s diagnose GOAL\n  a4s diagnose --event-log PATH --goal ID", (*cli).diagnose},
			{"events", "what has happened", "a4s events [--goal ID] [--since 1h] [--limit N]", (*cli).remoteEvents},
			{"approve", "allow a dangerous step of one goal", "a4s approve --goal ID --scope SCOPE [--reason TEXT]\n  a4s approve --scopes", (*cli).approve},
			{"remove", "stop an app; its volumes stay", "a4s remove GOAL [--reason TEXT]", (*cli).remove},
			{"withdraw", "leave an app alone from now on; it goes on running", "a4s withdraw GOAL [--reason TEXT]", (*cli).withdraw},
			{"secret", "hand over a secret file that sops encrypted", "a4s secret FILE", (*cli).secret},
		}},
		{"Before a change", []command{
			{"check", "look at a directory of goals as a server would", "a4s check --goals DIR --inventory FILE [--against DIR]", (*cli).check},
			{"validate", "look at one goal or scenario", "a4s validate FILE", (*cli).validate},
			{"simulate", "run a scenario in memory, with the real kernel", "a4s simulate FILE", (*cli).simulate},
			{"plan", "what would be done next for a scenario", "a4s plan --file FILE [--event-log PATH]", (*cli).plan},
			{"convert", "make goals from Kubernetes manifests, and back", "a4s convert --to goals|kubernetes --file PATH|- [--out DIR]",
				func(c *cli, args []string) error { return c.companion("a4s-convert", args) }},
		}},
		{"Hosts", []command{
			{"gpus", "the graphics processors this host could hand out", "a4s gpus [--json]", (*cli).gpus},
			{"update", "bring this host to a release, or back", updateUsage, (*cli).update},
			{"cordon", "place nothing new on a node", "a4s cordon --node ID [--reason TEXT] [--undo]", (*cli).cordon},
			{"releases", "which images were made and signed", "a4s releases", (*cli).releases},
			{"accept-commit", "agree with a repository whose history was rewritten", "a4s accept-commit --commit ID --reason TEXT", (*cli).acceptCommit},
		}},
		{"Keys and signatures", []command{
			{"keygen", "make one key pair", "a4s keygen --out PATH", (*cli).keygen},
			{"keys", "the keys that nodes trust, and changing them", keysUsage, (*cli).keys},
			{"attest", "sign that an image is yours", "a4s attest --image IMAGE --builder NAME --key PATH --key-id ID", (*cli).attest},
			{"seal", "encrypt one secret for one node", "a4s seal --secret NAME --version V --node ID --node-key PATH --in PATH --out DIR", (*cli).seal},
		}},
		{"Backup and recovery", []command{
			{"recovery", "archives of the whole controller", recoveryUsage, (*cli).recovery},
			{"backup", "copy the event log while it is in use", "a4s backup --event-log PATH --out PATH\n  a4s backup --verify PATH", (*cli).backup},
			{"restore", "put such a copy back", "a4s restore --from PATH --event-log PATH", (*cli).restore},
			{"history", "read an event log without a server", "a4s history --event-log PATH [--goal ID] [--since 1h]", (*cli).history},
			{"explain", "why something in an event log is as it is", "a4s explain --event-log PATH --target ID", (*cli).explain},
			{"standby", "follow another server's history", "a4s standby --event-log PATH --anchor PATH --file FILE --public-key FILE", (*cli).standby},
			{"takeover", "let a standby or a restored server decide", "a4s takeover --event-log PATH --anchor PATH --reason TEXT", (*cli).takeover},
		}},
		{"Programs that keep running", []command{
			{"server", "the control plane", "a4s server --event-log PATH --environment production|test [flags]", (*cli).runServer},
			{"node", "what carries actions out on a host", "a4s node --node-id ID --server HOST:PORT [flags]", (*cli).runNode},
		}},
		{"About a4s", []command{
			{"version", "which build this is", "a4s version [--json | --short]", (*cli).showVersion},
			{"completion", "complete commands and flags in a shell", "a4s completion bash|zsh|fish", (*cli).completion},
			{"help", "this, or everything about one command", "a4s help [COMMAND]", (*cli).help},
		}},
	}
}

func find(name string) (command, bool) {
	for _, group := range groups() {
		if at := slices.IndexFunc(group.commands, func(each command) bool { return each.name == name }); at >= 0 {
			return group.commands[at], true
		}
	}
	return command{}, false
}

func (c *cli) run(args []string) error {
	if len(args) == 0 {
		overview(c.stderr)
		return errReported
	}
	switch args[0] {
	case "-h", "--help":
		return c.help(nil)
	case a4snode.StartWithSecrets:
		return a4snode.StartProcess(args[1:])
	case completeWord:
		return c.complete(args[1:])
	}
	found, known := find(args[0])
	if !known {
		return fmt.Errorf("unknown command %q%s; a4s help has all of them", args[0], similar(args[0]))
	}
	if words := second[found.name]; words != nil && (len(args) == 1 || args[1] == "-h" || args[1] == "--help") {
		fmt.Fprintf(c.stderr, "a4s %s: %s\n\nUsage:\n  %s\n", found.name, found.summary, found.usage)
		if len(args) == 1 {
			return errReported
		}
		return flag.ErrHelp
	}
	return found.run(c, args[1:])
}

func overview(out io.Writer) {
	fmt.Fprint(out, `a4s runs AI agents, models and other apps on your own servers. Whatever thinks may only propose, and a kernel decides.

Usage: a4s COMMAND [flags]
`)
	for _, group := range groups() {
		fmt.Fprintf(out, "\n%s\n", group.title)
		for _, each := range group.commands {
			fmt.Fprintf(out, "  %-14s %s\n", each.name, each.summary)
		}
	}
	fmt.Fprint(out, `
Commands that ask a server read its address and your key from $A4S_CONFIG,
~/.config/a4s/client.json or /etc/a4s/client.json, whichever is there first.
a4s help COMMAND has everything about one of them.
`)
}

func (c *cli) help(args []string) error {
	if len(args) == 0 {
		overview(c.stdout)
		return nil
	}
	found, known := find(args[0])
	if !known {
		return fmt.Errorf("unknown command %q%s", args[0], similar(args[0]))
	}
	if found.name == "help" || found.name == "completion" {
		fmt.Fprintf(c.stdout, "%s: %s\n\nUsage:\n  %s\n", found.name, found.summary, found.usage)
		return nil
	}
	// The flags of a command are known to nobody but itself.
	asked := &cli{stdin: c.stdin, stdout: c.stdout, stderr: c.stdout}
	err := asked.run(append(slices.Clone(args), "-h"))
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

// flagSet returns a flag set whose usage and parse errors go to this cli's
// stderr rather than the process's. The name is that of the command, and that of
// what comes after it if there is anything.
func (c *cli) flagSet(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(c.stderr)
	flags.Usage = func() {
		word, _, more := strings.Cut(name, " ")
		if found, known := find(word); known && !more {
			fmt.Fprintf(c.stderr, "a4s %s: %s\n\nUsage:\n  %s\n", name, found.summary, found.usage)
		} else {
			fmt.Fprintf(c.stderr, "a4s %s\n", name)
		}
		any := false
		flags.VisitAll(func(*flag.Flag) { any = true })
		if any {
			fmt.Fprintln(c.stderr, "\nFlags:")
			flags.PrintDefaults()
		}
	}
	return flags
}

// parse reads flags that may stand before and after the one thing that a command is about,
// which can be given by its place or by its flag.
func parse(flags *flag.FlagSet, args []string, subject string) error {
	var given []string
	for {
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() == 0 {
			break
		}
		// What follows "--" is no flag, and flag does not say that it was there.
		given, args = append(given, flags.Arg(0)), flags.Args()[1:]
	}
	named := make(map[string]bool)
	flags.Visit(func(each *flag.Flag) { named[each.Name] = true })
	switch {
	case len(given) == 0:
		return nil
	case len(given) > 1:
		return fmt.Errorf("%s takes one %s and got %q", flags.Name(), subject, given)
	case named[subject]:
		return fmt.Errorf("%s got a %s twice: %q and --%s", flags.Name(), subject, given[0], subject)
	}
	return flags.Set(subject, given[0])
}

// elsewhere are words that other programs have for what a4s does.
var elsewhere = map[string]string{
	"apply": "a4s submit", "deploy": "a4s submit", "run": "a4s submit", "create": "a4s new",
	"get": "a4s status", "ps": "a4s status", "list": "a4s status", "ls": "a4s status", "describe": "a4s status GOAL",
	"delete": "a4s remove", "rm": "a4s remove", "stop": "a4s remove", "drain": "a4s cordon", "upgrade": "a4s update",
}

// similar suggests a command for a word that is none.
func similar(word string) string {
	if known := elsewhere[word]; known != "" {
		return ", here it is " + known
	}
	best, distance := "", 3
	for _, group := range groups() {
		for _, each := range group.commands {
			if d := edits(word, each.name); d < distance {
				best, distance = each.name, d
			}
		}
	}
	if best == "" {
		return ""
	}
	return fmt.Sprintf(", did you mean %s", best)
}

// edits counts the letters that have to be changed, added or left out.
func edits(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		before := row[0]
		row[0]++
		for j := range len(b) {
			cost := before
			if a[i] != b[j] {
				cost = 1 + min(before, row[j], row[j+1])
			}
			before, row[j+1] = row[j+1], cost
		}
	}
	return row[len(b)]
}
