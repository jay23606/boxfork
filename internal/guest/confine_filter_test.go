package guest

import (
	"encoding/binary"
	"fmt"
	"testing"
)

// These tests run the seccomp filter of each instruction set, as the kernel
// would, on the calls a program makes, and read what it answers. The
// filter is a program of jumps, and a jump that lands one instruction out
// lets a refused call through without a word from the kernel, so reading
// the program is not enough: it is run.

// seccompCall is what the kernel gives the filter: struct seccomp_data.
type seccompCall struct {
	arch uint32
	nr   uint32
	args [6]uint64
}

// bytes lays the call out as the kernel does on a little-endian machine,
// which amd64 and arm64 both are.
func (c seccompCall) bytes() []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint32(b[0:], c.nr)
	binary.LittleEndian.PutUint32(b[4:], c.arch)
	// instruction_pointer, at 8, is left at zero: the filter never reads it.
	for i, a := range c.args {
		binary.LittleEndian.PutUint64(b[16+8*i:], a)
	}
	return b
}

// checkProgram holds a filter to what the kernel checks before it takes
// one: only the instructions a seccomp filter may have, a word read from
// within struct seccomp_data and on a word's bound, every jump within the
// program, and an end that is an answer. The kernel refuses a program that
// breaks one of these, and a sandbox would then not start; this says which
// rule broke.
func checkProgram(t *testing.T, prog []sockFilter) {
	t.Helper()
	if len(prog) == 0 || len(prog) > 4096 {
		t.Fatalf("the filter is %d instructions; the kernel takes 1 to 4096", len(prog))
	}
	for i, ins := range prog {
		switch ins.code {
		case bpfLoadWord:
			if ins.k%4 != 0 || ins.k+4 > 64 {
				t.Fatalf("instruction %d reads the word at %d, which is not a word of struct seccomp_data", i, ins.k)
			}
		case bpfAndWith:
		case bpfJumpIfEqual, bpfJumpIfBits:
			if i+1+int(ins.jt) >= len(prog) || i+1+int(ins.jf) >= len(prog) {
				t.Fatalf("instruction %d jumps past the end of the filter", i)
			}
			continue
		case bpfReturn:
			continue
		default:
			t.Fatalf("instruction %d is 0x%x, which this filter has no use for", i, ins.code)
		}
		if i+1 >= len(prog) {
			t.Fatalf("the filter ends in instruction %d, which is not an answer", i)
		}
	}
}

// runFilter runs a filter on one call and returns its answer.
func runFilter(t *testing.T, prog []sockFilter, c seccompCall) uint32 {
	t.Helper()
	data := c.bytes()
	var a uint32
	for pc, n := 0, 0; ; n++ {
		if pc < 0 || pc >= len(prog) {
			t.Fatalf("the filter ran off its end at instruction %d", pc)
		}
		if n > len(prog) {
			t.Fatalf("the filter ran more instructions than it has, which only a jump back could do")
		}
		ins := prog[pc]
		switch ins.code {
		case bpfLoadWord:
			a = binary.LittleEndian.Uint32(data[ins.k:])
		case bpfAndWith:
			a &= ins.k
		case bpfJumpIfEqual:
			if a == ins.k {
				pc += 1 + int(ins.jt)
			} else {
				pc += 1 + int(ins.jf)
			}
			continue
		case bpfJumpIfBits:
			if a&ins.k != 0 {
				pc += 1 + int(ins.jt)
			} else {
				pc += 1 + int(ins.jf)
			}
			continue
		case bpfReturn:
			return ins.k
		default:
			t.Fatalf("instruction %d is 0x%x, which this interpreter does not know", pc, ins.code)
		}
		pc++
	}
}

// answerName says an answer of the filter in words, for a failure.
func answerName(k uint32) string {
	switch {
	case k == seccompAllow:
		return "allowed"
	case k&0xffff0000 == seccompErrno:
		return fmt.Sprintf("refused with errno %d", k&0xffff)
	}
	return fmt.Sprintf("answer 0x%x", k)
}

const allowed = seccompAllow

func refusedWith(errno uint32) uint32 { return errnoAnswer(errno) }

// The numbers of calls the filter has no rule for, on each instruction set:
// what every program makes, and which the filter must let through. They
// are from the kernel's tables, as the numbers of callTable are.
var plainCalls = map[string]map[string]uint32{
	"amd64": {"read": 0, "write": 1, "openat": 257, "execve": 59, "mmap": 9, "connect": 42, "bind": 49, "exit_group": 231, "fork": 57, "vfork": 58, "recvfrom": 45},
	"arm64": {"read": 63, "write": 64, "openat": 56, "execve": 221, "mmap": 222, "connect": 203, "bind": 200, "exit_group": 94, "recvfrom": 207},
}

// The instruction sets a program could be made for besides the one a
// filter is for. Each of them numbers its calls in its own way.
var otherArches = map[string]uint32{
	"i386":    0x40000003, // AUDIT_ARCH_I386
	"arm":     0x40000028, // AUDIT_ARCH_ARM
	"x86_64":  0xc000003e,
	"aarch64": 0xc00000b7,
}

// A family, a type and a protocol of a socket, by the numbers of Linux.
const (
	afPacket  = 17
	afAlg     = 38
	afVsock   = 40
	afSMC     = 43
	sockRaw   = 3
	sockSeq   = 5
	protoSCTP = 132
	protoUDPL = 136
	protoMPTC = 262
	sockNB    = 0x800
	sockCX    = 0x80000
	// netlinkSockDiag is the netlink protocol that lists the sockets of the
	// machine.
	netlinkSockDiag = 4
	// The flags of clone of an ordinary fork, of a thread as the C library
	// and Go's runtime make one, and of posix_spawn.
	sigchld     = 17
	cloneThread = 0x00000100 | 0x00000200 | 0x00000400 | 0x00000800 | 0x00010000 | 0x00040000 | 0x00080000 | 0x00100000 | 0x00200000
	cloneVfork  = 0x00000100 | 0x00004000 | sigchld
	clonePidFD  = 0x00001000 | sigchld
)

// TestTheFilterOfEachInstructionSetAnswersEveryCallAsItShould builds the
// filter of amd64 and of arm64, with a network and without, and runs each
// one on the calls a program makes.
func TestTheFilterOfEachInstructionSetAnswersEveryCallAsItShould(t *testing.T) {
	for _, table := range []callTable{amd64Calls, arm64Calls} {
		for _, network := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s network=%v", table.arch, network), func(t *testing.T) {
				prog, err := filterProgram(filterFor(table, network))
				if err != nil {
					t.Fatalf("the filter could not be built: %v", err)
				}
				checkProgram(t, prog)
				expect := func(what string, c seccompCall, want uint32) {
					t.Helper()
					if c.arch == 0 {
						c.arch = table.audit
					}
					if got := runFilter(t, prog, c); got != want {
						t.Errorf("%s: %s, want %s", what, answerName(got), answerName(want))
					}
				}
				call := func(nr int, args ...uint64) seccompCall {
					c := seccompCall{nr: uint32(nr)}
					copy(c.args[:], args)
					return c
				}
				expectAll(t, table, network, expect, call)
			})
		}
	}
}

func expectAll(t *testing.T, table callTable, network bool, expect func(string, seccompCall, uint32), call func(int, ...uint64) seccompCall) {
	// A program of another instruction set is refused as a whole, whatever
	// it asks for: its numbers mean other calls.
	for name, audit := range otherArches {
		if audit == table.audit {
			continue
		}
		for _, nr := range []int{0, 1, table.socket} {
			c := call(nr)
			c.arch = audit
			expect(fmt.Sprintf("call %d of a program made for %s", nr, name), c, refusedWith(linuxEPERM))
		}
	}
	// Every call of the list, refused.
	for _, c := range table.refusedCalls() {
		expect(c.name, call(c.nr), refusedWith(linuxEPERM))
		// Its arguments change nothing.
		expect(c.name+" with arguments", call(c.nr, 1, 2, 3, 4, 5, 6), refusedWith(linuxEPERM))
	}
	// The calls every program makes, let through.
	for name, nr := range plainCalls[table.arch] {
		expect(name, call(int(nr), 3, 0x20000000, 0, 0x20000000), allowed)
	}
	// x32 on amd64: the same name of the instruction set, numbers with
	// 0x40000000 in them. Every one of them refused, the calls of the list
	// and the plain ones alike.
	if table.other32 != 0 {
		for _, nr := range []int{0, 1, 101, table.socket, table.clone} {
			expect(fmt.Sprintf("x32 call %d", nr), call(nr|int(table.other32)), refusedWith(linuxEPERM))
		}
	}

	// socket: the allow-list.
	sock := func(family, typ, proto uint64) seccompCall { return call(table.socket, family, typ, proto) }
	for _, ok := range []struct {
		what               string
		family, typ, proto uint64
	}{
		{"a stream socket of the machine itself", afUnix, sockStream, 0},
		{"a datagram socket of the machine itself", afUnix, sockDgram | sockCX, 0},
		{"a packet socket of the machine itself", afUnix, sockSeq | sockNB | sockCX, 0},
		{"a netlink socket of NETLINK_ROUTE", afNetlink, sockRaw | sockCX, 0},
		{"TCP over IPv4", afInet, sockStream, 0},
		{"TCP over IPv4 by its protocol, as Go asks for it", afInet, sockStream | sockNB | sockCX, protoTCP},
		{"TCP over IPv6", afInet6, sockStream | sockCX, 0},
		{"TCP over IPv6 by its protocol", afInet6, sockStream, protoTCP},
		// The high half of an argument is nothing the kernel reads, so it is
		// nothing the filter may read either.
		{"TCP with the high half of every argument set", afInet | 0xffffffff00000000, sockStream | 0x1234567800000000, 0xdeadbeef00000000},
	} {
		expect(ok.what, sock(ok.family, ok.typ, ok.proto), allowed)
	}
	for _, no := range []struct {
		what               string
		family, typ, proto uint64
		errno              uint32
	}{
		{"multipath TCP over IPv4, which Landlock does not govern", afInet, sockStream, protoMPTC, linuxEPROTONOSUPPORT},
		{"multipath TCP over IPv6", afInet6, sockStream | sockNB | sockCX, protoMPTC, linuxEPROTONOSUPPORT},
		{"SCTP as a stream", afInet, sockStream, protoSCTP, linuxEPROTONOSUPPORT},
		{"SCTP as packets", afInet, sockSeq, protoSCTP, linuxESOCKTNOSUPPORT},
		{"a raw socket", afInet, sockRaw, 1, linuxESOCKTNOSUPPORT},
		{"a raw socket of IPv6", afInet6, sockRaw | sockCX, 58, linuxESOCKTNOSUPPORT},
		{"a stream with a flag the kernel does not know", afInet, sockStream | 0x100, 0, linuxESOCKTNOSUPPORT},
		{"a packet socket", afPacket, sockRaw, 0x0300, linuxEAFNOSUPPORT},
		{"a socket of the kernel's crypto", afAlg, sockSeq, 0, linuxEAFNOSUPPORT},
		{"a socket to a virtual machine's host", afVsock, sockStream, 0, linuxEAFNOSUPPORT},
		{"a socket of SMC", afSMC, sockStream, 0, linuxEAFNOSUPPORT},
		{"a netlink socket of sock_diag, which lists the sockets of every sandbox", afNetlink, sockRaw, netlinkSockDiag, linuxEPROTONOSUPPORT},
		{"a socket of the machine itself with a protocol", afUnix, sockStream, 1, linuxEPROTONOSUPPORT},
		{"multipath TCP with the high half of its family set", afInet | 0x100000000, sockStream, protoMPTC, linuxEPROTONOSUPPORT},
	} {
		expect(no.what, sock(no.family, no.typ, no.proto), refusedWith(no.errno))
	}
	// UDP and the two protocols of ping: with a network and not without.
	for _, dg := range []struct {
		what               string
		family, typ, proto uint64
	}{
		{"UDP over IPv4", afInet, sockDgram, 0},
		{"UDP over IPv4 by its protocol", afInet, sockDgram | sockNB | sockCX, protoUDP},
		{"UDP over IPv6", afInet6, sockDgram, protoUDP},
		{"ping over IPv4", afInet, sockDgram, protoICMP},
		{"ping over IPv6", afInet6, sockDgram, protoICMPv6},
	} {
		want := refusedWith(linuxESOCKTNOSUPPORT)
		if network {
			want = allowed
		}
		expect(dg.what, sock(dg.family, dg.typ, dg.proto), want)
	}
	want := refusedWith(linuxESOCKTNOSUPPORT)
	if network {
		want = refusedWith(linuxEPROTONOSUPPORT)
	}
	expect("UDP-Lite", sock(afInet, sockDgram, protoUDPL), want)

	// socketpair: of the machine itself, and nothing else.
	expect("a pair of sockets of the machine itself", call(table.socketpair, afUnix, sockStream|sockCX, 0), allowed)
	expect("a pair of datagram sockets of the machine itself", call(table.socketpair, afUnix, sockDgram, 0), allowed)
	expect("a pair of sockets of IPv4", call(table.socketpair, afInet, sockStream, 0), refusedWith(linuxEAFNOSUPPORT))
	expect("a pair of netlink sockets", call(table.socketpair, afNetlink, sockRaw, 0), refusedWith(linuxEAFNOSUPPORT))

	// clone: a fork, a thread and posix_spawn go through; a namespace does
	// not, by any of its flags.
	expect("a fork", call(table.clone, sigchld), allowed)
	expect("a thread", call(table.clone, cloneThread), allowed)
	expect("posix_spawn", call(table.clone, cloneVfork), allowed)
	expect("a fork that asks for a descriptor of its child", call(table.clone, clonePidFD), allowed)
	expect("a fork with the high half of its flags set", call(table.clone, 0x1000000000000000|sigchld), allowed)
	for name, flag := range map[string]uint64{
		"CLONE_NEWNS": 0x00020000, "CLONE_NEWCGROUP": 0x02000000, "CLONE_NEWUTS": 0x04000000,
		"CLONE_NEWIPC": 0x08000000, "CLONE_NEWUSER": 0x10000000, "CLONE_NEWPID": 0x20000000,
		"CLONE_NEWNET": 0x40000000,
	} {
		expect("a fork with "+name, call(table.clone, flag|sigchld), refusedWith(linuxEPERM))
		expect("a thread with "+name, call(table.clone, flag|cloneThread), refusedWith(linuxEPERM))
	}
	// clone3: "no such call", whatever it asks for.
	expect("clone3", call(sysClone3, 0, 88), refusedWith(linuxENOSYS))

	// A send that connects by itself: refused without a network, where
	// Landlock holds every connect, and let through with one.
	fastOpen := refusedWith(linuxEOPNOTSUPP)
	if network {
		fastOpen = allowed
	}
	for _, s := range []struct {
		name string
		nr   int
		arg  int
	}{{"sendto", table.sendto, 3}, {"sendmsg", table.sendmsg, 2}, {"sendmmsg", table.sendmmsg, 3}} {
		args := make([]uint64, 6)
		args[s.arg] = msgFastOpen | 0x40 // MSG_DONTWAIT beside it
		expect(s.name+" with MSG_FASTOPEN", call(s.nr, args...), fastOpen)
		args[s.arg] = 0x40 | 0x4000 // MSG_DONTWAIT | MSG_NOSIGNAL
		expect(s.name+" with other flags", call(s.nr, args...), allowed)
		args[s.arg] = 0
		expect(s.name+" with no flag", call(s.nr, args...), allowed)
	}
}

// TestTheTwoInstructionSetsRefuseTheSameCalls holds the two tables against
// each other, by name. A call named on one instruction set and forgotten on
// the other would be a filter that refuses less than it says, and the
// numbers are different there, so the compiler cannot catch it.
func TestTheTwoInstructionSetsRefuseTheSameCalls(t *testing.T) {
	names := func(table callTable) []string {
		var out []string
		for _, c := range table.refused {
			out = append(out, c.name)
		}
		return out
	}
	amd64, arm64 := names(amd64Calls), names(arm64Calls)
	if len(amd64) == 0 || len(arm64) == 0 {
		t.Fatal("one of the tables of refused calls is empty")
	}
	missing := func(from, in, only []string) []string {
		var out []string
		for _, name := range from {
			if !contains(in, name) && !contains(only, name) {
				out = append(out, name)
			}
		}
		return out
	}
	if gone := missing(amd64, arm64, amd64Calls.only); len(gone) > 0 {
		t.Errorf("the arm64 filter does not refuse %v, which the amd64 one does", gone)
	}
	if gone := missing(arm64, amd64, arm64Calls.only); len(gone) > 0 {
		t.Errorf("the amd64 filter does not refuse %v, which the arm64 one does", gone)
	}
	for _, table := range []callTable{amd64Calls, arm64Calls} {
		for _, name := range table.only {
			if !contains(names(table), name) {
				t.Errorf("the %s table says %s is its own, and does not refuse it", table.arch, name)
			}
		}
	}
}

// TestEachTableNamesACallOnceAndNumbersItLikeASystemCall holds each table
// against itself. A name that is in it twice is one refusal wasted, and two
// names on one number mean one of the two calls is not refused at all.
func TestEachTableNamesACallOnceAndNumbersItLikeASystemCall(t *testing.T) {
	// Linux numbers the calls of amd64 and of arm64 from one table each,
	// and both tables end far below this.
	const highestCall = 1024
	for _, table := range []callTable{amd64Calls, arm64Calls} {
		byName := map[string]bool{}
		byNumber := map[int]string{}
		read := []refusedCall{
			{"socket", table.socket}, {"socketpair", table.socketpair}, {"clone", table.clone},
			{"clone3", sysClone3}, {"sendto", table.sendto}, {"sendmsg", table.sendmsg}, {"sendmmsg", table.sendmmsg},
		}
		for _, c := range append(table.refusedCalls(), read...) {
			if c.name == "" {
				t.Errorf("%s: call %d has no name", table.arch, c.nr)
			}
			if byName[c.name] {
				t.Errorf("%s: %s is in the table twice", table.arch, c.name)
			}
			byName[c.name] = true
			if c.nr <= 0 || c.nr > highestCall {
				t.Errorf("%s: %s has number %d, which is no system call of a Linux table", table.arch, c.name, c.nr)
			}
			if other, ok := byNumber[c.nr]; ok {
				t.Errorf("%s: %s and %s both have number %d, so one of the two is not the call the filter means", table.arch, other, c.name, c.nr)
			}
			byNumber[c.nr] = c.name
		}
		// The ones the isolation of this mode rests on, by name.
		for _, name := range []string{"ptrace", "mount", "unshare", "setns", "bpf", "io_uring_setup", "open_by_handle_at"} {
			if !byName[name] {
				t.Errorf("%s: the filter does not refuse %s", table.arch, name)
			}
		}
		if table.audit == 0 {
			t.Errorf("%s: the table does not say how the kernel names the instruction set", table.arch)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
