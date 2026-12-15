package forgejo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// runnerServer fakes the runner-creation, Declare and delete endpoints.
type runnerServer struct {
	*httptest.Server
	mu         sync.Mutex
	declared   map[string]any // body of the Declare request
	declareHdr http.Header
	declareErr int // status to answer Declare with, 0 = ok
	deleted    bool
}

func newRunnerServer(t *testing.T) *runnerServer {
	t.Helper()
	rs := &runnerServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		switch {
		case r.URL.Path == "/api/actions/runner.v1.RunnerService/Declare":
			rs.declareHdr = r.Header.Clone()
			_ = json.NewDecoder(r.Body).Decode(&rs.declared)
			if rs.declareErr != 0 {
				w.WriteHeader(rs.declareErr)
				fmt.Fprint(w, `{"code":"unauthenticated","message":"invalid runner token"}`)
				return
			}
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 7, "uuid": "uuid-7", "token": "runner-secret"}`)
		case r.Method == http.MethodDelete:
			rs.deleted = true
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(rs.Close)
	return rs
}

func TestRegisterDeclaresLabelsWithTheRunnersOwnCredentials(t *testing.T) {
	rs := newRunnerServer(t)
	c, err := NewClient(ClientOptions{Instance: rs.URL + "/", Scope: ScopeInstance, Token: "api-token", Name: "n",
		Labels: []string{"windows-latest", "gpu"}, Version: "sbx-runner/1.2"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.Register(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.UUID != "uuid-7" {
		t.Errorf("runner = %v", r)
	}

	h := rs.declareHdr
	if h.Get("x-runner-uuid") != "uuid-7" || h.Get("x-runner-token") != "runner-secret" {
		t.Errorf("Declare must authenticate as the runner, headers = %v", h)
	}
	if h.Get("Authorization") != "" {
		t.Error("the long-lived API token must not be sent to the runner endpoint")
	}
	if h.Get("Content-Type") != "application/json" || h.Get("Connect-Protocol-Version") != "1" {
		t.Errorf("not a Connect JSON request: %v", h)
	}
	labels, _ := rs.declared["labels"].([]any)
	if len(labels) != 2 || labels[0] != "windows-latest" || labels[1] != "gpu" || rs.declared["version"] != "sbx-runner/1.2" {
		t.Errorf("declared = %v", rs.declared)
	}
}

func TestRegisterWithoutLabelsDoesNotDeclare(t *testing.T) {
	rs := newRunnerServer(t)
	c, _ := NewClient(ClientOptions{Instance: rs.URL, Scope: ScopeInstance, Token: "t", Name: "n"})
	if _, err := c.Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rs.declared != nil {
		t.Error("Declare was called with no labels configured")
	}
}

func TestRegisterDeletesTheRunnerWhenDeclareFails(t *testing.T) {
	rs := newRunnerServer(t)
	rs.declareErr = http.StatusUnauthorized
	c, _ := NewClient(ClientOptions{Instance: rs.URL, Scope: ScopeInstance, Token: "t", Name: "n", Labels: []string{"windows-latest"}})

	_, err := c.Register(context.Background())
	if err == nil || !strings.Contains(err.Error(), "declare labels") || !strings.Contains(err.Error(), "invalid runner token") {
		t.Fatalf("err = %v", err)
	}
	if !rs.deleted {
		t.Error("a runner that could not get labels would sit in Forgejo forever; it must be deleted")
	}
	if strings.Contains(err.Error(), "runner-secret") {
		t.Error("error leaks the runner token")
	}
}
