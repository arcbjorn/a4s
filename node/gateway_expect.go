package node

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// maxExpectedBody is how much of an answer is read to find something in it.
const maxExpectedBody = 256 << 10

// expected asks a route for everything its goal expects, and returns the first thing that
// is not so. What it says is the same as long as the fault is, because every change of it
// is recorded.
func expected(ctx context.Context, client *http.Client, base string, route control.RouteSnapshot, login *account) string {
	for _, check := range route.Expect {
		asked := cmp.Or(check.Path, route.Path, "/")
		with := login
		if route.Login.Open(asked) {
			with = nil
		}
		if problem := expect(ctx, client, base+asked, route.Host, with, check); problem != "" {
			return asked + " " + problem
		}
	}
	return ""
}

func expect(ctx context.Context, client *http.Client, url, realm string, login *account, check control.RouteCheck) string {
	limit := time.Duration(cmp.Or(check.WithinMS, control.MaxCheckMS)) * time.Millisecond
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	request, err := http.NewRequestWithContext(limited, http.MethodGet, url, nil)
	if err != nil {
		return err.Error()
	}
	request.Header.Set("User-Agent", probeAgent)
	if login != nil {
		request.SetBasicAuth(login.user, string(login.password.Bytes()))
	}
	answer, err := client.Do(request)
	var body []byte
	if err == nil {
		defer answer.Body.Close()
		body, err = io.ReadAll(io.LimitReader(answer.Body, maxExpectedBody))
	}
	if err != nil {
		if limited.Err() != nil {
			return fmt.Sprintf("did not answer within %s", limit)
		}
		return failure(err)
	}
	if login == nil && challenged(answer, realm) {
		return "asks for the password, and is meant to be open"
	}
	if want := cmp.Or(check.Status, http.StatusOK); answer.StatusCode != want {
		return fmt.Sprintf("answers %d and not %d", answer.StatusCode, want)
	}
	if check.Contains != "" && !bytes.Contains(body, []byte(check.Contains)) {
		return fmt.Sprintf("does not say %q", check.Contains)
	}
	for _, name := range slices.Sorted(maps.Keys(check.Headers)) {
		got, want := answer.Header.Get(name), check.Headers[name]
		if got == "" || want != "*" && got != want {
			return fmt.Sprintf("has not the header %s: %s", name, want)
		}
	}
	if check.CertificateDays > 0 {
		if answer.TLS == nil || len(answer.TLS.PeerCertificates) == 0 {
			return "has no certificate"
		}
		until := answer.TLS.PeerCertificates[0].NotAfter
		if time.Until(until) < time.Duration(check.CertificateDays)*24*time.Hour {
			return fmt.Sprintf("has a certificate that ends on %s", until.UTC().Format(time.DateOnly))
		}
	}
	return ""
}
