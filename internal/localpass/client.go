package localpass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credentials are the instance and the personal token of the CLI. The
// environment variables SAYSO_URL and SAYSO_TOKEN win over the file.
type Credentials struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	Login string `json:"login"`
}

// ConfigDir is the folder of the CLI files: $XDG_CONFIG_HOME/sayso, else
// ~/.config/sayso.
func ConfigDir() (string, error) {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "sayso"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "sayso"), nil
}

func credentialsPath() (string, error) {
	d, err := ConfigDir()
	return filepath.Join(d, "credentials.json"), err
}

// LoadCredentials reads the credentials file and applies the environment.
func LoadCredentials() (Credentials, error) {
	var c Credentials
	p, err := credentialsPath()
	if err != nil {
		return c, err
	}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			return c, fmt.Errorf("%s: %w", p, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	if v := os.Getenv("SAYSO_URL"); v != "" {
		c.URL = v
	}
	if v := os.Getenv("SAYSO_TOKEN"); v != "" {
		c.Token = v
	}
	c.URL = strings.TrimRight(c.URL, "/")
	if c.URL == "" || c.Token == "" {
		return c, errors.New("not signed in: run sayso login --url <instance>, or set SAYSO_URL and SAYSO_TOKEN")
	}
	return c, nil
}

// SaveCredentials writes the credentials file, readable only by the user.
func SaveCredentials(c Credentials) error {
	p, err := credentialsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(p, b, 0o600)
}

func writeAtomic(p string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// Client calls the Sayso API with a personal token.
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// APIError is an error answer of the API.
type APIError struct {
	Status int
	Detail string
}

func (e *APIError) Error() string {
	if e.Status == http.StatusUnauthorized {
		return e.Detail + " (run sayso login)"
	}
	return fmt.Sprintf("%s (status %d)", e.Detail, e.Status)
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

// do sends a request and decodes a JSON answer into out. It returns the
// response headers and the status.
func (c *Client) do(ctx context.Context, method, path string, headers map[string]string, in, out any) (http.Header, int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.http().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified {
		return res.Header, res.StatusCode, nil
	}
	if res.StatusCode >= 400 {
		var p struct {
			Detail string `json:"detail"`
			Title  string `json:"title"`
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(raw, &p) != nil || p.Detail == "" {
			p.Detail = strings.TrimSpace(string(raw))
			if p.Detail == "" {
				p.Detail = p.Title
			}
		}
		return res.Header, res.StatusCode, &APIError{Status: res.StatusCode, Detail: p.Detail}
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			return res.Header, res.StatusCode, err
		}
	}
	return res.Header, res.StatusCode, nil
}

// Branch is the answer of the branch lookup.
type Branch struct {
	Repository    string `json:"repository"`
	Mode          string `json:"mode"`
	DefaultBranch string `json:"default_branch"`
	PullRequest   int    `json:"pull_request"`
	BaseRef       string `json:"base_ref"`
}

func (c *Client) Branch(ctx context.Context, repo, branch string) (Branch, error) {
	var b Branch
	_, _, err := c.do(ctx, http.MethodGet, "/api/v1/local/branch?"+url.Values{"repository": {repo}, "branch": {branch}}.Encode(), nil, nil, &b)
	return b, err
}

// Finding is one finding of a pack ledger or a result.
type Finding struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	Path        string `json:"path"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	PreExisting bool   `json:"pre_existing"`
	Blocking    bool   `json:"blocking"`
}

// Pack is the local pack.
type Pack struct {
	Repository           string   `json:"repository"`
	Mode                 string   `json:"mode"`
	BaseSHA              string   `json:"base_sha"`
	PullRequest          int      `json:"pull_request"`
	ContractVersion      string   `json:"contract_version"`
	GlobalVersion        string   `json:"global_version"`
	RepositoryVersion    string   `json:"repository_version"`
	Execution            bool     `json:"execution"`
	ChallengeMinSeverity string   `json:"challenge_min_severity"`
	Ignore               []string `json:"ignore"`
	Nits                 string   `json:"nits"`
	Block                bool     `json:"block"`
	Skill                struct {
		Source  string            `json:"source"`
		Name    string            `json:"name"`
		Version string            `json:"version"`
		Commit  string            `json:"commit"`
		Path    string            `json:"path"`
		Files   map[string]string `json:"files"`
	} `json:"skill"`
	Stages map[string]struct {
		Text   string `json:"text"`
		SHA256 string `json:"sha256"`
	} `json:"stages"`
	Ledger   []Finding `json:"ledger"`
	Warnings []string  `json:"warnings"`
	SHA256   string    `json:"sha256"`
}

// Pack reads the local pack. With etag, a pack that did not change gives
// changed false and no pack.
func (c *Client) Pack(ctx context.Context, repo, base string, pull int, etag string) (*Pack, bool, error) {
	q := url.Values{"repository": {repo}, "base": {base}}
	if pull > 0 {
		q.Set("pull_request", fmt.Sprint(pull))
	}
	h := map[string]string{}
	if etag != "" {
		h["If-None-Match"] = `"` + etag + `"`
	}
	var p Pack
	_, status, err := c.do(ctx, http.MethodGet, "/api/v1/local/pack?"+q.Encode(), h, nil, &p)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotModified {
		return nil, false, nil
	}
	return &p, true, nil
}

// EarlyRequest is a request for an early review.
type EarlyRequest struct {
	Repository  string `json:"repository"`
	BaseSHA     string `json:"base_sha"`
	TreeSHA     string `json:"tree_sha"`
	Patch       []byte `json:"patch"`
	PatchSHA256 string `json:"patch_sha256"`
	Title       string `json:"title"`
	PreviousID  string `json:"previous_id,omitempty"`
	Branch      string `json:"branch,omitempty"`
}

func (c *Client) RequestEarly(ctx context.Context, key string, in EarlyRequest) (string, string, error) {
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_, _, err := c.do(ctx, http.MethodPost, "/api/v1/service/early-reviews", map[string]string{"Idempotency-Key": key}, in, &out)
	return out.ID, out.Status, err
}

// Result is the state and result of an early review.
type Result struct {
	ID          string    `json:"id"`
	Repository  string    `json:"repository"`
	PullRequest int       `json:"pull_request"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason"`
	WaitsFor    string    `json:"waits_for"`
	Verdict     string    `json:"verdict"`
	Risk        string    `json:"risk"`
	RoundURL    string    `json:"round_url"`
	Findings    []Finding `json:"findings"`
	Posted      *struct {
		PullRequest int    `json:"pull_request"`
		HeadSHA     string `json:"head_sha"`
	} `json:"posted"`
}

func (c *Client) Early(ctx context.Context, id string) (Result, error) {
	var r Result
	_, _, err := c.do(ctx, http.MethodGet, "/api/v1/service/early-reviews/"+url.PathEscape(id), nil, nil, &r)
	return r, err
}
