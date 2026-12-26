package cluster

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/arcbjorn/a4s/internal/fsutil"
)

// SameStore reports whether the API still has the store that the goals came from.
//
// An API that has lost its objects looks like one whose objects were all deleted. Nobody has
// asked for that, and ending every app would make it worse. So a store is known by what it
// gave its first namespace as an identity, and with another one no goal is taken away until
// somebody says that this is meant.
func SameStore(ctx context.Context, client kubernetes.Interface, plane ControlPlane, path string, accept bool) (bool, error) {
	system, err := client.CoreV1().Namespaces().Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("find out which store this is: %w", err)
	}
	now := string(system.UID)
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	known := strings.TrimSpace(string(raw))
	if known == now {
		return true, nil
	}
	if !accept {
		goals, err := plane.Goals()
		if err != nil {
			return false, err
		}
		for _, goal := range goals {
			if goal.Kubernetes != nil && goal.Kubernetes.Live {
				return false, nil
			}
		}
	}
	return true, fsutil.WriteFileAtomic(path, []byte(now+"\n"), 0o600)
}
