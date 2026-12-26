package cluster

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/operator"
	"github.com/arcbjorn/a4s/server"
)

// Remote is the control plane behind its operator API.
type Remote struct{ Client *operator.Client }

func (r Remote) get(path string, into any) error {
	answer, err := r.Client.Do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(answer, into); err != nil {
		return fmt.Errorf("decode the answer to %s: %w", path, err)
	}
	return nil
}

func (r Remote) Goals() (goals []control.Goal, err error) { return goals, r.get("/v1/goals", &goals) }

func (r Remote) World() (world control.World, err error) { return world, r.get("/v1/world", &world) }

func (r Remote) State(goal string) (state server.GoalState, err error) {
	return state, r.get("/v1/goals/"+url.PathEscape(goal), &state)
}

func (r Remote) Submit(goal control.Goal) error {
	_, err := r.Client.Do(http.MethodPost, "/v1/goals", goal)
	return err
}

func (r Remote) Remove(goal, reason string) error {
	_, err := r.Client.Do(http.MethodPost, "/v1/goals/"+url.PathEscape(goal)+"/remove", map[string]string{"reason": reason})
	return err
}

func (r Remote) AddSecret(file []byte) (string, error) {
	answer, err := r.Client.Do(http.MethodPost, "/v1/secrets", server.SecretFileBody{File: file})
	if err != nil {
		return "", err
	}
	var stored server.SecretFileBody
	if err := json.Unmarshal(answer, &stored); err != nil {
		return "", fmt.Errorf("decode the answer about a secret: %w", err)
	}
	return stored.Version, nil
}

// TakeAway ends every goal that follows an object in a Kubernetes API, for a host that is not
// going to have one any more. Their volumes stay.
func TakeAway(plane ControlPlane, out io.Writer) error {
	goals, err := plane.Goals()
	if err != nil {
		return err
	}
	for _, goal := range goals {
		if goal.Kubernetes == nil || !goal.Kubernetes.Live {
			continue
		}
		if state, err := plane.State(goal.ID); err != nil || state.Leaving {
			continue
		}
		if err := plane.Remove(goal.ID, "the Kubernetes API that it came from is taken away"); err != nil {
			return err
		}
		fmt.Fprintln(out, "goal", goal.ID, "is being removed")
	}
	return nil
}
