// Package tnsapi provides a WebSocket client for TrueNAS Scale API.
package tnsapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/fenio/tns-csi/pkg/metrics"
	"k8s.io/klog/v2"
)

// TrueNAS API methods, query/option keys, and ACL values used in JSON-RPC calls.
const (
	methodAuthLoginWithAPIKey = "auth.login_with_api_key" //nolint:gosec // API method name, not a credential
	methodAuthLoginEx         = "auth.login_ex"
	loginResponseSuccess      = "SUCCESS"

	// errNameNotAuthenticated is reported by the storage API when the
	// WebSocket session is not (or no longer) authenticated.
	errNameNotAuthenticated = "ENOTAUTHENTICATED"

	filterFieldName = "name"
	filterFieldPath = "path"

	queryOptExtra            = "extra"
	queryOptUserProperties   = "user_properties"
	queryOptUserPropsUpdate  = "user_properties_update"
	queryOptFlat             = "flat"
	queryOptRetrieveChildren = "retrieve_children"
	queryOptProperties       = "properties"
	queryOptKey              = "key"

	aclTagKey      = "tag"
	aclTypeKey     = "type"
	aclFlagsKey    = "flags"
	aclPermsKey    = "perms"
	aclTypeAllow   = "ALLOW"
	aclBasic       = "BASIC"
	aclInherit     = "INHERIT"
	aclFullControl = "FULL_CONTROL"
)

// Static errors for client operations.
var (
	ErrAuthenticationRejected = errors.New("authentication failed: Storage system rejected API key - verify key is correct and not revoked in System Settings -> API Keys")
	// ErrLoginIncomplete means auth.login_ex answered with neither success nor a verdict on the key.
	ErrLoginIncomplete       = errors.New("login did not complete")
	ErrResponseIDMismatch    = errors.New("authentication response ID mismatch")
	ErrClientClosed          = errors.New("client is closed")
	ErrConnectionClosed      = errors.New("connection closed while waiting for response")
	ErrCloneFailed           = errors.New("clone operation returned false (unsuccessful)")
	ErrClonedDatasetNotFound = errors.New("cloned dataset not found after successful clone")
	ErrSubsystemNotFound     = errors.New("subsystem not found - ensure subsystem is pre-configured in TrueNAS")
	ErrMultipleSubsystems    = errors.New("multiple subsystems found with same NQN")
	ErrListSubsystemsFailed  = errors.New("failed to list NVMe-oF subsystems with all methods")
	ErrDatasetNotFound       = errors.New("dataset not found")
	ErrJobNotFound           = errors.New("job not found")
	ErrJobFailed             = errors.New("job failed")
	ErrJobAborted            = errors.New("job was aborted")

	// Deletion operation errors - TrueNAS API returned false (unsuccessful).
	ErrDatasetDeletionFailed           = errors.New("dataset deletion returned false (unsuccessful)")
	ErrDatasetDeletionUnconfirmed      = errors.New("dataset deletion was not confirmed")
	ErrNFSShareDeletionFailed          = errors.New("NFS share deletion returned false (unsuccessful)")
	ErrSubsystemDeletionFailed         = errors.New("NVMe-oF subsystem deletion returned false (unsuccessful)")
	ErrNamespaceDeletionFailed         = errors.New("NVMe-oF namespace deletion returned false (unsuccessful)")
	ErrSnapshotDeletionFailed          = errors.New("snapshot deletion returned false (unsuccessful)")
	ErrISCSITargetDeletionFailed       = errors.New("iSCSI target deletion returned false (unsuccessful)")
	ErrISCSIExtentDeletionFailed       = errors.New("iSCSI extent deletion returned false (unsuccessful)")
	ErrISCSITargetExtentDeletionFailed = errors.New("iSCSI target-extent deletion returned false (unsuccessful)")
	ErrSMBShareDeletionFailed          = errors.New("SMB share deletion returned false (unsuccessful)")
)

// Client is a storage API client using JSON-RPC 2.0 over WebSocket.
//
//nolint:govet // fieldalignment: struct field order optimized for readability over memory layout
type Client struct {
	mu            sync.Mutex
	closeOnce     sync.Once
	conn          *websocket.Conn
	pending       map[string]chan *Response
	closeCh       chan struct{}
	url           string
	apiKey        string
	username      string    // owner of apiKey; selects auth.login_ex when set
	connectedAt   time.Time // Track connection start time for metrics
	retryInterval time.Duration
	// pingInterval is how often pingLoop pings TrueNAS; pingTimeout is how long it
	// waits for the pong. After pingFailureLimit consecutive failures the connection
	// is closed so readLoop reconnects.
	pingInterval     time.Duration
	pingTimeout      time.Duration
	pingFailureLimit int
	// connectRetryDelays holds the wait before each NewClient connection attempt
	// (one entry per attempt; the first is normally 0). Tests shorten it.
	connectRetryDelays []time.Duration
	reqID              uint64
	maxRetries         int
	closed             bool
	reconnecting       bool
	skipTLSVerify      bool // Skip TLS certificate verification
	authGate           chan struct{}
	reconnectDone      chan struct{}
	readLimit          int64 // Max WebSocket message size accepted from TrueNAS, in bytes

	// reauthMu coordinates session re-authentication after ENOTAUTHENTICATED.
	// Concurrent calls wait on reauthDone and reuse a re-authentication that
	// completed after their request started.
	reauthMu      sync.Mutex
	reauthDone    chan struct{}
	reauthEpoch   uint64
	lastReauthErr error
}

// Request represents a storage API WebSocket request (JSON-RPC 2.0 format).
type Request struct {
	ID      string        `json:"id"`
	JSONRPC string        `json:"jsonrpc"`
	Method  string        `json:"method"`
	Params  []interface{} `json:"params,omitempty"`
}

// Response represents a storage API WebSocket response.
type Response struct {
	Error  *Error          `json:"error,omitempty"`
	ID     string          `json:"id"`
	Msg    string          `json:"msg,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Error represents a storage API error.
type Error struct {
	Data      *ErrorData `json:"data,omitempty"`
	ErrorName string     `json:"errname"`
	Reason    string     `json:"reason"`
	Type      string     `json:"type"`
	Message   string     `json:"message"`
	ErrorCode int        `json:"error"`
	Code      int        `json:"code"`
}

// ErrorData represents the structured error data from TrueNAS API responses.
//
//nolint:govet // fieldalignment: keeping fields in logical order for readability
type ErrorData struct {
	Error     int         `json:"error"`
	ErrorName string      `json:"errname"`
	Reason    string      `json:"reason"`
	Trace     *ErrorTrace `json:"trace,omitempty"`
	Extra     interface{} `json:"extra,omitempty"`
}

// ErrorTrace represents stack trace information from TrueNAS API errors.
type ErrorTrace struct {
	Class     string      `json:"class"`
	Frames    interface{} `json:"-"` // Stack frames (omitted from JSON)
	Formatted string      `json:"-"` // Formatted trace (omitted from JSON)
	Repr      string      `json:"repr"`
}

func (e *Error) Error() string {
	// Try storage API error format first (using top-level Reason field)
	if e.Reason != "" {
		return fmt.Sprintf("Storage API error [%s]: %s", e.ErrorName, e.Reason)
	}
	// Fallback to JSON-RPC 2.0 format with structured error data
	if e.Data != nil {
		// Try to format Data as JSON for better error messages
		if dataBytes, err := json.Marshal(e.Data); err == nil {
			return fmt.Sprintf("Storage API error %d: %s (data: %s)", e.Code, e.Message, string(dataBytes))
		}
		return fmt.Sprintf("Storage API error %d: %s (data: %v)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("Storage API error %d: %s", e.Code, e.Message)
}

// isAuthenticationError checks if an error is a permanent authentication failure.
// These include:
// - 401 (unauthorized/invalid API key)
// - Rejected API key errors
// - 500 errors during authentication (likely indicates broken auth endpoint, not transient)
// These should not be retried as they indicate configuration/server issues.
func isAuthenticationError(err error) bool {
	if err == nil {
		return false
	}

	// Check for explicit authentication errors
	if errors.Is(err, ErrAuthenticationRejected) {
		return true
	}

	// Check error message for authentication-related failures
	errMsg := err.Error()
	return strings.Contains(errMsg, "401") ||
		strings.Contains(errMsg, "invalid API key") ||
		strings.Contains(errMsg, "rejected API key") ||
		(strings.Contains(errMsg, "authentication failed") && strings.Contains(errMsg, "500"))
}

// DefaultReadLimit is the default maximum size, in bytes, of a single WebSocket message
// (one JSON-RPC response) the client accepts from TrueNAS. Larger responses fail the read
// and drop the connection.
const DefaultReadLimit int64 = 10 * 1024 * 1024

// ClientOption configures optional Client behavior.
type ClientOption func(*Client)

// WithReadLimit sets the maximum WebSocket message size, in bytes, accepted from TrueNAS.
// Raise it when legitimately large responses (e.g. ListVolumes/ListSnapshots across many
// volumes) exceed DefaultReadLimit. Values <= 0 keep the default.
func WithReadLimit(n int64) ClientOption {
	return func(c *Client) {
		if n > 0 {
			c.readLimit = n
		}
	}
}

// defaultConnectRetryDelays is the wait before each initial connection attempt.
// Five attempts over ~75s tolerate TrueNAS or the network coming up after the driver.
var defaultConnectRetryDelays = []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}

// WithConnectRetryDelays overrides the per-attempt waits used while establishing the
// initial connection in NewClient. The number of attempts equals len(delays); an empty
// list keeps the default.
func WithConnectRetryDelays(delays ...time.Duration) ClientOption {
	return func(c *Client) {
		if len(delays) > 0 {
			c.connectRetryDelays = delays
		}
	}
}

// WithAPIUsername sets the TrueNAS user that owns the API key. With it the client
// logs in with auth.login_ex (API_KEY_PLAIN); without it, it falls back to
// auth.login_with_api_key, which TrueNAS 27 deprecates and plans to remove.
func WithAPIUsername(username string) ClientOption {
	return func(c *Client) {
		c.username = strings.TrimSpace(username)
	}
}

// Keepalive defaults: a ping every 20s answered within 10s; three misses in a row
// (about a minute of silence) mean the peer is gone even if TCP still looks fine.
const (
	defaultPingInterval     = 20 * time.Second
	defaultPingTimeout      = 10 * time.Second
	defaultPingFailureLimit = 3
)

// WithKeepalive sets how often the client pings TrueNAS and how long it waits for the
// pong. Non-positive values keep the defaults.
func WithKeepalive(interval, timeout time.Duration) ClientOption {
	return func(c *Client) {
		if interval > 0 {
			c.pingInterval = interval
		}
		if timeout > 0 {
			c.pingTimeout = timeout
		}
	}
}

// NewClient creates a new storage API client.
// skipTLSVerify should be set to true only for self-signed certificates (common in TrueNAS deployments).
func NewClient(url, apiKey string, skipTLSVerify bool, opts ...ClientOption) (*Client, error) {
	klog.V(4).Infof("Creating new storage API client for %s (skipTLSVerify=%v)", url, skipTLSVerify)

	// Trim whitespace from API key (common issue with secrets)
	apiKey = strings.TrimSpace(apiKey)
	klog.V(5).Infof("API key length after trim: %d characters", len(apiKey))

	newClientState := func() *Client {
		c := &Client{
			url:                url,
			apiKey:             apiKey,
			pending:            make(map[string]chan *Response),
			closeCh:            make(chan struct{}),
			maxRetries:         5,
			retryInterval:      5 * time.Second,
			pingInterval:       defaultPingInterval,
			pingTimeout:        defaultPingTimeout,
			pingFailureLimit:   defaultPingFailureLimit,
			connectRetryDelays: defaultConnectRetryDelays,
			skipTLSVerify:      skipTLSVerify,
			authGate:           make(chan struct{}, 1),
			readLimit:          DefaultReadLimit,
		}
		for _, opt := range opts {
			opt(c)
		}
		return c
	}
	c := newClientState()

	// Connect to WebSocket with retry logic
	// This is critical for driver initialization in environments with intermittent network connectivity
	retryDelays := c.connectRetryDelays
	maxAttempts := len(retryDelays)

	var lastConnErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			klog.Warningf("Connection attempt %d/%d to TrueNAS failed: %v", attempt-1, maxAttempts, lastConnErr)
			delay := retryDelays[attempt-1]
			klog.Infof("Retrying connection in %v...", delay)
			time.Sleep(delay)

			// Create a fresh client instance for retry to avoid goroutine conflicts
			c = newClientState()
		}

		klog.V(4).Infof("Attempting to connect to TrueNAS (attempt %d/%d)", attempt, maxAttempts)

		// Connect to WebSocket
		if err := c.connect(); err != nil {
			lastConnErr = err
			if attempt == maxAttempts {
				return nil, fmt.Errorf("failed to connect after %d attempts: %w", maxAttempts, err)
			}
			continue
		}

		// Start response handler
		go c.readLoop()

		// Start ping handler for connection health monitoring
		go c.pingLoop()

		// Authenticate
		if err := c.authenticate(context.Background()); err != nil {
			c.Close()
			lastConnErr = err

			// Don't retry on authentication errors (401, rejected API key) - these are permanent failures
			// Only retry on network/connection errors
			if errors.Is(err, ErrAuthenticationRejected) || isAuthenticationError(err) {
				klog.Errorf("Authentication failed permanently: %v", err)
				return nil, fmt.Errorf("authentication failed: %w", err)
			}

			if attempt == maxAttempts {
				return nil, fmt.Errorf("failed to authenticate after %d attempts: %w", maxAttempts, err)
			}
			continue
		}

		// Success — only log at info level if retries were needed
		if attempt > 1 {
			klog.Infof("Successfully connected to TrueNAS on attempt %d/%d", attempt, maxAttempts)
		} else {
			klog.V(4).Infof("Successfully connected to TrueNAS")
		}
		return c, nil
	}

	// This should never be reached due to the return in the loop, but keep for safety
	return nil, fmt.Errorf("failed to initialize client after %d attempts: %w", maxAttempts, lastConnErr)
}

// connect establishes WebSocket connection.
func (c *Client) connect() error {
	klog.V(4).Infof("Connecting to storage WebSocket at %s", c.url)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Configure HTTP client with TLS settings
	httpClient := &http.Client{}

	// For wss:// connections, configure TLS based on skipTLSVerify setting
	if strings.HasPrefix(c.url, "wss://") {
		var tlsConfig *tls.Config
		if c.skipTLSVerify {
			klog.V(4).Info("TLS certificate verification disabled (skipTLSVerify=true)")
			//nolint:gosec // G402: TLS InsecureSkipVerify set true - intentional when user explicitly enables skipTLSVerify for self-signed certs
			tlsConfig = &tls.Config{
				InsecureSkipVerify: true,
				MinVersion:         tls.VersionTLS12,
			}
		} else {
			// Use secure TLS config with system CA pool
			tlsConfig = &tls.Config{
				MinVersion: tls.VersionTLS12,
			}
		}
		httpClient.Transport = &http.Transport{
			TLSClientConfig: tlsConfig,
		}
	}

	conn, resp, err := websocket.Dial(ctx, c.url, &websocket.DialOptions{
		HTTPClient: httpClient,
	})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("failed to dial: %w", err)
	}

	// Read limit (DefaultReadLimit unless set via WithReadLimit) as a safety net for large
	// TrueNAS responses. Most queries use server-side filters, but ListVolumes/ListSnapshots
	// may still return large payloads on clusters with many volumes.
	readLimit := c.readLimit
	if readLimit <= 0 {
		readLimit = DefaultReadLimit
	}
	conn.SetReadLimit(readLimit)

	// coder/websocket answers the peer's pings while readLoop is reading, but it does
	// not detect a peer that stopped answering ours: that is pingLoop's job.

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		if closeErr := conn.Close(websocket.StatusNormalClosure, "client closed while connecting"); closeErr != nil {
			klog.V(5).Infof("Failed to close connection created during client shutdown: %v", closeErr)
		}
		return ErrClientClosed
	}
	c.conn = conn
	c.connectedAt = time.Now()
	c.mu.Unlock()

	// Update connection metrics
	metrics.SetWSConnectionStatus(true)

	return nil
}

// authenticate performs API key authentication using JSON-RPC 2.0.
func (c *Client) authenticate(ctx context.Context) error {
	if err := c.acquireAuthentication(ctx); err != nil {
		return err
	}
	defer c.releaseAuthentication()
	return c.authenticateLocked(ctx)
}

func (c *Client) authenticateLocked(ctx context.Context) error {
	method, params := c.loginRequest()
	klog.V(4).Infof("Authenticating with storage system using %s", method)

	authCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var authResult json.RawMessage
	if err := c.Call(authCtx, method, params, &authResult); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}
	if err := c.checkLoginResult(method, authResult); err != nil {
		return err
	}

	klog.V(4).Info("Successfully authenticated with storage system")
	return nil
}

// loginRequest returns the login method and parameters for this client's credentials.
func (c *Client) loginRequest() (method string, params []interface{}) {
	if c.username == "" {
		return methodAuthLoginWithAPIKey, []interface{}{c.apiKey}
	}
	return methodAuthLoginEx, []interface{}{map[string]string{
		"mechanism": "API_KEY_PLAIN", // a username plus an API key
		"username":  c.username,
		"api_key":   c.apiKey,
	}}
}

// checkLoginResult interprets a login response: auth.login_with_api_key returns a
// boolean, auth.login_ex an object whose response_type is SUCCESS on success.
func (c *Client) checkLoginResult(method string, result json.RawMessage) error {
	if method == methodAuthLoginEx {
		var resp struct {
			ResponseType string `json:"response_type"`
		}
		if len(result) > 0 {
			if err := json.Unmarshal(result, &resp); err != nil {
				return fmt.Errorf("failed to unmarshal authentication result: %w", err)
			}
		}
		switch resp.ResponseType {
		case loginResponseSuccess:
			return nil
		case "AUTH_ERR", "EXPIRED":
			klog.Errorf("Storage system rejected API key for user %q: %s", c.username, resp.ResponseType)
			return fmt.Errorf("%w (auth.login_ex returned %q for user %q, which must own the key)",
				ErrAuthenticationRejected, resp.ResponseType, c.username)
		default:
			// Not a verdict on the key: e.g. REDIRECT from an HA standby controller, or OTP_REQUIRED.
			return fmt.Errorf("%w: auth.login_ex returned %q for user %q; the key was not rejected",
				ErrLoginIncomplete, resp.ResponseType, c.username)
		}
	}

	var ok bool
	if len(result) > 0 {
		if err := json.Unmarshal(result, &ok); err != nil {
			return fmt.Errorf("failed to unmarshal authentication result: %w", err)
		}
	}
	if !ok {
		klog.Errorf("Storage system rejected API key (length: %d)", len(c.apiKey))
		return ErrAuthenticationRejected
	}
	return nil
}

// isLoginMethod reports whether method is one of the login calls, which the retry
// and reconnect logic must not treat like ordinary requests.
func isLoginMethod(method string) bool {
	return method == methodAuthLoginWithAPIKey || method == methodAuthLoginEx
}

// authenticateDirect performs API key authentication by directly reading from WebSocket
// This is used during reconnection when readLoop is blocked and can't handle responses.
func (c *Client) authenticateDirect() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.acquireAuthentication(ctx); err != nil {
		return err
	}
	defer c.releaseAuthentication()
	return c.authenticateDirectLocked(ctx)
}

func (c *Client) authenticateDirectLocked(ctx context.Context) error {
	method, params := c.loginRequest()
	klog.V(4).Infof("Authenticating with storage system using %s (direct mode)", method)

	c.mu.Lock()

	// Generate request ID
	id := strconv.FormatUint(atomic.AddUint64(&c.reqID, 1), 10)

	// Create authentication request
	req := &Request{
		ID:      id,
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}

	// Send request (log method only, not params which contain sensitive data)
	klog.V(5).Infof("Sending authentication request: method=%s, id=%s", req.Method, req.ID)
	if err := wsjson.Write(ctx, c.conn, req); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("failed to send authentication request: %w", err)
	}
	c.mu.Unlock()

	// Read response directly (don't use readLoop)
	_, rawMsg, err := c.conn.Read(ctx)
	if err != nil {
		return fmt.Errorf("failed to read authentication response: %w", err)
	}

	klog.V(5).Infof("Received raw response: %s", string(rawMsg))

	// Parse response
	var resp Response
	if err := json.Unmarshal(rawMsg, &resp); err != nil {
		return fmt.Errorf("failed to unmarshal authentication response: %w", err)
	}

	klog.V(5).Infof("Parsed response: %+v", resp)

	// Check for errors
	if resp.Error != nil {
		return fmt.Errorf("authentication error: %w", resp.Error)
	}

	// Verify response ID matches
	if resp.ID != id {
		return fmt.Errorf("%w: expected %s, got %s", ErrResponseIDMismatch, id, resp.ID)
	}

	if err := c.checkLoginResult(method, resp.Result); err != nil {
		return err
	}

	klog.V(4).Info("Successfully authenticated with storage system (direct mode)")
	return nil
}

func (c *Client) acquireAuthentication(ctx context.Context) error {
	select {
	case c.authGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closeCh:
		return ErrClientClosed
	}
}

func (c *Client) releaseAuthentication() {
	<-c.authGate
}

// isSessionAuthError reports whether err is an ENOTAUTHENTICATED error from
// the storage API — the WebSocket session lost its authentication while the
// connection itself stayed alive (observed after storage middleware restarts:
// protocol-level pings keep succeeding, so reconnect() never fires, yet every
// RPC fails). Unlike isAuthenticationError (permanent failures such as an
// invalid API key), this condition is recoverable by re-authenticating on the
// live connection.
func isSessionAuthError(err error) bool {
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.ErrorName == errNameNotAuthenticated {
		return true
	}
	return apiErr.Data != nil && apiErr.Data.ErrorName == errNameNotAuthenticated
}

// reauthenticate restores session authentication on the live connection after
// an ENOTAUTHENTICATED response. Concurrent callers reuse a re-authentication
// completed since their request attempt began.
func (c *Client) reauthenticate(ctx context.Context, requestEpoch uint64) error {
	for {
		c.reauthMu.Lock()
		if c.reauthEpoch != requestEpoch {
			err := c.lastReauthErr
			c.reauthMu.Unlock()
			return err
		}
		if reauthDone := c.reauthDone; reauthDone != nil {
			c.reauthMu.Unlock()
			select {
			case <-reauthDone:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		reauthDone := make(chan struct{})
		c.reauthDone = reauthDone
		c.reauthMu.Unlock()

		performedAuth, err := c.performReauthentication(ctx, requestEpoch)
		c.finishReauthentication(ctx, reauthDone, err, performedAuth)
		return err
	}
}

func (c *Client) performReauthentication(ctx context.Context, requestEpoch uint64) (bool, error) {
	if err := c.acquireAuthentication(ctx); err != nil {
		return false, err
	}
	defer c.releaseAuthentication()

	c.reauthMu.Lock()
	defer c.reauthMu.Unlock()
	if c.reauthEpoch != requestEpoch {
		return false, c.lastReauthErr
	}

	// Authentication dispatch also takes reauthMu, preventing regular RPCs
	// from capturing the old epoch while the authentication request is sent.
	c.reauthMu.Unlock()
	err := c.authenticateLocked(ctx)
	c.reauthMu.Lock()
	return true, err
}

func (c *Client) finishReauthentication(ctx context.Context, done chan struct{}, err error, performedAuth bool) {
	c.reauthMu.Lock()
	defer c.reauthMu.Unlock()

	// Do not make one caller's cancellation the shared result for callers
	// that still have time to perform authentication themselves.
	if performedAuth && ctx.Err() == nil && !isConnectionError(err) {
		c.reauthEpoch++
		c.lastReauthErr = err
	}
	c.reauthDone = nil
	close(done)
}

func (c *Client) currentReauthEpoch() uint64 {
	c.reauthMu.Lock()
	defer c.reauthMu.Unlock()
	return c.reauthEpoch
}

func (c *Client) recordReauthentication(err error) {
	c.reauthMu.Lock()
	c.reauthEpoch++
	c.lastReauthErr = err
	c.reauthMu.Unlock()
}

// isConnectionError checks if the error is a connection-related error that should trigger a retry.
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConnectionClosed) {
		return true
	}
	errStr := err.Error()
	return strings.Contains(errStr, "use of closed network connection") ||
		strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "i/o timeout")
}

// ErrUncertainOutcome is returned when a non-idempotent request was sent but the
// connection was lost before its response arrived: TrueNAS may or may not have applied it.
var ErrUncertainOutcome = errors.New("request outcome unknown: connection lost after the request was sent")

// errResponseLost marks a request that was written to the connection but whose
// response never arrived because the connection was lost.
var errResponseLost = errors.New("connection lost after the request was sent")

// isIdempotentMethod reports whether repeating method has the same effect as running it
// once, so it may be retried after its response was lost. Reads, absolute-state updates
// and deletes (callers treat not-found as already deleted) qualify. Creates, clones,
// promotions, replication runs and anything unknown do not: they default to no retry.
func isIdempotentMethod(method string) bool {
	switch method {
	case "core.get_jobs", "filesystem.stat", "filesystem.getacl", "filesystem.setacl":
		return true
	}
	for _, suffix := range []string{".query", ".config", ".update", ".delete"} {
		if strings.HasSuffix(method, suffix) {
			return true
		}
	}
	return false
}

// Call makes a JSON-RPC 2.0 call with automatic retry on connection failures.
func (c *Client) Call(ctx context.Context, method string, params []interface{}, result interface{}) error {
	// Start timing for metrics
	timer := metrics.NewWSMessageTimer(method)
	defer timer.Observe()

	// Retry configuration: 3 attempts with exponential backoff (1s, 2s, 4s)
	const maxRetries = 3
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		requestEpoch, err := c.callOnce(ctx, method, params, result)
		if err == nil {
			return nil
		}

		lastErr = err
		retryErr, retry, terminalErr := c.prepareCallRetry(ctx, method, attempt, maxRetries, requestEpoch, err)
		if terminalErr != nil {
			return terminalErr
		}
		if retryErr != nil {
			lastErr = retryErr
		}
		if !retry {
			break
		}
	}

	return fmt.Errorf("request failed after %d attempts: %w", maxRetries, lastErr)
}

func (c *Client) prepareCallRetry(
	ctx context.Context,
	method string,
	attempt int,
	maxRetries int,
	requestEpoch uint64,
	err error,
) (retryErr error, retry bool, terminalErr error) {

	// A live connection can lose its server-side session authentication. The
	// auth method is excluded here so a rejected auth request cannot recurse.
	if !isLoginMethod(method) && isSessionAuthError(err) {
		if attempt >= maxRetries {
			return nil, false, nil
		}
		reauthErr := c.reauthenticateAfterSessionLoss(ctx, method, attempt, maxRetries, requestEpoch)
		if reauthErr != nil && !isConnectionError(reauthErr) {
			return nil, false, reauthErr
		}
		return reauthErr, true, nil
	}

	// Connection initialization and live-session reauthentication coordinate
	// auth retries themselves and need the connection loss immediately.
	if isLoginMethod(method) && isConnectionError(err) {
		return nil, false, err
	}
	// A request that may already have been applied is only repeated if that is harmless.
	if errors.Is(err, errResponseLost) && !isIdempotentMethod(method) {
		return nil, false, fmt.Errorf("%w (%s): %w", ErrUncertainOutcome, method, err)
	}
	if waitErr := c.waitForCallRetry(ctx, attempt, maxRetries, err); waitErr != nil {
		return nil, false, waitErr
	}
	return nil, true, nil
}

func (c *Client) reauthenticateAfterSessionLoss(
	ctx context.Context,
	method string,
	attempt int,
	maxRetries int,
	requestEpoch uint64,
) error {

	klog.Warningf("Request %s failed with %s on a live connection (attempt %d/%d), re-authenticating...",
		method, errNameNotAuthenticated, attempt, maxRetries)
	if err := c.reauthenticate(ctx, requestEpoch); err != nil {
		if isConnectionError(err) {
			return err
		}
		return fmt.Errorf("re-authentication after %s failed: %w", errNameNotAuthenticated, err)
	}
	return nil
}

func (c *Client) waitForCallRetry(ctx context.Context, attempt, maxRetries int, err error) error {
	if !isConnectionError(err) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return ErrClientClosed
	}
	if attempt >= maxRetries {
		return nil
	}

	backoff := time.Duration(1<<(attempt-1)) * time.Second
	klog.V(4).Infof("Request failed with connection error (attempt %d/%d): %v, retrying in %v...",
		attempt, maxRetries, err, backoff)
	select {
	case <-time.After(backoff):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closeCh:
		return ErrClientClosed
	}
}

// callOnce makes a single JSON-RPC 2.0 call attempt.
func (c *Client) callOnce(ctx context.Context, method string, params []interface{}, result interface{}) (uint64, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return 0, ErrClientClosed
		}
		reconnectDone := c.reconnectDone
		if reconnectDone == nil {
			break
		}
		c.mu.Unlock()
		if isLoginMethod(method) {
			return 0, ErrConnectionClosed
		}

		select {
		case <-reconnectDone:
			continue
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-c.closeCh:
			return 0, ErrClientClosed
		}
	}

	// Generate request ID
	id := strconv.FormatUint(atomic.AddUint64(&c.reqID, 1), 10)

	// Create request
	req := &Request{
		ID:      id,
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}

	// Create response channel
	respCh := make(chan *Response, 1)
	c.pending[id] = respCh

	// Send request (log method and id only to avoid logging sensitive data in params)
	klog.V(5).Infof("Sending request: method=%s, id=%s", method, id)
	// Use a short timeout for writing to avoid blocking forever
	writeCtx, writeCancel := context.WithTimeout(ctx, 10*time.Second)
	// Keep the authentication generation stable from capture through dispatch.
	c.reauthMu.Lock()
	requestEpoch := c.reauthEpoch
	err := wsjson.Write(writeCtx, c.conn, req)
	c.reauthMu.Unlock()
	writeCancel()
	if err != nil {
		delete(c.pending, id)
		c.mu.Unlock()
		return requestEpoch, fmt.Errorf("failed to send request: %w", err)
	}
	metrics.RecordWSMessage("sent")
	c.mu.Unlock()

	// Wait for response
	select {
	case resp, ok := <-respCh:
		if !ok {
			// The connection was lost after the request was written: TrueNAS may have
			// applied it. Still an ErrConnectionClosed for existing callers.
			return requestEpoch, fmt.Errorf("%w: %w", ErrConnectionClosed, errResponseLost)
		}
		metrics.RecordWSMessage("received")
		if resp.Error != nil {
			return requestEpoch, resp.Error
		}
		if result != nil && resp.Result != nil {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return requestEpoch, fmt.Errorf("failed to unmarshal result: %w", err)
			}
		}
		return requestEpoch, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return requestEpoch, ctx.Err()
	case <-c.closeCh:
		return requestEpoch, ErrClientClosed
	}
}

// readLoop reads responses from WebSocket.
func (c *Client) readLoop() {
	defer c.cleanupReadLoop()

	for {
		// Use background context - connection health is monitored by pingLoop.
		// We don't timeout reads because idle periods are normal (no pending requests).
		// The read will return when: data arrives, connection closes, or error occurs.
		_, rawMsg, err := c.conn.Read(context.Background())

		if err != nil {
			if c.handleReadError(err) {
				continue // Successfully handled, continue loop
			}
			return // Unrecoverable error, exit loop
		}

		c.processResponse(rawMsg)
	}
}

// cleanupReadLoop performs cleanup when readLoop exits.
func (c *Client) cleanupReadLoop() {
	c.mu.Lock()
	c.closed = true
	for _, ch := range c.pending {
		close(ch)
	}
	c.pending = make(map[string]chan *Response)
	c.mu.Unlock()
	c.signalClose()
}

// handleReadError handles WebSocket read errors with reconnection logic.
// Returns true if error was handled and loop should continue, false if loop should exit.
func (c *Client) handleReadError(err error) bool {
	// Check if client was intentionally closed
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()

	// Log error only if not a normal closure
	// coder/websocket uses CloseStatus to check close codes
	closeStatus := websocket.CloseStatus(err)
	if closeStatus != websocket.StatusNormalClosure && closeStatus != websocket.StatusGoingAway {
		klog.Errorf("WebSocket read error: %v", err)
	}
	if !c.beginReconnect() {
		return false
	}
	defer c.endReconnect()

	// Attempt to reconnect
	if c.reconnect() {
		klog.Info("Successfully reconnected to storage WebSocket")
		return true
	}

	// Reconnection failed, attempt full reinitialization
	return c.reinitializeConnection()
}

// reinitializeConnection performs full connection reinitialization after reconnect failures.
func (c *Client) reinitializeConnection() bool {
	klog.Warning("Failed to reconnect after 5 attempts, will reinitialize connection in 30 seconds...")
	select {
	case <-time.After(30 * time.Second):
	case <-c.closeCh:
		return false
	}

	klog.Info("Reinitializing WebSocket connection from scratch...")
	if err := c.connectAndAuthenticateDirect(); err != nil {
		if errors.Is(err, ErrClientClosed) {
			return false
		}
		klog.Errorf("Connection reinitialization failed: %v, will retry", err)
		return true
	}

	klog.Info("Successfully reinitialized WebSocket connection")
	return true
}

// processResponse unmarshals and dispatches a response to the waiting caller.
func (c *Client) processResponse(rawMsg []byte) {
	klog.V(5).Infof("Received raw response: %s", string(rawMsg))

	var resp Response
	if err := json.Unmarshal(rawMsg, &resp); err != nil {
		klog.Errorf("Failed to unmarshal response: %v", err)
		return
	}

	klog.V(5).Infof("Parsed response: %+v", resp)

	c.mu.Lock()
	if ch, ok := c.pending[resp.ID]; ok {
		delete(c.pending, resp.ID)
		ch <- &resp
		close(ch)
	}
	c.mu.Unlock()
}

// reconnect attempts to reconnect to the WebSocket and re-authenticate.
func (c *Client) reconnect() bool {
	klog.Warning("WebSocket connection lost, attempting to reconnect...")

	// Update metrics - connection lost
	metrics.SetWSConnectionStatus(false)

	// Fail every in-flight request now, before the first backoff. Their responses can
	// no longer arrive on this connection; idempotent calls queue behind the reconnect
	// and non-idempotent ones report ErrUncertainOutcome so the caller can look the
	// resource up instead of burning its own deadline waiting here.
	c.failPendingRequests()

	for attempt := 1; attempt <= c.maxRetries; attempt++ {
		// Record reconnection attempt
		metrics.RecordWSReconnection()
		// Exponential backoff: 2^(attempt-1) * retryInterval, max 60s
		// Use max(0, attempt-1) to satisfy gosec G115 (integer overflow check)
		shift := attempt - 1
		if shift < 0 {
			shift = 0
		}
		backoff := time.Duration(1<<shift) * c.retryInterval
		if backoff > 60*time.Second {
			backoff = 60 * time.Second
		}

		klog.Infof("Reconnection attempt %d/%d (waiting %v)...", attempt, c.maxRetries, backoff)
		// Wait with cancellation support
		select {
		case <-time.After(backoff):
		case <-c.closeCh:
			klog.Info("Reconnection canceled - client is closing")
			return false
		}

		// Close old connection
		c.mu.Lock()
		if c.conn != nil {
			// coder/websocket Close takes status code and reason
			// Ignore close error during reconnection - connection may already be broken
			//nolint:errcheck,gosec // G104: Intentionally ignoring close error during reconnection
			c.conn.Close(websocket.StatusGoingAway, "reconnecting")
		}
		c.mu.Unlock()
		// Reset pending requests for new connection
		c.failPendingRequests()

		// Reconnect and authenticate while live re-authentication is excluded;
		// readLoop is blocked here, so authentication must read directly.
		if err := c.connectAndAuthenticateDirect(); err != nil {
			klog.Errorf("Re-authentication attempt %d failed: %v", attempt, err)
			continue
		}

		klog.Infof("Successfully reconnected on attempt %d", attempt)
		return true
	}

	return false
}

// failPendingRequests closes every pending response channel so waiting callers see
// the connection as lost, and starts a fresh pending map for the next connection.
func (c *Client) failPendingRequests() {
	c.mu.Lock()
	for _, ch := range c.pending {
		close(ch)
	}
	c.pending = make(map[string]chan *Response)
	c.mu.Unlock()
}

func (c *Client) beginReconnect() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reconnecting {
		return false
	}
	c.reconnecting = true
	c.reconnectDone = make(chan struct{})
	return true
}

func (c *Client) endReconnect() {
	c.mu.Lock()
	c.reconnecting = false
	close(c.reconnectDone)
	c.reconnectDone = nil
	c.mu.Unlock()
}

func (c *Client) connectAndAuthenticateDirect() error {
	gateCtx, gateCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer gateCancel()
	if err := c.acquireAuthentication(gateCtx); err != nil {
		return fmt.Errorf("failed to acquire authentication gate: %w", err)
	}
	defer c.releaseAuthentication()

	if err := c.connect(); err != nil {
		return err
	}
	authCtx, authCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer authCancel()
	if err := c.authenticateDirectLocked(authCtx); err != nil {
		return err
	}
	c.recordReauthentication(nil)
	return nil
}

// pingLoop sends periodic pings to detect a peer that stopped answering.
//
// A missed pong does not close the connection by itself: coder/websocket only closes
// on read errors, so a wedged middlewared (or a flow silently dropped by a firewall
// while the local TCP stack stays happy) would leave readLoop blocked forever and every
// RPC timing out on its own context. After pingFailureLimit consecutive misses the
// loop closes the connection itself, which makes readLoop's Read fail and reconnect.
func (c *Client) pingLoop() {
	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()

	failures := 0
	for {
		select {
		case <-ticker.C:
			c.mu.Lock()
			if c.closed || c.conn == nil || c.reconnecting {
				c.mu.Unlock()
				if c.reconnecting {
					// Skip ping during reconnection - connection is being replaced
					failures = 0
					continue
				}
				return
			}

			// Update connection duration metric
			if !c.connectedAt.IsZero() {
				metrics.SetWSConnectionDuration(time.Since(c.connectedAt))
			}

			conn := c.conn
			c.mu.Unlock()

			// Send ping using coder/websocket's Ping method with timeout context
			ctx, cancel := context.WithTimeout(context.Background(), c.pingTimeout)
			err := conn.Ping(ctx)
			cancel()

			if err == nil {
				failures = 0
				klog.V(6).Info("Sent WebSocket ping")
				continue
			}

			failures++
			if failures < c.pingFailureLimit {
				klog.Warningf("WebSocket ping failed (%d/%d): %v", failures, c.pingFailureLimit, err)
				continue
			}
			klog.Errorf("WebSocket peer did not answer %d pings in a row (last: %v); closing the connection to force a reconnect", failures, err)
			failures = 0
			c.mu.Lock()
			if c.conn == conn {
				// CloseNow skips the close handshake: the peer is not answering.
				if closeErr := conn.CloseNow(); closeErr != nil {
					klog.V(4).Infof("Closing unresponsive WebSocket connection: %v", closeErr)
				}
			}
			c.mu.Unlock()

		case <-c.closeCh:
			return
		}
	}
}

// Close closes the client connection.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}

	klog.V(4).Info("Closing storage API client")
	c.closed = true
	conn := c.conn
	c.mu.Unlock()
	c.signalClose()

	if conn != nil {
		// coder/websocket Close sends close frame and closes the connection
		// Ignore close error - we're shutting down anyway
		//nolint:errcheck,gosec // G104: Intentionally ignoring close error during shutdown
		conn.Close(websocket.StatusNormalClosure, "client closing")
	}
}

func (c *Client) signalClose() {
	c.closeOnce.Do(func() {
		close(c.closeCh)
	})
}

// Pool API methods

var (
	// ErrPoolNotFound is returned when a requested pool is not found.
	ErrPoolNotFound = errors.New("pool not found")
)

// Pool represents a ZFS storage pool.
//
//nolint:govet // Field alignment optimized for JSON unmarshaling performance
type Pool struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Topology struct {
		Data []interface{} `json:"data"`
	} `json:"topology"`
	Status string `json:"status"`
	Path   string `json:"path"`
	// Capacity in bytes. pool.query returns these as top-level integers (null when
	// unavailable, decoded as 0).
	Size      int64 `json:"size"`
	Allocated int64 `json:"allocated"`
	Free      int64 `json:"free"`
}

// QueryPool retrieves information about a specific ZFS pool.
func (c *Client) QueryPool(ctx context.Context, poolName string) (*Pool, error) {
	klog.V(4).Infof("Querying pool: %s", poolName)

	var result []Pool
	err := c.Call(ctx, "pool.query", []interface{}{
		[]interface{}{
			[]interface{}{filterFieldName, "=", poolName},
		},
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query pool: %w", err)
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrPoolNotFound, poolName)
	}

	klog.V(4).Infof("Successfully queried pool %s: size=%d bytes, free=%d bytes, used=%d bytes",
		result[0].Name,
		result[0].Size,
		result[0].Free,
		result[0].Allocated)

	return &result[0], nil
}

// Dataset API methods

// EncryptionOptions represents encryption configuration for dataset creation.
// Used by both DatasetCreateParams and ZvolCreateParams.
//
//nolint:govet // fieldalignment: struct layout prioritizes readability over memory optimization
type EncryptionOptions struct {
	// GenerateKey automatically generates an encryption key for the dataset.
	// If true, no passphrase or key needs to be provided.
	GenerateKey bool `json:"generate_key,omitempty"`

	// Algorithm specifies the encryption algorithm.
	// Valid values: AES-128-CCM, AES-192-CCM, AES-256-CCM, AES-128-GCM, AES-192-GCM, AES-256-GCM
	// Default: AES-256-GCM
	Algorithm string `json:"algorithm,omitempty"`

	// Passphrase for encryption (minimum 8 characters).
	// Either passphrase or key must be specified (unless generate_key is true).
	Passphrase string `json:"passphrase,omitempty"`

	// Key is a hex-encoded 256-bit key (exactly 64 characters).
	// Either passphrase or key must be specified (unless generate_key is true).
	Key string `json:"key,omitempty"`

	// Pbkdf2iters is the number of PBKDF2 iterations for passphrase key derivation.
	// Higher values improve security but increase unlock time.
	// Minimum: 100000, Default: 350000
	Pbkdf2iters int `json:"pbkdf2iters,omitempty"`
}

// DatasetCreateParams represents parameters for dataset creation.
// Supports configurable ZFS properties via StorageClass parameters.
//
//nolint:govet // fieldalignment: struct layout prioritizes readability over memory optimization
type DatasetCreateParams struct {
	Name string `json:"name"`
	Type string `json:"type"` // FILESYSTEM, VOLUME

	// UserProperties are ZFS user properties set atomically by pool.dataset.create
	// (TrueNAS 25.10+), so a dataset never exists without its ownership metadata.
	UserProperties []UserPropertyKV `json:"user_properties,omitempty"`

	// ShareType tells TrueNAS to optimize the dataset for a specific sharing protocol.
	// "SMB" configures NFSv4 ACLs (acltype=nfsv4, aclmode=restricted) automatically.
	// "GENERIC" is the default (POSIX ACLs). Used by NFS and other protocols.
	ShareType string `json:"share_type,omitempty"`

	// RefQuota limits the space this dataset can consume (in bytes).
	// Note: TrueNAS enforces a minimum of 1 GiB for quota values.
	RefQuota *int64 `json:"refquota,omitempty"`

	// Encryption enables ZFS native encryption for the dataset.
	Encryption bool `json:"encryption,omitempty"`

	// InheritEncryption inherits encryption settings from parent dataset.
	// Default: true (if parent is encrypted, child will inherit)
	InheritEncryption *bool `json:"inherit_encryption,omitempty"`

	// EncryptionOptions specifies encryption algorithm and key/passphrase.
	// Only used when Encryption is true.
	EncryptionOptions *EncryptionOptions `json:"encryption_options,omitempty"`

	// ZFS Properties (optional - passed to TrueNAS pool.dataset.create API)
	// These can be configured per-StorageClass with the "zfs." prefix
	// Example StorageClass parameter: zfs.compression: "lz4"

	// Compression algorithm: off, lz4, gzip, gzip-1 through gzip-9, zstd, zstd-1 through zstd-19, lzjb, zle
	Compression string `json:"compression,omitempty"`
	// Deduplication: off, on, verify, sha256, sha512
	Dedup string `json:"deduplication,omitempty"`
	// Access time updates: on, off
	Atime string `json:"atime,omitempty"`
	// Synchronous write behavior: standard, always, disabled
	Sync string `json:"sync,omitempty"`
	// Record size: 512, 1K, 2K, 4K, 8K, 16K, 32K, 64K, 128K, 256K, 512K, 1M
	Recordsize string `json:"recordsize,omitempty"`
	// Number of data copies: 1, 2, 3
	Copies *int `json:"copies,omitempty"`
	// Snapshot directory visibility: hidden, visible
	Snapdir string `json:"snapdir,omitempty"`
	// Read-only mode: on, off
	Readonly string `json:"readonly,omitempty"`
	// Executable files: on, off
	Exec string `json:"exec,omitempty"`
	// ACL mode: passthrough, restricted, discard, groupmask
	Aclmode string `json:"aclmode,omitempty"`
	// ACL type: off, nfsv4, posix
	Acltype string `json:"acltype,omitempty"`
	// Case sensitivity: sensitive, insensitive, mixed (only at creation, cannot be changed)
	Casesensitivity string `json:"casesensitivity,omitempty"`
	// Comments is a free-form text field visible in TrueNAS UI (set via commentTemplate StorageClass parameter)
	Comments string `json:"comments,omitempty"`
}

// Dataset represents a ZFS dataset.
type Dataset struct {
	Available map[string]interface{} `json:"available,omitempty"`
	Used      map[string]interface{} `json:"used,omitempty"`
	Volsize   map[string]interface{} `json:"volsize,omitempty"`  // ZVOL size (for VOLUME type datasets)
	Refquota  map[string]interface{} `json:"refquota,omitempty"` // Filesystem size limit (for FILESYSTEM datasets)
	Origin    map[string]interface{} `json:"origin,omitempty"`   // Origin snapshot of a clone (empty value when not a clone)
	// ReceiveResumeToken is set while the dataset holds an interrupted resumable receive.
	ReceiveResumeToken map[string]interface{} `json:"receive_resume_token,omitempty"`
	ID                 string                 `json:"id"`
	Name               string                 `json:"name"`
	Type               string                 `json:"type"`
	Mountpoint         string                 `json:"mountpoint,omitempty"`
}

// ReceiveIncomplete reports whether the dataset holds an interrupted resumable receive. It
// is false when the query did not return receive_resume_token, or returned it unset:
// TrueNAS 25.10 reports an unset token as value "NONE" (rawvalue "none", parsed null),
// older releases as "-" or "".
func (d *Dataset) ReceiveIncomplete() bool {
	token, ok := d.ReceiveResumeToken["value"].(string)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(token)) {
	case "", "-", "none":
		return false
	}
	return true
}

// CreateDataset creates a new ZFS dataset.
func (c *Client) CreateDataset(ctx context.Context, params DatasetCreateParams) (*Dataset, error) {
	klog.V(4).Infof("Creating dataset: %s", params.Name)

	var result Dataset
	err := c.Call(ctx, "pool.dataset.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create dataset: %w", err)
	}

	klog.V(4).Infof("Successfully created dataset: %s", result.Name)
	return &result, nil
}

// DeleteDataset deletes a ZFS dataset.
func (c *Client) DeleteDataset(ctx context.Context, datasetID string) error {
	klog.Infof("DeleteDataset: Starting deletion of dataset %s", datasetID)

	// Recursive delete removes the dataset and all child snapshots atomically.
	// This is safe because the caller's guard (datasetHasCSIManagedSnapshots) already
	// verified no CSI-managed snapshots exist before reaching this point.
	// Matches democratic-csi's approach: guard first, then recursive delete.
	var result bool
	params := []interface{}{
		datasetID,
		map[string]interface{}{
			"recursive": true,
			"force":     true,
		},
	}
	err := c.Call(ctx, "pool.dataset.delete", params, &result)
	if err != nil {
		klog.Errorf("DeleteDataset: API call failed for %s: %v", datasetID, err)
		return fmt.Errorf("failed to delete dataset: %w", err)
	}

	klog.Infof("DeleteDataset: TrueNAS API returned result=%v for dataset %s", result, datasetID)

	// TrueNAS API returns true on success, false on failure
	// We must check this because the API may return false without an error
	if !result {
		klog.Errorf("DeleteDataset: TrueNAS returned false for %s - deletion unsuccessful", datasetID)
		return fmt.Errorf("%w: %s", ErrDatasetDeletionFailed, datasetID)
	}

	// TrueNAS 26 can return true even when the underlying ZFS destroy failed.
	// Verify the destructive operation before reporting success to Kubernetes.
	_, verifyErr := c.Dataset(ctx, datasetID)
	if errors.Is(verifyErr, ErrDatasetNotFound) {
		klog.Infof("DeleteDataset: Successfully deleted dataset %s", datasetID)
		return nil
	}
	if verifyErr != nil {
		return fmt.Errorf("failed to verify deletion of dataset %s: %w", datasetID, verifyErr)
	}

	klog.Errorf("DeleteDataset: TrueNAS reported success but dataset %s still exists", datasetID)
	return fmt.Errorf("%w: %s still exists", ErrDatasetDeletionUnconfirmed, datasetID)
}

// Dataset retrieves dataset information.
// Returns ErrDatasetNotFound if the dataset does not exist.
func (c *Client) Dataset(ctx context.Context, datasetID string) (*Dataset, error) {
	klog.V(4).Infof("Getting dataset: %s", datasetID)

	// pool.dataset.query always returns an array, even when filtering by ID
	var result []Dataset
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", datasetID},
		},
		datasetQueryOptions(false, datasetDecodedProperties),
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to get dataset: %w", err)
	}

	// Empty array means dataset not found
	if len(result) == 0 {
		return nil, ErrDatasetNotFound
	}

	return &result[0], nil
}

// NFS Share API methods

// NFSShareCreateParams represents parameters for NFS share creation.
type NFSShareCreateParams struct {
	Path         string   `json:"path"`
	Comment      string   `json:"comment,omitempty"`
	MaprootUser  string   `json:"maproot_user,omitempty"`
	MaprootGroup string   `json:"maproot_group,omitempty"`
	Hosts        []string `json:"hosts,omitempty"`
	Networks     []string `json:"networks,omitempty"`
	Enabled      bool     `json:"enabled"`
}

// NFSShare represents an NFS share.
type NFSShare struct {
	Path     string   `json:"path"`
	Comment  string   `json:"comment"`
	Hosts    []string `json:"hosts"`
	Networks []string `json:"networks"`
	ID       int      `json:"id"`
	Enabled  bool     `json:"enabled"`
}

// CreateNFSShare creates a new NFS share.
func (c *Client) CreateNFSShare(ctx context.Context, params NFSShareCreateParams) (*NFSShare, error) {
	klog.V(4).Infof("Creating NFS share for path: %s", params.Path)

	var result NFSShare
	err := c.Call(ctx, "sharing.nfs.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create NFS share: %w", err)
	}

	klog.V(4).Infof("Successfully created NFS share with ID: %d", result.ID)
	return &result, nil
}

// DeleteNFSShare deletes an NFS share.
func (c *Client) DeleteNFSShare(ctx context.Context, shareID int) error {
	klog.V(4).Infof("Deleting NFS share: %d", shareID)

	var result bool
	err := c.Call(ctx, "sharing.nfs.delete", []interface{}{shareID}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete NFS share: %w", err)
	}

	// TrueNAS API returns true on success, false on failure
	if !result {
		return fmt.Errorf("%w: share ID %d", ErrNFSShareDeletionFailed, shareID)
	}

	klog.V(4).Infof("Successfully deleted NFS share: %d", shareID)
	return nil
}

// QueryNFSShare queries NFS shares by path.
func (c *Client) QueryNFSShare(ctx context.Context, path string) ([]NFSShare, error) {
	klog.V(4).Infof("Querying NFS shares for path: %s", path)

	var result []NFSShare
	err := c.Call(ctx, "sharing.nfs.query", []interface{}{
		[]interface{}{
			[]interface{}{filterFieldPath, "=", path},
		},
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query NFS shares: %w", err)
	}

	return result, nil
}

// QueryNFSShareByID queries a single NFS share by its ID using server-side filtering.
func (c *Client) QueryNFSShareByID(ctx context.Context, shareID int) (*NFSShare, error) {
	klog.V(4).Infof("Querying NFS share by ID: %d", shareID)

	var result []NFSShare
	err := c.Call(ctx, "sharing.nfs.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", shareID},
		},
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query NFS share by ID: %w", err)
	}

	if len(result) == 0 {
		return nil, nil //nolint:nilnil // nil means "not found"
	}

	return &result[0], nil
}

// SMB share API methods

// SMBShareCreateParams represents parameters for SMB share creation.
type SMBShareCreateParams struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Comment string `json:"comment,omitempty"`
	Purpose string `json:"purpose,omitempty"` // DEFAULT_SHARE, LEGACY_SHARE, etc.
	Enabled bool   `json:"enabled"`
}

// SMBShare represents an SMB share returned by TrueNAS.
//
//nolint:govet // fieldalignment: struct layout prioritizes readability over memory optimization
type SMBShare struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Comment string `json:"comment"`
	Locked  *bool  `json:"locked"`
	ID      int    `json:"id"`
	Enabled bool   `json:"enabled"`
}

// CreateSMBShare creates a new SMB share.
func (c *Client) CreateSMBShare(ctx context.Context, params SMBShareCreateParams) (*SMBShare, error) {
	klog.V(4).Infof("Creating SMB share %q for path: %s", params.Name, params.Path)

	var result SMBShare
	err := c.Call(ctx, "sharing.smb.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create SMB share: %w", err)
	}

	klog.V(4).Infof("Successfully created SMB share %q with ID: %d", result.Name, result.ID)
	return &result, nil
}

// UpdateSMBShare updates an existing SMB share, triggering TrueNAS to regenerate
// smb4.conf and reload the SMB service. This is used after creating shares for ZFS
// clones to work around a TrueNAS issue where the initial config generation during
// sharing.smb.create can silently exclude shares whose filesystem metadata isn't
// fully propagated yet.
func (c *Client) UpdateSMBShare(ctx context.Context, shareID int, params SMBShareUpdateParams) (*SMBShare, error) {
	klog.V(4).Infof("Updating SMB share %d to force config regeneration", shareID)

	var result SMBShare
	err := c.Call(ctx, "sharing.smb.update", []interface{}{shareID, params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to update SMB share %d: %w", shareID, err)
	}

	klog.V(4).Infof("Successfully updated SMB share %d (name: %q)", result.ID, result.Name)
	return &result, nil
}

// SMBShareUpdateParams holds parameters for updating an SMB share.
type SMBShareUpdateParams struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// DeleteSMBShare deletes an SMB share.
func (c *Client) DeleteSMBShare(ctx context.Context, shareID int) error {
	klog.V(4).Infof("Deleting SMB share: %d", shareID)

	var result bool
	err := c.Call(ctx, "sharing.smb.delete", []interface{}{shareID}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete SMB share: %w", err)
	}

	// TrueNAS API returns true on success, false on failure
	if !result {
		return fmt.Errorf("%w: share ID %d", ErrSMBShareDeletionFailed, shareID)
	}

	klog.V(4).Infof("Successfully deleted SMB share: %d", shareID)
	return nil
}

// QuerySMBShare queries SMB shares by path.
func (c *Client) QuerySMBShare(ctx context.Context, path string) ([]SMBShare, error) {
	klog.V(4).Infof("Querying SMB shares for path: %s", path)

	var result []SMBShare
	err := c.Call(ctx, "sharing.smb.query", []interface{}{
		[]interface{}{
			[]interface{}{filterFieldPath, "=", path},
		},
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query SMB shares: %w", err)
	}

	return result, nil
}

// QuerySMBShareByID queries a single SMB share by its ID using server-side filtering.
func (c *Client) QuerySMBShareByID(ctx context.Context, shareID int) (*SMBShare, error) {
	klog.V(4).Infof("Querying SMB share by ID: %d", shareID)

	var result []SMBShare
	err := c.Call(ctx, "sharing.smb.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", shareID},
		},
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query SMB share by ID: %w", err)
	}

	if len(result) == 0 {
		return nil, nil //nolint:nilnil // nil means "not found"
	}

	return &result[0], nil
}

// QueryAllSMBShares queries all SMB shares.
func (c *Client) QueryAllSMBShares(ctx context.Context, pathFilter string) ([]SMBShare, error) {
	// Always query all shares - ignore pathFilter parameter
	// Callers filter client-side using strings.HasSuffix or similar
	_ = pathFilter // Explicitly ignore - kept for API compatibility

	klog.V(5).Info("Querying all SMB shares")

	var result []SMBShare
	// Pass empty params to get all shares - TrueNAS API expects either no filter or a valid filter array
	err := c.Call(ctx, "sharing.smb.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query SMB shares: %w", err)
	}

	klog.V(5).Infof("Found %d SMB shares", len(result))
	return result, nil
}

// Filesystem API methods

// FilesystemStat checks if a path exists and is accessible on TrueNAS.
// Returns nil error if the path exists, or an error if it doesn't.
func (c *Client) FilesystemStat(ctx context.Context, path string) error {
	var result map[string]interface{}
	err := c.Call(ctx, "filesystem.stat", []interface{}{path}, &result)
	if err != nil {
		return fmt.Errorf("filesystem.stat failed for %s: %w", path, err)
	}
	return nil
}

// GetFilesystemACL retrieves the ACL information for a path.
// Returns the acltype ("NFS4" or "POSIX1E") and the full ACL response.
// This is useful for diagnosing ACL issues on ZFS clones.
func (c *Client) GetFilesystemACL(ctx context.Context, path string) (string, error) {
	var result map[string]interface{}
	err := c.Call(ctx, "filesystem.getacl", []interface{}{path}, &result)
	if err != nil {
		return "", fmt.Errorf("filesystem.getacl failed for %s: %w", path, err)
	}
	acltype, _ := result["acltype"].(string) //nolint:errcheck // type assertion ok to fail
	trivial, _ := result["trivial"].(bool)   //nolint:errcheck // type assertion ok to fail
	klog.Infof("[SMB clone diag] filesystem.getacl(%s): acltype=%s, trivial=%v", path, acltype, trivial)
	return acltype, nil
}

// SetFilesystemACL sets NFSv4 ACLs on a dataset to allow full access for SMB users.
// SMB datasets are created with share_type=SMB which gives them NFSv4 ACLs, but
// the default ACL only grants access to root. This sets everyone@ FULL_CONTROL
// so any authenticated SMB user can read/write.
func (c *Client) SetFilesystemACL(ctx context.Context, path string) error {
	klog.Infof("SetFilesystemACL: setting NFSv4 ACL on %s (owner@/group@/everyone@ FULL_CONTROL)", path)

	dacl := []map[string]interface{}{
		{
			aclTagKey:   "owner@",
			"id":        -1,
			aclTypeKey:  aclTypeAllow,
			aclPermsKey: map[string]string{aclBasic: aclFullControl},
			aclFlagsKey: map[string]string{aclBasic: aclInherit},
		},
		{
			aclTagKey:   "group@",
			"id":        -1,
			aclTypeKey:  aclTypeAllow,
			aclPermsKey: map[string]string{aclBasic: aclFullControl},
			aclFlagsKey: map[string]string{aclBasic: aclInherit},
		},
		{
			aclTagKey:   "everyone@",
			"id":        -1,
			aclTypeKey:  aclTypeAllow,
			aclPermsKey: map[string]string{aclBasic: aclFullControl},
			aclFlagsKey: map[string]string{aclBasic: aclInherit},
		},
	}

	params := map[string]interface{}{
		"path": path,
		"dacl": dacl,
	}

	var jobID int
	if err := c.Call(ctx, "filesystem.setacl", []interface{}{params}, &jobID); err != nil {
		return fmt.Errorf("filesystem.setacl call failed for %s: %w", path, err)
	}

	klog.Infof("SetFilesystemACL: filesystem.setacl submitted as job %d for %s, waiting for completion", jobID, path)

	if err := c.WaitForJob(ctx, jobID, 1*time.Second); err != nil {
		return fmt.Errorf("filesystem.setacl job %d failed for %s: %w", jobID, path, err)
	}

	klog.Infof("SetFilesystemACL: successfully set NFSv4 ACL on %s", path)
	return nil
}

// NVMe-oF API methods

// ZvolCreateParams represents parameters for ZVOL creation.
// Supports configurable ZFS properties via StorageClass parameters.
//
//nolint:govet // fieldalignment: struct layout prioritizes readability over memory optimization
type ZvolCreateParams struct {
	// UserProperties: see DatasetCreateParams.UserProperties.
	UserProperties []UserPropertyKV `json:"user_properties,omitempty"`

	Name         string `json:"name"`
	Type         string `json:"type"`
	Volblocksize string `json:"volblocksize,omitempty"`
	Volsize      int64  `json:"volsize"`

	// Encryption enables ZFS native encryption for the ZVOL.
	Encryption bool `json:"encryption,omitempty"`

	// InheritEncryption inherits encryption settings from parent dataset.
	// Default: true (if parent is encrypted, child will inherit)
	InheritEncryption *bool `json:"inherit_encryption,omitempty"`

	// EncryptionOptions specifies encryption algorithm and key/passphrase.
	// Only used when Encryption is true.
	EncryptionOptions *EncryptionOptions `json:"encryption_options,omitempty"`

	// ZFS Properties (optional - passed to TrueNAS pool.dataset.create API)
	// These can be configured per-StorageClass with the "zfs." prefix
	// Example StorageClass parameter: zfs.compression: "lz4"

	// Compression algorithm: off, lz4, gzip, gzip-1 through gzip-9, zstd, zstd-1 through zstd-19, lzjb, zle
	Compression string `json:"compression,omitempty"`
	// Deduplication: off, on, verify, sha256, sha512
	Dedup string `json:"deduplication,omitempty"`
	// Synchronous write behavior: standard, always, disabled
	Sync string `json:"sync,omitempty"`
	// Number of data copies: 1, 2, 3
	Copies *int `json:"copies,omitempty"`
	// Read-only mode: on, off
	Readonly string `json:"readonly,omitempty"`
	// Sparse ZVOL (thin provisioning): true allocates space on demand
	Sparse *bool `json:"sparse,omitempty"`
	// Comments is a free-form text field visible in TrueNAS UI (set via commentTemplate StorageClass parameter)
	Comments string `json:"comments,omitempty"`
}

// CreateZvol creates a new ZVOL (block device).
func (c *Client) CreateZvol(ctx context.Context, params ZvolCreateParams) (*Dataset, error) {
	klog.V(4).Infof("Creating ZVOL: %s (size: %d)", params.Name, params.Volsize)

	var result Dataset
	err := c.Call(ctx, "pool.dataset.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create ZVOL: %w", err)
	}

	klog.V(4).Infof("Successfully created ZVOL: %s", result.Name)
	return &result, nil
}

// NVMeOFSubsystemCreateParams represents parameters for NVMe-oF subsystem creation.
type NVMeOFSubsystemCreateParams struct {
	Name         string `json:"name"`
	Subnqn       string `json:"subnqn"`
	AllowAnyHost bool   `json:"allow_any_host"` // Allow any host to connect
}

// NVMeOFSubsystem represents an NVMe-oF subsystem.
type NVMeOFSubsystem struct {
	Name    string `json:"name"`   // Short NQN without UUID prefix
	NQN     string `json:"subnqn"` // Full NQN with UUID prefix
	Serial  string `json:"serial"`
	ID      int    `json:"id"`
	Enabled bool   `json:"enabled"`
}

// CreateNVMeOFSubsystem creates a new NVMe-oF subsystem.
func (c *Client) CreateNVMeOFSubsystem(ctx context.Context, params NVMeOFSubsystemCreateParams) (*NVMeOFSubsystem, error) {
	klog.V(4).Infof("Creating NVMe-oF subsystem: %s", params.Name)

	var result NVMeOFSubsystem
	err := c.Call(ctx, "nvmet.subsys.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create NVMe-oF subsystem: %w", err)
	}

	klog.V(4).Infof("Successfully created NVMe-oF subsystem with ID: %d", result.ID)
	return &result, nil
}

// DeleteNVMeOFSubsystem deletes an NVMe-oF subsystem.
func (c *Client) DeleteNVMeOFSubsystem(ctx context.Context, subsystemID int) error {
	klog.V(4).Infof("Deleting NVMe-oF subsystem: %d", subsystemID)

	var result bool
	err := c.Call(ctx, "nvmet.subsys.delete", []interface{}{subsystemID}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete NVMe-oF subsystem: %w", err)
	}

	// TrueNAS API returns true on success, false on failure
	if !result {
		return fmt.Errorf("%w: subsystem ID %d", ErrSubsystemDeletionFailed, subsystemID)
	}

	klog.V(4).Infof("Successfully deleted NVMe-oF subsystem: %d", subsystemID)
	return nil
}

// NVMeOFNamespaceCreateParams represents parameters for NVMe-oF namespace creation.
type NVMeOFNamespaceCreateParams struct {
	DevicePath string `json:"device_path"`
	DeviceType string `json:"device_type"`
	SubsysID   int    `json:"subsys_id"`
	NSID       int    `json:"nsid,omitempty"`
}

// NVMeOFNamespaceSubsystem represents the nested subsystem object in namespace responses.
type NVMeOFNamespaceSubsystem struct {
	Name   string `json:"name"`   // Short NQN (e.g., "nqn.2137.csi.tns:pvc-...")
	SubNQN string `json:"subnqn"` // Full NQN with UUID prefix
	ID     int    `json:"id"`
}

// NVMeOFNamespace represents an NVMe-oF namespace.
type NVMeOFNamespace struct {
	Subsys     *NVMeOFNamespaceSubsystem `json:"subsys"`      // Nested subsystem object from TrueNAS API
	Device     string                    `json:"device"`      // Device path from API response
	DevicePath string                    `json:"device_path"` // Alternative field name that TrueNAS might use
	ID         int                       `json:"id"`
	NSID       int                       `json:"nsid"`
}

// GetDevice returns the device path, trying both possible field names.
func (n *NVMeOFNamespace) GetDevice() string {
	if n.Device != "" {
		return n.Device
	}
	return n.DevicePath
}

// GetSubsystemID returns the subsystem ID from the nested subsys object.
func (n *NVMeOFNamespace) GetSubsystemID() int {
	if n.Subsys != nil {
		return n.Subsys.ID
	}
	return 0
}

// GetSubsystemNQN returns the short subsystem NQN (name field) from the nested subsys object.
func (n *NVMeOFNamespace) GetSubsystemNQN() string {
	if n.Subsys != nil {
		return n.Subsys.Name
	}
	return ""
}

// GetSubsystemSubNQN returns the full subsystem NQN (subnqn field) from the nested subsys object.
func (n *NVMeOFNamespace) GetSubsystemSubNQN() string {
	if n.Subsys != nil {
		return n.Subsys.SubNQN
	}
	return ""
}

// CreateNVMeOFNamespace creates a new NVMe-oF namespace.
func (c *Client) CreateNVMeOFNamespace(ctx context.Context, params NVMeOFNamespaceCreateParams) (*NVMeOFNamespace, error) {
	klog.V(4).Infof("Creating NVMe-oF namespace for device: %s", params.DevicePath)

	var result NVMeOFNamespace
	err := c.Call(ctx, "nvmet.namespace.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create NVMe-oF namespace: %w", err)
	}

	klog.V(4).Infof("Successfully created NVMe-oF namespace with ID: %d (NSID: %d)", result.ID, result.NSID)
	return &result, nil
}

// DeleteNVMeOFNamespace deletes an NVMe-oF namespace.
func (c *Client) DeleteNVMeOFNamespace(ctx context.Context, namespaceID int) error {
	klog.V(4).Infof("Deleting NVMe-oF namespace: %d", namespaceID)

	var result bool
	err := c.Call(ctx, "nvmet.namespace.delete", []interface{}{namespaceID}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete NVMe-oF namespace: %w", err)
	}

	// TrueNAS API returns true on success, false on failure
	if !result {
		return fmt.Errorf("%w: namespace ID %d", ErrNamespaceDeletionFailed, namespaceID)
	}

	klog.V(4).Infof("Successfully deleted NVMe-oF namespace: %d", namespaceID)
	return nil
}

// QueryNVMeOFNamespaceByID queries a single NVMe-oF namespace by its ID using server-side filtering.
func (c *Client) QueryNVMeOFNamespaceByID(ctx context.Context, namespaceID int) (*NVMeOFNamespace, error) {
	klog.V(4).Infof("Querying NVMe-oF namespace by ID: %d", namespaceID)

	var rawResult json.RawMessage
	err := c.Call(ctx, "nvmet.namespace.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", namespaceID},
		},
	}, &rawResult)
	if err != nil {
		return nil, fmt.Errorf("failed to query NVMe-oF namespace by ID: %w", err)
	}

	var result []NVMeOFNamespace
	if err := json.Unmarshal(rawResult, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal NVMe-oF namespace: %w", err)
	}

	if len(result) == 0 {
		return nil, nil //nolint:nilnil // nil means "not found"
	}

	return &result[0], nil
}

// QueryNVMeOFSubsystem queries NVMe-oF subsystems by NQN.
// This lists all subsystems and filters client-side by the 'name' field,
// since TrueNAS uses 'name' for the short NQN and 'subnqn' for the full UUID-prefixed NQN.
func (c *Client) QueryNVMeOFSubsystem(ctx context.Context, nqn string) ([]NVMeOFSubsystem, error) {
	klog.V(4).Infof("Querying NVMe-oF subsystems for NQN: %s", nqn)

	// Filter on 'name' (the short NQN without the UUID prefix) on the server. The API
	// response has both:
	// - 'name': short NQN (e.g., "nqn.2005-03.org.truenas:csi-test")
	// - 'subnqn': full NQN with UUID prefix (e.g., "nqn.2011-06.com.truenas:uuid:<uuid>:nqn.2005-03.org.truenas:csi-test")
	subsystems, err := c.QueryNVMeOFSubsystems(ctx, []interface{}{[]interface{}{filterFieldName, "=", nqn}})
	if err != nil {
		return nil, fmt.Errorf("failed to list subsystems: %w", err)
	}

	// Re-check client-side; cheap, and keeps the result exact if a server ever ignores the filter.
	var result []NVMeOFSubsystem
	for _, sub := range subsystems {
		if sub.Name == nqn {
			result = append(result, sub)
		}
	}

	klog.V(4).Infof("Found %d subsystems matching NQN: %s", len(result), nqn)
	return result, nil
}

// NVMeOFSubsystemByNQN retrieves a single NVMe-oF subsystem by NQN.
// Returns error if subsystem is not found or if multiple subsystems match.
func (c *Client) NVMeOFSubsystemByNQN(ctx context.Context, nqn string) (*NVMeOFSubsystem, error) {
	klog.V(4).Infof("Getting NVMe-oF subsystem for NQN: %s", nqn)

	subsystems, err := c.QueryNVMeOFSubsystem(ctx, nqn)
	if err != nil {
		return nil, fmt.Errorf("failed to query subsystem: %w", err)
	}
	if len(subsystems) == 0 {
		return nil, fmt.Errorf("%w: NQN %s", ErrSubsystemNotFound, nqn)
	}
	if len(subsystems) > 1 {
		return nil, fmt.Errorf("%w: NQN %s (expected 1, found %d)", ErrMultipleSubsystems, nqn, len(subsystems))
	}

	klog.V(4).Infof("Found NVMe-oF subsystem: ID=%d, Name=%s, FullNQN=%s", subsystems[0].ID, subsystems[0].Name, subsystems[0].NQN)
	return &subsystems[0], nil
}

// ListAllNVMeOFSubsystems lists all NVMe-oF subsystems (no filter).
func (c *Client) ListAllNVMeOFSubsystems(ctx context.Context) ([]NVMeOFSubsystem, error) {
	klog.V(4).Infof("Listing all NVMe-oF subsystems")

	var result []NVMeOFSubsystem
	err := c.Call(ctx, "nvmet.subsys.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListSubsystemsFailed, err)
	}

	klog.V(4).Infof("Found %d NVMe-oF subsystems", len(result))
	return result, nil
}

// AddSubsystemToPort associates an NVMe-oF subsystem with a port.
func (c *Client) AddSubsystemToPort(ctx context.Context, subsystemID, portID int) error {
	klog.V(4).Infof("Adding subsystem %d to port %d", subsystemID, portID)

	// Use nvmet.port_subsys.create to create port-subsystem association
	var result map[string]interface{}
	err := c.Call(ctx, "nvmet.port_subsys.create", []interface{}{
		map[string]interface{}{
			"port_id":   portID,
			"subsys_id": subsystemID,
		},
	}, &result)
	if err != nil {
		return fmt.Errorf("failed to add subsystem %d to port %d: %w", subsystemID, portID, err)
	}

	klog.V(4).Infof("Successfully added subsystem %d to port %d", subsystemID, portID)
	return nil
}

// NVMeOFPortSubsystem represents a port-subsystem association.
// TrueNAS API returns this with fields like "port", "subsys" (nested objects containing id, name, etc.)
type NVMeOFPortSubsystem struct {
	Port        json.RawMessage `json:"port"`      // Can be int or object with id field
	Subsystem   json.RawMessage `json:"subsystem"` // Alternative field name (may not be used)
	Subsys      json.RawMessage `json:"subsys"`    // Nested object: {"id": int, "name": "...", "subnqn": "..."}
	ID          int             `json:"id"`        // Binding ID
	PortID      int             `json:"port_id"`   // Direct port ID (may not be present)
	SubsystemID int             `json:"subsys_id"` // Direct subsystem ID (may not be present)
	SubsysID    int             `json:"subsysid"`  // Alternative field name
}

// GetPortID returns the port ID, trying multiple possible field names.
func (ps *NVMeOFPortSubsystem) GetPortID() int {
	if ps.PortID != 0 {
		return ps.PortID
	}
	// Try to parse Port as int
	if len(ps.Port) > 0 {
		var portInt int
		if err := json.Unmarshal(ps.Port, &portInt); err == nil {
			return portInt
		}
		// Try to parse as object with id field
		var portObj struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(ps.Port, &portObj); err == nil && portObj.ID != 0 {
			return portObj.ID
		}
	}
	return 0
}

// GetSubsystemID returns the subsystem ID, trying multiple possible field names and formats.
// TrueNAS may return subsystem as:
// - Direct field: subsys_id, subsysid.
// - Nested object in "subsys": {"id": 338, "name": "...", ...}.
// - Nested object in "subsystem": {"id": 338, "name": "...", ...}.
func (ps *NVMeOFPortSubsystem) GetSubsystemID() int {
	// Try direct fields first
	if ps.SubsystemID != 0 {
		return ps.SubsystemID
	}
	if ps.SubsysID != 0 {
		return ps.SubsysID
	}

	// Try to parse Subsys (the actual field name TrueNAS uses) as object or int
	if len(ps.Subsys) > 0 {
		// Try as int first
		var subsysInt int
		if err := json.Unmarshal(ps.Subsys, &subsysInt); err == nil && subsysInt != 0 {
			return subsysInt
		}
		// Try to parse as object with id field
		var subsysObj struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(ps.Subsys, &subsysObj); err == nil && subsysObj.ID != 0 {
			return subsysObj.ID
		}
	}

	// Fallback: Try Subsystem field (alternative naming)
	if len(ps.Subsystem) > 0 {
		var subsysInt int
		if err := json.Unmarshal(ps.Subsystem, &subsysInt); err == nil && subsysInt != 0 {
			return subsysInt
		}
		var subsysObj struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(ps.Subsystem, &subsysObj); err == nil && subsysObj.ID != 0 {
			return subsysObj.ID
		}
	}
	return 0
}

// QuerySubsystemPortBindings queries all port bindings for a specific subsystem.
func (c *Client) QuerySubsystemPortBindings(ctx context.Context, subsystemID int) ([]NVMeOFPortSubsystem, error) {
	klog.V(4).Infof("Querying port bindings for subsystem %d", subsystemID)

	// First, get raw JSON to debug the actual field names
	var rawResult json.RawMessage
	err := c.Call(ctx, "nvmet.port_subsys.query", []interface{}{}, &rawResult)
	if err != nil {
		return nil, fmt.Errorf("failed to query port-subsystem bindings: %w", err)
	}

	// Log raw JSON for debugging (first 2000 chars to avoid log spam)
	rawStr := string(rawResult)
	if len(rawStr) > 2000 {
		rawStr = rawStr[:2000] + "..."
	}
	klog.Infof("QuerySubsystemPortBindings: Raw JSON response: %s", rawStr)

	// Now unmarshal into our struct
	var allBindings []NVMeOFPortSubsystem
	if err := json.Unmarshal(rawResult, &allBindings); err != nil {
		return nil, fmt.Errorf("failed to unmarshal port-subsystem bindings: %w", err)
	}

	klog.Infof("QuerySubsystemPortBindings: Found %d total port bindings", len(allBindings))

	// Filter for this specific subsystem
	var result []NVMeOFPortSubsystem
	for _, binding := range allBindings {
		subsysID := binding.GetSubsystemID()
		klog.V(5).Infof("QuerySubsystemPortBindings: Binding ID=%d, SubsystemID=%d (looking for %d)",
			binding.ID, subsysID, subsystemID)
		if subsysID == subsystemID {
			result = append(result, binding)
		}
	}

	klog.Infof("Found %d port binding(s) for subsystem %d", len(result), subsystemID)
	return result, nil
}

// RemoveSubsystemFromPort removes an NVMe-oF subsystem from a port binding.
func (c *Client) RemoveSubsystemFromPort(ctx context.Context, portSubsysID int) error {
	klog.V(4).Infof("Removing port-subsystem binding: %d", portSubsysID)

	var result bool
	err := c.Call(ctx, "nvmet.port_subsys.delete", []interface{}{portSubsysID}, &result)
	if err != nil {
		return fmt.Errorf("failed to remove port-subsystem binding %d: %w", portSubsysID, err)
	}

	klog.V(4).Infof("Successfully removed port-subsystem binding: %d", portSubsysID)
	return nil
}

// QueryNVMeOFPorts queries available NVMe-oF ports.
func (c *Client) QueryNVMeOFPorts(ctx context.Context) ([]NVMeOFPort, error) {
	klog.V(4).Info("Querying NVMe-oF ports")

	var result []NVMeOFPort
	err := c.Call(ctx, "nvmet.port.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query NVMe-oF ports: %w", err)
	}

	return result, nil
}

// NVMeOFPort represents an NVMe-oF port/listener.
type NVMeOFPort struct {
	Transport string `json:"addr_trtype"`
	Address   string `json:"addr_traddr"`
	ID        int    `json:"id"`
	Port      int    `json:"addr_trsvcid"`
}

// Dataset Update API methods

// DatasetUpdateParams represents parameters for dataset update.
type DatasetUpdateParams struct {
	Quota               *int64 `json:"quota,omitempty"`                // Quota in bytes (for NFS)
	RefQuota            *int64 `json:"refquota,omitempty"`             // Reference quota in bytes
	Volsize             *int64 `json:"volsize,omitempty"`              // Volume size in bytes (for ZVOLs)
	RefreservPercentage *int   `json:"refreserv_percentage,omitempty"` // Reference reservation percentage
	Comments            string `json:"comments,omitempty"`             // Comments
	Acltype             string `json:"acltype,omitempty"`              // ACL type: OFF, NFSV4, POSIX
	Aclmode             string `json:"aclmode,omitempty"`              // ACL mode: PASSTHROUGH, RESTRICTED, DISCARD
}

// UpdateDataset updates a ZFS dataset or ZVOL.
func (c *Client) UpdateDataset(ctx context.Context, datasetID string, params DatasetUpdateParams) (*Dataset, error) {
	klog.V(4).Infof("Updating dataset: %s with params: %+v", datasetID, params)

	var result Dataset
	err := c.Call(ctx, "pool.dataset.update", []interface{}{datasetID, params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to update dataset: %w", err)
	}

	klog.V(4).Infof("Successfully updated dataset: %s", result.Name)
	return &result, nil
}

// Snapshot API methods

// SnapshotCreateParams represents parameters for snapshot creation.
type SnapshotCreateParams struct {
	Dataset   string `json:"dataset"`             // Dataset name (e.g., "pool/dataset")
	Name      string `json:"name"`                // Snapshot name (will be appended to dataset as dataset@name)
	Recursive bool   `json:"recursive,omitempty"` // Create recursive snapshot
}

// Snapshot represents a ZFS snapshot.
//
//nolint:govet // fieldalignment: keeping fields in logical order for readability
type Snapshot struct {
	ID         string                 `json:"id"`         // Full snapshot name (dataset@snapshot)
	Name       string                 `json:"name"`       // Snapshot name portion
	Dataset    string                 `json:"dataset"`    // Parent dataset name
	CreateTXG  string                 `json:"createtxg"`  // Creation transaction group
	Properties map[string]interface{} `json:"properties"` // ZFS properties
}

// CreateSnapshot creates a new ZFS snapshot.
func (c *Client) CreateSnapshot(ctx context.Context, params SnapshotCreateParams) (*Snapshot, error) {
	klog.V(4).Infof("Creating snapshot %s for dataset %s", params.Name, params.Dataset)

	var result Snapshot
	err := c.Call(ctx, "pool.snapshot.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create snapshot: %w", err)
	}

	klog.V(4).Infof("Successfully created snapshot: %s", result.ID)
	return &result, nil
}

// DeleteSnapshot deletes a ZFS snapshot.
// Uses defer=true to handle snapshots with dependent clones (ZFS clones from snapshot restore).
// With defer=true, the snapshot will be marked for deletion and automatically removed
// when all dependent clones are destroyed.
func (c *Client) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	klog.V(4).Infof("Deleting snapshot: %s", snapshotID)

	// TrueNAS API expects snapshot deletion parameters
	// Use defer=true to handle snapshots with dependent clones (restored volumes)
	// The snapshot will be automatically deleted when all clones are destroyed
	params := map[string]interface{}{
		"defer": true,
	}

	var result bool
	err := c.Call(ctx, "pool.snapshot.delete", []interface{}{snapshotID, params}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete snapshot: %w", err)
	}

	// TrueNAS API returns true on success, false on failure
	if !result {
		return fmt.Errorf("%w: %s", ErrSnapshotDeletionFailed, snapshotID)
	}

	klog.V(4).Infof("Successfully deleted snapshot: %s (defer=true)", snapshotID)
	return nil
}

// QuerySnapshots queries ZFS snapshots with optional filters.
func (c *Client) QuerySnapshots(ctx context.Context, filters []interface{}) ([]Snapshot, error) {
	klog.V(4).Infof("Querying snapshots with filters: %+v", filters)

	var result []Snapshot
	err := c.Call(ctx, "pool.snapshot.query", []interface{}{filters}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query snapshots: %w", err)
	}

	klog.V(4).Infof("Found %d snapshots", len(result))
	return result, nil
}

// QuerySnapshotsWithProperties queries ZFS snapshots with all properties included.
// This uses extra.user_properties=true which, for pool.snapshot.query, returns all
// properties (built-in and user-defined) in the "properties" field. Each property
// is a map with "value", "rawvalue", "source", and "parsed" keys.
//
// Note: Despite the name "user_properties", TrueNAS's pool.snapshot.query returns
// ALL properties in the "properties" field (not "user_properties"). The extra.properties
// list option is silently ignored for snapshots — only user_properties=true works.
func (c *Client) QuerySnapshotsWithProperties(ctx context.Context, filters []interface{}) ([]Snapshot, error) {
	klog.V(4).Infof("Querying snapshots with properties, filters: %+v", filters)

	queryOpts := map[string]interface{}{
		queryOptExtra: map[string]interface{}{
			queryOptUserProperties: true,
		},
	}
	var result []Snapshot
	err := c.Call(ctx, "pool.snapshot.query", []interface{}{filters, queryOpts}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query snapshots with properties: %w", err)
	}

	klog.V(4).Infof("Found %d snapshots with properties", len(result))
	return result, nil
}

// GetSnapshotPropertyValue extracts a string value from a snapshot's Properties map.
// TrueNAS returns each property as {"value": "...", "rawvalue": "...", "source": "...", "parsed": ...}.
// Returns the value and true if found, or ("", false) if the property doesn't exist.
func GetSnapshotPropertyValue(snap Snapshot, propertyName string) (string, bool) {
	if snap.Properties == nil {
		return "", false
	}
	propVal, ok := snap.Properties[propertyName]
	if !ok {
		return "", false
	}
	propMap, ok := propVal.(map[string]interface{})
	if !ok {
		return "", false
	}
	val, ok := propMap["value"].(string)
	return val, ok
}

// QuerySnapshotIDs is a lightweight version of QuerySnapshots that only returns snapshot IDs.
// It uses select: ["id"] to minimize response size, which is critical when datasets have
// many snapshots with large property sets (e.g., after migration from democratic-csi).
func (c *Client) QuerySnapshotIDs(ctx context.Context, filters []interface{}) ([]string, error) {
	klog.V(4).Infof("Querying snapshot IDs with filters: %+v", filters)

	queryOpts := map[string]interface{}{
		"select": []string{"id"},
	}
	var result []struct {
		ID string `json:"id"`
	}
	err := c.Call(ctx, "pool.snapshot.query", []interface{}{filters, queryOpts}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query snapshot IDs: %w", err)
	}

	ids := make([]string, len(result))
	for i, s := range result {
		ids[i] = s.ID
	}

	klog.V(4).Infof("Found %d snapshot IDs", len(ids))
	return ids, nil
}

// CloneSnapshotParams represents parameters for cloning a snapshot.
type CloneSnapshotParams struct {
	DatasetProperties map[string]string `json:"dataset_properties,omitempty"`
	Snapshot          string            `json:"snapshot"`
	Dataset           string            `json:"dataset_dst"`
}

// cloneSnapshot makes the pool.snapshot.clone call, which returns a boolean, not the Dataset.
func (c *Client) cloneSnapshot(ctx context.Context, params CloneSnapshotParams) error {
	var result bool
	if err := c.Call(ctx, "pool.snapshot.clone", []interface{}{params}, &result); err != nil {
		return fmt.Errorf("failed to clone snapshot: %w", err)
	}
	if !result {
		return ErrCloneFailed
	}
	return nil
}

// CloneSnapshot clones a ZFS snapshot to a new dataset.
func (c *Client) CloneSnapshot(ctx context.Context, params CloneSnapshotParams) (*Dataset, error) {
	klog.V(4).Infof("Cloning snapshot %s to dataset %s", params.Snapshot, params.Dataset)

	err := c.cloneSnapshot(ctx, params)
	if err != nil && len(params.DatasetProperties) > 0 && IsInvalidProperty(err) {
		// TrueNAS 27 clones through libzfs, which takes native ZFS properties only (#389).
		// Clone bare, then set the user properties; a clone that can't be labeled is
		// removed, so it never stays behind without tns-csi:managed_by.
		klog.Infof("pool.snapshot.clone rejected user properties; cloning %s without them and setting them afterwards", params.Dataset)
		props := params.DatasetProperties
		params.DatasetProperties = nil
		if err = c.cloneSnapshot(ctx, params); err == nil {
			if err = c.SetDatasetProperties(ctx, params.Dataset, props); err != nil {
				if delErr := c.DeleteDataset(ctx, params.Dataset); delErr != nil && !IsNotFound(delErr) {
					klog.Errorf("Failed to remove clone %s after its properties could not be set: %v", params.Dataset, delErr)
				}
				return nil, fmt.Errorf("failed to set ownership properties on clone %s: %w", params.Dataset, err)
			}
		}
	}
	if err != nil {
		return nil, err
	}

	klog.V(4).Infof("Clone operation successful, querying for cloned dataset: %s", params.Dataset)

	// Query the newly cloned dataset to get its full information
	datasets, err := c.queryDatasets(ctx, params.Dataset)
	if err != nil {
		return nil, fmt.Errorf("failed to query cloned dataset: %w", err)
	}

	if len(datasets) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrClonedDatasetNotFound, params.Dataset)
	}

	klog.V(4).Infof("Successfully cloned snapshot to dataset: %s", datasets[0].Name)
	return &datasets[0], nil
}

// PromoteDataset promotes a cloned dataset to become independent from its origin snapshot.
// After promotion, the clone becomes a standalone dataset with no dependency on the parent.
// This is essential for "detached snapshots" where you want an independent copy of data.
//
// The promotion operation:
// 1. Reverses the parent-child relationship between clone and origin
// 2. Makes the clone independent (it no longer depends on the snapshot)
// 3. Allows the original snapshot to be deleted (if no other clones depend on it)
//
// Note: This uses the TrueNAS pool.dataset.promote API which wraps ZFS promote.
func (c *Client) PromoteDataset(ctx context.Context, datasetID string) error {
	klog.Infof("PromoteDataset: Calling pool.dataset.promote for dataset: %s", datasetID)

	// TrueNAS pool.dataset.promote takes the dataset ID and returns success/failure
	// The API expects just the dataset ID as a string parameter
	// Note: TrueNAS API returns null on success, which Go unmarshals as false for bool.
	// We use json.RawMessage to capture the raw response and check for errors properly.
	var result json.RawMessage
	err := c.Call(ctx, "pool.dataset.promote", []interface{}{datasetID}, &result)
	if err != nil {
		if !IsNotAClone(err) { // callers treat "not a clone" as nothing to do
			klog.Errorf("PromoteDataset: API call failed for %s: %v", datasetID, err)
		}
		return fmt.Errorf("failed to promote dataset %s: %w", datasetID, err)
	}

	// If no error was returned, the promote operation succeeded.
	// TrueNAS returns null on success, which is valid.
	klog.Infof("PromoteDataset: Success for %s (raw response: %s)", datasetID, string(result))
	return nil
}

// QueryAllDatasets queries all datasets with optional prefix filter.
func (c *Client) QueryAllDatasets(ctx context.Context, prefix string) ([]Dataset, error) {
	filters := []interface{}{}
	if prefix != "" {
		filters = append(filters, []interface{}{"id", "^", prefix})
	}

	var result []Dataset
	if err := c.Call(ctx, "pool.dataset.query", []interface{}{
		filters,
		datasetQueryOptions(false, datasetDecodedProperties),
	}, &result); err != nil {
		return nil, fmt.Errorf("failed to query datasets: %w", err)
	}

	klog.V(5).Infof("Found %d datasets", len(result))
	return result, nil
}

// QueryAllNFSShares queries all NFS shares.
// The pathFilter parameter is ignored - all shares are returned and callers
// should filter client-side. This is more reliable than server-side regex
// filtering which may have inconsistent behavior across TrueNAS versions.
func (c *Client) QueryAllNFSShares(ctx context.Context, pathFilter string) ([]NFSShare, error) {
	// Always query all shares - ignore pathFilter parameter
	// Callers filter client-side using strings.HasSuffix or similar
	_ = pathFilter // Explicitly ignore - kept for API compatibility

	klog.V(5).Info("Querying all NFS shares")

	var result []NFSShare
	// Pass empty params to get all shares - TrueNAS API expects either no filter or a valid filter array
	err := c.Call(ctx, "sharing.nfs.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query NFS shares: %w", err)
	}

	klog.V(5).Infof("Found %d NFS shares", len(result))
	return result, nil
}

// QueryAllNVMeOFNamespaces queries all NVMe-oF namespaces.
func (c *Client) QueryAllNVMeOFNamespaces(ctx context.Context) ([]NVMeOFNamespace, error) {
	result, err := c.QueryNVMeOFNamespaces(ctx, nil)
	if err != nil {
		return nil, err
	}
	klog.V(5).Infof("QueryAllNVMeOFNamespaces: found %d NVMe-oF namespaces", len(result))
	return result, nil
}

// queryDatasets queries datasets by name (internal helper).
func (c *Client) queryDatasets(ctx context.Context, datasetName string) ([]Dataset, error) {
	klog.V(5).Infof("Querying datasets with name: %s", datasetName)

	var result []Dataset
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", datasetName},
		},
		datasetQueryOptions(false, datasetDecodedProperties),
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query datasets: %w", err)
	}

	return result, nil
}

// ZFS User Property API methods
//
// These methods manage ZFS user properties on datasets, which are used to store
// CSI metadata for reliable tracking and safe deletion verification.

// SetDatasetProperties sets ZFS user properties on a dataset.
// Properties are stored in the ZFS dataset's user_properties field.
// This is used to track CSI metadata like NFS share IDs, NVMe-oF subsystem IDs, etc.
func (c *Client) SetDatasetProperties(ctx context.Context, datasetID string, properties map[string]string) error {
	klog.V(4).Infof("Setting %d user properties on dataset %s: %v", len(properties), datasetID, properties)

	if len(properties) == 0 {
		return nil
	}

	// TrueNAS pool.dataset.update accepts user_properties_update as a list of objects
	// The API expects: {"user_properties_update": [{"key": "property_name", "value": "property_value"}, ...]}
	// Convert our simple map to the list format expected by TrueNAS
	userProps := make([]map[string]string, 0, len(properties))
	for key, value := range properties {
		userProps = append(userProps, map[string]string{
			queryOptKey: key,
			"value":     value,
		})
	}

	params := map[string]interface{}{
		queryOptUserPropsUpdate: userProps,
	}
	klog.V(4).Infof("Sending pool.dataset.update with user_properties_update: %v", userProps)

	var result Dataset
	err := c.Call(ctx, "pool.dataset.update", []interface{}{datasetID, params}, &result)
	if err != nil {
		return fmt.Errorf("failed to set user properties on dataset %s: %w", datasetID, err)
	}

	klog.V(4).Infof("Successfully set %d user properties on dataset: %s", len(properties), datasetID)
	return nil
}

// SetSnapshotProperties sets ZFS user properties on a snapshot.
// Properties are stored in the ZFS snapshot's user_properties field.
// This is used to track CSI metadata like NFS share IDs, NVMe-oF subsystem IDs, etc.
func (c *Client) SetSnapshotProperties(ctx context.Context, snapshotID string, updateProperties map[string]string, removeProperties []string) error {
	klog.V(4).Infof("Setting %d user properties on snapshot %s: %v", len(updateProperties), snapshotID, updateProperties)

	if len(updateProperties) == 0 && len(removeProperties) == 0 {
		return nil
	}

	// TrueNAS pool.snapshot.update accepts user_properties_update as a list of objects
	// The API expects: {"user_properties_update": [{"key": "property_name", "value": "property_value"}, ...]}
	// Convert our simple map to the list format expected by TrueNAS
	userPropsUpdate := make([]map[string]string, 0, len(updateProperties))
	for key, value := range updateProperties {
		userPropsUpdate = append(userPropsUpdate, map[string]string{
			queryOptKey: key,
			"value":     value,
		})
	}

	params := map[string]interface{}{
		queryOptUserPropsUpdate: userPropsUpdate,
	}
	if len(removeProperties) > 0 {
		params["user_properties_remove"] = removeProperties
	}

	klog.V(4).Infof("Sending pool.snapshot.update with user_properties_update: %v", userPropsUpdate)

	var result Snapshot
	err := c.Call(ctx, "pool.snapshot.update", []interface{}{snapshotID, params}, &result)
	if err != nil {
		return fmt.Errorf("failed to set user properties on snapshot %s: %w", snapshotID, err)
	}

	klog.V(4).Infof("Successfully set %d user properties on snapshot: %s", len(updateProperties), snapshotID)
	return nil
}

// DatasetWithProperties represents a dataset with its user properties.
// This struct is used when querying datasets with extra properties included.
//
//nolint:govet // fieldalignment: struct embeds Dataset for readability.
type DatasetWithProperties struct {
	Dataset
	UserProperties map[string]UserProperty `json:"user_properties,omitempty"`
}

// UserProperty represents a ZFS user property value.
type UserProperty struct {
	Value  string `json:"value"`
	Source string `json:"source,omitempty"`
}

// GetDatasetWithProperties queries a single dataset by exact ID and returns it with all user properties.
// This is the O(1) lookup primitive for volumes whose ID is the full dataset path (e.g., "pool/parent/pvc-xxx").
// Returns nil, nil if the dataset is not found.
func (c *Client) GetDatasetWithProperties(ctx context.Context, datasetID string) (*DatasetWithProperties, error) {
	klog.V(4).Infof("GetDatasetWithProperties: querying dataset %s", datasetID)

	var result []DatasetWithProperties
	queryOpts := datasetQueryOptions(true, datasetDecodedProperties)
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", datasetID},
		},
		queryOpts,
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query dataset %s with properties: %w", datasetID, err)
	}

	if len(result) == 0 {
		klog.V(4).Infof("GetDatasetWithProperties: dataset %s not found", datasetID)
		return nil, nil //nolint:nilnil // nil, nil indicates "not found" - callers check for nil result
	}

	klog.V(4).Infof("GetDatasetWithProperties: found dataset %s", datasetID)
	return &result[0], nil
}

// GetDatasetProperties retrieves ZFS user properties from a dataset.
// Returns a map of property name to value for the requested properties.
// Properties that don't exist will not be included in the returned map.
func (c *Client) GetDatasetProperties(ctx context.Context, datasetID string, propertyNames []string) (map[string]string, error) {
	klog.V(4).Infof("Getting %d user properties from dataset %s: %v", len(propertyNames), datasetID, propertyNames)

	// Query the dataset with extra options to include user_properties
	// TrueNAS pool.dataset.query extra options:
	// - "flat": true - return flat list instead of tree
	// - "retrieve_children": false - don't retrieve child datasets
	// - "user_properties": true - include user-defined ZFS properties
	// Note: "properties": true was causing TypeError in TrueNAS because it expects
	// a list of ZFS property names, not a boolean. We only need user_properties, so
	// an empty list skips loading ZFS properties entirely.
	var result []DatasetWithProperties
	queryOpts := datasetQueryOptions(true, []string{})
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", datasetID},
		},
		queryOpts,
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query dataset properties for %s: %w", datasetID, err)
	}

	if len(result) == 0 {
		klog.V(4).Infof("GetDatasetProperties: dataset %s not found", datasetID)
		return nil, fmt.Errorf("dataset not found: %s: %w", datasetID, ErrDatasetNotFound)
	}

	// Extract requested properties from user_properties
	props := make(map[string]string)
	dataset := result[0]

	klog.V(4).Infof("GetDatasetProperties: dataset %s has UserProperties=%v", datasetID, dataset.UserProperties)

	if dataset.UserProperties == nil {
		klog.V(4).Infof("Dataset %s has no user properties", datasetID)
		return props, nil
	}

	for _, name := range propertyNames {
		if prop, ok := dataset.UserProperties[name]; ok {
			klog.V(5).Infof("Found property %q = %q", name, prop.Value)
			props[name] = prop.Value
		} else {
			klog.V(5).Infof("Property %q not found in user_properties", name)
		}
	}

	klog.V(4).Infof("Retrieved %d user properties from dataset %s: %v", len(props), datasetID, props)
	return props, nil
}

// GetAllDatasetProperties retrieves all ZFS user properties from a dataset.
// Returns a map of all property names to values.
func (c *Client) GetAllDatasetProperties(ctx context.Context, datasetID string) (map[string]string, error) {
	klog.V(4).Infof("Getting all user properties from dataset: %s", datasetID)

	// Query the dataset with user_properties only (no ZFS properties are read here)
	var result []DatasetWithProperties
	queryOpts := datasetQueryOptions(true, []string{})
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", datasetID},
		},
		queryOpts,
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query dataset properties for %s: %w", datasetID, err)
	}

	if len(result) == 0 {
		return nil, fmt.Errorf("dataset not found: %s: %w", datasetID, ErrDatasetNotFound)
	}

	// Extract all user properties
	props := make(map[string]string)
	dataset := result[0]

	if dataset.UserProperties == nil {
		klog.V(4).Infof("Dataset %s has no user properties", datasetID)
		return props, nil
	}

	for name, prop := range dataset.UserProperties {
		props[name] = prop.Value
	}

	klog.V(4).Infof("Retrieved %d user properties from dataset: %s", len(props), datasetID)
	return props, nil
}

// InheritDatasetProperty removes a ZFS user property from a dataset.
// Uses the documented pool.dataset.update API with user_properties_update and remove flag.
func (c *Client) InheritDatasetProperty(ctx context.Context, datasetID, propertyName string) error {
	klog.V(4).Infof("Removing user property %s from dataset: %s", propertyName, datasetID)

	params := map[string]interface{}{
		queryOptUserPropsUpdate: []map[string]interface{}{
			{queryOptKey: propertyName, "remove": true},
		},
	}

	var result Dataset
	err := c.Call(ctx, "pool.dataset.update", []interface{}{datasetID, params}, &result)
	if err != nil {
		return fmt.Errorf("failed to remove user property %s on dataset %s: %w", propertyName, datasetID, err)
	}

	klog.V(4).Infof("Successfully removed user property %s from dataset: %s", propertyName, datasetID)
	return nil
}

// ClearDatasetProperties removes multiple ZFS user properties from a dataset.
// This is a convenience method that calls InheritDatasetProperty for each property.
func (c *Client) ClearDatasetProperties(ctx context.Context, datasetID string, propertyNames []string) error {
	klog.V(4).Infof("Clearing %d user properties from dataset: %s", len(propertyNames), datasetID)

	for _, name := range propertyNames {
		if err := c.InheritDatasetProperty(ctx, datasetID, name); err != nil {
			return fmt.Errorf("failed to clear property %s: %w", name, err)
		}
	}

	klog.V(4).Infof("Successfully cleared %d user properties from dataset: %s", len(propertyNames), datasetID)
	return nil
}

// ReplicationRunOnetimeParams contains parameters for running a one-time replication task.
// This is used for creating detached snapshots via zfs send/receive.
//
//nolint:govet // fieldalignment: prefer readability over memory alignment for config structs
type ReplicationRunOnetimeParams struct {
	Direction               string   `json:"direction"`                  // "PUSH" or "PULL"
	Transport               string   `json:"transport"`                  // "LOCAL", "SSH", or "SSH+NETCAT"
	SourceDatasets          []string `json:"source_datasets"`            // Source dataset paths
	TargetDataset           string   `json:"target_dataset"`             // Target dataset path
	Recursive               bool     `json:"recursive"`                  // Recursive replication
	Properties              bool     `json:"properties"`                 // Include ZFS properties
	PropertiesExclude       []string `json:"properties_exclude"`         // Properties to exclude
	Replicate               bool     `json:"replicate"`                  // Full filesystem replication
	Encryption              bool     `json:"encryption"`                 // Enable encryption
	Name                    *string  `json:"name,omitempty"`             // Snapshot name to create
	NameRegex               *string  `json:"name_regex,omitempty"`       // Regex for snapshot names
	NamingSchema            []string `json:"naming_schema"`              // Naming schema for snapshots
	AlsoIncludeNamingSchema []string `json:"also_include_naming_schema"` // Additional naming schemas
	RetentionPolicy         string   `json:"retention_policy"`           // "SOURCE", "CUSTOM", or "NONE"
	Readonly                string   `json:"readonly"`                   // "SET", "REQUIRE", "IGNORE"
	AllowFromScratch        bool     `json:"allow_from_scratch"`         // Allow initial full send
}

// ReplicationJobState represents the state of a replication job.
//
//nolint:govet // fieldalignment: prefer readability over memory alignment for API response structs
type ReplicationJobState struct {
	ID          int                    `json:"id"`
	Method      string                 `json:"method"`
	State       string                 `json:"state"` // "WAITING", "RUNNING", "SUCCESS", "FAILED"
	Progress    map[string]interface{} `json:"progress"`
	Error       string                 `json:"error"`
	Result      interface{}            `json:"result"`
	TimeStarted *ejsonDate             `json:"time_started,omitempty"`
	TimeEnded   *ejsonDate             `json:"time_finished,omitempty"`
	Arguments   []json.RawMessage      `json:"arguments,omitempty"` // the call's params
}

type ejsonDate struct {
	time.Time
}

func (e *ejsonDate) UnmarshalJSON(data []byte) error {
	aux := struct {
		Time int64 `json:"$date"`
	}{}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	e.Time = time.UnixMilli(aux.Time)
	return nil
}

func (e ejsonDate) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Time int64 `json:"$date"`
	}{
		Time: e.UnixMilli(),
	})
}

// RunOnetimeReplication runs a one-time replication task using zfs send/receive.
// This is the core method for creating detached snapshots - it performs a full
// data copy from source to destination without maintaining ZFS clone dependencies.
//
// The replication uses LOCAL transport for same-system operations (detached snapshots),
// which means the data is copied using zfs send | zfs receive within the same TrueNAS system.
//
// Returns the job ID which can be used to poll for completion status.
func (c *Client) RunOnetimeReplication(ctx context.Context, params ReplicationRunOnetimeParams) (int, error) {
	klog.Infof("RunOnetimeReplication: Starting replication %s -> %s (transport: %s)",
		params.SourceDatasets, params.TargetDataset, params.Transport)

	var jobID int
	err := c.Call(ctx, "replication.run_onetime", []interface{}{params}, &jobID)
	if err != nil {
		klog.Errorf("RunOnetimeReplication: Failed to start: %v", err)
		return 0, fmt.Errorf("failed to start one-time replication: %w", err)
	}

	klog.Infof("RunOnetimeReplication: Started job %d for %s -> %s", jobID, params.SourceDatasets, params.TargetDataset)
	return jobID, nil
}

// GetJobStatus retrieves the status of a job by its ID.
// Used to poll for completion of long-running operations like replication.
func (c *Client) GetJobStatus(ctx context.Context, jobID int) (*ReplicationJobState, error) {
	klog.V(5).Infof("Getting job status for job %d", jobID)

	// Query returns an array, we need to get the first element
	var jobs []ReplicationJobState
	err := c.Call(ctx, "core.get_jobs", []interface{}{
		[]interface{}{
			[]interface{}{"id", "=", jobID},
		},
	}, &jobs)
	if err != nil {
		return nil, fmt.Errorf("failed to get job status: %w", err)
	}

	if len(jobs) == 0 {
		return nil, fmt.Errorf("job %d: %w", jobID, ErrJobNotFound)
	}

	return &jobs[0], nil
}

// WaitForJob waits for a job to complete, polling at the specified interval.
// Returns nil if the job succeeds, or an error if it fails or times out.
func (c *Client) WaitForJob(ctx context.Context, jobID int, pollInterval time.Duration) error {
	klog.V(4).Infof("Waiting for job %d to complete", jobID)

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("context canceled while waiting for job %d: %w", jobID, ctx.Err())
		case <-ticker.C:
			status, err := c.GetJobStatus(ctx, jobID)
			if err != nil {
				// core.get_jobs only knows jobs middlewared still holds in memory; a
				// job that is gone (middlewared restarted) never comes back, and a
				// closed client never answers. Keep polling only through transient
				// failures such as a reconnect in progress.
				if errors.Is(err, ErrJobNotFound) || errors.Is(err, ErrClientClosed) {
					return fmt.Errorf("waiting for job %d: %w", jobID, err)
				}
				klog.Warningf("Failed to get job %d status: %v", jobID, err)
				continue
			}

			klog.V(5).Infof("Job %d state: %s", jobID, status.State)

			switch status.State {
			case "SUCCESS":
				klog.V(4).Infof("Job %d completed successfully", jobID)
				return nil
			case "FAILED":
				return fmt.Errorf("job %d: %w: %s", jobID, ErrJobFailed, status.Error)
			case "ABORTED":
				return fmt.Errorf("job %d: %w", jobID, ErrJobAborted)
			case "WAITING", "RUNNING":
				// Still in progress, continue polling
				continue
			default:
				klog.Warningf("Unknown job state: %s", status.State)
			}
		}
	}
}

// FindReplicationJobsForTarget returns the one-time replication jobs middlewared still
// holds (it forgets them on restart) that replicate into target, oldest first.
func (c *Client) FindReplicationJobsForTarget(ctx context.Context, target string) ([]ReplicationJobState, error) {
	var jobs []ReplicationJobState
	err := c.Call(ctx, "core.get_jobs", []interface{}{
		[]interface{}{
			[]interface{}{"method", "=", "replication.run_onetime"},
		},
	}, &jobs)
	if err != nil {
		return nil, fmt.Errorf("failed to query replication jobs: %w", err)
	}

	matching := make([]ReplicationJobState, 0, len(jobs))
	for i := range jobs {
		if len(jobs[i].Arguments) == 0 {
			continue
		}
		var params struct {
			TargetDataset string `json:"target_dataset"`
		}
		if json.Unmarshal(jobs[i].Arguments[0], &params) == nil && params.TargetDataset == target {
			matching = append(matching, jobs[i])
		}
	}
	slices.SortFunc(matching, func(a, b ReplicationJobState) int { return a.ID - b.ID })
	return matching, nil
}

// RunOnetimeReplicationAndWait runs a one-time replication and waits for completion.
// This is a convenience method that combines RunOnetimeReplication and WaitForJob.
func (c *Client) RunOnetimeReplicationAndWait(ctx context.Context, params ReplicationRunOnetimeParams, pollInterval time.Duration) error {
	jobID, err := c.RunOnetimeReplication(ctx, params)
	if err != nil {
		return err
	}

	return c.WaitForJob(ctx, jobID, pollInterval)
}

// FindDatasetsByProperty searches for datasets that have a specific ZFS user property value.
// This is useful for:
// - Finding all volumes managed by tns-csi (property: tns-csi:managed_by, value: tns-csi)
// - Finding a volume by its CSI volume name
// - Orphan detection and volume recovery
//
// The search is performed under the specified prefix (e.g., "tank/k8s").
// If prefix is empty, searches all datasets across all pools.
// Returns a list of DatasetWithProperties that match the property filter.
func (c *Client) FindDatasetsByProperty(ctx context.Context, prefix, propertyName, propertyValue string) ([]DatasetWithProperties, error) {
	klog.V(4).Infof("Finding datasets with property %s=%s under prefix: %q", propertyName, propertyValue, prefix)

	// Query datasets under the prefix that carry the property, with user properties included.
	// With flat=true the id/property filters still match every descendant under the prefix;
	// retrieve_children=false only drops the nested "children" copies (see datasetQueryOptions).
	var result []DatasetWithProperties
	err := c.Call(ctx, "pool.dataset.query", []interface{}{
		propertyQueryFilters(prefix, propertyName, propertyValue),
		datasetQueryOptions(true, datasetDecodedProperties),
	}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query datasets with properties: %w", err)
	}
	klog.V(4).Infof("Query returned %d datasets (prefix: %q)", len(result), prefix)

	// Re-check the match client-side. The server-side filter already did this, but the
	// check is cheap and keeps results correct if a property name had to fall back to
	// prefix-only filtering (see propertyQueryFilters).
	// If propertyValue is empty, match any dataset that has the property (regardless of value)
	var matched []DatasetWithProperties
	for _, ds := range result {
		if ds.UserProperties == nil {
			continue
		}
		if prop, ok := ds.UserProperties[propertyName]; ok {
			// Empty propertyValue means "match any value" (just check property exists)
			if propertyValue == "" || prop.Value == propertyValue {
				matched = append(matched, ds)
			}
		}
	}

	klog.V(4).Infof("Found %d datasets with property %s=%s (out of %d returned)", len(matched), propertyName, propertyValue, len(result))
	return matched, nil
}

// datasetDecodedProperties are the ZFS properties the Dataset struct decodes (Used,
// Available, Volsize, Refquota, Origin, ReceiveResumeToken). Requesting only these keeps pool.dataset.query from loading
// and serializing every ZFS property of every matching dataset, which the client would
// discard during decoding anyway. Top-level fields (id, name, pool, type, mountpoint) are
// always returned. Keep this in sync with the Dataset struct.
var datasetDecodedProperties = []string{"used", "available", "volsize", "refquota", "origin", "receive_resume_token"}

// datasetQueryOptions builds pool.dataset.query options that return only what the client
// decodes:
//   - flat=true, retrieve_children=false: one flat entry per matching dataset. The
//     middleware's defaults also embed each dataset's whole child tree in a nested
//     "children" field, duplicating descendants that an "id ^ prefix" scan already
//     returns as their own entries (and returning an entire subtree for an exact-id
//     lookup of a parent). With flat=true, filters still match descendants.
//   - properties: the ZFS properties to load; pass an empty (non-nil) slice when only
//     user properties are needed.
func datasetQueryOptions(userProperties bool, properties []string) map[string]interface{} {
	return map[string]interface{}{
		queryOptExtra: map[string]interface{}{
			queryOptFlat:             true,
			queryOptRetrieveChildren: false,
			queryOptUserProperties:   userProperties,
			queryOptProperties:       properties,
		},
	}
}

// propertyQueryFilters builds the pool.dataset.query filters for FindDatasetsByProperty.
//
// The user-property match is done server-side so TrueNAS returns only matching
// datasets. Filtering client-side instead means fetching every dataset under the
// prefix (with an empty prefix: every dataset on the system) together with all of its
// properties, which on a NAS with a few thousand datasets is tens of MB — more than
// the WebSocket read limit, so the connection drops and the call fails.
//
//   - propertyValue set:   ["user_properties.<name>.value", "=", value]
//   - propertyValue empty: ["user_properties.<name>", "!=", null] (property exists)
//
// The middleware splits filter paths on ".", so a property name containing "." cannot
// be addressed and falls back to prefix-only filtering (callers re-check client-side).
// An empty prefix adds no id filter: ["id", "^", ""] is not reliably handled.
func propertyQueryFilters(prefix, propertyName, propertyValue string) []interface{} {
	filters := []interface{}{}
	if prefix != "" {
		filters = append(filters, []interface{}{"id", "^", prefix})
	}
	if propertyName == "" || strings.Contains(propertyName, ".") {
		return filters
	}

	path := "user_properties." + propertyName
	if propertyValue == "" {
		return append(filters, []interface{}{path, "!=", nil})
	}
	return append(filters, []interface{}{path + ".value", "=", propertyValue})
}

// FindManagedDatasets finds all datasets managed by tns-csi under the given prefix.
// This is a convenience method that searches for datasets with PropertyManagedBy=ManagedByValue.
// Useful for listing all CSI-provisioned volumes and orphan detection.
func (c *Client) FindManagedDatasets(ctx context.Context, prefix string) ([]DatasetWithProperties, error) {
	return c.FindDatasetsByProperty(ctx, prefix, PropertyManagedBy, ManagedByValue)
}

// FindDatasetByCSIVolumeName finds a dataset by its CSI volume name (PVC name).
// Returns the dataset if found, or nil if not found.
// This is useful for volume recovery when the controller restarts.
func (c *Client) FindDatasetByCSIVolumeName(ctx context.Context, prefix, csiVolumeName string) (*DatasetWithProperties, error) {
	datasets, err := c.FindDatasetsByProperty(ctx, prefix, PropertyCSIVolumeName, csiVolumeName)
	if err != nil {
		return nil, err
	}

	if len(datasets) == 0 {
		return nil, nil //nolint:nilnil // nil, nil indicates "not found" - callers check for nil dataset
	}

	if len(datasets) > 1 {
		klog.Warningf("Found multiple datasets with CSI volume name %s (returning first): %d datasets", csiVolumeName, len(datasets))
	}

	return &datasets[0], nil
}

// =============================================================================
// iSCSI API Methods
// =============================================================================

// ISCSIGlobalConfig represents the global iSCSI configuration.
type ISCSIGlobalConfig struct {
	PoolAvailThreshold *int     `json:"pool_avail_threshold,omitempty"`
	Basename           string   `json:"basename"`
	ISNSServers        []string `json:"isns_servers"`
	ID                 int      `json:"id"`
}

// GetISCSIGlobalConfig retrieves the global iSCSI configuration.
func (c *Client) GetISCSIGlobalConfig(ctx context.Context) (*ISCSIGlobalConfig, error) {
	klog.V(4).Infof("Getting iSCSI global configuration")

	var result ISCSIGlobalConfig
	err := c.Call(ctx, "iscsi.global.config", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to get iSCSI global config: %w", err)
	}

	klog.V(4).Infof("iSCSI global config: basename=%s", result.Basename)
	return &result, nil
}

// ISCSIPortal represents an iSCSI portal (network interface for iSCSI traffic).
type ISCSIPortal struct {
	Comment string              `json:"comment"`
	Listen  []ISCSIPortalListen `json:"listen"`
	ID      int                 `json:"id"`
	Tag     int                 `json:"tag"`
}

// ISCSIPortalListen represents a portal listen address.
type ISCSIPortalListen struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// QueryISCSIPortals retrieves all iSCSI portals.
func (c *Client) QueryISCSIPortals(ctx context.Context) ([]ISCSIPortal, error) {
	klog.V(4).Infof("Querying iSCSI portals")

	var result []ISCSIPortal
	err := c.Call(ctx, "iscsi.portal.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query iSCSI portals: %w", err)
	}

	klog.V(4).Infof("Found %d iSCSI portals", len(result))
	return result, nil
}

// ISCSIInitiator represents an iSCSI initiator group.
type ISCSIInitiator struct {
	Comment    string   `json:"comment"`
	Initiators []string `json:"initiators"`
	ID         int      `json:"id"`
	Tag        int      `json:"tag"`
}

// QueryISCSIInitiators retrieves all iSCSI initiator groups.
func (c *Client) QueryISCSIInitiators(ctx context.Context) ([]ISCSIInitiator, error) {
	klog.V(4).Infof("Querying iSCSI initiators")

	var result []ISCSIInitiator
	err := c.Call(ctx, "iscsi.initiator.query", []interface{}{}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query iSCSI initiators: %w", err)
	}

	klog.V(4).Infof("Found %d iSCSI initiator groups", len(result))
	return result, nil
}

// CreateISCSIInitiator creates an iSCSI initiator group.
func (c *Client) CreateISCSIInitiator(ctx context.Context, initiators []string, comment string) (*ISCSIInitiator, error) {
	var result ISCSIInitiator
	params := map[string]interface{}{"initiators": initiators, "comment": comment}
	if err := c.Call(ctx, "iscsi.initiator.create", []interface{}{params}, &result); err != nil {
		return nil, fmt.Errorf("failed to create iSCSI initiator group: %w", err)
	}
	return &result, nil
}

// UpdateISCSIInitiator replaces the initiators of an iSCSI initiator group.
func (c *Client) UpdateISCSIInitiator(ctx context.Context, id int, initiators []string) (*ISCSIInitiator, error) {
	var result ISCSIInitiator
	params := map[string]interface{}{"initiators": initiators}
	if err := c.Call(ctx, "iscsi.initiator.update", []interface{}{id, params}, &result); err != nil {
		return nil, fmt.Errorf("failed to update iSCSI initiator group %d: %w", id, err)
	}
	return &result, nil
}

// ISCSITargetGroup represents a target group configuration (portal + initiator + auth).
type ISCSITargetGroup struct {
	Auth       *int   `json:"auth,omitempty"`
	AuthMethod string `json:"authmethod,omitempty"`
	Portal     int    `json:"portal"`
	Initiator  int    `json:"initiator"`
}

// ISCSITargetCreateParams represents parameters for iSCSI target creation.
type ISCSITargetCreateParams struct {
	Name   string             `json:"name"`             // Target name (appended to base IQN)
	Alias  string             `json:"alias,omitempty"`  // Human-readable alias
	Mode   string             `json:"mode,omitempty"`   // "ISCSI", "FC", "BOTH" (default: ISCSI)
	Groups []ISCSITargetGroup `json:"groups,omitempty"` // Portal/initiator/auth groups
}

// ISCSITarget represents an iSCSI target.
type ISCSITarget struct {
	Name   string             `json:"name"`
	Alias  string             `json:"alias"`
	Mode   string             `json:"mode"`
	Groups []ISCSITargetGroup `json:"groups"`
	ID     int                `json:"id"`
}

// CreateISCSITarget creates a new iSCSI target.
func (c *Client) CreateISCSITarget(ctx context.Context, params ISCSITargetCreateParams) (*ISCSITarget, error) {
	klog.V(4).Infof("Creating iSCSI target: %s", params.Name)

	// Set default mode if not specified
	if params.Mode == "" {
		params.Mode = "ISCSI"
	}

	var result ISCSITarget
	err := c.Call(ctx, "iscsi.target.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create iSCSI target: %w", err)
	}

	klog.V(4).Infof("Successfully created iSCSI target with ID: %d", result.ID)
	return &result, nil
}

// UpdateISCSITarget replaces the portal/initiator groups of an iSCSI target.
func (c *Client) UpdateISCSITarget(ctx context.Context, id int, groups []ISCSITargetGroup) (*ISCSITarget, error) {
	var result ISCSITarget
	params := map[string]interface{}{"groups": groups}
	if err := c.Call(ctx, "iscsi.target.update", []interface{}{id, params}, &result); err != nil {
		return nil, fmt.Errorf("failed to update iSCSI target %d: %w", id, err)
	}
	return &result, nil
}

// DeleteISCSITarget deletes an iSCSI target.
func (c *Client) DeleteISCSITarget(ctx context.Context, targetID int, force bool) error {
	klog.V(4).Infof("Deleting iSCSI target: %d (force=%v)", targetID, force)

	var result bool
	err := c.Call(ctx, "iscsi.target.delete", []interface{}{targetID, force}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete iSCSI target: %w", err)
	}

	if !result {
		return fmt.Errorf("%w: target ID %d", ErrISCSITargetDeletionFailed, targetID)
	}

	klog.V(4).Infof("Successfully deleted iSCSI target: %d", targetID)
	return nil
}

// QueryISCSITargets retrieves iSCSI targets matching the given filters.
func (c *Client) QueryISCSITargets(ctx context.Context, filters []interface{}) ([]ISCSITarget, error) {
	klog.V(4).Infof("Querying iSCSI targets with filters: %v", filters)

	if filters == nil {
		filters = []interface{}{}
	}

	var result []ISCSITarget
	err := c.Call(ctx, "iscsi.target.query", []interface{}{filters}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query iSCSI targets: %w", err)
	}

	klog.V(4).Infof("Found %d iSCSI targets", len(result))
	return result, nil
}

// ISCSITargetByName finds an iSCSI target by name.
func (c *Client) ISCSITargetByName(ctx context.Context, name string) (*ISCSITarget, error) {
	filters := []interface{}{
		[]interface{}{filterFieldName, "=", name},
	}

	targets, err := c.QueryISCSITargets(ctx, filters)
	if err != nil {
		return nil, err
	}

	if len(targets) == 0 {
		return nil, nil //nolint:nilnil // nil, nil indicates "not found"
	}

	return &targets[0], nil
}

// ISCSIExtentCreateParams represents parameters for iSCSI extent creation.
type ISCSIExtentCreateParams struct {
	Enabled     *bool  `json:"enabled,omitempty"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Disk        string `json:"disk,omitempty"`
	Path        string `json:"path,omitempty"`
	RPM         string `json:"rpm,omitempty"`
	Comment     string `json:"comment,omitempty"`
	Filesize    int64  `json:"filesize,omitempty"`
	Blocksize   int    `json:"blocksize,omitempty"`
	InsecureTPC bool   `json:"insecure_tpc,omitempty"`
	Xen         bool   `json:"xen,omitempty"`
}

// ISCSIExtent represents an iSCSI extent.
type ISCSIExtent struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Disk      string `json:"disk"`
	Path      string `json:"path"`
	RPM       string `json:"rpm"`
	Comment   string `json:"comment"`
	ID        int    `json:"id"`
	Blocksize int    `json:"blocksize"`
	Enabled   bool   `json:"enabled"`
}

// CreateISCSIExtent creates a new iSCSI extent.
func (c *Client) CreateISCSIExtent(ctx context.Context, params ISCSIExtentCreateParams) (*ISCSIExtent, error) {
	klog.V(4).Infof("Creating iSCSI extent: %s (type=%s)", params.Name, params.Type)

	var result ISCSIExtent
	err := c.Call(ctx, "iscsi.extent.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create iSCSI extent: %w", err)
	}

	klog.V(4).Infof("Successfully created iSCSI extent with ID: %d", result.ID)
	return &result, nil
}

// DeleteISCSIExtent deletes an iSCSI extent.
func (c *Client) DeleteISCSIExtent(ctx context.Context, extentID int, removeFile, force bool) error {
	klog.V(4).Infof("Deleting iSCSI extent: %d (removeFile=%v, force=%v)", extentID, removeFile, force)

	// Pass parameters as positional arguments: id, remove, force
	var result bool
	err := c.Call(ctx, "iscsi.extent.delete", []interface{}{extentID, removeFile, force}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete iSCSI extent: %w", err)
	}

	if !result {
		return fmt.Errorf("%w: extent ID %d", ErrISCSIExtentDeletionFailed, extentID)
	}

	klog.V(4).Infof("Successfully deleted iSCSI extent: %d", extentID)
	return nil
}

// QueryISCSIExtents retrieves iSCSI extents matching the given filters.
func (c *Client) QueryISCSIExtents(ctx context.Context, filters []interface{}) ([]ISCSIExtent, error) {
	klog.V(4).Infof("Querying iSCSI extents with filters: %v", filters)

	if filters == nil {
		filters = []interface{}{}
	}

	var result []ISCSIExtent
	err := c.Call(ctx, "iscsi.extent.query", []interface{}{filters}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query iSCSI extents: %w", err)
	}

	klog.V(4).Infof("Found %d iSCSI extents", len(result))
	return result, nil
}

// ISCSIExtentByName finds an iSCSI extent by name.
func (c *Client) ISCSIExtentByName(ctx context.Context, name string) (*ISCSIExtent, error) {
	filters := []interface{}{
		[]interface{}{filterFieldName, "=", name},
	}

	extents, err := c.QueryISCSIExtents(ctx, filters)
	if err != nil {
		return nil, err
	}

	if len(extents) == 0 {
		return nil, nil //nolint:nilnil // nil, nil indicates "not found"
	}

	return &extents[0], nil
}

// ISCSITargetExtentCreateParams represents parameters for target-extent association.
type ISCSITargetExtentCreateParams struct {
	Target int `json:"target"` // Target ID
	Extent int `json:"extent"` // Extent ID
	LunID  int `json:"lunid"`  // LUN number (typically 0 for single-extent targets)
}

// ISCSITargetExtent represents a target-extent association (LUN mapping).
type ISCSITargetExtent struct {
	ID     int `json:"id"`
	Target int `json:"target"` // Target ID
	Extent int `json:"extent"` // Extent ID
	LunID  int `json:"lunid"`  // LUN number
}

// CreateISCSITargetExtent creates a target-extent association (maps extent to target as LUN).
func (c *Client) CreateISCSITargetExtent(ctx context.Context, params ISCSITargetExtentCreateParams) (*ISCSITargetExtent, error) {
	klog.V(4).Infof("Creating iSCSI target-extent association: target=%d, extent=%d, lun=%d",
		params.Target, params.Extent, params.LunID)

	var result ISCSITargetExtent
	err := c.Call(ctx, "iscsi.targetextent.create", []interface{}{params}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to create iSCSI target-extent association: %w", err)
	}

	klog.V(4).Infof("Successfully created iSCSI target-extent association with ID: %d", result.ID)
	return &result, nil
}

// DeleteISCSITargetExtent deletes a target-extent association.
func (c *Client) DeleteISCSITargetExtent(ctx context.Context, targetExtentID int, force bool) error {
	klog.V(4).Infof("Deleting iSCSI target-extent association: %d (force=%v)", targetExtentID, force)

	var result bool
	err := c.Call(ctx, "iscsi.targetextent.delete", []interface{}{targetExtentID, force}, &result)
	if err != nil {
		return fmt.Errorf("failed to delete iSCSI target-extent association: %w", err)
	}

	if !result {
		return fmt.Errorf("%w: target-extent ID %d", ErrISCSITargetExtentDeletionFailed, targetExtentID)
	}

	klog.V(4).Infof("Successfully deleted iSCSI target-extent association: %d", targetExtentID)
	return nil
}

// QueryISCSITargetExtents retrieves target-extent associations matching the given filters.
func (c *Client) QueryISCSITargetExtents(ctx context.Context, filters []interface{}) ([]ISCSITargetExtent, error) {
	klog.V(4).Infof("Querying iSCSI target-extent associations with filters: %v", filters)

	if filters == nil {
		filters = []interface{}{}
	}

	var result []ISCSITargetExtent
	err := c.Call(ctx, "iscsi.targetextent.query", []interface{}{filters}, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to query iSCSI target-extent associations: %w", err)
	}

	klog.V(4).Infof("Found %d iSCSI target-extent associations", len(result))
	return result, nil
}

// ISCSITargetExtentByTarget finds target-extent associations for a given target ID.
func (c *Client) ISCSITargetExtentByTarget(ctx context.Context, targetID int) ([]ISCSITargetExtent, error) {
	filters := []interface{}{
		[]interface{}{"target", "=", targetID},
	}

	return c.QueryISCSITargetExtents(ctx, filters)
}

// ReloadISCSIService triggers a reload of the iSCSI service to pick up new configuration.
// This is needed after creating targets to make them discoverable via iSCSI discovery.
func (c *Client) ReloadISCSIService(ctx context.Context) error {
	klog.V(4).Info("Reloading iSCSI service to apply configuration changes")

	// For iSCSI, the service name is "iscsitarget" on TrueNAS Scale.
	jobID, err := c.reloadService(ctx, "iscsitarget")
	if err != nil {
		return err
	}

	klog.V(4).Infof("iSCSI service reload completed (job ID: %d)", jobID)
	return nil
}

// reloadService runs service.control RELOAD for a service and returns the job ID.
// service.control(verb, service, options) is the documented API for managing services;
// it returns a job ID (integer), not a boolean.
//
// It falls back to RESTART only when middlewared itself rejects the RELOAD with an API
// error (the verb is not supported for that service or release). A lost response, an
// expired context or a connection failure is returned as is: the RELOAD may already have
// run, and a RESTART would drop every active session of the service (for iSCSI, every
// mounted volume on every node) to work around a failure that was never the service's.
func (c *Client) reloadService(ctx context.Context, service string) (int, error) {
	var jobID int
	err := c.Call(ctx, "service.control", []interface{}{"RELOAD", service}, &jobID)
	if err == nil {
		return jobID, nil
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		return 0, fmt.Errorf("failed to reload %s service: %w", service, err)
	}
	klog.Warningf("Service %s rejected RELOAD (%v), trying RESTART", service, err)
	if err := c.Call(ctx, "service.control", []interface{}{"RESTART", service}, &jobID); err != nil {
		return 0, fmt.Errorf("failed to reload/restart %s service: %w", service, err)
	}
	return jobID, nil
}

// ReloadSMBService triggers a reload of the SMB/CIFS service.
// This regenerates smb4.conf from the share database and sends SIGHUP to smbd.
// Needed after creating shares for ZFS clones: TrueNAS's initial config generation
// during sharing.smb.create can silently exclude the share if the clone's filesystem
// metadata isn't fully ready for os.getxattr() yet.
func (c *Client) ReloadSMBService(ctx context.Context) error {
	klog.V(4).Info("Reloading SMB/CIFS service to apply configuration changes")

	jobID, err := c.reloadService(ctx, "cifs")
	if err != nil {
		return err
	}

	klog.V(4).Infof("SMB/CIFS service reload completed (job ID: %d)", jobID)
	return nil
}

// queryFilters returns filters, or an empty filter list when filters is nil
// (TrueNAS expects either no params or a valid filter array).
func queryFilters(filters []interface{}) []interface{} {
	if filters == nil {
		return []interface{}{}
	}
	return filters
}

// QueryNFSShares returns the NFS shares matching filters (TrueNAS query-filters, e.g.
// [["path", "=", "/mnt/tank/pvc-1"]]). Prefer this over QueryAllNFSShares whenever the
// caller is looking for specific shares.
func (c *Client) QueryNFSShares(ctx context.Context, filters []interface{}) ([]NFSShare, error) {
	var result []NFSShare
	if err := c.Call(ctx, "sharing.nfs.query", []interface{}{queryFilters(filters)}, &result); err != nil {
		return nil, fmt.Errorf("failed to query NFS shares: %w", err)
	}
	return result, nil
}

// QuerySMBShares returns the SMB shares matching filters.
func (c *Client) QuerySMBShares(ctx context.Context, filters []interface{}) ([]SMBShare, error) {
	var result []SMBShare
	if err := c.Call(ctx, "sharing.smb.query", []interface{}{queryFilters(filters)}, &result); err != nil {
		return nil, fmt.Errorf("failed to query SMB shares: %w", err)
	}
	return result, nil
}

// QueryNVMeOFNamespaces returns the NVMe-oF namespaces matching filters, e.g.
// [["subsys_id", "=", 7]].
func (c *Client) QueryNVMeOFNamespaces(ctx context.Context, filters []interface{}) ([]NVMeOFNamespace, error) {
	var result []NVMeOFNamespace
	if err := c.Call(ctx, "nvmet.namespace.query", []interface{}{queryFilters(filters)}, &result); err != nil {
		return nil, fmt.Errorf("failed to query NVMe-oF namespaces: %w", err)
	}
	return result, nil
}

// QueryNVMeOFSubsystems returns the NVMe-oF subsystems matching filters, e.g.
// [["id", "=", 7]] or [["name", "=", nqn]].
func (c *Client) QueryNVMeOFSubsystems(ctx context.Context, filters []interface{}) ([]NVMeOFSubsystem, error) {
	var result []NVMeOFSubsystem
	if err := c.Call(ctx, "nvmet.subsys.query", []interface{}{queryFilters(filters)}, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListSubsystemsFailed, err)
	}
	return result, nil
}
