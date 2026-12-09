package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"boxfork/internal/api"
)

// A port bridge is the connection to a port of a sandbox: raw bytes in both
// directions, with nothing of the bridge itself in them. It is not a
// terminal session (shell.go): there are no frames here, because there is
// no size of a terminal to send and no exit status to read.

// Bridge is an open connection to a port of a sandbox. Read gives what the
// program in the sandbox sent, Write sends to it, and EndInput says that
// nothing more follows. The caller closes it.
type Bridge struct {
	body io.ReadWriteCloser
	// conn is the connection under the answer. EndInput needs it: the body
	// of an upgraded answer offers no way to close one half.
	conn net.Conn
}

// Bridge opens a connection to a port of a sandbox. The daemon hands the
// connection over, so ctx bounds only the opening: the bridge then lasts
// until it is closed.
//
// The daemon answers before anything is handed over, so a port that nothing
// listens on is an error here and not a connection that answers nothing.
func (c *Client) Bridge(ctx context.Context, id string, port int) (*Bridge, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("the port is %d; a port of a sandbox is from 1 to 65535", port)
	}
	taken := make(chan net.Conn, 1)
	req, err := http.NewRequestWithContext(ctx, "POST", c.URL+sb(id)+"/ports/"+strconv.Itoa(port), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.PortUpgrade)
	res, err := bridging(c.HTTP, taken).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the boxfork daemon at %s could not be reached (%w); is \"boxfork serve\" running?", c.URL, unwrapURL(err))
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer res.Body.Close()
		return nil, answerErr(res)
	}
	body, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		res.Body.Close()
		return nil, errors.New("the daemon answered 101 but did not hand the connection over")
	}
	b := &Bridge{body: body}
	select {
	case b.conn = <-taken:
	default:
	}
	return b, nil
}

// bridging is HTTP for one port bridge: the rules of an upgraded request,
// and a dialer that hands the connection over.
//
// EndInput needs the connection itself. This transport keeps no connection
// of its own, so its dialer runs for this one request and what it hands
// over is this bridge's connection.
func bridging(hc *http.Client, taken chan<- net.Conn) *http.Client {
	up := upgradeHTTP(hc)
	tr, ok := up.Transport.(*http.Transport)
	if !ok {
		// A transport of somebody else's: whoever set it decides how it
		// dials, and EndInput then says that it cannot close one half.
		return up
	}
	tr = tr.Clone()
	tr.DisableKeepAlives = true
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil {
			select {
			case taken <- conn:
			default:
			}
		}
		return conn, err
	}
	return &http.Client{Transport: tr, CheckRedirect: up.CheckRedirect}
}

// ErrBridgeCut says that a bridge ended before the program in the sandbox
// closed its side of the connection.
//
// The daemon resets the connection for that, which is the one thing it can
// say in a stream of raw bytes, and Read gives this error for the reset. A
// client that reads an answer to the end of a stream must not take what it
// read for a whole answer.
var ErrBridgeCut = errors.New("the connection to the port of the sandbox ended before the program in the sandbox closed its side, " +
	"so what was read is not a whole answer: the sandbox was killed or reset, it reached its timeout, or the daemon stopped")

// Read gives what the program in the sandbox sent. It ends with io.EOF once
// that program closed its side of the connection, and with an error that
// wraps ErrBridgeCut for a bridge that ended any other way: a kill, a reset
// or the timeout of the sandbox, a daemon that stopped, or a stream that
// was cut short.
//
// Over HTTPS one end is outside that rule. A daemon that SIGKILL or a crash
// of its machine ends resets nothing: the system closes its connections,
// and crypto/tls gives io.EOF for the end of a TLS stream at a boundary of
// a record, with or without the goodbye of TLS in it. So this client reads
// that one end as the end of the program's own stream. Every end the daemon
// itself makes still arrives as a reset.
func (b *Bridge) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		// net.ErrClosed is this caller's own Close, which is not an end the
		// daemon said anything about.
		err = fmt.Errorf("%w (%w)", ErrBridgeCut, err)
	}
	return n, err
}

// Write sends bytes to the port in the sandbox.
func (b *Bridge) Write(p []byte) (int, error) { return b.body.Write(p) }

// EndInput says that nothing more follows from this side. The program in
// the sandbox then reads the end of its input and can still answer, as a
// program whose caller closed the write half of its connection does.
func (b *Bridge) EndInput() error {
	if cw, ok := b.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("this connection cannot be closed one way, so the program in the sandbox cannot be told that the input ended")
}

// Close ends the bridge. The helper in the sandbox ends with it.
func (b *Bridge) Close() error { return b.body.Close() }

var _ io.ReadWriteCloser = (*Bridge)(nil)
