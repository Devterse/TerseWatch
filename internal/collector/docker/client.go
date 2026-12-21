package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ErrMethodNotAllowed is returned by the GET-only transport for any request
// that is not a GET. The request never reaches the network.
var ErrMethodNotAllowed = errors.New("docker: only GET requests are allowed")

// maxBody bounds every Engine API response read into memory.
const maxBody = 4 << 20

// getOnlyTransport refuses every non-GET request before it is sent
// (CLAUDE.md: Docker API is GET-only through a socket proxy).
type getOnlyTransport struct{ base http.RoundTripper }

func (t getOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%w (got %s %s)", ErrMethodNotAllowed, req.Method, req.URL.Path)
	}
	return t.base.RoundTrip(req)
}

// newHTTPClient builds a small, GET-only HTTP client for the socket proxy.
func newHTTPClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil, // talk to the socket proxy directly
		DialContext:           (&net.Dialer{Timeout: timeout}).DialContext,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   2,
		MaxConnsPerHost:       2,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Transport: getOnlyTransport{base: tr},
		Timeout:   2 * timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("docker: redirects are not followed")
		},
	}
}

// baseURL converts docker.host (tcp://h:p, http://h:p, https://h:p) to an
// http(s) base URL. The raw unix socket is refused: a GET-only proxy is required.
func baseURL(host string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(host))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("docker.host %q: expected tcp://host:port or http(s)://host:port", host)
	}
	switch u.Scheme {
	case "tcp", "http":
		u.Scheme = "http"
	case "https":
	default:
		return "", fmt.Errorf("docker.host %q: scheme %q not supported (use a GET-only socket proxy over tcp/http)", host, u.Scheme)
	}
	u.User = nil
	return strings.TrimRight(u.String(), "/"), nil
}

// engine is the narrow Engine API surface the collectors use. Plain net/http
// is used instead of the moby SDK: we need three GET endpoints, the SDK's
// transport would have to be wrapped anyway, and it pulls in far more code
// and memory than the resource target (<50MB) warrants.
type engine interface {
	Ping(ctx context.Context) error
	// ListContainers lists all containers, or only those with the given
	// exact names when names is non-empty.
	ListContainers(ctx context.Context, names []string) ([]containerSummary, error)
	Inspect(ctx context.Context, id string) (containerInspect, error)
	Stats(ctx context.Context, id string) (containerStats, error)
}

type httpEngine struct {
	base string
	hc   *http.Client
}

func (e *httpEngine) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+path, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", stripQuery(path), err)
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, maxBody)
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(body, 512))
		return fmt.Errorf("GET %s: status %d: %s", stripQuery(path), resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, body)
		return nil
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return fmt.Errorf("GET %s: decode: %w", stripQuery(path), err)
	}
	return nil
}

func stripQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

func (e *httpEngine) Ping(ctx context.Context) error { return e.get(ctx, "/_ping", nil) }

// ListContainers lists containers, stopped ones included (all=1). With
// names, the daemon filters by exact name (filters={"name":["^/n$",...]}:
// the Engine API name filter is an unanchored regular expression, so each
// name is quoted and anchored), so a host with many unrelated containers
// does not send them all on every tick.
func (e *httpEngine) ListContainers(ctx context.Context, names []string) ([]containerSummary, error) {
	path, err := listPath(names)
	if err != nil {
		return nil, err
	}
	var out []containerSummary
	err = e.get(ctx, path, &out)
	return out, err
}

func listPath(names []string) (string, error) {
	const base = "/containers/json?all=1"
	if len(names) == 0 {
		return base, nil
	}
	exprs := make([]string, len(names))
	for i, n := range names {
		exprs[i] = "^/" + regexp.QuoteMeta(n) + "$"
	}
	f, err := json.Marshal(map[string][]string{"name": exprs})
	if err != nil {
		return "", fmt.Errorf("encode list filter: %w", err)
	}
	return base + "&filters=" + url.QueryEscape(string(f)), nil
}

func (e *httpEngine) Inspect(ctx context.Context, id string) (containerInspect, error) {
	var out containerInspect
	err := e.get(ctx, "/containers/"+url.PathEscape(id)+"/json", &out)
	return out, err
}

// Stats uses stream=false&one-shot=true: a single sample without the daemon's
// 1s wait; CPU% is computed from our own previous sample.
func (e *httpEngine) Stats(ctx context.Context, id string) (containerStats, error) {
	var out containerStats
	err := e.get(ctx, "/containers/"+url.PathEscape(id)+"/stats?stream=false&one-shot=true", &out)
	return out, err
}

// --- Engine API JSON subsets ---

type containerSummary struct {
	ID    string   `json:"Id"`
	Names []string `json:"Names"`
	State string   `json:"State"`
}

type containerInspect struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	Image        string `json:"Image"` // image ID (sha256:...)
	RestartCount int    `json:"RestartCount"`
	State        struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status        string `json:"Status"`
			FailingStreak int    `json:"FailingStreak"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image string `json:"Image"` // image reference (repo:tag)
	} `json:"Config"`
}

type containerStats struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs  uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}
