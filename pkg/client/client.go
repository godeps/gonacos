package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultNamespace = "public"
	DefaultGroup     = "DEFAULT_GROUP"
	DefaultTimeout   = 10 * time.Second
	defaultMaxBody   = 16 << 20
)

var (
	ErrNotFound     = errors.New("gonacos client: configuration not found")
	ErrUnauthorized = errors.New("gonacos client: authentication required or expired")
	ErrForbidden    = errors.New("gonacos client: access denied")
)

// Options controls one independent client. New does not make network requests.
// Token and Username/Password are alternative authentication methods. With
// username/password authentication, the client logs in lazily and obtains a new
// token shortly before its current token expires. A rejected login token is
// discarded for the next call; the failed request is never replayed. Static
// tokens are not renewed.
type Options struct {
	ServerURL        string
	Token            string
	Username         string
	Password         string
	Timeout          time.Duration
	HTTPClient       *http.Client
	MaxResponseBytes int64
}

// ConfigKey identifies a configuration. An empty namespace or group uses the
// GoNacos defaults; DataID is required.
type ConfigKey struct {
	NamespaceID string
	GroupName   string
	DataID      string
}

// Config is the configuration content and metadata returned to an application.
// Type describes the content; it does not cause the client to execute or parse it.
type Config struct {
	Key              ConfigKey
	Content          string
	Type             string
	MD5              string
	LastModified     int64
	Beta             bool
	EncryptedDataKey string
}

// APIError reports status codes without including the server's response body,
// message, credentials, or configuration values. errors.Is recognizes the three
// exported sentinel errors even when GoNacos returns an error in HTTP 200.
type APIError struct {
	StatusCode int
	Code       int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gonacos client: server returned HTTP %d (code %d)", e.StatusCode, e.Code)
}

func (e *APIError) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.StatusCode == http.StatusNotFound || e.Code == http.StatusNotFound
	case ErrUnauthorized:
		return e.StatusCode == http.StatusUnauthorized || e.Code == http.StatusUnauthorized
	case ErrForbidden:
		return e.StatusCode != http.StatusUnauthorized && (e.StatusCode == http.StatusForbidden || e.Code == http.StatusForbidden)
	}
	return false
}

// requestError preserves cancellation and transport errors for errors.Is/As,
// while its default string deliberately does not echo the request URL or body.
type requestError struct{ cause error }

func (e *requestError) Error() string {
	switch {
	case errors.Is(e.cause, context.Canceled):
		return "gonacos client: request canceled"
	case errors.Is(e.cause, context.DeadlineExceeded):
		return "gonacos client: request timed out"
	default:
		return "gonacos client: HTTP request failed"
	}
}

func (e *requestError) Unwrap() error { return e.cause }

// Client is safe for concurrent use. Each client owns its authentication state;
// credentials are sent in the login request body or Authorization header only.
type Client struct {
	base      url.URL
	http      *http.Client
	maxBody   int64
	username  string
	password  string
	loginGate chan struct{}
	tokenMu   sync.RWMutex
	token     string
	refreshAt time.Time
}

func New(opts Options) (*Client, error) {
	u, err := url.Parse(opts.ServerURL)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("gonacos client: ServerURL must be an absolute HTTP or HTTPS URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("gonacos client: ServerURL must not contain credentials, a query, or a fragment")
	}
	if opts.Timeout < 0 || opts.MaxResponseBytes < 0 {
		return nil, errors.New("gonacos client: timeout and response size limit must not be negative")
	}
	if opts.MaxResponseBytes == math.MaxInt64 {
		return nil, errors.New("gonacos client: response size limit is too large")
	}
	if opts.Token != "" && !validToken(opts.Token) {
		return nil, errors.New("gonacos client: invalid access token format")
	}
	if opts.Token != "" && (opts.Username != "" || opts.Password != "") {
		return nil, errors.New("gonacos client: choose a token or username/password authentication")
	}
	if (opts.Username == "") != (opts.Password == "") {
		return nil, errors.New("gonacos client: username and password must be supplied together")
	}
	// Copy the HTTP client so defaults and redirect handling cannot mutate the
	// caller's client. A custom transport, cookie jar, and timeout are retained.
	hc := &http.Client{}
	if opts.HTTPClient != nil {
		*hc = *opts.HTTPClient
	}
	if opts.Timeout > 0 {
		hc.Timeout = opts.Timeout
	} else if hc.Timeout <= 0 {
		hc.Timeout = DefaultTimeout
	}
	originalRedirect := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.User != nil || req.URL.Scheme != u.Scheme || !strings.EqualFold(req.URL.Host, u.Host) {
			return errors.New("gonacos client: redirect to another origin is not allowed")
		}
		if len(via) >= 10 {
			return errors.New("gonacos client: too many redirects")
		}
		if originalRedirect != nil {
			return originalRedirect(req, via)
		}
		return nil
	}
	limit := opts.MaxResponseBytes
	if limit == 0 {
		limit = defaultMaxBody
	}
	// Keep encoded path separators intact for reverse proxies that use them
	// in a mount prefix. Trimming the decoded path would change that prefix.
	prefix := strings.TrimRight(u.EscapedPath(), "/")
	u.Path, _ = url.PathUnescape(prefix)
	u.RawPath = prefix
	return &Client{
		base: *u, http: hc, maxBody: limit,
		username: opts.Username, password: opts.Password,
		token: opts.Token, loginGate: make(chan struct{}, 1),
	}, nil
}

// Get returns the configuration visible to this client, including an applicable
// beta release. It does not fall back to a different namespace on an error.
func (c *Client) Get(ctx context.Context, key ConfigKey) (Config, error) {
	key, err := normalizeKey(key)
	if err != nil {
		return Config{}, err
	}
	var data struct {
		ResultCode       int    `json:"resultCode"`
		ErrorCode        int    `json:"errorCode"`
		Content          string `json:"content"`
		ContentType      string `json:"contentType"`
		MD5              string `json:"md5"`
		LastModified     int64  `json:"lastModified"`
		Beta             bool   `json:"beta"`
		EncryptedDataKey string `json:"encryptedDataKey"`
	}
	if err := c.request(ctx, http.MethodGet, "/v3/client/cs/config", key.values(), &data); err != nil {
		return Config{}, err
	}
	if data.ErrorCode != 0 || data.ResultCode != http.StatusOK {
		code := data.ErrorCode
		if code == 0 {
			code = data.ResultCode
		}
		return Config{}, &APIError{StatusCode: http.StatusOK, Code: code}
	}
	return Config{
		Key: key, Content: data.Content, Type: data.ContentType,
		MD5: data.MD5, LastModified: data.LastModified, Beta: data.Beta,
		EncryptedDataKey: data.EncryptedDataKey,
	}, nil
}

// Publish creates or replaces one configuration through the console API. The
// server decides whether the authenticated identity has write permission.
func (c *Client) Publish(ctx context.Context, config Config) error {
	key, err := normalizeKey(config.Key)
	if err != nil {
		return err
	}
	values := key.values()
	values.Set("content", config.Content)
	values.Set("type", config.Type)
	if config.EncryptedDataKey != "" {
		values.Set("encryptedDataKey", config.EncryptedDataKey)
	}
	var accepted bool
	if err := c.request(ctx, http.MethodPost, "/v3/console/cs/config", values, &accepted); err != nil {
		return err
	}
	if !accepted {
		return errors.New("gonacos client: configuration was not published")
	}
	return nil
}

func (c *Client) Delete(ctx context.Context, key ConfigKey) error {
	key, err := normalizeKey(key)
	if err != nil {
		return err
	}
	var accepted bool
	if err := c.request(ctx, http.MethodDelete, "/v3/console/cs/config", key.values(), &accepted); err != nil {
		return err
	}
	if !accepted {
		return errors.New("gonacos client: configuration was not deleted")
	}
	return nil
}

func normalizeKey(key ConfigKey) (ConfigKey, error) {
	key.NamespaceID = strings.TrimSpace(key.NamespaceID)
	key.GroupName = strings.TrimSpace(key.GroupName)
	key.DataID = strings.TrimSpace(key.DataID)
	if key.DataID == "" {
		return ConfigKey{}, errors.New("gonacos client: DataID is required")
	}
	if strings.ContainsAny(key.NamespaceID+key.GroupName+key.DataID, "\x00\r\n") {
		return ConfigKey{}, errors.New("gonacos client: configuration identifiers contain a control character")
	}
	if key.NamespaceID == "" {
		key.NamespaceID = DefaultNamespace
	}
	if key.GroupName == "" {
		key.GroupName = DefaultGroup
	}
	return key, nil
}

func (key ConfigKey) values() url.Values {
	return url.Values{"namespaceId": {key.NamespaceID}, "groupName": {key.GroupName}, "dataId": {key.DataID}}
}

func (c *Client) request(ctx context.Context, method, path string, values url.Values, out any) error {
	if ctx == nil {
		return errors.New("gonacos client: context must not be nil")
	}
	token, err := c.accessToken(ctx)
	if err != nil {
		return err
	}
	err = c.send(ctx, method, path, values, token, out)
	if c.username != "" && errors.Is(err, ErrUnauthorized) {
		// Do not replay a failed request: the caller decides whether to retry.
		// A concurrent request may already have obtained a replacement token.
		c.tokenMu.Lock()
		if c.token == token {
			c.token = ""
			c.refreshAt = time.Time{}
		}
		c.tokenMu.Unlock()
	}
	return err
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.tokenMu.RLock()
	token, refreshAt := c.token, c.refreshAt
	c.tokenMu.RUnlock()
	if c.username == "" || (token != "" && time.Now().Before(refreshAt)) {
		return token, nil
	}
	// A context-aware gate avoids a second login per concurrent reader without
	// making a canceled caller wait for another caller's network timeout.
	select {
	case c.loginGate <- struct{}{}:
		defer func() { <-c.loginGate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	c.tokenMu.RLock()
	token, refreshAt = c.token, c.refreshAt
	c.tokenMu.RUnlock()
	if token != "" && time.Now().Before(refreshAt) {
		return token, nil
	}
	var data struct {
		AccessToken string `json:"accessToken"`
		TokenTTL    int64  `json:"tokenTtl"`
	}
	form := url.Values{"username": {c.username}, "password": {c.password}}
	if err := c.send(ctx, http.MethodPost, "/v3/auth/user/login", form, "", &data); err != nil {
		return "", err
	}
	if !validToken(data.AccessToken) || data.TokenTTL <= 0 || data.TokenTTL > 365*24*60*60 {
		return "", errors.New("gonacos client: invalid login response")
	}
	lifetime := time.Duration(data.TokenTTL) * time.Second
	margin := lifetime / 10
	if margin > 30*time.Second {
		margin = 30 * time.Second
	}
	c.tokenMu.Lock()
	c.token = data.AccessToken
	c.refreshAt = time.Now().Add(lifetime - margin)
	c.tokenMu.Unlock()
	return data.AccessToken, nil
}

func validToken(token string) bool {
	if token == "" {
		return false
	}
	for _, ch := range token {
		if ch <= ' ' || ch >= 127 {
			return false
		}
	}
	return true
}

func (c *Client) send(ctx context.Context, method, path string, values url.Values, token string, out any) error {
	u := c.base
	u.RawPath = u.EscapedPath() + path
	u.Path += path
	var body io.Reader
	if method == http.MethodGet {
		u.RawQuery = values.Encode()
	} else {
		body = strings.NewReader(values.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return errors.New("gonacos client: cannot construct HTTP request")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &requestError{cause: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return &requestError{cause: err}
	}
	if int64(len(raw)) > c.maxBody {
		return errors.New("gonacos client: response exceeds size limit")
	}
	var envelope struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	decodeErr := json.Unmarshal(raw, &envelope)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := resp.StatusCode
		if decodeErr == nil && envelope.Code != nil && *envelope.Code != 0 {
			code = *envelope.Code
		}
		return &APIError{StatusCode: resp.StatusCode, Code: code}
	}
	if decodeErr != nil || envelope.Code == nil {
		return errors.New("gonacos client: invalid response envelope")
	}
	if *envelope.Code != 0 {
		return &APIError{StatusCode: resp.StatusCode, Code: *envelope.Code}
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" || json.Unmarshal(envelope.Data, out) != nil {
		return errors.New("gonacos client: invalid response data")
	}
	return nil
}
