package qbit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Torrent struct {
	Hash      string  `json:"hash"`
	Name      string  `json:"name"`
	Size      int64   `json:"size"`
	Progress  float64 `json:"progress"`
	Dlspeed   int64   `json:"dlspeed"`
	Upspeed   int64   `json:"upspeed"`
	State     string  `json:"state"`
	Ratio     float64 `json:"ratio"`
	Tags      string  `json:"tags"`
	SeqDl     bool    `json:"seq_dl"`
	Category  string  `json:"category"`
	SavePath  string  `json:"save_path"`
	AddedOn   int64   `json:"added_on"`
	NumSeeds  int     `json:"num_seeds"`
	NumLeechs int     `json:"num_leechs"`
}

func (t *Torrent) TagList() []string {
	if t.Tags == "" {
		return nil
	}
	raw := strings.Split(t.Tags, ",")
	tags := make([]string, 0, len(raw))
	for _, tag := range raw {
		if tr := strings.TrimSpace(tag); tr != "" {
			tags = append(tags, tr)
		}
	}
	return tags
}

func (t *Torrent) HasTag(tag string) bool {
	for _, tg := range t.TagList() {
		if strings.EqualFold(tg, tag) {
			return true
		}
	}
	return false
}

type Client struct {
	baseURL    string
	username   string
	password   string
	httpClient *http.Client
	mu         sync.Mutex
	isLoggedIn bool
}

func normalizeURL(rawURL string) string {
	clean := strings.TrimRight(rawURL, "/")
	if strings.HasPrefix(clean, "http://localhost:") {
		return "http://127.0.0.1:" + clean[len("http://localhost:"):]
	}
	if strings.HasPrefix(clean, "https://localhost:") {
		return "https://127.0.0.1:" + clean[len("https://localhost:"):]
	}
	return clean
}

func NewClient(baseURL, username, password string) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}

	cleanURL := normalizeURL(baseURL)

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        50,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}

	return &Client{
		baseURL:  cleanURL,
		username: username,
		password: password,
		httpClient: &http.Client{
			Jar:       jar,
			Timeout:   15 * time.Second,
			Transport: transport,
		},
	}, nil
}

func (c *Client) credentialsSnapshot() (baseURL, username, password string, loggedIn bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.baseURL, c.username, c.password, c.isLoggedIn
}

func (c *Client) UpdateCredentials(baseURL, username, password string) {
	normalized := normalizeURL(baseURL)
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.baseURL != normalized || c.username != username || c.password != password {
		c.baseURL = normalized
		c.username = username
		c.password = password
		c.isLoggedIn = false
	}
}

func (c *Client) Login(ctx context.Context) error {
	baseURL, username, password, _ := c.credentialsSnapshot()

	loginURL := fmt.Sprintf("%s/api/v2/auth/login", baseURL)

	data := url.Values{}
	data.Set("username", username)
	data.Set("password", password)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, strings.NewReader(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", baseURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.mu.Lock()
		c.isLoggedIn = false
		c.mu.Unlock()
		return fmt.Errorf("qBittorrent connection failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	respStr := strings.TrimSpace(string(body))

	// qBittorrent returns 200 "Ok.", 200 "", or 204 No Content on success
	// It returns 200 "Fails.", 401, or 403 on invalid credentials
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || respStr == "Fails." {
		c.mu.Lock()
		c.isLoggedIn = false
		c.mu.Unlock()
		return fmt.Errorf("invalid qBittorrent username or password")
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		c.mu.Lock()
		c.isLoggedIn = false
		c.mu.Unlock()
		return fmt.Errorf("login failed with status %d: %s", resp.StatusCode, respStr)
	}

	c.mu.Lock()
	c.isLoggedIn = true
	c.mu.Unlock()
	return nil
}

func (c *Client) ensureAuth(ctx context.Context) error {
	_, _, _, loggedIn := c.credentialsSnapshot()
	if !loggedIn {
		return c.Login(ctx)
	}
	return nil
}

func (c *Client) GetTorrents(ctx context.Context, category string) ([]Torrent, error) {
	return c.getTorrents(ctx, category, true)
}

func (c *Client) getTorrents(ctx context.Context, category string, retry bool) ([]Torrent, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}

	baseURL, _, _, _ := c.credentialsSnapshot()
	reqURL := fmt.Sprintf("%s/api/v2/torrents/info", baseURL)
	if category != "" {
		reqURL += "?category=" + url.QueryEscape(category)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		if !retry {
			return nil, fmt.Errorf("failed to get torrents: unauthorized (status %d)", resp.StatusCode)
		}
		if err := c.Login(ctx); err != nil {
			return nil, err
		}
		return c.getTorrents(ctx, category, false)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get torrents: status %d", resp.StatusCode)
	}

	var torrents []Torrent
	if err := json.NewDecoder(resp.Body).Decode(&torrents); err != nil {
		return nil, fmt.Errorf("failed to decode torrent list: %w", err)
	}

	return torrents, nil
}

func (c *Client) AddTorrent(ctx context.Context, torrentURL, category, savePath string, tags []string, seqDl bool) error {
	return c.addTorrent(ctx, torrentURL, category, savePath, tags, seqDl, true)
}

func (c *Client) addTorrent(ctx context.Context, torrentURL, category, savePath string, tags []string, seqDl, retry bool) error {
	if err := c.ensureAuth(ctx); err != nil {
		return err
	}

	baseURL, _, _, _ := c.credentialsSnapshot()
	addURL := fmt.Sprintf("%s/api/v2/torrents/add", baseURL)

	data := url.Values{}
	data.Set("urls", torrentURL)
	if category != "" {
		data.Set("category", category)
	}
	if savePath != "" {
		data.Set("savepath", savePath)
	}
	if len(tags) > 0 {
		data.Set("tags", strings.Join(tags, ","))
	}
	data.Set("paused", "false")
	if seqDl {
		data.Set("sequentialDownload", "true")
		data.Set("firstLastPiecePrio", "true")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addURL, strings.NewReader(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", baseURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		if !retry {
			return fmt.Errorf("failed to add torrent: unauthorized (status %d)", resp.StatusCode)
		}
		if err := c.Login(ctx); err != nil {
			return err
		}
		return c.addTorrent(ctx, torrentURL, category, savePath, tags, seqDl, false)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to add torrent (%d): %s", resp.StatusCode, string(body))
	}

	return nil
}

func (c *Client) DeleteTorrent(ctx context.Context, hash string, deleteFiles bool) error {
	return c.deleteTorrent(ctx, hash, deleteFiles, true)
}

func (c *Client) deleteTorrent(ctx context.Context, hash string, deleteFiles, retry bool) error {
	if err := c.ensureAuth(ctx); err != nil {
		return err
	}

	baseURL, _, _, _ := c.credentialsSnapshot()
	delURL := fmt.Sprintf("%s/api/v2/torrents/delete", baseURL)

	data := url.Values{}
	data.Set("hashes", hash)
	data.Set("deleteFiles", fmt.Sprintf("%t", deleteFiles))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, delURL, strings.NewReader(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", baseURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		if !retry {
			return fmt.Errorf("failed to delete torrent: unauthorized (status %d)", resp.StatusCode)
		}
		if err := c.Login(ctx); err != nil {
			return err
		}
		return c.deleteTorrent(ctx, hash, deleteFiles, false)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to delete torrent (%d): %s", resp.StatusCode, string(body))
	}

	return nil
}

func (c *Client) ToggleSequentialDownload(ctx context.Context, hash string) error {
	return c.toggleSequentialDownload(ctx, hash, true)
}

func (c *Client) toggleSequentialDownload(ctx context.Context, hash string, retry bool) error {
	if err := c.ensureAuth(ctx); err != nil {
		return err
	}

	baseURL, _, _, _ := c.credentialsSnapshot()
	toggleURL := fmt.Sprintf("%s/api/v2/torrents/toggleSequentialDownload", baseURL)

	data := url.Values{}
	data.Set("hashes", hash)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, toggleURL, strings.NewReader(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", baseURL)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		if !retry {
			return fmt.Errorf("failed to toggle sequential download: unauthorized (status %d)", resp.StatusCode)
		}
		if err := c.Login(ctx); err != nil {
			return err
		}
		return c.toggleSequentialDownload(ctx, hash, false)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to toggle sequential download (%d): %s", resp.StatusCode, string(body))
	}

	return nil
}

func (c *Client) CheckHealth(ctx context.Context) (string, error) {
	return c.checkHealth(ctx, true)
}

func (c *Client) checkHealth(ctx context.Context, retry bool) (string, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return "", err
	}

	baseURL, _, _, _ := c.credentialsSnapshot()
	verURL := fmt.Sprintf("%s/api/v2/app/version", baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verURL, nil)
	if err != nil {
		return "", err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		if !retry {
			return "", fmt.Errorf("health check unauthorized (status %d)", resp.StatusCode)
		}
		if err := c.Login(ctx); err != nil {
			return "", err
		}
		return c.checkHealth(ctx, false)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("health check status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(body)), nil
}
