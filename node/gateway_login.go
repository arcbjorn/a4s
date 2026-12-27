package node

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"golang.org/x/crypto/bcrypt"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// logins opens the passwords that routes ask for.
//
// Caddy gets a hash in a file of its own, and its configuration names the file. So neither
// that, nor the copy of it that is kept on disk, says anything about a password. A file
// that is missing makes Caddy refuse the configuration, and never leaves a route open.
type logins struct {
	broker SecretBroker
	// dir is where Caddy reads the hashes.
	dir string

	mu sync.Mutex
	// held are the ones that are open, by their fingerprint. served are those that the
	// configuration can have.
	held, served map[string]account
}

// account is one user and the password, and the file with its hash.
type account struct {
	user     string
	password SecretMaterial
	path     string
}

func (l *logins) path(id string) string { return filepath.Join(l.dir, "login-"+id[:32]) }

const (
	// loginCost is the least that bcrypt does. Every request that Caddy passes on costs it
	// once, and so does every guess, which are free to make. A costly hash is for when it is
	// stolen, and whoever can read this one can tell Caddy what to do.
	loginCost = bcrypt.MinCost
	// Nothing slows down whoever guesses but the length. bcrypt takes 72 bytes at most.
	minPassword, maxPassword = 12, 72
)

// passwordHash is how the hashes begin that people store in the place of a password.
var passwordHash = regexp.MustCompile(`^\$(2[abxy]?|argon2[a-z]*|[156y]|apr1)\$`)

// checkPassword refuses what would lock everybody out or let a guess in. It does not repeat
// any of it.
func checkPassword(password []byte) error {
	for _, letter := range password {
		if letter < ' ' || letter > '~' {
			return errors.New("it holds something else than plain letters, digits and signs, such as a line break at its end")
		}
	}
	switch {
	case passwordHash.Match(password):
		return errors.New("it is a hash; store the password itself")
	case len(password) < minPassword || len(password) > maxPassword:
		return fmt.Errorf("it must have %d to %d characters", minPassword, maxPassword)
	}
	return nil
}

// account opens the password of a login, or returns it if that was done before.
func (l *logins) account(ctx context.Context, login control.RouteLogin) (account, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := control.LoginFingerprint(&login)
	if held, ok := l.held[id]; ok {
		return held, nil
	}
	if l.dir == "" {
		return account{}, errors.New("a login needs a directory that the gateway reads; start this node with --gateway-upstreams")
	}
	if l.broker == nil {
		return account{}, errors.New("this node opens no secrets")
	}
	password, err := l.broker.Fetch(ctx, login.Ref())
	if err == nil {
		err = checkPassword(password.Bytes())
	}
	if err != nil {
		return account{}, fmt.Errorf("password %q version %q: %w", login.Secret, login.Version, err)
	}
	opened := account{user: login.User, password: password, path: l.path(id)}
	if l.held == nil {
		l.held = map[string]account{}
	}
	l.held[id] = opened
	return opened, nil
}

// open opens the logins of all routes and forgets every other one.
//
// One that cannot be opened is served by the hash that is there from before, which a node
// that was only restarted has. Without that it is left out, and its route is closed. The
// others have no part in it either way.
func (l *logins) open(ctx context.Context, snapshots []control.RouteSnapshot) map[string]account {
	held, served := map[string]account{}, map[string]account{}
	for _, snapshot := range snapshots {
		if snapshot.Login == nil {
			continue
		}
		id := control.LoginFingerprint(snapshot.Login)
		if opened, err := l.account(ctx, *snapshot.Login); err == nil {
			held[id], served[id] = opened, opened
		} else if before := (account{user: snapshot.Login.User, path: l.path(id)}); l.dir != "" && before.written() {
			served[id] = before
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held, l.served = held, served
	return served
}

// written reports whether the hash of every login is in place.
func written(accounts map[string]account) bool {
	for _, account := range accounts {
		if !account.written() {
			return false
		}
	}
	return true
}

func (a account) written() bool {
	hash, err := os.ReadFile(a.path)
	if err != nil || a.password.Len() == 0 {
		return err == nil && len(hash) > 0
	}
	return bcrypt.CompareHashAndPassword(hash, a.password.Bytes()) == nil
}

// write puts the hashes in place, and reports whether one was not. Caddy reads them when it
// is given a configuration and not again, so it has to be given one then.
func (l *logins) write(accounts map[string]account) (bool, error) {
	changed := false
	for _, account := range accounts {
		if account.written() {
			continue
		}
		hash, err := bcrypt.GenerateFromPassword(account.password.Bytes(), loginCost)
		if err != nil {
			return false, errors.New("hash the password of a login: bcrypt does not take it")
		}
		if err := fsutil.WriteFileAtomic(account.path, hash, 0o644); err != nil {
			return false, fmt.Errorf("write login: %w", err)
		}
		changed = true
	}
	return changed, nil
}

var loginFile = regexp.MustCompile(`^\.?login-[0-9a-f]{32}(\.tmp-[0-9]+)?$`)

// prune removes the hashes that no route uses. It comes after the configuration that
// stopped naming them.
func (l *logins) prune(accounts map[string]account) error {
	if l.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return fmt.Errorf("read login directory: %w", err)
	}
	used := map[string]bool{}
	for _, account := range accounts {
		used[account.path] = true
	}
	for _, entry := range entries {
		path := filepath.Join(l.dir, entry.Name())
		if used[path] || !loginFile.MatchString(entry.Name()) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove login: %w", err)
		}
	}
	return nil
}

// challenge is what a browser is asked with. It is what Caddy sends by itself, so that both
// answers are the same.
func challenge(host string) string { return fmt.Sprintf("Basic realm=%q", host) }

// challenged reports whether an answer is the gateway asking for the password.
func challenged(answer *http.Response, host string) bool {
	return answer.StatusCode == http.StatusUnauthorized && answer.Header.Get("Www-Authenticate") == challenge(host)
}

// guarded renders a route that is passed on with its password only. It is two of them:
// whoever does not even name the user is turned away before anything is computed.
//
// Caddy would compare the password of a user it does not know with a hash of its own, so
// that nobody can tell. That takes a second of a processor for each guess, and whether
// somebody guesses is not in our hands. The name of the user is no secret here.
func (g *CaddyGateway) guarded(match map[string]any, snapshot control.RouteSnapshot, forward []map[string]any) []map[string]any {
	g.logins.mu.Lock()
	login, served := g.logins.served[control.LoginFingerprint(snapshot.Login)]
	g.logins.mu.Unlock()
	if !served {
		return []map[string]any{{
			"match": []map[string]any{match},
			"handle": []map[string]any{{
				"handler": "static_response", "status_code": http.StatusServiceUnavailable,
				"body": "the password of this site cannot be checked",
			}},
		}}
	}
	var open []map[string]any
	if len(snapshot.Login.Except) > 0 {
		open = g.unguarded(match, snapshot.Login.Except, login.user, forward)
	}
	strangers := make(map[string]any, len(match)+1)
	for name, value := range match {
		strangers[name] = value
	}
	// All values of the header at once, for the reason blocked has.
	strangers["not"] = []map[string]any{{"vars_regexp": map[string]any{
		"{http.request.header.Authorization}": map[string]any{"pattern": credentialsOf(login.user)},
	}}}
	return append(open, []map[string]any{{
		"match": []map[string]any{strangers},
		"handle": []map[string]any{{
			"handler": "static_response", "status_code": http.StatusUnauthorized,
			"headers": map[string]any{"Www-Authenticate": []string{challenge(snapshot.Host)}},
		}},
	}, {
		"match": []map[string]any{match},
		"handle": append([]map[string]any{{
			"handler": "authentication",
			"providers": map[string]any{"http_basic": map[string]any{
				"realm": snapshot.Host,
				"hash":  map[string]any{"algorithm": "bcrypt"},
				"accounts": []map[string]any{{
					"username": login.user, "password": "{file." + login.path + "}",
				}},
			}},
		}, {
			// The password is for the gateway. A workload that has logins of its own would
			// take it for one of them.
			"handler": "headers", "request": map[string]any{"delete": []string{"Authorization"}},
		}}, forward...),
	}}...)
}

// evasive matches a path that a workload may read as another one than the gateway does.
//
// The gateway cleans a path before it compares it, and passes it on as it came. So
// "/admin/../open/x" is below "/open/" here, and a workload that goes by how a path begins
// serves it as one below "/admin". Such a request is not open, whatever it is for: with the
// password it goes through as it always did. The rest are the ways in which one program or
// another writes the same: a parameter after the dots, a backslash, or a second encoding.
const evasive = `//|\\|(^|/)\.\.?(/|;|$)|(?i:%(2e|2f|5c))`

// unguarded renders the paths of a route that its login leaves open. A browser sends the
// password along to those too once it knows it, and there it is taken out as well. What
// else the header has is for the workload, such as the token of the program that asks.
func (g *CaddyGateway) unguarded(match map[string]any, paths []string, user string, forward []map[string]any) []map[string]any {
	open := maps.Clone(match)
	open["path"] = paths
	open["not"] = []map[string]any{{"vars_regexp": map[string]any{
		"{http.request.uri.path}": map[string]any{"pattern": evasive},
	}}}
	known := maps.Clone(open)
	known["vars_regexp"] = map[string]any{
		"{http.request.header.Authorization}": map[string]any{"pattern": credentialsOf(user)},
	}
	return []map[string]any{{
		"match": []map[string]any{known},
		"handle": append([]map[string]any{{
			"handler": "headers", "request": map[string]any{"delete": []string{"Authorization"}},
		}}, forward...),
	}, {
		"match": []map[string]any{open}, "handle": forward,
	}}
}

const base64Letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// credentialsOf is a regular expression for the header of a user, with any password.
//
// Three bytes make four letters, so the letters after the last whole three bytes of the
// name and its colon say something about the password as well.
func credentialsOf(user string) string {
	name := []byte(user + ":")
	whole := len(name) - len(name)%3
	letters := regexp.QuoteMeta(base64.StdEncoding.EncodeToString(name[:whole]))
	if rest := name[whole:]; len(rest) > 0 {
		bits, known := 0, 8*len(rest)
		for _, letter := range rest {
			bits = bits<<8 | int(letter)
		}
		for ; known >= 6; known -= 6 {
			letters += regexp.QuoteMeta(base64Letters[bits>>(known-6)&63 : bits>>(known-6)&63+1])
		}
		first := bits & (1<<known - 1) << (6 - known)
		letters += "[" + base64Letters[first:first+1<<(6-known)] + "]"
	}
	return "^(?i:basic) " + letters + "[A-Za-z0-9+/]*={0,2}$"
}

// OpenLogin finds out whether this node can open the password of a login.
func (g *CaddyGateway) OpenLogin(ctx context.Context, login control.RouteLogin) error {
	_, err := g.logins.account(ctx, login)
	return err
}

// probe asks for a route the way a visitor does, and returns the status. Where there is a
// login it does that twice, because a route is only what was asked for if it turns away
// whoever has no password. The answer of the workload is behind the password.
func probe(ctx context.Context, client *http.Client, url, host string, login *account) (int, error) {
	answer, err := head(ctx, client, url, nil)
	if err != nil || login == nil {
		return status(answer), err
	}
	if !challenged(answer, host) {
		return 0, fmt.Errorf("the gateway lets everybody in without a login, it answers %d", answer.StatusCode)
	}
	if answer, err = head(ctx, client, url, login); err != nil {
		return 0, err
	}
	if challenged(answer, host) {
		return 0, errors.New("the gateway refuses the login that it was given")
	}
	return answer.StatusCode, nil
}

func status(answer *http.Response) int {
	if answer == nil {
		return 0
	}
	return answer.StatusCode
}
