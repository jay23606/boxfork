package guest

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// The bridge is a connection to a port of the sandbox itself. A client of
// the API asks the daemon for one, the daemon runs this command, and the
// bytes of the client's connection and the bytes of the port pass through
// the input and the output of this process. The daemon opens no network
// connection into a sandbox (decision 5), and this keeps that so: the one
// way in is still an exec of the helper.
//
// Only the loopback addresses of the sandbox. The bridge reaches a port of
// this sandbox, and it is not a way into the networks that the sandbox can
// reach: a client that could name a host would reach whatever the sandbox
// reaches, with the API key alone. A sandbox with no network has loopback
// all the same, so the bridge works there as well.
//
// It is a stream in both directions and each direction ends on its own:
//
//   - The end of the input of this process is the end of what the client
//     sends. It closes the write side of the connection to the port, so the
//     program in the sandbox reads an end of file and can still answer.
//   - The end of what the program sends ends this process. The daemon reads
//     that as the end of the output, and it closes the write side of the
//     connection to its client.
//
// The cost of the second one is that the first one is cut with it: a program
// that closes its write side and reads on does not get what the client sends
// after that. A client that is gone is why: the daemon then has nothing to
// put the bytes of the port into, and a bridge that waited for a program to
// close its side would keep the sandbox until the sandbox timed out.

// bridgeDial bounds the connection to the port. Loopback refuses at once
// when nothing listens, so this is the bound for a port that is listening
// and does not take the connection.
const bridgeDial = 5 * time.Second

// BridgeOK is the first word of the answer of the bridge command once the
// connection to the port is open. BridgeErr is followed by the reason.
//
// The daemon reads this line before it tells its own client that the bridge
// is open. A helper of an earlier build does not know the command and
// answers no line at all, which is how the daemon knows that build.
const (
	BridgeOK  = "OK"
	BridgeErr = "ERR"
)

// runBridge connects to a port on the loopback of this sandbox and copies
// bytes both ways between that connection and its own input and output. It
// answers one line first, BridgeOK or "ERR <reason>", so that the daemon
// tells a port with nothing on it from a port that answers nothing.
func runBridge(arg string, in io.Reader, out io.Writer) int {
	port, err := strconv.Atoi(arg)
	if err != nil || port < 1 || port > 65535 {
		// An address is refused here as well: only a port of this sandbox is
		// a bridge, and a host would make this a way into the networks that
		// the sandbox reaches.
		fmt.Fprintf(out, "%s invalid port %q; the bridge takes a port of this sandbox, from 1 to 65535\n", BridgeErr, arg)
		return 1
	}
	conn, err := dialLoopback(arg)
	if err != nil {
		fmt.Fprintf(out, "%s %s\n", BridgeErr, strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	defer conn.Close()
	if _, err := io.WriteString(out, BridgeOK+"\n"); err != nil {
		return 1
	}
	go func() {
		io.Copy(conn, in)
		// Nothing more follows from the client. The program in the sandbox
		// reads the end of its input and can still answer, as it can when
		// the program that talks to it closes its own write side.
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	if _, err := io.Copy(out, conn); err != nil {
		return 1
	}
	return 0
}

// dialTCP connects to one address. It is what dialLoopback dials with, and
// a test replaces it: the two addresses of dialLoopback are addresses of
// the machine the test runs on, so a test cannot otherwise say which of
// them answers, and whatever else runs on that machine would decide it.
var dialTCP = func(address string) (net.Conn, error) {
	return net.DialTimeout("tcp", address, bridgeDial)
}

// dialLoopback connects to a port on the loopback of this sandbox: the IPv4
// address, and the IPv6 one for a program that listens only there.
func dialLoopback(port string) (net.Conn, error) {
	conn, err := dialTCP(net.JoinHostPort("127.0.0.1", port))
	if err == nil {
		return conn, nil
	}
	if six, err6 := dialTCP(net.JoinHostPort("::1", port)); err6 == nil {
		return six, nil
	}
	// The failure of the IPv4 address is the one to report: a program that
	// listens on neither is the usual reason, and a machine without an IPv6
	// loopback would otherwise answer with a reason about IPv6.
	return nil, err
}
