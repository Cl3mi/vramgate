package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// HubFile describes one file of a pinned model revision.
type HubFile struct {
	Path   string
	Size   int64
	SHA256 string // content SHA-256; set for LFS files
	BlobID string // git blob SHA-1; identifies the content of non-LFS files
}

// Hub is a source of model files. HFClient implements it for the Hugging Face Hub.
// repo and revision come from a validated catalog.
type Hub interface {
	ListFiles(ctx context.Context, repo, revision string) ([]HubFile, error)
	// Open streams the file starting at offset. It returns the offset the
	// stream actually starts at: offset if the server honoured the range,
	// otherwise 0.
	Open(ctx context.Context, repo, revision, path string, offset int64) (io.ReadCloser, int64, error)
}

// HFClient talks to the Hugging Face Hub (or a mirror with the same API).
type HFClient struct {
	base    *url.URL
	baseErr error
	token   string
	http    *http.Client
}

// NewHFClient returns a client for the hub at baseURL. The client honours
// HTTPS_PROXY/NO_PROXY and SSL_CERT_FILE, as corporate networks require.
func NewHFClient(baseURL, token string) *HFClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Second
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err == nil && (base.Scheme == "" || base.Host == "") {
		err = fmt.Errorf("invalid hub URL %q", baseURL)
	}
	if err == nil && base.Scheme != "https" && !isLoopbackHost(base.Hostname()) {
		err = fmt.Errorf("hub endpoint %q must use https", baseURL)
	}
	return &HFClient{base: base, baseErr: err, token: token, http: &http.Client{Transport: tr}}
}

// isLoopbackHost reports whether host is localhost or a loopback address, the
// only places a plain-http hub (tests, local mirrors) is acceptable.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// escapeRepo escapes each segment of a repo id ("org/name").
func escapeRepo(repo string) string {
	segs := strings.Split(repo, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	OID  string `json:"oid"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// ListFiles lists every file of repo at revision.
func (c *HFClient) ListFiles(ctx context.Context, repo, revision string) ([]HubFile, error) {
	if c.baseErr != nil {
		return nil, c.baseErr
	}
	next := fmt.Sprintf("%s/api/models/%s/tree/%s?recursive=true", c.base.String(), escapeRepo(repo), url.PathEscape(revision))
	var files []HubFile
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("pagination loop at %s", next)
		}
		seen[next] = true
		resp, err := c.get(ctx, next, nil)
		if err != nil {
			return nil, err
		}
		var page []treeEntry
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode file list: %w", err)
		}
		for _, e := range page {
			if e.Type != "file" {
				continue
			}
			f := HubFile{Path: e.Path, Size: e.Size, BlobID: e.OID}
			if e.LFS != nil {
				f.SHA256 = e.LFS.OID
				f.Size = e.LFS.Size
			}
			files = append(files, f)
		}
		next, err = c.nextLink(resp.Header.Get("Link"))
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// Open streams one file of repo at revision, starting at offset.
func (c *HFClient) Open(ctx context.Context, repo, revision, path string, offset int64) (io.ReadCloser, int64, error) {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	if c.baseErr != nil {
		return nil, 0, c.baseErr
	}
	u := fmt.Sprintf("%s/%s/resolve/%s/%s", c.base.String(), escapeRepo(repo), url.PathEscape(revision), strings.Join(segs, "/"))
	hdr := http.Header{}
	if offset > 0 {
		hdr.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := c.get(ctx, u, hdr)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusPartialContent {
		return resp.Body, offset, nil
	}
	return resp.Body, 0, nil
}

func (c *HFClient) get(ctx context.Context, u string, hdr http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "vramgate")
	if c.token != "" {
		// net/http drops this header when a redirect leaves the hub's host (e.g. to the CDN).
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s: %s", u, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

// nextLink extracts the rel="next" URL from a Link header. It refuses links
// that leave the hub's origin, so the bearer token cannot be sent elsewhere.
func (c *HFClient) nextLink(header string) (string, error) {
	for _, part := range strings.Split(header, ",") {
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start, end := strings.Index(part, "<"), strings.Index(part, ">")
		if start < 0 || end <= start {
			return "", nil
		}
		ref, err := url.Parse(part[start+1 : end])
		if err != nil {
			return "", fmt.Errorf("invalid pagination link: %w", err)
		}
		link := c.base.ResolveReference(ref)
		if link.Scheme != c.base.Scheme || link.Host != c.base.Host {
			return "", fmt.Errorf("refusing pagination link to %s://%s (hub is %s://%s)", link.Scheme, link.Host, c.base.Scheme, c.base.Host)
		}
		return link.String(), nil
	}
	return "", nil
}
