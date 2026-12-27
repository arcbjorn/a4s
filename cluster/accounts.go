package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/arcbjorn/a4s/kube"
	"github.com/arcbjorn/a4s/node"
)

// Tokens for the Kubernetes API, for the apps that use it.
//
// A secret of a copy cannot change while it runs, so a new token means a new copy. That is why one
// is asked for that lasts long, and exchanged well before it ends.
const (
	tokenLife    = 365 * 24 * time.Hour
	tokenRenewed = 60 * 24 * time.Hour
	renewEvery   = 6 * time.Hour
)

// Accounts tells the converter about a service account.
func (w *Watcher) Accounts(namespace, name string) (mount, known bool) {
	held, there, err := w.accounts.GetStore().GetByKey(namespace + "/" + name)
	if err != nil || !there {
		return false, false
	}
	wants := held.(*corev1.ServiceAccount).AutomountServiceAccountToken
	return wants == nil || *wants, true
}

// token returns the version of the secret with a token for the account of an app.
func (c *Controller) token(a *app) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	accounts := c.Kube.CoreV1().ServiceAccounts(a.Object.Namespace)
	account, err := accounts.Get(ctx, a.Account, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: the ServiceAccount %s is not there yet", kube.ErrWaiting, a.Account)
	}
	if err != nil {
		return "", fmt.Errorf("the ServiceAccount %s: %w", a.Account, err)
	}
	// An account that was made again is another one, and the tokens of the old one are void.
	name, identity := a.Object.Namespace+"/"+kube.AccountSecret+"/"+a.Account, string(account.UID)+"\n"+c.Authority
	return c.Seal.Lasting(name, identity, c.Now(), c.Server.AddSecret, func() (map[string]string, time.Time, error) {
		life := int64(tokenLife / time.Second)
		made, err := accounts.CreateToken(ctx, a.Account, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &life}}, metav1.CreateOptions{})
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("a token for the ServiceAccount %s: %w", a.Account, err)
		}
		if made.Status.Token == "" {
			return nil, time.Time{}, fmt.Errorf("the API gave no token for the ServiceAccount %s", a.Account)
		}
		return map[string]string{kube.AccountToken: made.Status.Token, kube.AccountAuthority: c.Authority, kube.AccountNamespace: a.Object.Namespace},
			made.Status.ExpirationTimestamp.Add(-tokenRenewed), nil
	})
}

const (
	// forwardLimit is how many connections of containers to the API there can be at once.
	forwardLimit = 1000
	// forwardEach is how many of them one address may have, so that no container can shut out the others.
	forwardEach = 100
	// farewell is how long a container may keep a connection open that the API has closed.
	farewell = 10 * time.Second
)

// Forward passes connections of containers on to the API, which only listens for this host. They are
// encrypted from end to end, so there is nothing to see here and nothing to decide: whoever connects
// has to show the API a token. It listens until the context ends.
func Forward(ctx context.Context, listen, to string, log *slog.Logger) error {
	listener, err := node.ListenEarly(ctx, listen)
	if err != nil {
		return fmt.Errorf("let containers reach the API: %w", err)
	}
	defer context.AfterFunc(ctx, func() { _ = listener.Close() })()
	slots := make(chan struct{}, forwardLimit)
	var mu sync.Mutex
	open := make(map[netip.Addr]int)
	for {
		slots <- struct{}{}
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			<-slots
			time.Sleep(100 * time.Millisecond)
			continue
		}
		from := conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
		mu.Lock()
		allowed := open[from] < forwardEach
		if allowed {
			open[from]++
		}
		mu.Unlock()
		if !allowed {
			_ = conn.Close()
			<-slots
			continue
		}
		go func() {
			defer func() {
				mu.Lock()
				if open[from]--; open[from] == 0 {
					delete(open, from)
				}
				mu.Unlock()
				<-slots
			}()
			pass(ctx, conn.(*net.TCPConn), to, log)
		}()
	}
}

func pass(ctx context.Context, near *net.TCPConn, to string, log *slog.Logger) {
	defer near.Close()
	made, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", to)
	if err != nil {
		log.Warn("the API does not answer", slog.Any("error", err))
		return
	}
	far := made.(*net.TCPConn)
	defer far.Close()
	defer context.AfterFunc(ctx, func() { _, _ = near.Close(), far.Close() })()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(far, near)
		_ = far.CloseWrite()
	}()
	_, _ = io.Copy(near, far)
	_ = near.CloseWrite()
	_ = near.SetReadDeadline(time.Now().Add(farewell))
	<-done
}
