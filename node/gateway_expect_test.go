package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func TestExpectedAnswers(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		switch r.URL.Path {
		case "/broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow":
			time.Sleep(200 * time.Millisecond)
		}
		_, _ = w.Write([]byte("<h1>welcome</h1>"))
	}))
	defer site.Close()
	for name, test := range map[string]struct {
		check control.RouteCheck
		want  string
	}{
		"fine":           {control.RouteCheck{Contains: "welcome", Headers: map[string]string{"X-Frame-Options": "DENY"}}, ""},
		"any value":      {control.RouteCheck{Headers: map[string]string{"X-Frame-Options": "*"}}, ""},
		"another status": {control.RouteCheck{Path: "/broken"}, "answers 500 and not 200"},
		"meant to fail":  {control.RouteCheck{Path: "/broken", Status: 500}, ""},
		"another text":   {control.RouteCheck{Contains: "goodbye"}, "does not say"},
		"no header":      {control.RouteCheck{Headers: map[string]string{"X-Other": "1"}}, "has not the header"},
		"too slow":       {control.RouteCheck{Path: "/slow", WithinMS: 20}, "did not answer within"},
	} {
		route := control.RouteSnapshot{Host: "a.example", Expect: []control.RouteCheck{test.check}}
		got := expected(context.Background(), site.Client(), site.URL, route, nil)
		if (test.want == "") != (got == "") || !strings.Contains(got, test.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// What a login leaves open comes before the login, and the password does not go along.
func TestLoginLeavesSomePathsOpen(t *testing.T) {
	caddy := newFakeCaddy(t)
	route := guardedRoute()
	route.Login.Except = []string{"/gate/*"}
	gateway := guardedGateway(t, caddy, t.TempDir(), &passwords{values: map[string]string{"v1": loginPassword}})
	if err := gateway.Apply(context.Background(), []control.RouteSnapshot{route}); err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(caddy.last(t))
	if err != nil {
		t.Fatal(err)
	}
	open, asked := strings.Index(string(document), "/gate/*"), strings.Index(string(document), "http_basic")
	if open < 0 || asked < 0 || open > asked {
		t.Fatalf("the open path does not come before the login: %s", document)
	}
	if !strings.Contains(string(document), "http.request.uri.path") {
		t.Fatalf("a path that only looks open is let through: %s", document)
	}
	if !slices.Contains(route.Login.Except, "/gate/*") || !route.Login.Open("/gate/x") {
		t.Fatal("the path is not open")
	}
}

// The gateway reads the first of these as open, and what is behind it may read something
// else that is not.
func TestEvasivePathsAreNotOpen(t *testing.T) {
	pattern := regexp.MustCompile(evasive)
	for path, evades := range map[string]bool{
		"/admin/../gate/x": true, "/gate/./x": true, "/gate/..": true, "/gate/..;/admin": true, "//gate/x": true,
		`/gate/..\admin`: true, "/gate/%2e%2E/admin": true, "/gate/%2fadmin": true,
		"/gate/x": false, "/gate/x.tar.gz": false, "/gate/..x": false, "/gate/100%": false, "/gate/.well-known": false,
	} {
		if pattern.MatchString(path) != evades {
			t.Errorf("%s: evades should be %t", path, evades)
		}
	}
}
