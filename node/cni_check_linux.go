//go:build linux

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/version"
)

// checkExec runs the plugins, and leaves the hardware addresses of the host's own
// interfaces out of what a check compares.
//
// They are not the plugin's to promise. With the default MACAddressPolicy=persistent
// systemd-udevd gives every new interface another address a moment after it was made,
// before or after the plugin has read it. If after, the check calls a network broken
// that works, for as long as the allocation exists. What is inside the allocation's
// namespace is out of udev's reach, and is compared in full.
type checkExec struct{ invoke.Exec }

// defaultExec is what libcni uses when it is given nothing.
func defaultExec() invoke.Exec {
	return &invoke.DefaultExec{RawExec: &invoke.RawExec{Stderr: os.Stderr}, PluginDecoder: version.PluginDecoder{}}
}

func (e checkExec) ExecPlugin(ctx context.Context, plugin string, stdin []byte, environ []string) ([]byte, error) {
	if slices.Contains(environ, "CNI_COMMAND=CHECK") {
		var err error
		if stdin, err = withoutHostAddresses(stdin); err != nil {
			return nil, fmt.Errorf("read what to check: %w", err)
		}
	}
	return e.Exec.ExecPlugin(ctx, plugin, stdin, environ)
}

// withoutHostAddresses drops "mac" from every interface of the previous result that is
// in no namespace. Everything else is passed on as it was.
func withoutHostAddresses(stdin []byte) ([]byte, error) {
	var config, result map[string]json.RawMessage
	if err := json.Unmarshal(stdin, &config); err != nil {
		return nil, err
	}
	if len(config["prevResult"]) == 0 {
		return stdin, nil
	}
	if err := json.Unmarshal(config["prevResult"], &result); err != nil {
		return nil, err
	}
	if len(result["interfaces"]) == 0 {
		return stdin, nil
	}
	var interfaces []map[string]json.RawMessage
	if err := json.Unmarshal(result["interfaces"], &interfaces); err != nil {
		return nil, err
	}
	for _, held := range interfaces {
		if sandbox := string(held["sandbox"]); sandbox == "" || sandbox == `""` {
			delete(held, "mac")
		}
	}
	var err error
	if result["interfaces"], err = json.Marshal(interfaces); err != nil {
		return nil, err
	}
	if config["prevResult"], err = json.Marshal(result); err != nil {
		return nil, err
	}
	return json.Marshal(config)
}
