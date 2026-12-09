package guest

import (
	"bufio"
	"bytes"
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

// freePort is a port that nothing listens on.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	if err != nil {
		t.Fatal(err)
	}
	return port
}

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
	code := Main([]string{"bridge", freePort(t)}, strings.NewReader(""), &out, io.Discard)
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
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			took.Add(1)
			c.Close()
		}
	}()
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

	// And the port alone is dialled on the loopback, not on every address
	// of this machine: a program that listens on another address of it is
	// not reached. A machine with no other address cannot show this.
	other := otherAddress(t)
	if other == "" {
		return
	}
	elsewhere, err := net.Listen("tcp", net.JoinHostPort(other, "0"))
	if err != nil {
		t.Fatalf("listening on %s: %v", other, err)
	}
	defer elsewhere.Close()
	go func() {
		for {
			c, err := elsewhere.Accept()
			if err != nil {
				return
			}
			took.Add(1)
			c.Close()
		}
	}()
	var out bytes.Buffer
	code := Main([]string{"bridge", strconv.Itoa(elsewhere.Addr().(*net.TCPAddr).Port)},
		strings.NewReader(""), &out, io.Discard)
	if code == 0 || !strings.HasPrefix(out.String(), "ERR ") {
		t.Fatalf("the bridge reached a port of %s: code %d, answer %q", other, code, out.String())
	}
	if n := took.Load(); n != 0 {
		t.Fatalf("the bridge reached %s; it dials the loopback of the sandbox and nothing else", other)
	}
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

// A program that listens only on the IPv6 loopback is reached as well: a
// client asks for a port of the sandbox and not for an address of it.
//
// On a machine with no IPv6 loopback the second address has nothing to
// reach, and the rule is then the other half of the same one: the answer
// gives the failure of the IPv4 address, which is the address a client
// means, and not a failure about IPv6.
func TestABridgeReachesAPortOnTheIPv6Loopback(t *testing.T) {
	port, ok := echoOn(t, "tcp6", "[::1]:0")
	if !ok {
		var out bytes.Buffer
		Main([]string{"bridge", freePort(t)}, strings.NewReader(""), &out, io.Discard)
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
