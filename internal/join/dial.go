package join

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Config is how a daemon joins a control service.
type Config struct {
	// Control is the address of the control service. https is for use;
	// http is for tests and for a control service on the same machine.
	Control *url.URL
	// Insecure permits an http Control on another machine. The join token
	// and every request then cross the network as plain text.
	Insecure bool
	// Token is the join token the control service made for this cluster.
	Token string
	// Cluster, Labels and Version go in the Hello of each connection.
	Cluster string
	Labels  map[string]string
	Version string
	// GPUs reports the daemon's GPUs for the Hello; nil for a daemon
	// without any. What it reports is at most gpuAge old.
	GPUs func(context.Context) []GPU
	// TLS is for an https control service; nil trusts the system's
	// certificate authorities.
	TLS *tls.Config
	// Idle is how many idle connections to keep open; zero is DefaultIdle.
	Idle int
	Log  *slog.Logger
}

// Wait times between attempts to reach a control service that is gone. The
// longest is short: when the control service is back, a call made through it
// waits for the daemon to come back too.
const (
	minRetry = 250 * time.Millisecond
	maxRetry = 5 * time.Second
	// handshake bounds the dial and the upgrade of one connection.
	handshake = 15 * time.Second
	// gpuAge is how long a report of the GPUs is used again. A connection
	// is dialled for each request, and asking the driver for each would be
	// slow; the control service only orders clusters by it, and the
	// daemon's own GPU allocator has the last word.
	gpuAge = 5 * time.Second
)

// RefusedError is a control service's answer to a join that is not an
// upgrade, such as a wrong token.
type RefusedError struct {
	Status  int
	Message string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("the control service refused the join (%d): %s", e.Status, e.Message)
}

// Serve serves the API handler h to the control service until ctx ends. It
// returns only then: a control service that cannot be reached, or refuses
// the token, is tried again and again, with the reason in the log.
func Serve(ctx context.Context, c Config, h http.Handler) error {
	if err := c.check(); err != nil {
		return err
	}
	if c.Idle <= 0 {
		c.Idle = DefaultIdle
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	ln := &listener{conns: make(chan net.Conn), done: make(chan struct{})}
	// No time limits: a connection waits idle for as long as the control
	// service has no request for it, and a request takes as long as its
	// command does.
	srv := &http.Server{Handler: h, ErrorLog: slog.NewLogLogger(c.Log.Handler(), slog.LevelWarn)}
	// One request for each connection: then it closes and a new one is dialled.
	srv.SetKeepAlivesEnabled(false)
	go srv.Serve(ln)
	d := &dialer{c: c}
	var wg sync.WaitGroup
	for range c.Idle {
		wg.Go(func() { d.keep(ctx, ln) })
	}
	<-ctx.Done()
	ln.Close()
	wg.Wait()
	// Requests under way get a moment to end; idle connections just close.
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(shut) != nil {
		srv.Close()
	}
	return nil
}

func (c *Config) check() error {
	if c.Control == nil || (c.Control.Scheme != "https" && c.Control.Scheme != "http") || c.Control.Host == "" {
		return errors.New("the address of the control service must be https://host:port, or http:// for a test")
	}
	if c.Control.Scheme == "http" && !c.Insecure && !loopback(c.Control.Hostname()) {
		return fmt.Errorf("the control service at %s would get the join token and every request as plain text: use https://, or http:// to 127.0.0.1 or localhost; --join-insecure (Config.Insecure) permits it", c.Control.Redacted())
	}
	if c.Token == "" {
		return errors.New("joining a control service needs the join token it made for this cluster")
	}
	return Hello{Cluster: c.Cluster, Labels: c.Labels}.Check()
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

type dialer struct {
	c Config

	mu sync.Mutex
	// last is what the log said last, so that four loops that fail the same
	// way, again and again, say it once. Until said, the log said nothing:
	// the first join that works is in the log too.
	said   bool
	last   string
	gpus   []GPU
	gpusAt time.Time
}

func (d *dialer) hello(ctx context.Context) Hello {
	h := Hello{Cluster: d.c.Cluster, Labels: d.c.Labels, Version: d.c.Version}
	if d.c.GPUs == nil {
		return h
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.gpusAt) > gpuAge {
		d.gpus, d.gpusAt = d.c.GPUs(ctx), time.Now()
	}
	h.GPUs = d.gpus
	return h
}

// keep keeps one idle connection open: it dials one, hands it to the server,
// and dials the next when a request arrives on it or it closes unused.
func (d *dialer) keep(ctx context.Context, ln *listener) {
	retry := minRetry
	for ctx.Err() == nil {
		conn, err := d.open(ctx)
		if err != nil {
			d.report(err)
			if !sleep(ctx, retry) {
				return
			}
			retry = min(2*retry, maxRetry)
			continue
		}
		d.report(nil)
		tc := &tunnelConn{Conn: conn, used: make(chan struct{}), closed: make(chan struct{})}
		if !ln.hand(ctx, tc) {
			tc.Close()
			return
		}
		select {
		case <-tc.used:
			retry = minRetry
		case <-tc.closed:
			// Closed unused: the control service went away or dropped it.
			// A control service that closes each connection at once must not
			// be dialled in a tight loop.
			if !sleep(ctx, retry) {
				return
			}
			retry = min(2*retry, maxRetry)
		case <-ctx.Done():
			// An idle tunnel has nothing to finish. The server's shutdown
			// waits for the ones that carry a request.
			select {
			case <-tc.used:
			default:
				tc.Close()
			}
			return
		}
	}
}

func (d *dialer) report(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.said && msg == d.last {
		return
	}
	d.said, d.last = true, msg
	if err != nil {
		d.c.Log.Warn("cannot join the control service; trying again", "control", d.c.Control.Redacted(), "error", err)
		return
	}
	d.c.Log.Info("joined the control service", "control", d.c.Control.Redacted())
}

// sleep waits about d, less a random part so that daemons that lost the
// control service at one moment do not all come back at one moment.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d - rand.N(d/4))
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// open dials the control service and upgrades the connection to a tunnel.
func (d *dialer) open(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshake)
	defer cancel()
	u := d.c.Control
	addr := u.Host
	if u.Port() == "" {
		port := "443"
		if u.Scheme == "http" {
			port = "80"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}
	nd := &net.Dialer{KeepAlive: 15 * time.Second}
	var conn net.Conn
	var err error
	if u.Scheme == "https" {
		conf := &tls.Config{}
		if d.c.TLS != nil {
			conf = d.c.TLS.Clone()
		}
		if conf.ServerName == "" {
			conf.ServerName = u.Hostname()
		}
		conf.MinVersion = max(conf.MinVersion, tls.VersionTLS12)
		conn, err = (&tls.Dialer{NetDialer: nd, Config: conf}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = nd.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	// The upgrade below does not look at ctx; a deadline in the past ends it.
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	c, err := d.upgrade(ctx, conn)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return c, nil
}

func (d *dialer) upgrade(ctx context.Context, conn net.Conn) (net.Conn, error) {
	hello, err := encodeHello(d.hello(ctx))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, d.c.Control.JoinPath(Path).String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", Protocol)
	req.Header.Set("Authorization", "Bearer "+d.c.Token)
	req.Header.Set(HelloHeader, hello)
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		var e struct {
			Error struct{ Message string } `json:"error"`
		}
		msg := string(raw)
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		return nil, &RefusedError{Status: res.StatusCode, Message: msg}
	}
	if res.Header.Get("Upgrade") != Protocol {
		return nil, fmt.Errorf("the control service upgraded the connection to %q, not to %s", res.Header.Get("Upgrade"), Protocol)
	}
	// The control service can send a request at once, in the same packet as
	// its answer; br holds whatever came with it.
	return &bufConn{Conn: conn, r: br}, nil
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// tunnelConn tells its dial loop when a request arrives on it and when it
// closes.
type tunnelConn struct {
	net.Conn
	usedOnce, closeOnce sync.Once
	used, closed        chan struct{}
}

func (t *tunnelConn) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	if n > 0 {
		t.usedOnce.Do(func() { close(t.used) })
	}
	return n, err
}

func (t *tunnelConn) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return t.Conn.Close()
}

// listener hands the tunnels to an http.Server as if they were accepted.
type listener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *listener) hand(ctx context.Context, c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *listener) Addr() net.Addr { return tunnelAddr{} }

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "tunnel" }
func (tunnelAddr) String() string  { return "control service" }
