package guest

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// echoOn answers each connection with what it was sent, and closes it when
// its input ends.
func echoOn(t *testing.T, network, address string) (port string, ok bool) {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		return "", false
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	_, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port, true
}

// closedPort is a port that nothing listens on in practice: a port under
// 1024 needs the privileges of root on Linux, nothing of this project asks
// for one, and no usual service uses port 1. A machine where a program does
// listen there makes these tests fail, not pass.
//
// A port that the kernel hands out instead is free at the moment a test asks
// for it, and whatever runs beside the test can be listening there a moment
// later. A test of a port with nothing on it then reads the answer of that
// other program.
const closedPort = "1"

// bridged is one run of the bridge command: its input, its output and the
// code it ended with.
type bridged struct {
	in   *io.PipeWriter
	out  *bufio.Reader
	done chan int
}

func startBridge(t *testing.T, port string) *bridged {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	b := &bridged{in: inW, out: bufio.NewReader(outR), done: make(chan int, 1)}
	go func() {
		b.done <- Main([]string{"bridge", port}, inR, outW, io.Discard)
		outW.Close()
		inR.Close()
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return b
}

func (b *bridged) answer(t *testing.T) string {
	t.Helper()
	line, err := b.out.ReadString('\n')
	if err != nil {
		t.Fatalf("the bridge answered no line: %v", err)
	}
	return line
}

// rest reads the output of the bridge to its end, with a deadline: an
// output that never ends must fail the test that waits for it by name, and
// not time the package out.
func (b *bridged) rest(t *testing.T, what string) string {
	t.Helper()
	type read struct {
		got []byte
		err error
	}
	done := make(chan read, 1)
	go func() {
		got, err := io.ReadAll(b.out)
		done <- read{got, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("reading %s: %v", what, r.err)
		}
		return string(r.got)
	case <-time.After(10 * time.Second):
		t.Fatalf("the output of the bridge did not end while waiting for %s", what)
		return ""
	}
}

func (b *bridged) ended(t *testing.T, what string) int {
	t.Helper()
	select {
	case code := <-b.done:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("the bridge did not end %s", what)
		return 0
	}
}

// The bridge answers one line, and then its input and its output are the
// two directions of a connection to the port.
func TestTheBridgeCarriesBytesBothWaysToALoopbackPort(t *testing.T) {
	port, _ := echoOn(t, "tcp", "127.0.0.1:0")
	b := startBridge(t, port)
	if line := b.answer(t); line != "OK\n" {
		t.Fatalf("the bridge answered %q, want \"OK\\n\"", line)
	}
	if _, err := io.WriteString(b.in, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(b.out, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("the port answered %q, %v; want \"ping\"", buf, err)
	}
}

// The end of the input of the bridge is the end of the input of the program
// in the sandbox, and that program can still answer. A client that sends a
// request and then says that nothing more follows thus gets its answer.
func TestTheEndOfTheInputOfTheBridgeLeavesTheAnswerOfThePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// It reads to the end of its input, which only a connection whose
		// write side is closed ever reaches, and then answers.
		got, _ := io.ReadAll(c)
		io.WriteString(c, "read "+strconv.Itoa(len(got))+" bytes")
		c.Close()
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b := startBridge(t, port)
	if line := b.answer(t); line != "OK\n" {
		t.Fatalf("the bridge answered %q, want \"OK\\n\"", line)
	}
	if _, err := io.WriteString(b.in, "0123456789"); err != nil {
		t.Fatal(err)
	}
	b.in.Close()
	rest := b.rest(t, "the answer of the port after the end of the input")
	if rest != "read 10 bytes" {
		t.Fatalf("the port answered %q after the end of the input; want \"read 10 bytes\"", rest)
	}
	if code := b.ended(t, "when the port closed its side"); code != 0 {
		t.Fatalf("the bridge ended with %d, want 0", code)
	}
}

// The end of what the port sends ends the bridge, so the daemon reads the
// end of the output and tells its client that the port is done.
func TestTheBridgeEndsWhenThePortClosesItsSide(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.WriteString(c, "bye")
		c.Close()
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b := startBridge(t, port)
	if line := b.answer(t); line != "OK\n" {
		t.Fatalf("the bridge answered %q, want \"OK\\n\"", line)
	}
	rest := b.rest(t, "the end of the output after the port closed its side")
	if rest != "bye" {
		t.Fatalf("the output of the bridge is %q, want \"bye\"", rest)
	}
	if code := b.ended(t, "when the port closed its side"); code != 0 {
		t.Fatalf("the bridge ended with %d, want 0", code)
	}
}

// A port that nothing listens on is one line that says so, and no bridge.
// The daemon reads that line and tells its client; it does not leave the
// client with a connection that answers nothing.
func TestABridgeToAPortWithNothingOnItSaysSo(t *testing.T) {
	var out bytes.Buffer
	code := Main([]string{"bridge", closedPort}, strings.NewReader(""), &out, io.Discard)
	if code == 0 {
		t.Fatalf("the bridge ended with 0 for a port with nothing on it; it answered %q", out.String())
	}
	if !strings.HasPrefix(out.String(), "ERR ") {
		t.Fatalf("the bridge answered %q for a port with nothing on it; want a line that starts with \"ERR \"", out.String())
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("the bridge answered %q; one line says what is wrong", out.String())
	}
}

// A port outside the range of a TCP port is refused in the sandbox as well,
// so a daemon of a later build that sends one gets a line and not a dial.
func TestABridgeRefusesAPortThatIsNotAPort(t *testing.T) {
	for _, arg := range []string{"0", "65536", "-1", "notaport", "80 ", "0x50"} {
		var out bytes.Buffer
		code := Main([]string{"bridge", arg}, strings.NewReader(""), &out, io.Discard)
		if code == 0 || !strings.HasPrefix(out.String(), "ERR invalid port") {
			t.Fatalf("the bridge took the port %q: code %d, answer %q", arg, code, out.String())
		}
	}
}

// The bridge reaches the loopback of the sandbox and nothing else: it is a
// way to a port of this sandbox, and not a way into the networks that the
// sandbox can reach.
func TestABridgeReachesOnlyTheLoopbackOfTheSandbox(t *testing.T) {
	// A listener that an address given to the bridge would reach, so that
	// a bridge which took an address would get through to it.
	var took atomic.Int64
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	countOn(ln, &took)
	port := ln.Addr().(*net.TCPAddr).Port
	for _, arg := range []string{
		"1.2.3.4:" + strconv.Itoa(port),
		"127.0.0.1:" + strconv.Itoa(port),
		"localhost:" + strconv.Itoa(port),
		"example.com:80",
		"[::1]:" + strconv.Itoa(port),
	} {
		var out bytes.Buffer
		code := Main([]string{"bridge", arg}, strings.NewReader(""), &out, io.Discard)
		if code == 0 || !strings.HasPrefix(out.String(), "ERR invalid port") {
			t.Fatalf("the bridge took the address %q: code %d, answer %q", arg, code, out.String())
		}
	}
	if n := took.Load(); n != 0 {
		t.Fatalf("the bridge reached the address it was given %d times; it dials the loopback of the sandbox and nothing else", n)
	}

	// And the port alone is dialled on the loopback of the sandbox, and not
	// on every address of this machine. One port, a program of this test on
	// each of the two addresses: the bridge must reach the one on the
	// loopback and never the other one. A machine with no other address
	// cannot show this.
	other := otherAddress(t)
	if other == "" {
		return
	}
	var onLoopback, onOther atomic.Int64
	loopback, elsewhere, shared := listenOnBoth(t, other)
	countOn(loopback, &onLoopback)
	countOn(elsewhere, &onOther)

	var out bytes.Buffer
	if code := Main([]string{"bridge", shared}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("the bridge to port %s: code %d, answer %q", shared, code, out.String())
	}
	if !strings.HasPrefix(out.String(), BridgeOK) {
		t.Fatalf("the bridge to port %s answered %q, want %s", shared, out.String(), BridgeOK)
	}
	if n, k := onLoopback.Load(), onOther.Load(); n != 1 || k != 0 {
		t.Fatalf("the bridge made %d connections to the loopback and %d to %s; it dials the loopback of the sandbox and nothing else", n, k, other)
	}
}

// countOn counts the connections that a listener takes, and closes each one
// so that a bridge to it ends.
func countOn(ln net.Listener, n *atomic.Int64) {
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			c.Close()
		}
	}()
}

// listenOnBoth gives a listener on the loopback and a listener on another
// address of this machine, both on one port, and that port.
//
// A port that the kernel gives on one address can be taken on the other, so
// it tries a few. The pair of them is what makes the test say something:
// whatever else on this machine listens where, the port of the bridge is
// taken on both addresses by a program of this test, and the count of each
// says which one the bridge reached.
func listenOnBoth(t *testing.T, other string) (net.Listener, net.Listener, string) {
	t.Helper()
	for try := 0; try < 20; try++ {
		elsewhere, err := net.Listen("tcp", net.JoinHostPort(other, "0"))
		if err != nil {
			t.Fatalf("listening on %s: %v", other, err)
		}
		_, port, err := net.SplitHostPort(elsewhere.Addr().String())
		if err != nil {
			elsewhere.Close()
			t.Fatal(err)
		}
		loopback, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			// Port taken on the loopback: let this one go and ask for
			// another, so that the two listeners are of this test alone.
			elsewhere.Close()
			continue
		}
		t.Cleanup(func() { loopback.Close(); elsewhere.Close() })
		return loopback, elsewhere, port
	}
	t.Fatalf("no port was free on both the loopback and %s", other)
	return nil, nil, ""
}

// otherAddress is an address of this machine that is not its loopback, or
// "" where it has none.
func otherAddress(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() && !ip.IP.IsLinkLocalUnicast() {
			return ip.IP.String()
		}
	}
	return ""
}

// refuseIPv4 makes the dial of the IPv4 loopback fail, and leaves the dial
// of the IPv6 one as it is.
//
// The two addresses of dialLoopback are addresses of the machine the test
// runs on. The port of a listener on "[::1]" is a port of the IPv4 loopback
// as well, and whatever else runs on the machine can be listening there: a
// test of the IPv6 address that needed that port to be free on the IPv4 one
// would read whatever answered first. This says which of the two refuses,
// so nothing of the machine decides the test.
func refuseIPv4(t *testing.T) {
	t.Helper()
	real := dialTCP
	t.Cleanup(func() { dialTCP = real })
	dialTCP = func(address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			t.Errorf("the bridge dialled %q, which is not an address and a port: %v", address, err)
			return nil, err
		}
		if host == "127.0.0.1" {
			// The failure of a real dial, word for word: the bridge puts it
			// in its answer, and a test reads the address out of that.
			return nil, fmt.Errorf("dial tcp %s: connect: connection refused", address)
		}
		return real(address)
	}
}

// A program that listens only on the IPv6 loopback is reached as well: a
// client asks for a port of the sandbox and not for an address of it.
//
// The IPv4 address refuses for certain here, so this is the IPv6 address
// alone. A machine with no IPv6 loopback has nothing to reach there, and
// the rule is then the other half of the same one: the answer gives the
// failure of the IPv4 address, which is the address a client means, and not
// a failure about IPv6.
func TestABridgeReachesAPortOnTheIPv6Loopback(t *testing.T) {
	refuseIPv4(t)
	port, ok := echoOn(t, "tcp6", "[::1]:0")
	if !ok {
		var out bytes.Buffer
		Main([]string{"bridge", closedPort}, strings.NewReader(""), &out, io.Discard)
		if !strings.Contains(out.String(), "127.0.0.1") {
			t.Fatalf("this machine has no IPv6 loopback, and the answer %q does not give the failure of the IPv4 address", out.String())
		}
		return
	}
	b := startBridge(t, port)
	if line := b.answer(t); line != "OK\n" {
		t.Fatalf("the bridge answered %q, want \"OK\\n\"", line)
	}
	if _, err := io.WriteString(b.in, "ping6"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(b.out, buf); err != nil || string(buf) != "ping6" {
		t.Fatalf("the port answered %q, %v; want \"ping6\"", buf, err)
	}
}

// The usage of the helper names the command, and the command needs its one
// argument.
func TestTheBridgeNeedsOnePort(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Main([]string{"bridge"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Fatalf("the bridge with no port ended with %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "usage: guest bridge <port>") {
		t.Fatalf("the error output is %q; it must give the usage", errOut.String())
	}
	errOut.Reset()
	Main(nil, strings.NewReader(""), &out, &errOut)
	if !strings.Contains(errOut.String(), "bridge <port>") {
		t.Fatalf("the usage of the helper is %q; it must name the bridge", errOut.String())
	}
}
