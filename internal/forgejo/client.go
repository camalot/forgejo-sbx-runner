package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MinMajorVersion is the oldest Forgejo major version with ephemeral runners
// and the runner registration API.
const MinMajorVersion = 15

// Scope says where runners are created.
type Scope string

// The scopes mirror config.ScopeInstance, ScopeOrg and ScopeRepo.
const (
	ScopeInstance Scope = "instance"
	ScopeOrg      Scope = "org"
	ScopeRepo     Scope = "repo"
)

// ClientOptions configures a Client.
type ClientOptions struct {
	Instance string // base URL, for example https://forgejo.example/
	Scope    Scope
	Owner    string // organization, or repository owner
	Repo     string // repository name for ScopeRepo
	Token    string // API token allowed to manage runners at Scope
	Name     string // name given to each ephemeral runner
	// Labels are declared for each runner after it is created (names only, for
	// example "windows-latest"). Forgejo gives an API-created runner no labels,
	// and `forgejo-runner one-job` does not declare any, so without this no
	// job's runs-on matches. Empty skips the declaration.
	Labels []string
	// Version is reported as the runner version in Declare. Default: sbx-runner.
	Version string
	// HTTPClient is used for all requests. Default: a client with a 30 s timeout.
	HTTPClient *http.Client
}

// Client talks to the Forgejo API and implements Registrar.
type Client struct {
	base       string // <instance>/api/v1
	runners    string // path prefix of the runners collection, below base
	token      string
	name       string
	labels     []string
	version    string
	instance   string // base URL without a trailing slash
	httpClient *http.Client
}

var _ Registrar = (*Client)(nil)

// NewClient validates opt and returns a Client.
func NewClient(opt ClientOptions) (*Client, error) {
	u, err := url.Parse(opt.Instance)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("instance must be an absolute http or https URL")
	}
	if opt.Token == "" {
		return nil, errors.New("API token is empty")
	}
	if strings.TrimSpace(opt.Name) == "" {
		return nil, errors.New("runner name is empty")
	}

	var runners string
	switch opt.Scope {
	case ScopeInstance:
		runners = "/admin/actions/runners"
	case ScopeOrg:
		if opt.Owner == "" {
			return nil, errors.New("owner is required for org scope")
		}
		runners = "/orgs/" + url.PathEscape(opt.Owner) + "/actions/runners"
	case ScopeRepo:
		if opt.Owner == "" || opt.Repo == "" {
			return nil, errors.New("owner and repo are required for repo scope")
		}
		runners = "/repos/" + url.PathEscape(opt.Owner) + "/" + url.PathEscape(opt.Repo) + "/actions/runners"
	default:
		return nil, fmt.Errorf("unknown scope %q", opt.Scope)
	}

	hc := opt.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		base:       strings.TrimRight(opt.Instance, "/") + "/api/v1",
		runners:    runners,
		token:      opt.Token,
		name:       opt.Name,
		labels:     slices.Clone(opt.Labels),
		version:    firstNonEmpty(opt.Version, "sbx-runner"),
		instance:   strings.TrimRight(opt.Instance, "/"),
		httpClient: hc,
	}, nil
}

// Version returns Forgejo's version string, for example "17.0.3+gitea-1.22.0".
// The endpoint needs no authentication.
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"version"`
	}
	if err := c.do(ctx, http.MethodGet, "/version", nil, false, &out); err != nil {
		return "", err
	}
	if out.Version == "" {
		return "", errors.New("version response has no version")
	}
	return out.Version, nil
}

// CheckVersion fails if Forgejo is older than MinMajorVersion.
func (c *Client) CheckVersion(ctx context.Context) (string, error) {
	v, err := c.Version(ctx)
	if err != nil {
		return "", err
	}
	major, err := MajorVersion(v)
	if err != nil {
		return v, err
	}
	if major < MinMajorVersion {
		return v, fmt.Errorf("version %s is too old: ephemeral runners need Forgejo %d or newer", v, MinMajorVersion)
	}
	return v, nil
}

// MajorVersion extracts the major number from a Forgejo version string.
func MajorVersion(v string) (int, error) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	major, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0, fmt.Errorf("cannot read a major version from %q", v)
	}
	return n, nil
}

// Register implements Registrar by creating an ephemeral runner.
func (c *Client) Register(ctx context.Context) (Runner, error) {
	body := map[string]any{
		"name":        c.name,
		"description": RunnerDescription,
		"ephemeral":   true,
	}
	var out struct {
		ID    int64  `json:"id"`
		UUID  string `json:"uuid"`
		Token string `json:"token"`
	}
	if err := c.do(ctx, http.MethodPost, c.runners, body, true, &out); err != nil {
		return Runner{}, fmt.Errorf("register runner: %w", err)
	}
	if out.ID == 0 || out.UUID == "" || out.Token == "" {
		return Runner{}, errors.New("register runner: response is missing id, uuid or token")
	}
	r := Runner{ID: out.ID, UUID: out.UUID, Token: out.Token}
	if len(c.labels) > 0 {
		if err := c.declare(ctx, r); err != nil {
			// A runner without labels can never get a job; do not leave it behind.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_ = c.Delete(cleanup, r)
			return Runner{}, fmt.Errorf("declare labels: %w", err)
		}
	}
	return r, nil
}

// declare tells Forgejo the runner's labels, as `forgejo-runner daemon` does at
// startup. It uses the runner protocol (Connect, JSON encoding) with the
// runner's own uuid and token; the API token is not sent.
func (c *Client) declare(ctx context.Context, r Runner) error {
	body, err := json.Marshal(map[string]any{"version": c.version, "labels": c.labels})
	if err != nil {
		return err
	}
	const path = "/api/actions/runner.v1.RunnerService/Declare"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.instance+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-runner-uuid", r.UUID)
	req.Header.Set("x-runner-token", r.Token)
	req.Header.Set("User-Agent", "sbx-runner")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return redact(redact(err, c.token), r.Token)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &HTTPError{Method: http.MethodPost, Path: path, Status: resp.StatusCode, Message: connectMessage(data)}
	}
	return nil
}

// connectMessage extracts the message of a Connect error body, {"code","message"}.
func connectMessage(data []byte) string {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &e) == nil && (e.Code != "" || e.Message != "") {
		return strings.TrimSpace(e.Code + " " + e.Message)
	}
	return errorMessage(data)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Delete implements Registrar. A runner Forgejo no longer has is not an error.
func (c *Client) Delete(ctx context.Context, r Runner) error {
	if r.ID == 0 {
		return errors.New("delete runner: runner has no id")
	}
	err := c.do(ctx, http.MethodDelete, c.runners+"/"+strconv.FormatInt(r.ID, 10), nil, true, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete runner %d: %w", r.ID, err)
	}
	return nil
}

// RunnerDescription is the description every runner created here carries. With
// the name and the ephemeral flag it is how Orphans recognises our own runners.
const RunnerDescription = "sbx-runner ephemeral runner"

// RunnerInfo is a runner as Forgejo lists it.
type RunnerInfo struct {
	ID          int64    `json:"id"`
	UUID        string   `json:"uuid"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Ephemeral   bool     `json:"ephemeral"`
	Status      string   `json:"status"` // offline, idle or active
	Labels      []string `json:"labels"`
}

const (
	listPageSize = 50
	listMaxPages = 200 // 10,000 runners; a stop against a server that never ends a list
)

// List returns the runners at the configured scope that the scope itself owns
// (not those it merely sees). It follows the pages.
func (c *Client) List(ctx context.Context) ([]RunnerInfo, error) {
	var all []RunnerInfo
	for page := 1; page <= listMaxPages; page++ {
		var batch []RunnerInfo
		path := fmt.Sprintf("%s?page=%d&limit=%d", c.runners, page, listPageSize)
		if err := c.do(ctx, http.MethodGet, path, nil, true, &batch); err != nil {
			return nil, fmt.Errorf("list runners: %w", err)
		}
		all = append(all, batch...)
		if len(batch) < listPageSize {
			return all, nil
		}
	}
	return nil, fmt.Errorf("list runners: more than %d runners", listPageSize*listMaxPages)
}

// Orphans returns the runners this configuration created and never removed:
// ephemeral, named forgejo.name and described by RunnerDescription. Run it only
// when no supervisor using this name is active, or it lists that one's live
// runner too. Two hosts must not share a name at one scope.
func (c *Client) Orphans(ctx context.Context) ([]RunnerInfo, error) {
	all, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []RunnerInfo
	for _, r := range all {
		if r.Ephemeral && r.Name == c.name && r.Description == RunnerDescription {
			out = append(out, r)
		}
	}
	return out, nil
}

// VerifyAccess checks that the token can register and delete runners at the
// configured scope by creating a runner and deleting it again. A failed delete
// leaves an ephemeral runner behind, which is reported in the error.
func (c *Client) VerifyAccess(ctx context.Context) error {
	r, err := c.Register(ctx)
	if err != nil {
		return err
	}
	if err := c.Delete(ctx, r); err != nil {
		return fmt.Errorf("the token can register runners but not delete them (runner %d was left behind): %w", r.ID, err)
	}
	return nil
}

// HTTPError is a non-2xx response from Forgejo.
type HTTPError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

// do sends a request below c.base. The token is attached only when auth is
// true and never appears in errors.
func (c *Client) do(ctx context.Context, method, path string, in any, auth bool, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "token "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return redact(err, c.token)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Message: errorMessage(data)}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: parse response: %w", method, path, err)
		}
	}
	return nil
}

// errorMessage extracts Forgejo's {"message": "..."} or a short body excerpt.
func errorMessage(data []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &e) == nil && e.Message != "" {
		return e.Message
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// redact removes the token from a transport error, in case a proxy or
// library echoes request headers.
func redact(err error, token string) error {
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "[redacted]"))
}
