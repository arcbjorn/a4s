package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// Connections to names on the internet.
//
// A firewall knows addresses and a goal names a host, and only an answer about the name leads
// from one to the other. A container has this node's DNS server and no other one, so the
// answer passes here: the node opens the addresses in it, and then hands it on. A name that no
// rule mentions gets no answer, which also keeps a question from carrying data out.

const (
	// learnedAtLeast is how long an address stays open after a name last led there. Clients
	// keep an answer longer than its owner asks them to. learnedFor is what it gets, so that
	// not every lookup has to change the rules.
	learnedAtLeast = time.Hour
	learnedFor     = 2 * learnedAtLeast
	// hostSet is the set in the table of a container that has these addresses.
	hostSet = "hosts"
	// maxLearned bounds what one container can make the node keep.
	maxLearned = 1024
)

// learnedAddress is one that a name led to.
type learnedAddress struct {
	Name    string     `json:"name"`
	Address netip.Addr `json:"address"`
	Until   time.Time  `json:"until"`
}

// lookups is what a container may ask the DNS server of this node about the world.
type lookups struct {
	all   bool
	hosts []control.Opening
}

// Verdict is what the DNS server does with a question about a name that is not a4s's own.
type Verdict int

const (
	// LookupNothing denies that the name exists.
	LookupNothing Verdict = iota
	// LookupAddresses answers for addresses, and has nothing to say about anything else.
	LookupAddresses
	// LookupAll passes every question on.
	LookupAll
)

// Asks reports what a container may have looked up about a name of the world.
//
// A question for a name travels as far as the name server of whoever owns it, and can carry
// what the asker wants to get out. So a workload gets answers about the names in its policy.
// One that may connect to a range of addresses may ask for all, because nobody can tell which
// names lead there. An address that nobody knows gets none.
func (f *Firewall) Asks(client netip.Addr, name string) Verdict {
	held := f.admission.Load()
	if held == nil || f.config.DryRun || f.config.Absent {
		return LookupAll
	}
	outside := f.outside.Load()
	if held.damaged != nil || outside == nil {
		return LookupNothing
	}
	may := (*outside)[client.Unmap()]
	switch {
	case may.all:
		return LookupAll
	case slices.ContainsFunc(may.hosts, func(opening control.Opening) bool { return control.HostMatches(opening.Host, name) }):
		return LookupAddresses
	}
	return LookupNothing
}

// hostOpenings are the rules of a workload that name a host.
func hostOpenings(rules control.WorkloadRules) []control.Opening {
	var hosts []control.Opening
	for _, opening := range rules.Egress {
		if opening.Host != "" {
			hosts = append(hosts, opening)
		}
	}
	return hosts
}

// Learn opens the addresses that a name led to, for the container that asked. It returns once
// they are open, so that the container can connect as soon as it has the answer.
//
// What is open already costs next to nothing. For anything new the container waits its turn, so
// one that asks for name after name delays itself and not the others.
func (f *Firewall) Learn(ctx context.Context, client netip.Addr, name string, addresses []netip.Addr) error {
	outside := f.outside.Load()
	if outside == nil || len(addresses) == 0 || f.config.DryRun || f.config.Absent {
		return nil
	}
	client, name = client.Unmap(), strings.TrimSuffix(strings.ToLower(name), ".")
	if !slices.ContainsFunc((*outside)[client].hosts, func(opening control.Opening) bool { return control.HostMatches(opening.Host, name) }) {
		return nil
	}
	// Whoever owns a name can have it lead anywhere, also to a private network.
	addresses = slices.DeleteFunc(slices.Clone(addresses), func(address netip.Addr) bool { return !address.Is4() || !onInternet(address) })
	if f.opened(client, name, addresses) {
		return nil
	}
	turn := f.turnOf(client)
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return fmt.Errorf("open the way to %s: %w", name, ctx.Err())
	}
	if f.opened(client, name, addresses) {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("open the way to %s: %w", name, err)
	}
	allocations := f.config.Allocations()
	at := slices.IndexFunc(allocations, func(each FilteredAllocation) bool { return each.Address == client.String() })
	if at < 0 {
		return nil
	}
	allocation, now := allocations[at], time.Now()
	before := f.learned[allocation.ID]
	learned := slices.DeleteFunc(slices.Clone(before), func(each learnedAddress) bool {
		return !now.Before(each.Until) || each.Name == name && slices.Contains(addresses, each.Address)
	})
	for _, address := range addresses {
		learned = append(learned, learnedAddress{name, address, now.Add(learnedFor)})
	}
	learned = learned[max(0, len(learned)-maxLearned):]
	f.learned[allocation.ID] = learned
	rules, policed := f.policy.For(allocation.Workload)
	if policed && allocation.networked() && f.installed[allocation.ID] != "" {
		// Otherwise they come with the rules. The time that is left of a lookup is no measure
		// for a change that others rely on.
		if err := f.install(context.WithoutCancel(ctx), allocation.Namespace, renderLearned(rules, learned, now)); err != nil {
			f.learned[allocation.ID] = before
			return err
		}
	}
	f.learnedChanged = true
	f.publishOpen(allocations)
	return nil
}

// openAddress is one that a container can reach because of a name.
type openAddress struct {
	client  netip.Addr
	name    string
	address netip.Addr
}

// opened reports whether all of the addresses are open for long enough.
func (f *Firewall) opened(client netip.Addr, name string, addresses []netip.Addr) bool {
	open, limit := f.open.Load(), time.Now().Add(learnedAtLeast)
	for _, address := range addresses {
		if open == nil || (*open)[openAddress{client, name, address}].Before(limit) {
			return false
		}
	}
	return true
}

// publishOpen makes what is known readable without waiting for changes to the rules.
func (f *Firewall) publishOpen(allocations []FilteredAllocation) {
	open := make(map[openAddress]time.Time)
	for _, allocation := range allocations {
		client, err := netip.ParseAddr(allocation.Address)
		if err != nil || f.installed[allocation.ID] == "" {
			continue
		}
		for _, each := range f.learned[allocation.ID] {
			open[openAddress{client.Unmap(), each.Name, each.Address}] = each.Until
		}
	}
	f.open.Store(&open)
}

// turnOf returns what a container has to hold to open an address.
func (f *Firewall) turnOf(client netip.Addr) chan struct{} {
	turn, _ := f.turns.LoadOrStore(client, make(chan struct{}, 1))
	return turn.(chan struct{})
}

// renderLearned replaces what is in the set of a container by what is known now.
func renderLearned(rules control.WorkloadRules, learned []learnedAddress, now time.Time) string {
	script := fmt.Sprintf("flush set inet %s %s\n", firewallTable, hostSet)
	if elements := hostElements(rules, learned, now); elements != "" {
		script += fmt.Sprintf("add element inet %s %s { %s }\n", firewallTable, hostSet, elements)
	}
	return script
}

func hostElements(rules control.WorkloadRules, learned []learnedAddress, now time.Time) string {
	until := make(map[string]time.Time)
	for _, opening := range hostOpenings(rules) {
		for _, each := range learned {
			if element := fmt.Sprintf("%s . %d", each.Address, opening.Port); control.HostMatches(opening.Host, each.Name) && each.Until.After(until[element]) {
				until[element] = each.Until
			}
		}
	}
	var elements []string
	for _, element := range sortedKeys(until) {
		if left := int(until[element].Sub(now).Seconds()); left > 0 {
			elements = append(elements, fmt.Sprintf("%s timeout %ds", element, left))
		}
	}
	return strings.Join(elements, ", ")
}

// hostMark marks the connections to hosts that these rules allowed. An address leaves the set
// after a while and a connection may last longer. It goes on while the rules are the same, and
// ends when they change, like every other one.
func hostMark(hosts []control.Opening) uint32 {
	var names []string
	for _, opening := range hosts {
		names = append(names, fmt.Sprintf("%s:%d", opening.Host, opening.Port))
	}
	slices.Sort(names)
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(strings.Join(names, "\n")))
	return sum.Sum32() | 1
}

// keepLearned writes down what is open, now and then and when the node agent stops. A workload
// does not ask again because the node agent was restarted.
func (f *Firewall) keepLearned() error {
	if f.config.HostsPath == "" || !f.learnedChanged {
		return nil
	}
	raw, err := json.Marshal(f.learned)
	if err != nil {
		return fmt.Errorf("encode addresses of hosts: %w", err)
	}
	if err := writeAtomic(f.config.HostsPath, raw); err != nil {
		return fmt.Errorf("keep addresses of hosts: %w", err)
	}
	f.learnedChanged = false
	return nil
}

// restoreLearned goes on with it. Without the file, workloads have to ask again.
func (f *Firewall) restoreLearned() error {
	if f.config.HostsPath == "" {
		return nil
	}
	raw, err := os.ReadFile(f.config.HostsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read addresses of hosts: %w", err)
	}
	learned := make(map[string][]learnedAddress)
	if err := json.Unmarshal(raw, &learned); err != nil {
		return fmt.Errorf("decode addresses of hosts %s: %w", f.config.HostsPath, err)
	}
	f.learned = learned
	return nil
}

func sortedKeys[V any](values map[string]V) []string { return slices.Sorted(maps.Keys(values)) }

// addressesIn returns the IPv4 addresses in an answer, at whatever name of a chain they are. It
// has the client ask again before they are closed: no record is valid for longer than that.
func addressesIn(message []byte) []netip.Addr {
	if len(message) < 12 {
		return nil
	}
	questions, records := int(binary.BigEndian.Uint16(message[4:6])), int(binary.BigEndian.Uint16(message[6:8]))
	at := 12
	for range questions {
		if at = skipName(message, at); at < 0 || at+4 > len(message) {
			return nil
		}
		at += 4
	}
	var addresses []netip.Addr
	for range records {
		if at = skipName(message, at); at < 0 || at+10 > len(message) {
			break
		}
		kind, class := binary.BigEndian.Uint16(message[at:]), binary.BigEndian.Uint16(message[at+2:])
		if most := uint32(learnedAtLeast / time.Second); binary.BigEndian.Uint32(message[at+4:]) > most {
			binary.BigEndian.PutUint32(message[at+4:], most)
		}
		length := int(binary.BigEndian.Uint16(message[at+8:]))
		if at += 10; at+length > len(message) {
			break
		}
		if kind == 1 && class == 1 && length == 4 {
			addresses = append(addresses, netip.AddrFrom4([4]byte(message[at:at+4])))
		}
		at += length
	}
	return addresses
}

// skipName returns where a name in a message ends, or -1.
func skipName(message []byte, at int) int {
	for at < len(message) {
		switch length := int(message[at]); {
		case length == 0:
			return at + 1
		case length&0xC0 == 0xC0:
			// The rest of the name is somewhere else.
			return at + 2
		case length&0xC0 != 0:
			return -1
		default:
			at += 1 + length
		}
	}
	return -1
}
