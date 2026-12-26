package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/net/netutil"
	"golang.org/x/time/rate"
)

const (
	queueLimit = 64
	queueBytes = 8 << 20
)

const pagesOrigin = "https://naturalselect.github.io"

// NOTE: Override at link time for a client hosted at the origin root.
var webOrigin = pagesOrigin

func BrowserLink(link string) string {
	base := webOrigin + "/"
	if webOrigin == pagesOrigin {
		base += "angela/"
	}
	// NOTE: The entire pairing link must stay out of the HTTP request.
	fragment := url.URL{Fragment: link}
	return base + "#connect=" + fragment.EscapedFragment()
}

type Attach struct {
	Generation uint64
	First      bool
}

type Delivery struct {
	Generation uint64
	Epoch      uint64
	Input      Input
}

type endpoint struct {
	listener net.Listener
	scheme   string
	host     string
	release  func()
}

type startup struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Controller struct {
	send          func(any)
	globalDataDir func() string
	openFunnel    func(context.Context, string, string, func(Progress)) (endpoint, error)

	mu       sync.Mutex
	sharing  *share
	starting *startup
	closed   bool
	next     uint64
	active   atomic.Pointer[peer]
}

type share struct {
	owner    *Controller
	endpoint endpoint
	server   *http.Server
	key      [32]byte
	attempts *rate.Limiter
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	workers  sync.WaitGroup
	stopOnce sync.Once
	paired   bool
}

type peer struct {
	generation uint64
	cancel     context.CancelFunc
	queue      chan Event
	bytes      atomic.Int64
	// NOTE: Each resume grants a new odd epoch to reject queued inputs.
	epoch atomic.Uint64
}

func New(send func(any), globalDataDir func() string) *Controller {
	return &Controller{send: send, globalDataDir: globalDataDir, openFunnel: openFunnel}
}

func (c *Controller) Start(ctx context.Context, conn Connection) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	runctx, cancel := context.WithCancel(ctx)
	attempt := &startup{cancel: cancel, done: make(chan struct{})}
	c.mu.Lock()
	if c.closed || c.sharing != nil || c.starting != nil {
		c.mu.Unlock()
		cancel()
		return "", errors.New("remote control is not available")
	}
	c.starting = attempt
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.starting == attempt {
			c.starting = nil
		}
		c.mu.Unlock()
		close(attempt.done)
	}()

	ep, err := c.openEndpoint(runctx, conn)
	if err != nil {
		cancel()
		return "", err
	}
	s := &share{
		owner: c, endpoint: ep, attempts: rate.NewLimiter(2, 8),
		ctx: runctx, cancel: cancel,
	}
	rand.Read(s.key[:])
	s.server = &http.Server{
		Handler: s, ReadHeaderTimeout: ioTimeout, WriteTimeout: ioTimeout, IdleTimeout: ioTimeout,
		MaxHeaderBytes: 8 << 10, ErrorLog: log.New(io.Discard, "", 0),
	}
	c.mu.Lock()
	if c.closed || runctx.Err() != nil {
		c.mu.Unlock()
		cancel()
		ep.release()
		return "", runctx.Err()
	}
	c.sharing = s
	c.starting = nil
	s.workers.Go(func() { _ = s.server.Serve(netutil.LimitListener(ep.listener, 8)) })
	context.AfterFunc(runctx, s.stop)
	c.mu.Unlock()
	return ep.scheme + "://" + ep.host + "/ws#" + base64.RawURLEncoding.EncodeToString(s.key[:]), nil
}

// NOTE: A reload can change the trusted global data directory between starts.
func (c *Controller) funnelStateDir() string {
	if c.globalDataDir == nil {
		return ""
	}
	return filepath.Join(c.globalDataDir(), "funnel")
}

func (c *Controller) openEndpoint(ctx context.Context, conn Connection) (endpoint, error) {
	var port uint16
	var publicHost string
	switch conn.Mode {
	case Funnel:
		return c.openFunnel(ctx, c.funnelStateDir(), conn.AuthKey, func(progress Progress) { c.notify(progress) })
	case ProxyMode:
		var err error
		publicHost, err = conn.Proxy.publicHost()
		if err != nil {
			return endpoint{}, err
		}
		port = conn.Proxy.Port
	case Local:
	default:
		return endpoint{}, errors.New("unknown remote connection mode")
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		return endpoint{}, err
	}
	ep := endpoint{listener: listener, scheme: "ws", host: listener.Addr().String(), release: func() { _ = listener.Close() }}
	if conn.Mode == ProxyMode {
		ep.scheme, ep.host = "wss", publicHost
	}
	return ep, nil
}

func (c *Controller) Stop() {
	c.stop()
}

func (c *Controller) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.stop()
}

func (c *Controller) stop() {
	c.mu.Lock()
	s := c.sharing
	attempt := c.starting
	if attempt != nil {
		attempt.cancel()
	}
	c.mu.Unlock()
	if s != nil {
		s.stop()
	}
	if attempt != nil {
		<-attempt.done
	}
}

func (s *share) stop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.owner.active.Store(nil)
		s.cancel()
		s.mu.Unlock()
		_ = s.server.Close()
		s.workers.Wait()
		s.endpoint.release()
		// NOTE: Only replace a listener after it closes.
		s.owner.mu.Lock()
		s.owner.sharing = nil
		s.owner.mu.Unlock()
	})
}

func (c *Controller) notify(message any) {
	if c.send != nil {
		c.send(message)
	}
}

func (c *Controller) Connected(generation uint64) bool {
	p := c.active.Load()
	return p != nil && p.generation == generation
}

func (c *Controller) Accepts(d Delivery) bool {
	p := c.active.Load()
	return p != nil && p.generation == d.Generation && d.Epoch%2 == 1 && p.epoch.Load() == d.Epoch
}

func (c *Controller) Publish(generation uint64, event Event) bool {
	p := c.active.Load()
	if p == nil || p.generation != generation {
		return false
	}
	if event.Payload.Paused && p.epoch.Load()%2 == 1 {
		p.epoch.Add(1)
	}
	if p.bytes.Add(int64(event.weight())) <= queueBytes {
		select {
		case p.queue <- event:
			if event.Kind == "snapshot" && !event.Payload.Paused && p.epoch.Load()%2 == 0 {
				p.epoch.Add(1)
			}
			return true
		default:
		}
	}
	c.active.CompareAndSwap(p, nil)
	p.cancel()
	return false
}

func (s *share) matchesHost(host string) bool {
	if host == s.endpoint.host {
		return true
	}
	if s.endpoint.scheme != "wss" {
		return false
	}
	canonical, err := canonicalWSSHost(host)
	return err == nil && canonical == s.endpoint.host
}

func (s *share) checkAuthority(r *http.Request) *http.Request {
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || !s.matchesHost(r.Host) {
		return nil
	}
	if len(origins) == 0 || origins[0] == webOrigin {
		return r
	}
	scheme := "http"
	if s.endpoint.scheme == "wss" {
		scheme = "https"
	}
	originScheme, host, ok := strings.Cut(origins[0], "://")
	if !ok || !strings.EqualFold(originScheme, scheme) || !s.matchesHost(host) {
		return nil
	}
	// NOTE: WebSocket upgrades compare Host and Origin literally.
	if host != r.Host {
		r = r.Clone(r.Context())
		r.Host = s.endpoint.host
		r.Header.Set("Origin", scheme+"://"+s.endpoint.host)
	}
	return r
}

func (s *share) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = s.checkAuthority(r)
	if r == nil || r.Method != http.MethodGet || r.RequestURI != "/ws" ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !s.attempts.Allow() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.workers.Done()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{webOrigin}})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ch, err := authenticate(s.ctx, conn, s.key)
	if err != nil {
		return
	}
	s.servePeer(ch)
}

func (s *share) servePeer(ch *secureChannel) {
	c := s.owner
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	c.next++
	p := &peer{generation: c.next, cancel: cancel, queue: make(chan Event, queueLimit)}
	first := !s.paired
	s.paired = true
	previous := c.active.Swap(p)
	s.mu.Unlock()
	if previous != nil {
		previous.cancel()
	}
	defer c.active.CompareAndSwap(p, nil)
	c.notify(Attach{Generation: p.generation, First: first})
	s.workers.Go(func() {
		defer cancel()
		p.writeLoop(ctx, ch, []byte(base64.RawURLEncoding.EncodeToString(s.key[:])))
	})
	inputs := rate.NewLimiter(120, 60)
	for {
		data, err := ch.read(ctx)
		if err != nil || !inputs.Allow() {
			return
		}
		in, err := decodeInput(data)
		if err != nil {
			return
		}
		d := Delivery{Generation: p.generation, Epoch: p.epoch.Load(), Input: in}
		if c.Accepts(d) {
			c.notify(d)
		}
	}
}

func (p *peer) writeLoop(ctx context.Context, ch *secureChannel, token []byte) {
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			deadline, cancel := context.WithTimeout(ctx, ioTimeout)
			err := ch.conn.Ping(deadline)
			cancel()
			if err != nil {
				return
			}
		case e := <-p.queue:
			p.bytes.Add(-int64(e.weight()))
			if ctx.Err() != nil {
				return
			}
			data, err := json.Marshal(e)
			if err != nil || bytes.Contains(data, token) || ch.write(ctx, data) != nil {
				return
			}
		}
	}
}
