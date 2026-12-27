package kube

import (
	"net"
	"net/netip"
	"slices"

	"github.com/arcbjorn/a4s/control"
)

// Apps that use the Kubernetes API themselves, as operators do.
//
// In Kubernetes every pod is given a token for the API, whether it asks or not. Here only a pod that
// names a service account of its own is, because only that has rights anyway. What it may do with it
// is for the API to say (RBAC), and what comes of that is judged by the kernel like every goal.

// AccountSecret is the name of the secret with what a container needs for the API. Its version is
// still to be filled in, like that of InlineSecret.
const AccountSecret = "a4s-service-account"

// AccountToken, AccountAuthority and AccountNamespace are its entries, and the names of the files.
const (
	AccountToken     = "token"
	AccountAuthority = "ca.crt"
	AccountNamespace = "namespace"
)

// accountPath is where every client for Kubernetes looks for them.
const accountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

// account remembers which service account a pod runs as, and whether it is given a token.
func (a *app) runsAs(i *importer, path, name string, mount *bool) {
	cluster := i.options.Cluster
	if cluster == nil || cluster.API == "" || cluster.Accounts == nil {
		if name != "" && name != "default" || mount != nil && *mount {
			a.on.change(path, "an app has no token and no access to the control plane")
		}
		return
	}
	if name == "" || name == "default" {
		if mount != nil && *mount {
			a.on.change(path, "only a pod with a service account of its own is given a token")
		}
		return
	}
	mounts, known := cluster.Accounts(a.namespace(), name)
	if !known {
		a.waiting = true
		a.on.refuse(path, "there is no ServiceAccount %s yet", name)
		return
	}
	a.account, a.mountsToken = name, mounts
	if mount != nil {
		a.mountsToken = *mount
	}
}

// access gives the containers of a pod what they need for the API.
func (i *importer) access(a *app) {
	if a.account == "" {
		return
	}
	w := a.workload()
	host, port, err := net.SplitHostPort(i.options.Cluster.API)
	if err != nil {
		return
	}
	give := func(container *control.WorkloadContainer) {
		for _, variable := range [][2]string{{"KUBERNETES_SERVICE_HOST", host}, {"KUBERNETES_SERVICE_PORT", port}, {"KUBERNETES_SERVICE_PORT_HTTPS", port}} {
			if !slices.ContainsFunc(container.Env, func(own control.ContainerEnv) bool { return own.Name == variable[0] }) {
				container.Env = append(container.Env, control.ContainerEnv{Name: variable[0], Value: variable[1]})
			}
		}
		if !a.mountsToken || slices.ContainsFunc(container.Mounts, func(own control.ContainerMount) bool { return own.Path == accountPath }) {
			return
		}
		a.usesToken = true
		mount := control.ContainerMount{Path: accountPath}
		for _, entry := range []string{AccountAuthority, AccountNamespace, AccountToken} {
			mount.Files = append(mount.Files, control.MountedFile{Name: entry, Secret: AccountSecret, Key: entry})
		}
		container.Mounts = append(container.Mounts, mount)
	}
	for index := range w.Containers {
		give(&w.Containers[index])
	}
	for index := range w.Init {
		give(&w.Init[index].WorkloadContainer)
	}
	if a.usesToken {
		w.Secrets = append(w.Secrets, control.SecretRef{Name: AccountSecret, Version: PendingVersion, Format: control.SecretMap})
	}
}

// apiOpen reports whether a rule for all addresses, but for some, lets an app connect to the API.
func (i *importer) apiOpen(ports []int, except []string) bool {
	if i.options.Cluster == nil {
		return false
	}
	at, err := netip.ParseAddrPort(i.options.Cluster.API)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(ports, func(port int) bool { return port == 0 || port == 443 || port == int(at.Port()) }) &&
		!slices.ContainsFunc(except, func(text string) bool {
			prefix, err := netip.ParsePrefix(text)
			return err != nil || prefix.Contains(at.Addr())
		})
}

// reachAPI lets an app with an account connect to the API, which is on the node and so is not part of
// what "everything" means in a policy. One whose policies name what it may reach gets there if they
// let it go anywhere on that port, as they would have to in Kubernetes.
func (i *importer) reachAPI(a *app, policy *control.NetworkPolicy, restricted bool) {
	if a.account == "" {
		return
	}
	at, err := netip.ParseAddrPort(i.options.Cluster.API)
	if err != nil {
		return
	}
	if restricted && !a.apiOpen {
		return
	}
	policy.Egress = append(policy.Egress, control.EgressRule{ToCIDR: at.Addr().String() + "/32", Port: int(at.Port())})
}
