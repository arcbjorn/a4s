package server

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/operatorapi"
)

// APIConfig configures the operator HTTP API.
type APIConfig struct {
	// Logger receives request outcomes. Authentication failures are logged at
	// warn: they are the signal that someone is probing the control plane.
	Logger *slog.Logger
	// Now supplies the clock, so tests can drive expiry deterministically.
	Now func() time.Time
	// Metrics records request outcomes. Optional.
	Metrics *obs.Metrics
	// Signer signs the history that a standby is sent. Without it a standby that wants
	// to know whose history it gets takes none.
	Signer *Signer
	// Connected lists the nodes that are connected now. Optional.
	Connected func() []string
	// Readers are the public keys that may see the view and nothing else, by key id.
	Readers map[string]ed25519.PublicKey
	// Version is the release this control plane runs, Environment what it is for, and Source
	// says what it last read from its repository. They are for the view. Optional.
	Version     string
	Environment control.Environment
	Source      func() *operatorapi.Source
}

// API serves the operator surface over HTTP.
//
// Every mutating endpoint requires a signed request from a known operator key.
// The API holds no operator private key and cannot manufacture authority: it
// verifies statements operators made and refuses everything else.
type API struct {
	server *Server
	config APIConfig
	nonces *nonceLedger
	// startedAt bounds which mutating requests can be fresh; see authenticated.
	startedAt time.Time
}

// NewAPI builds the operator API for a server.
func NewAPI(server *Server, config APIConfig) *API {
	if config.Logger == nil {
		config.Logger = obs.Discard()
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &API{server: server, config: config, nonces: newNonceLedger(), startedAt: config.Now()}
}

// Handler returns the HTTP handler for the operator API.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()

	// Reads. These are authenticated too: the world projection, history, and
	// diagnoses describe the whole cluster, which is not public information.
	mux.HandleFunc("GET /v1/status", a.authenticated(a.status))
	mux.HandleFunc("GET /v1/world", a.authenticated(a.world))
	mux.HandleFunc("GET /v1/goals", a.authenticated(a.listGoals))
	mux.HandleFunc("GET /v1/goals/{goal}", a.authenticated(a.goalState))
	mux.HandleFunc("GET /v1/states", a.authenticated(a.goalStates))
	mux.HandleFunc("GET /v1/events", a.authenticated(a.events))
	mux.HandleFunc("GET /v1/approvals", a.authenticated(a.approvals))
	mux.HandleFunc("GET /v1/directory", a.authenticated(a.directory))
	mux.HandleFunc("GET /v1/routes", a.authenticated(a.routes))
	mux.HandleFunc("GET /v1/zone/{node}", a.authenticated(a.zone))
	mux.HandleFunc("GET /v1/explain/{target}", a.authenticated(a.explain))
	mux.HandleFunc("GET /v1/plan/{goal}", a.authenticated(a.plan))
	mux.HandleFunc("GET /v1/diagnose/{goal}", a.authenticated(a.diagnose))
	mux.HandleFunc("GET /v1/nodes/{node}/evacuation", a.authenticated(a.evacuation))
	mux.HandleFunc("GET /v1/records", a.authenticated(a.records))
	mux.HandleFunc("GET /v1/secrets/{version}", a.authenticated(a.secretFile))

	a.addView(mux)

	// Writes.
	mux.HandleFunc("POST /v1/goals", a.authenticated(a.submitGoal))
	mux.HandleFunc("POST /v1/goals/{goal}/withdraw", a.authenticated(a.withdrawGoal))
	mux.HandleFunc("POST /v1/goals/{goal}/remove", a.authenticated(a.removeGoal))
	mux.HandleFunc("POST /v1/commits/{commit}/accept", a.authenticated(a.acceptCommit))
	mux.HandleFunc("POST /v1/secrets", a.authenticated(a.addSecretFile))
	mux.HandleFunc("POST /v1/approvals", a.authenticated(a.approve))
	mux.HandleFunc("POST /v1/approvals/revoke", a.authenticated(a.revoke))
	mux.HandleFunc("POST /v1/nodes/{node}/cordon", a.authenticated(a.cordon))
	mux.HandleFunc("POST /v1/nodes/{node}/uncordon", a.authenticated(a.uncordon))

	// Health is unauthenticated on purpose: a load balancer or supervisor must
	// be able to ask whether the process is alive without holding an operator
	// key. It reports liveness only and discloses no cluster state.
	mux.HandleFunc("GET /v1/health", a.health)

	// Metrics are authenticated. Counts of allocations, nodes, and refused
	// requests describe the cluster's shape and are not public information.
	mux.HandleFunc("GET /v1/metrics", a.authenticated(a.metrics))

	return mux
}

// addView adds what a reader may ask for as well. It is all that one may.
func (a *API) addView(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/view", a.signedBy(a.viewers, slog.LevelDebug, "viewed", a.overview))
	mux.HandleFunc("GET /v1/view/{goal}", a.signedBy(a.viewers, slog.LevelDebug, "viewed", a.detail))
}

func (a *API) metrics(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	if a.config.Metrics == nil {
		http.Error(writer, "metrics are not enabled", http.StatusNotFound)
		return
	}
	a.writeMetrics(writer)
}

// MetricsHandler answers GET /metrics without a signature, and the view with one. It has
// nothing that decides anything.
//
// A scraper cannot sign requests, and a key given to one would be an operator's. This is
// the same text as the operator API has. It names goals and nodes and says how they are,
// so it belongs on an address that only the monitoring can reach, and never next to the
// operator API, where a missing signature has to stay an error.
//
// The view says more than the metrics do, so it takes a signature here too. It is there only
// when there is a reader: without one nobody asked for it.
func (a *API) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	if a.config.Metrics != nil {
		mux.HandleFunc("GET /metrics", func(writer http.ResponseWriter, _ *http.Request) { a.writeMetrics(writer) })
	}
	if len(a.config.Readers) > 0 {
		a.addView(mux)
	}
	return mux
}

func (a *API) writeMetrics(writer http.ResponseWriter) {
	// Refresh the gauges that describe current world shape, so a scrape
	// reports what is true now rather than at the last reconciliation.
	status := a.server.Status()
	a.config.Metrics.SetGauge("a4s_world_revision", int64(status.Revision))
	a.config.Metrics.SetGauge("a4s_goals", int64(status.Goals))
	a.config.Metrics.SetGauge("a4s_goals_suspended", int64(status.Suspended))
	a.config.Metrics.SetGauge("a4s_nodes", int64(status.Nodes))
	a.config.Metrics.SetGauge("a4s_allocations", int64(status.Allocations))
	a.config.Metrics.SetGauge("a4s_routes", int64(status.Routes))
	a.config.Metrics.SetGauge("a4s_events", int64(status.Events))
	// The safeguards, so an alert can fire on a cluster that has quietly
	// stopped being able to place work rather than on the symptom hours later.
	a.config.Metrics.SetGauge("a4s_nodes_schedulable", int64(status.Schedulable))
	a.config.Metrics.SetGauge("a4s_nodes_cordoned", int64(status.Cordoned))
	a.config.Metrics.SetGauge("a4s_abandoned_copies", int64(status.Abandoned))
	a.config.Metrics.SetGauge("a4s_recent_disruptions", int64(status.Disruptions))
	a.config.Metrics.SetGauge("a4s_targets_backing_off", int64(status.BackingOff))

	writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(writer, a.config.Metrics.Text())
}

// authenticated is for everything that only an operator may ask for.
func (a *API) authenticated(handler func(http.ResponseWriter, *http.Request, operatorapi.RequestEnvelope)) http.HandlerFunc {
	return a.signedBy(a.server.OperatorKeys, slog.LevelInfo, "accepted", handler)
}

// signedBy wraps a handler with body limiting, signature verification, and replay rejection.
// Every endpoint but health goes through here, with the keys that are good enough for it. An
// accepted request is logged at level and counted as outcome.
func (a *API) signedBy(keys func() map[string]ed25519.PublicKey, level slog.Level, outcome string,
	handler func(http.ResponseWriter, *http.Request, operatorapi.RequestEnvelope)) http.HandlerFunc {

	return func(writer http.ResponseWriter, request *http.Request) {
		// Limit before reading. An unbounded read is a denial-of-service vector
		// that does not require a valid signature to exploit.
		request.Body = http.MaxBytesReader(writer, request.Body, operatorapi.MaxRequestBody)
		body, err := io.ReadAll(request.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				a.deny(writer, request, http.StatusRequestEntityTooLarge, "request body exceeds limit")
				return
			}
			a.deny(writer, request, http.StatusBadRequest, "request body could not be read")
			return
		}

		header := request.Header.Get(operatorapi.SignatureHeader)
		if header == "" {
			a.deny(writer, request, http.StatusUnauthorized, "request is not signed")
			return
		}
		if len(header) > operatorapi.MaxSignatureHeader {
			a.deny(writer, request, http.StatusRequestEntityTooLarge, "signature header exceeds limit")
			return
		}
		var signed operatorapi.SignedRequest
		if err := json.Unmarshal([]byte(header), &signed); err != nil {
			a.deny(writer, request, http.StatusUnauthorized, "signature header is malformed")
			return
		}

		now := a.config.Now()
		envelope, err := operatorapi.VerifyRequest(signed, keys(),
			request.Method, request.URL.Path, body, now)
		if err != nil {
			// The specific reason goes to the log, not the caller: an attacker
			// tuning a forgery should not learn which check rejected it.
			a.config.Logger.Warn("operator request refused",
				slog.String("path", request.URL.Path),
				slog.String("method", request.Method),
				slog.Any("error", err))
			a.record("denied")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		// The nonce ledger lives in memory and forgets everything on restart,
		// so a mutating request captured before this process started would
		// otherwise be accepted again for the rest of its validity window: a
		// cordon an operator has since undone, or an approval since revoked.
		// Every client signs at the moment it sends, so refusing requests
		// issued before startup costs a legitimate caller only a re-sign.
		// Reads are exempt; replaying one changes nothing.
		if request.Method != http.MethodGet && envelope.IssuedAt.Before(a.startedAt) {
			a.config.Logger.Warn("operator request predates this server",
				slog.String("path", request.URL.Path),
				slog.String("operator", envelope.IssuedBy),
				slog.Time("issued_at", envelope.IssuedAt),
				slog.Time("started_at", a.startedAt))
			a.record("replayed")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		if _, reader := a.config.Readers[envelope.KeyID]; reader && a.nonces.full(envelope.KeyID, now) {
			a.deny(writer, request, http.StatusTooManyRequests, "too many requests")
			return
		}
		if !a.nonces.observe(envelope.KeyID, envelope.Nonce, envelope.ExpiresAt, now) {
			a.config.Logger.Warn("operator request replayed",
				slog.String("path", request.URL.Path),
				slog.String("operator", envelope.IssuedBy),
				slog.String("nonce", envelope.Nonce))
			a.record("replayed")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}

		// Handlers that decode a body read it from here rather than the request,
		// because the body was already consumed to verify its digest.
		request = request.WithContext(withBody(request.Context(), body))
		a.config.Logger.Log(request.Context(), level, "operator request",
			slog.String("method", request.Method),
			slog.String("path", request.URL.Path),
			slog.String("operator", envelope.IssuedBy),
			slog.String("key_id", envelope.KeyID))
		a.record(outcome)
		handler(writer, request, envelope)
	}
}

func (a *API) record(outcome string) {
	if a.config.Metrics != nil {
		a.config.Metrics.CountRequest(outcome)
	}
}

func (a *API) deny(writer http.ResponseWriter, request *http.Request, status int, reason string) {
	a.config.Logger.Warn("operator request refused",
		slog.String("path", request.URL.Path),
		slog.String("method", request.Method),
		slog.String("reason", reason))
	a.record("denied")
	http.Error(writer, reason, status)
}

func (a *API) health(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) status(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	status := a.server.Status()
	if a.config.Connected != nil {
		status.Connected = len(a.config.Connected())
	}
	writeJSON(writer, http.StatusOK, status)
}

func (a *API) world(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.World())
}

func (a *API) listGoals(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.Goals())
}

func (a *API) directory(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.Directory())
}

func (a *API) routes(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.RouteSnapshots())
}

func (a *API) approvals(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.Approvals())
}

// zone reports the names a given node's resolver should answer. Resolution is
// vantage-dependent, so the node is part of the request rather than implied.
func (a *API) zone(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.ServiceZone(request.PathValue("node")))
}

// events answers a history query. The filters mirror the `a4s history` command,
// so the CLI and API cannot drift into answering differently.
func (a *API) events(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	query := HistoryQuery{
		GoalID: request.URL.Query().Get("goal"),
		Target: request.URL.Query().Get("target"),
		Kind:   request.URL.Query().Get("kind"),
	}
	// Both ends of the window are parsed here. The query type has always
	// supported an upper bound; leaving it off the endpoint meant an operator
	// asking "what happened before the outage" could not express it.
	for _, bound := range []struct {
		name  string
		field *time.Time
	}{{"since", &query.Since}, {"until", &query.Until}} {
		raw := request.URL.Query().Get(bound.name)
		if raw == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			http.Error(writer, bound.name+" must be an RFC3339 timestamp", http.StatusBadRequest)
			return
		}
		*bound.field = at
	}
	if raw := request.URL.Query().Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 {
			http.Error(writer, "limit must be a non-negative integer", http.StatusBadRequest)
			return
		}
		query.Limit = limit
	}
	events, err := a.server.query(query)
	if err != nil {
		http.Error(writer, "cannot read event history", http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK, events)
}

func (a *API) explain(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	target := request.PathValue("target")
	events, err := a.server.query(HistoryQuery{})
	if err != nil {
		http.Error(writer, "cannot read event history", http.StatusInternalServerError)
		return
	}
	explanation := control.Explain(events, target)
	if !explanation.Found {
		writeJSON(writer, http.StatusNotFound, explanation)
		return
	}
	writeJSON(writer, http.StatusOK, explanation)
}

func (a *API) plan(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	result, err := a.server.Plan(request.PathValue("goal"))
	if err != nil {
		http.Error(writer, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}

func (a *API) diagnose(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	// The API uses the deterministic diagnoser. A model-backed explanation is
	// available through the CLI, where the operator chooses to consult a model
	// and can see the provenance of the answer.
	events, err := a.server.query(HistoryQuery{})
	if err != nil {
		http.Error(writer, "cannot read event history", http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK,
		control.LogDiagnoser{}.Diagnose(request.PathValue("goal"), events, a.server.View()))
}

// submitGoal accepts an operator goal. Validation happens inside Submit, so an
// unsatisfiable goal is refused at this boundary rather than failing later.
func (a *API) submitGoal(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	var goal control.Goal
	if err := decodeBody(request, &goal); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.server.SubmitAs("operator:"+envelope.IssuedBy, goal); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("goal accepted",
		slog.String("goal", goal.ID), slog.String("operator", envelope.IssuedBy))
	writeJSON(writer, http.StatusCreated, map[string]string{"goal": goal.ID})
}

// SecretFileBody carries an encrypted file to the server and back.
type SecretFileBody struct {
	Version string `json:"version,omitempty"`
	File    []byte `json:"file,omitempty"`
}

// addSecretFile takes an encrypted file that a goal is going to name.
func (a *API) addSecretFile(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	var body SecretFileBody
	if err := decodeBody(request, &body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	version, err := a.server.AddSecretFile(body.File)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("secret file stored",
		slog.String("version", version), slog.String("operator", envelope.IssuedBy))
	writeJSON(writer, http.StatusCreated, SecretFileBody{Version: version})
}

// secretFile returns an encrypted file, for a standby to keep as well.
func (a *API) secretFile(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	version := request.PathValue("version")
	file, err := a.server.SecretFile(version)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(writer, http.StatusOK, SecretFileBody{Version: version, File: file})
}

// withdrawGoal stops the server driving a goal, leaving its workloads running.
func (a *API) withdrawGoal(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	goal := request.PathValue("goal")
	reason, err := decodeReason(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.server.Withdraw(goal, reason, envelope.IssuedBy); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("goal withdrawn", slog.String("goal", goal),
		slog.String("operator", envelope.IssuedBy), slog.String("reason", reason))
	writeJSON(writer, http.StatusOK, map[string]string{"goal": goal, "status": "withdrawn"})
}

// removeGoal has the server take away what a goal has running, and then forget it.
func (a *API) removeGoal(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	goal := request.PathValue("goal")
	reason, err := decodeReason(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	returns, err := a.server.Remove(goal, reason, envelope.IssuedBy)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("goal is to be removed", slog.String("goal", goal),
		slog.String("operator", envelope.IssuedBy), slog.String("reason", reason))
	writeJSON(writer, http.StatusOK, RemovedGoal{Goal: goal, InRepository: returns})
}

// acceptCommit lets the repository move to a commit that does not follow the last one.
func (a *API) acceptCommit(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	commit := request.PathValue("commit")
	reason, err := decodeReason(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.server.AcceptCommit(commit, reason, envelope.IssuedBy); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("commit accepted", slog.String("commit", commit),
		slog.String("operator", envelope.IssuedBy), slog.String("reason", reason))
	writeJSON(writer, http.StatusOK, map[string]string{"commit": commit, "status": "accepted"})
}

// RemovedGoal is the answer to an operator who removes a goal.
type RemovedGoal struct {
	Goal string `json:"goal"`
	// InRepository says that its file is still there and brings it back.
	InRepository bool `json:"in_repository,omitempty"`
}

// decodeReason reads the optional reason an operator gave for a decision. A
// body that is sent must be well formed, so a typo in it is refused instead of
// silently recording the decision without its reason.
func decodeReason(request *http.Request) (string, error) {
	var body struct {
		Reason string `json:"reason"`
	}
	if len(bodyFrom(request.Context())) == 0 {
		return "", nil
	}
	err := decodeBody(request, &body)
	return body.Reason, err
}

// approve records an operator-signed approval grant.
//
// The grant carries its own operator signature, separate from the request
// signature. That is deliberate: the request signature proves who is calling,
// while the grant signature is the durable authenticated record of the decision
// itself, which outlives the connection and is what the kernel later checks.
func (a *API) approve(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	var signed control.SignedApproval
	if err := decodeBody(request, &signed); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	grant, err := a.server.Approve(signed)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("approval recorded",
		slog.String("approval", grant.ID),
		slog.String("scope", grant.Scope),
		slog.String("goal", grant.GoalID),
		slog.String("issued_by", grant.IssuedBy))
	writeJSON(writer, http.StatusCreated, grant)
}

// cordon takes a node out of service. The operator comes from the verified
// request envelope rather than the body, so a caller cannot attribute the
// decision to someone else.
func (a *API) cordon(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	node := request.PathValue("node")
	reason, err := decodeReason(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.server.Cordon(node, reason, envelope.IssuedBy); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("node cordoned",
		slog.String("node", node), slog.String("operator", envelope.IssuedBy),
		slog.String("reason", reason))
	writeJSON(writer, http.StatusOK, a.server.Evacuation(node))
}

func (a *API) uncordon(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	node := request.PathValue("node")
	if err := a.server.Uncordon(node, envelope.IssuedBy); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	a.config.Logger.Info("node uncordoned",
		slog.String("node", node), slog.String("operator", envelope.IssuedBy))
	writeJSON(writer, http.StatusOK, map[string]string{"node": node, "status": "schedulable"})
}

// records serves hashed history to a follower catching up.
//
// It is authenticated like every other read, and for a stronger reason than
// most: this is the whole of the cluster's history, which is the most complete
// description of the deployment that exists anywhere.
func (a *API) records(writer http.ResponseWriter, request *http.Request, envelope operatorapi.RequestEnvelope) {
	var after uint64
	if raw := request.URL.Query().Get("after"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			http.Error(writer, "after must be a non-negative integer", http.StatusBadRequest)
			return
		}
		after = parsed
	}
	limit := 0
	if raw := request.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			http.Error(writer, "limit must be a non-negative integer", http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	records, err := a.server.readBatch(after, limit)
	if err != nil {
		http.Error(writer, "cannot read replication batch", http.StatusInternalServerError)
		return
	}
	if a.config.Signer != nil {
		head, err := a.server.signHead(*a.config.Signer, after, records, envelope.Nonce)
		if err != nil {
			http.Error(writer, "cannot sign replication batch", http.StatusInternalServerError)
			return
		}
		writer.Header().Set(HeadHeader, head)
	}
	writeJSON(writer, http.StatusOK, records)
}

// evacuation reports what draining a node would cost, changing nothing.
func (a *API) evacuation(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.Evacuation(request.PathValue("node")))
}

func (a *API) revoke(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	var signed control.SignedApproval
	if err := decodeBody(request, &signed); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	if err := a.server.Revoke(signed); err != nil {
		http.Error(writer, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]string{"status": "revoked"})
}

// decodeBody strictly decodes the already-read request body. Unknown fields are
// refused so a payload written against different semantics cannot be silently
// accepted with the parts this build understands.
func decodeBody(request *http.Request, target any) error {
	body := bodyFrom(request.Context())
	if len(body) == 0 {
		return fmt.Errorf("request body is required")
	}
	decoder := json.NewDecoder(newReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("malformed request body")
	}
	if decoder.More() {
		return fmt.Errorf("request body has trailing content")
	}
	return nil
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}
