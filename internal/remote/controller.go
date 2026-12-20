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

type Proxy struct {
	Host string
	Port uint16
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

type Controller struct {
	send    func(any)
	mu      sync.Mutex
	sharing *share
	closed  bool
	next    uint64
	active  atomic.Pointer[peer]
}

type share struct {
	owner        *Controller
	server       *http.Server
	host, origin string
	key          [32]byte
	attempts     *rate.Limiter
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	workers      sync.WaitGroup
	paired       bool
}

type peer struct {
	generation uint64
	cancel     context.CancelFunc
	queue      chan Event
	bytes      atomic.Int64
	// NOTE: Each resume grants a new odd epoch to reject queued inputs.
	epoch atomic.Uint64
}

func New(send func(any)) *Controller { return &Controller{send: send} }

func (c *Controller) Start(proxy Proxy) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sharing != nil {
		return "", errors.New("remote control is not available")
	}
	if proxy != (Proxy{}) {
		u, err := url.Parse("wss://" + proxy.Host)
		if err != nil || u.Hostname() == "" || u.Host != proxy.Host || u.User != nil || proxy.Port == 0 || strings.ContainsAny(proxy.Host, "/?#@%\\") {
			return "", errors.New("expected a public WSS host and a local port")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(proxy.Port))))
	if err != nil {
		cancel()
		return "", err
	}
	s := &share{owner: c, host: listener.Addr().String(), attempts: rate.NewLimiter(2, 8), ctx: ctx, cancel: cancel}
	scheme := "ws"
	s.origin = "http://" + s.host
	if proxy.Host != "" {
		scheme, s.host = "wss", proxy.Host
		s.origin = "https://" + s.host
	}
	rand.Read(s.key[:])
	s.server = &http.Server{
		Handler: s, ReadHeaderTimeout: ioTimeout, WriteTimeout: ioTimeout, IdleTimeout: ioTimeout,
		MaxHeaderBytes: 8 << 10, ErrorLog: log.New(io.Discard, "", 0),
	}
	c.sharing = s
	s.workers.Go(func() { _ = s.server.Serve(netutil.LimitListener(listener, 8)) })
	return scheme + "://" + s.host + "/ws#" + base64.RawURLEncoding.EncodeToString(s.key[:]), nil
}

func (c *Controller) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stop()
}

func (c *Controller) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stop()
}

func (c *Controller) stop() {
	s := c.sharing
	if s == nil {
		return
	}
	s.mu.Lock()
	c.active.Store(nil)
	s.cancel()
	s.mu.Unlock()
	_ = s.server.Close()
	s.workers.Wait()
	c.sharing = nil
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

func (s *share) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origins := r.Header.Values("Origin")
	if r.Method != http.MethodGet || r.RequestURI != "/ws" || r.Host != s.host ||
		(len(origins) != 0 && (len(origins) != 1 || origins[0] != s.origin && origins[0] != webOrigin)) ||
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
	c.send(Attach{Generation: p.generation, First: first})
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
			c.send(d)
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
