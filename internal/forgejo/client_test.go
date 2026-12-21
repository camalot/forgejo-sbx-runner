package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// server is a fake Forgejo recording requests.
type server struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []string
}

func newServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Method+" "+r.URL.Path+"|"+r.Header.Get("Authorization")+"|"+r.Header.Get("Content-Type"))
		s.mu.Unlock()
		h(w, r, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func client(t *testing.T, s *server, mutate ...func(*ClientOptions)) *Client {
	t.Helper()
	opt := ClientOptions{Instance: s.URL, Scope: ScopeRepo, Owner: "acme", Repo: "widgets", Token: "tok123", Name: "windows-sbx"}
	for _, m := range mutate {
		m(&opt)
	}
	c, err := NewClient(opt)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRegisterSendsEphemeralRequestAtRepoScope(t *testing.T) {
	s := newServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["name"] != "windows-sbx" || body["ephemeral"] != true {
			t.Errorf("body = %v, want name and ephemeral=true", body)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id": 42, "uuid": "uuid-1", "token": "runnertoken"}`)
	})
	got, err := client(t, s).Register(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != (Runner{ID: 42, UUID: "uuid-1", Token: "runnertoken"}) {
		t.Errorf("runner = %+v", got)
	}
	want := "POST /api/v1/repos/acme/widgets/actions/runners|token tok123|application/json"
	if s.reqs[0] != want {
		t.Errorf("request = %q, want %q", s.reqs[0], want)
	}
}

func TestScopesChooseTheRightEndpoint(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ClientOptions)
		want   string
	}{
		{"instance", func(o *ClientOptions) { o.Scope, o.Owner, o.Repo = ScopeInstance, "", "" }, "/api/v1/admin/actions/runners"},
		{"org", func(o *ClientOptions) { o.Scope, o.Repo = ScopeOrg, "" }, "/api/v1/orgs/acme/actions/runners"},
		{"repo", func(o *ClientOptions) {}, "/api/v1/repos/acme/widgets/actions/runners"},
		{"escaped", func(o *ClientOptions) { o.Owner = "a b" }, "/api/v1/repos/a%20b/widgets/actions/runners"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
				gotPath = r.URL.EscapedPath()
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id": 1, "uuid": "u", "token": "t"}`)
			})
			if _, err := client(t, s, tt.mutate).Register(context.Background()); err != nil {
				t.Fatal(err)
			}
			if gotPath != tt.want {
				t.Errorf("path = %q, want %q", gotPath, tt.want)
			}
		})
	}
}

func TestInstanceURLWithTrailingSlashAndPrefix(t *testing.T) {
	var gotPath string
	s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		gotPath = r.URL.Path
		fmt.Fprint(w, `{"version": "17.0.3+gitea-1.22.0"}`)
	})
	c := client(t, s, func(o *ClientOptions) { o.Instance = s.URL + "/forge/" })
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/forge/api/v1/version" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestRegisterErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, _ map[string]any)
		want    string
	}{
		{"unauthorized", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message": "token does not have at least one of required scope(s): [write:repository]"}`)
		}, "write:repository"},
		{"non-json error body", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		}, "502"},
		{"incomplete response", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 1}`)
		}, "missing"},
		{"garbage response", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `<html>`)
		}, "parse response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := client(t, newServer(t, tt.handler)).Register(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want substring %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "tok123") {
				t.Errorf("error leaks the API token: %v", err)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	t.Run("deletes by id", func(t *testing.T) {
		s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { w.WriteHeader(http.StatusNoContent) })
		if err := client(t, s).Delete(context.Background(), Runner{ID: 42}); err != nil {
			t.Fatal(err)
		}
		if want := "DELETE /api/v1/repos/acme/widgets/actions/runners/42|token tok123|"; s.reqs[0] != want {
			t.Errorf("request = %q, want %q", s.reqs[0], want)
		}
	})
	t.Run("already gone is not an error", func(t *testing.T) {
		s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { w.WriteHeader(http.StatusNotFound) })
		if err := client(t, s).Delete(context.Background(), Runner{ID: 42}); err != nil {
			t.Fatalf("404 must count as deleted: %v", err)
		}
	})
	t.Run("other failures are errors", func(t *testing.T) {
		s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { w.WriteHeader(http.StatusForbidden) })
		err := client(t, s).Delete(context.Background(), Runner{ID: 42})
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusForbidden {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("needs an id", func(t *testing.T) {
		s := newServer(t, func(http.ResponseWriter, *http.Request, map[string]any) { t.Error("unexpected request") })
		if err := client(t, s).Delete(context.Background(), Runner{}); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestVersionNeedsNoToken(t *testing.T) {
	s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("version request carried credentials")
		}
		fmt.Fprint(w, `{"version": "17.0.3+gitea-1.22.0"}`)
	})
	v, err := client(t, s).Version(context.Background())
	if err != nil || v != "17.0.3+gitea-1.22.0" {
		t.Fatalf("Version = %q, %v", v, err)
	}
}

func TestCheckVersion(t *testing.T) {
	for version, wantErr := range map[string]bool{
		"17.0.3+gitea-1.22.0": false,
		"15.0.0":              false,
		"14.0.2+gitea-1.22.0": true,
		"1.22.0":              true,
		"garbage":             true,
	} {
		s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			fmt.Fprintf(w, `{"version": %q}`, version)
		})
		_, err := client(t, s).CheckVersion(context.Background())
		if (err != nil) != wantErr {
			t.Errorf("version %q: err = %v, wantErr %v", version, err, wantErr)
		}
	}
}

func TestVerifyAccess(t *testing.T) {
	t.Run("registers then deletes", func(t *testing.T) {
		s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id": 7, "uuid": "u", "token": "t"}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		if err := client(t, s).VerifyAccess(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(s.reqs) != 2 || !strings.HasPrefix(s.reqs[1], "DELETE ") || !strings.Contains(s.reqs[1], "/runners/7|") {
			t.Errorf("requests = %v", s.reqs)
		}
	})
	t.Run("reports a runner left behind", func(t *testing.T) {
		s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id": 7, "uuid": "u", "token": "t"}`)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		})
		err := client(t, s).VerifyAccess(context.Background())
		if err == nil || !strings.Contains(err.Error(), "left behind") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestNewClientValidation(t *testing.T) {
	good := ClientOptions{Instance: "https://f.example", Scope: ScopeRepo, Owner: "o", Repo: "r", Token: "t", Name: "n"}
	tests := map[string]func(*ClientOptions){
		"bad instance":  func(o *ClientOptions) { o.Instance = "f.example" },
		"no token":      func(o *ClientOptions) { o.Token = "" },
		"no name":       func(o *ClientOptions) { o.Name = " " },
		"unknown scope": func(o *ClientOptions) { o.Scope = "global" },
		"repo no repo":  func(o *ClientOptions) { o.Repo = "" },
		"org no owner":  func(o *ClientOptions) { o.Scope, o.Owner = ScopeOrg, "" },
	}
	for name, mutate := range tests {
		opt := good
		mutate(&opt)
		if _, err := NewClient(opt); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := NewClient(good); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStringOmitsToken(t *testing.T) {
	r := Runner{ID: 1, UUID: "u", Token: "supersecret"}
	for _, s := range []string{fmt.Sprint(r), fmt.Sprintf("%v", r), fmt.Sprintf("%+v", r), fmt.Sprintf("%#v", r), fmt.Sprintf("%s", r)} {
		if strings.Contains(s, "supersecret") {
			t.Errorf("formatted runner leaks token: %q", s)
		}
	}
}

func TestTransportErrorsDoNotLeakToken(t *testing.T) {
	c, err := NewClient(ClientOptions{Instance: "http://127.0.0.1:1", Scope: ScopeInstance, Token: "tok123", Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Register(context.Background())
	if err == nil || strings.Contains(err.Error(), "tok123") {
		t.Fatalf("err = %v", err)
	}
}

func runnerJSON(id int, name, desc string, ephemeral bool) string {
	return fmt.Sprintf(`{"id": %d, "uuid": "u-%d", "name": %q, "description": %q, "ephemeral": %t, "status": "offline"}`, id, id, name, desc, ephemeral)
}

func TestListFollowsPages(t *testing.T) {
	s := newServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("limit") != "50" {
			t.Errorf("limit = %q", r.URL.Query().Get("limit"))
		}
		var items []string
		switch r.URL.Query().Get("page") {
		case "1":
			for i := 1; i <= 50; i++ {
				items = append(items, runnerJSON(i, "x", "", false))
			}
		case "2":
			items = append(items, runnerJSON(51, "x", "", false))
		}
		fmt.Fprint(w, "["+strings.Join(items, ",")+"]")
	})
	got, err := client(t, s).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 51 || got[50].ID != 51 {
		t.Errorf("got %d runners", len(got))
	}
	if len(s.reqs) != 2 || !strings.HasPrefix(s.reqs[0], "GET /api/v1/repos/acme/widgets/actions/runners|token tok123") {
		t.Errorf("requests = %v", s.reqs)
	}
}

func TestOrphansAreOnlyOurOwnEphemeralRunners(t *testing.T) {
	s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		fmt.Fprint(w, "["+strings.Join([]string{
			runnerJSON(1, "windows-sbx", RunnerDescription, true),    // ours
			runnerJSON(2, "windows-sbx", RunnerDescription, false),   // not ephemeral
			runnerJSON(3, "other-host", RunnerDescription, true),     // another host's
			runnerJSON(4, "windows-sbx", "a hand-made runner", true), // same name, not ours
			runnerJSON(5, "windows-sbx", RunnerDescription, true),    // ours
		}, ",")+"]")
	})
	got, err := client(t, s).Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 5 {
		t.Errorf("orphans = %+v", got)
	}
}

func TestListReportsAForbiddenToken(t *testing.T) {
	s := newServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := client(t, s).List(context.Background())
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusForbidden {
		t.Errorf("err = %v", err)
	}
}

func TestRegisteredRunnersAreRecognisedAsOrphans(t *testing.T) {
	// What Register sends is what Orphans looks for.
	var sent map[string]any
	s := newServer(t, func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		sent = body
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id": 1, "uuid": "u", "token": "t"}`)
	})
	if _, err := client(t, s).Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent["description"] != RunnerDescription {
		t.Errorf("description = %v, want %q", sent["description"], RunnerDescription)
	}
}
