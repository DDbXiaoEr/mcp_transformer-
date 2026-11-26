package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	reconnectDelay      = 500 * time.Millisecond
	maxReconnectDelay   = 5 * time.Second
	initializeTimeout   = 10 * time.Second
	healthCheckInterval = 30 * time.Second
	healthCheckTimeout  = 5 * time.Second
)

var errUpstreamDown = errors.New("upstream MCP server is unavailable")

// newSharedHTTPClient returns an HTTP client whose transport pool is shared by
// every SSE / Streamable HTTP upstream. Reusing one pool lets keep-alive
// connections be reused across upstreams instead of each client maintaining
// its own idle connections.
func newSharedHTTPClient() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{}
	}
	t := base.Clone()
	t.MaxIdleConns = 100
	t.MaxIdleConnsPerHost = 20
	t.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: t}
}

// proxy wraps a swappable MCP client to one upstream. The upstream may be a
// stdio process (detected via stderr EOF) or an SSE / Streamable HTTP server
// (detected via connection-loss events and periodic pings). A monitor
// goroutine transparently reconnects with exponential backoff when it dies.
type proxy struct {
	name string
	cfg  ServerConfig

	// httpClient is shared across all HTTP-based upstreams for connection reuse.
	httpClient *http.Client

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.RWMutex
	client   *client.Client
	closed   bool
	restarts int

	// lost is signalled when an HTTP-based transport reports a broken
	// connection (currently only SSE supports this event).
	lost chan struct{}

	wg sync.WaitGroup
}

func newProxy(ctx context.Context, sc ServerConfig, httpClient *http.Client) (*proxy, error) {
	pctx, cancel := context.WithCancel(ctx)
	p := &proxy{
		name:       sc.Name,
		cfg:        sc,
		httpClient: httpClient,
		ctx:        pctx,
		cancel:     cancel,
		lost:       make(chan struct{}, 1),
	}
	if err := p.connect(pctx); err != nil {
		cancel()
		return nil, err
	}
	p.wg.Add(1)
	go p.monitor()
	return p, nil
}

// newClient creates a fresh upstream client for the configured transport.
func (p *proxy) newClient() (*client.Client, error) {
	switch p.cfg.Transport {
	case transportStdio:
		return client.NewStdioMCPClient(p.cfg.Command, envList(p.cfg.Env), p.cfg.Args...)
	case transportSSE:
		opts := []transport.ClientOption{client.WithHeaders(p.cfg.Headers)}
		if p.httpClient != nil {
			opts = append(opts, client.WithHTTPClient(p.httpClient))
		}
		return client.NewSSEMCPClient(p.cfg.URL, opts...)
	case transportStreamableHTTP:
		opts := []transport.StreamableHTTPCOption{transport.WithHTTPHeaders(p.cfg.Headers)}
		if p.httpClient != nil {
			opts = append(opts, transport.WithHTTPBasicClient(p.httpClient))
		}
		return client.NewStreamableHttpClient(p.cfg.URL, opts...)
	default:
		return nil, fmt.Errorf("unsupported transport %q", p.cfg.Transport)
	}
}

// connect creates a fresh client, performs the MCP handshake, and swaps it in
// as the current client on success.
func (p *proxy) connect(ctx context.Context) error {
	c, err := p.newClient()
	if err != nil {
		return fmt.Errorf("create %s client: %w", p.cfg.Transport, err)
	}
	// SSE requires Start before Initialize, and the SSE stream is bound to this
	// context, so pass the long-lived proxy context (not the init timeout).
	if err := c.Start(ctx); err != nil {
		_ = c.Close()
		return fmt.Errorf("start %s transport: %w", p.cfg.Transport, err)
	}
	initCtx, cancel := context.WithTimeout(ctx, initializeTimeout)
	defer cancel()
	if _, err := c.Initialize(initCtx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "mcptransformer", Version: "1.0.0"},
		},
	}); err != nil {
		_ = c.Close()
		return fmt.Errorf("initialize: %w", err)
	}

	// SSE transports can report a dropped event stream immediately; register
	// the hook here so losses between initialize and the monitor are not missed.
	if p.cfg.Transport == transportSSE {
		c.OnConnectionLost(func(err error) {
			select {
			case p.lost <- struct{}{}:
			default:
			}
		})
	}

	p.mu.Lock()
	p.client = c
	p.mu.Unlock()
	return nil
}

func (p *proxy) current() *client.Client {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.client
}

func (p *proxy) isClosed() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.closed
}

// status reports the current connection state of the upstream process.
func (p *proxy) status() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return "stopped"
	}
	if p.client == nil {
		return "down"
	}
	return "running"
}

func (p *proxy) restartCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.restarts
}

// monitor watches the current client for a lost upstream and reconnects with
// exponential backoff. Death detection is transport-specific: stdio relies on
// stderr EOF, while HTTP-based transports use connection-loss events and
// periodic pings.
func (p *proxy) monitor() {
	defer p.wg.Done()
	delay := reconnectDelay
	for {
		c := p.current()
		if c == nil {
			return
		}
		if !p.waitDisconnect(c) {
			return
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		if p.client == c {
			p.client = nil
		}
		p.mu.Unlock()
		_ = c.Close()

		if p.ctx.Err() != nil {
			return
		}
		log.Printf("[%s] upstream disconnected, reconnecting", p.name)
		for {
			if p.ctx.Err() != nil {
				return
			}
			if err := p.connect(p.ctx); err != nil {
				log.Printf("[%s] reconnect failed: %v (retrying in %s)", p.name, err, delay)
				if !sleepOrDone(p.ctx, delay) {
					return
				}
				if delay < maxReconnectDelay {
					delay *= 2
				}
				continue
			}
			p.mu.Lock()
			p.restarts++
			n := p.restarts
			p.mu.Unlock()
			delay = reconnectDelay
			log.Printf("[%s] reconnected (restarts=%d)", p.name, n)
			break
		}
	}
}

// waitDisconnect blocks until the given client's upstream is deemed gone.
// It returns false when the proxy is shutting down.
func (p *proxy) waitDisconnect(c *client.Client) bool {
	switch p.cfg.Transport {
	case transportStdio:
		stderr, ok := client.GetStderr(c)
		if !ok {
			return false
		}
		_, _ = io.Copy(&namedWriter{name: p.name}, stderr)
		return true
	default:
		return p.waitHTTPDisconnect(c)
	}
}

// waitHTTPDisconnect watches an SSE / Streamable HTTP client for a broken
// connection. SSE can notify us immediately via OnConnectionLost; for both
// HTTP transports we also ping periodically to catch silent failures (e.g. a
// restarted server with an invalidated session).
func (p *proxy) waitHTTPDisconnect(c *client.Client) bool {
	// Drop any stale signal left over from a previous connection.
	select {
	case <-p.lost:
	default:
	}

	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return false
		case <-p.lost:
			return true
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(p.ctx, healthCheckTimeout)
			err := c.Ping(pingCtx)
			cancel()
			if err == nil || p.ctx.Err() != nil || errors.Is(err, mcp.ErrMethodNotFound) {
				continue // healthy, shutting down, or server has no ping support
			}
			return true
		}
	}
}

func (p *proxy) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	c := p.client
	p.client = nil
	p.mu.Unlock()

	p.cancel()
	if c != nil {
		_ = c.Close()
	}
	p.wg.Wait()
}

func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (p *proxy) ListTools(ctx context.Context, req mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.ListTools(ctx, req)
}

func (p *proxy) ListResources(ctx context.Context, req mcp.ListResourcesRequest) (*mcp.ListResourcesResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.ListResources(ctx, req)
}

func (p *proxy) ListResourceTemplates(ctx context.Context, req mcp.ListResourceTemplatesRequest) (*mcp.ListResourceTemplatesResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.ListResourceTemplates(ctx, req)
}

func (p *proxy) ListPrompts(ctx context.Context, req mcp.ListPromptsRequest) (*mcp.ListPromptsResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.ListPrompts(ctx, req)
}

func (p *proxy) CallTool(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.CallTool(ctx, req)
}

func (p *proxy) ReadResource(ctx context.Context, req mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.ReadResource(ctx, req)
}

func (p *proxy) GetPrompt(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	c := p.current()
	if c == nil {
		return nil, errUpstreamDown
	}
	return c.GetPrompt(ctx, req)
}

type namedWriter struct {
	name string
}

func (w *namedWriter) Write(p []byte) (int, error) {
	log.Printf("[%s/stderr] %s", w.name, strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
