package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttest "k8s.io/client-go/testing"

	"github.com/arcbjorn/a4s/kube"
)

// A token is asked for once, and again only when it is about to end or belongs to another account.
func TestATokenIsKeptWhileItLasts(t *testing.T) {
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: "shop", UID: "1"}}
	client := fake.NewClientset(account)
	now, asked := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0
	client.PrependReactor("create", "serviceaccounts", func(action clienttest.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		asked++
		life := time.Duration(*action.(clienttest.CreateAction).GetObject().(*authenticationv1.TokenRequest).Spec.ExpirationSeconds) * time.Second
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: "word", ExpirationTimestamp: metav1.Time{Time: now.Add(life)}}}, nil
	})
	plane := newControlPlane(t)
	controller := newController(t, client, plane)
	controller.Now, controller.Authority = func() time.Time { return now }, "PEM"
	path := controller.Seal.Path
	a := &app{AppGoal: kube.AppGoal{Account: "operator", Object: &kube.Object{Kind: "Deployment", Namespace: "shop", Name: "operator"}}}
	version := func() string {
		t.Helper()
		made, err := controller.token(a)
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	first := version()
	// Also after this program was started again.
	controller.Seal = &Sealer{Command: controller.Seal.Command, Recipients: controller.Seal.Recipients, Path: path}
	now = now.Add(200 * 24 * time.Hour)
	if version() != first || asked != 1 {
		t.Fatalf("it asked %d times", asked)
	}
	now = now.Add(110 * 24 * time.Hour)
	version()
	if asked != 2 {
		t.Fatalf("it asked %d times although the token is about to end", asked)
	}
	account.UID = "2"
	if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("serviceaccounts"), account, "shop"); err != nil {
		t.Fatal(err)
	}
	if version(); asked != 3 {
		t.Fatal("the token of an account that is gone is used on")
	}
	a.Account = "missing"
	if _, err := controller.token(a); !errors.Is(err, kube.ErrWaiting) {
		t.Fatalf("it does not wait for the account: %v", err)
	}
}

func TestConnectionsArePassedOn(t *testing.T) {
	api, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	go func() {
		for {
			conn, err := api.Accept()
			if err != nil {
				return
			}
			go func() {
				said, _ := io.ReadAll(conn)
				_, _ = conn.Write(bytes.ToUpper(said))
				conn.Close()
			}()
		}
	}()
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := free.Addr().String()
	free.Close()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- Forward(ctx, at, api.Addr().String(), slog.New(slog.DiscardHandler)) }()
	var conn net.Conn
	for range 100 {
		if conn, err = net.Dial("tcp4", at); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("hello"))
	_ = conn.(*net.TCPConn).CloseWrite()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if answer, err := io.ReadAll(conn); err != nil || string(answer) != "HELLO" {
		t.Fatalf("%q, %v", answer, err)
	}
	stop()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if err := Forward(t.Context(), "192.0.2.1:1", "x", slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("an address of somebody else")
	}
}
