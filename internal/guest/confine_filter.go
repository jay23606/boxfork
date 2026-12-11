package guest

import (
	"fmt"
	"slices"
)

// The seccomp filter of a sandbox: the instructions it is made of, the
// rules it holds, and the assembler that turns the rules into the program
// the kernel reads.
//
// A filter is a program of jumps counted in instructions, and a jump that
// lands one instruction out is the one mistake in it that nothing catches:
// the kernel takes such a program without a word and then lets a refused
// call through. So the jumps are written as names here and counted by the
// assembler, and a test on any machine builds the program of either
// instruction set and runs it; see confine_filter_test.go.

// sockFilter is one instruction of the filter, as the kernel reads it:
// struct sock_filter.
type sockFilter struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

// The instructions the filter is made of, by the numbers the kernel gives
// them.
const (
	bpfLoadWord    = 0x20 // BPF_LD | BPF_W | BPF_ABS: a word of what the kernel gives the filter
	bpfAndWith     = 0x54 // BPF_ALU | BPF_AND | BPF_K: take bits out of that word
	bpfJumpIfEqual = 0x15 // BPF_JMP | BPF_JEQ | BPF_K
	bpfJumpIfBits  = 0x45 // BPF_JMP | BPF_JSET | BPF_K: jump where any of the bits is set
	bpfReturn      = 0x06 // BPF_RET | BPF_K: the filter's answer
)

// What the filter answers with.
const (
	// seccompAllow lets the call through.
	seccompAllow = 0x7fff0000
	// seccompErrno answers the call with an error number, so a program sees
	// a refusal it can report instead of being killed.
	seccompErrno = 0x00050000
)

// errnoAnswer is the filter's answer that gives the caller an error number.
func errnoAnswer(errno uint32) uint32 { return seccompErrno | errno&0xffff }

// The error numbers the filter answers with, as Linux numbers them on
// amd64 and on arm64. They are written out and not taken from the Go
// library, because the filter is built and tested on machines whose own
// numbers are not Linux's; a test on Linux holds them against the
// library's.
const (
	linuxEPERM           = 1
	linuxENOSYS          = 38
	linuxEPROTONOSUPPORT = 93
	linuxESOCKTNOSUPPORT = 94
	linuxEOPNOTSUPP      = 95
	linuxEAFNOSUPPORT    = 97
)

// Where the kernel puts what the filter reads: the fields of struct
// seccomp_data.
//
// An argument is 64 bits wide and both of our instruction sets are
// little-endian, so the low half of one is at the offset below and the
// high half four bytes above it. The filter reads the low half alone,
// because every argument it reads is one the kernel itself takes as an
// int, or as an unsigned long of which it reads the low 32 bits: socket's
// family, type and protocol, the flags of send, sendto, sendmsg and
// sendmmsg, and clone's flags (lower_32_bits in kernel/fork.c). The high
// half changes nothing the kernel does, so it may change nothing the filter
// answers.
const (
	seccompNumber = 0 // the system call's number
	seccompArch   = 4 // which instruction set it was made from
	seccompArg0   = 16
)

// seccompArg is where the low half of argument n is.
func seccompArg(n int) uint32 { return uint32(seccompArg0 + 8*n) }

// The families, the types and the protocols of a socket the filter reads.
// Linux numbers these the same on amd64 and on arm64.
const (
	afUnix    = 1
	afInet    = 2
	afInet6   = 10
	afNetlink = 16

	sockStream = 1
	sockDgram  = 2
	// sockFlags are the bits a program adds to the type of a socket to say
	// how the descriptor behaves. They say nothing about the socket, so
	// they are taken out before the type is read; any other bit left in it
	// makes it no type of the list.
	sockFlags = 0x800 | 0x80000 // SOCK_NONBLOCK | SOCK_CLOEXEC

	// protoOne is "the one protocol of this family and this type", which is
	// what nearly every program asks for. It is also NETLINK_ROUTE, the one
	// netlink protocol a sandbox may have: the C library asks the kernel
	// over it for the names and the addresses of the machine's interfaces.
	protoOne    = 0
	protoTCP    = 6
	protoUDP    = 17
	protoICMP   = 1
	protoICMPv6 = 58
)

// msgFastOpen is the flag of a send that connects a TCP socket and sends
// in one call: TCP Fast Open. Landlock's rule for connect is held at the
// connect call, and a send with this flag connects without one, so a
// sandbox without a network that could send with it would reach any TCP
// port it liked. Measured on kernel 7.1.8: a connect to a port no rule
// allowed was refused, and a send with this flag to the same port was not.
const msgFastOpen = 0x20000000

// The flags of clone that make a namespace. A namespace is where a mount
// would be hidden, and a process in a user namespace of its own holds
// capabilities again, so clone is refused for any of them and allowed for
// an ordinary fork, thread or posix_spawn.
//
// CLONE_NEWTIME is not among them: the low byte of clone's flags is the
// signal the child ends with, so that flag is clone3's alone, and clone3
// is answered "no such call".
const cloneNamespace = 0x00020000 | // CLONE_NEWNS
	0x02000000 | // CLONE_NEWCGROUP
	0x04000000 | // CLONE_NEWUTS
	0x08000000 | // CLONE_NEWIPC
	0x10000000 | // CLONE_NEWUSER
	0x20000000 | // CLONE_NEWPID
	0x40000000 // CLONE_NEWNET

// filterRules is everything the filter is built from.
type filterRules struct {
	// audit is how the kernel names the instruction set to a filter.
	audit uint32
	// other32 is the bit that a call number carries on the 32-bit ABI which
	// reports the same instruction set: x32 on amd64, which numbers its
	// calls 0x40000000 higher. Such a call matches none of the numbers of
	// the table, so it would fall through to the answer that lets a call
	// through; it is refused instead. Zero where there is no such ABI.
	other32 uint32
	// refused is every call the filter refuses, outright or by what one of
	// its arguments holds.
	refused []refusal
	// socket says which sockets a sandbox may make.
	socket socketRules
}

// refusal is one call the filter refuses, and the answer its caller gets.
type refusal struct {
	// name is the kernel's name for the call. A number is never read on its
	// own: the name is what holds the two instruction sets' tables against
	// each other, and what a failing test can report.
	name string
	nr   int
	// errno is the answer: "operation not permitted" where it is zero.
	errno uint32
	// flags, where it is not zero, refuses the call only when argument arg
	// holds one of those bits, and lets it through otherwise.
	flags uint32
	arg   int
}

// socketRules say which sockets a sandbox may make.
//
// Landlock governs TCP alone. Its port rules say nothing about UDP, about
// SCTP, or about multipath TCP, which is a protocol of its own number
// under the family and the type of TCP. A sandbox that could make one of
// those would not be held to its own range of ports at all, and a sandbox
// with its network off would still reach the network. So the filter reads
// the three arguments of socket itself and refuses every socket that is
// not named here.
type socketRules struct {
	// nr and pairNr are the numbers of socket and of socketpair.
	nr, pairNr int
	// datagram is whether the sandbox may make a datagram socket of the
	// internet families: UDP, and the two protocols that ping uses. A
	// sandbox with its network off may not, because nothing can hold a UDP
	// port to a range.
	datagram bool
}

// filterFor is the rules of the filter of a sandbox on an instruction set,
// for a sandbox that has a network or for one that has none.
//
// The calls read by number alone are a list of refusals and not a list of
// what is allowed, because a sandbox runs the user's own programs: a
// compiler, a package manager, a language's runtime. Which calls those
// make is not a list anyone can keep. The calls whose arguments the filter
// reads are the exception, and each one is read for one reason:
//
//   - socket and socketpair, because Landlock governs TCP and nothing
//     else, so a range of ports means nothing while a sandbox can make a
//     socket of another protocol. Those sockets are an allow-list; see
//     socketRules.
//   - clone, because a sandbox that makes a namespace of its own holds
//     capabilities in it, and unshare and setns alone do not close that
//     door.
//   - clone3, because its flags are behind a pointer the filter cannot
//     follow. It is answered "no such call", which is what the C library
//     takes as the sign to fall back to clone.
//   - sendto, sendmsg and sendmmsg, in a sandbox without a network,
//     because a send with MSG_FASTOPEN connects a TCP socket with no
//     connect call, which is where Landlock holds a connect. It is answered
//     "not supported", as a kernel without TCP Fast Open answers it, so a
//     program falls back to a connect, which Landlock then refuses.
func filterFor(t callTable, network bool) filterRules {
	r := filterRules{
		audit:   t.audit,
		other32: t.other32,
		socket:  socketRules{nr: t.socket, pairNr: t.socketpair, datagram: network},
	}
	for _, c := range t.refusedCalls() {
		r.refused = append(r.refused, refusal{name: c.name, nr: c.nr})
	}
	r.refused = append(r.refused,
		refusal{name: "clone", nr: t.clone, flags: cloneNamespace, arg: 0},
		refusal{name: "clone3", nr: sysClone3, errno: linuxENOSYS},
	)
	if !network {
		r.refused = append(r.refused,
			refusal{name: "sendto", nr: t.sendto, flags: msgFastOpen, arg: 3, errno: linuxEOPNOTSUPP},
			refusal{name: "sendmsg", nr: t.sendmsg, flags: msgFastOpen, arg: 2, errno: linuxEOPNOTSUPP},
			refusal{name: "sendmmsg", nr: t.sendmmsg, flags: msgFastOpen, arg: 3, errno: linuxEOPNOTSUPP},
		)
	}
	return r
}

// step is one instruction of the filter before the jumps are counted. Each
// jump names the step it goes to.
type step struct {
	// at is this step's own name, where something jumps to it.
	at   string
	code uint16
	k    uint32
	// ifSo is where to go when the comparison holds and ifNot where to go
	// when it does not. An empty one is the next step.
	ifSo, ifNot string
}

// The steps of the filter that something jumps to.
const (
	stepDeny    = "deny"
	stepAllow   = "allow"
	stepSocket  = "socket"
	stepPair    = "socketpair"
	stepOneOnly = "one-protocol-only"
	stepIP      = "an-internet-socket"
	stepTCP     = "a-stream-of-the-internet"
	stepUDP     = "a-datagram-of-the-internet"
)

// answerStep is the name of the step that answers with an error number.
func answerStep(errno uint32) string { return fmt.Sprintf("answer-%d", errno) }

// filterProgram builds the filter of a sandbox and returns the program the
// kernel reads.
func filterProgram(r filterRules) ([]sockFilter, error) {
	if r.audit == 0 {
		return nil, fmt.Errorf("the seccomp filter is for no instruction set")
	}
	if len(r.refused) == 0 {
		return nil, fmt.Errorf("the seccomp filter refuses no call at all")
	}
	if r.socket.nr == 0 || r.socket.pairNr == 0 {
		return nil, fmt.Errorf("the seccomp filter does not know the number of socket or of socketpair")
	}
	// Each answer is one step at the end of the program, named after the
	// number it answers with, and every refusal of that number jumps to it.
	var errnos []uint32
	answer := func(errno uint32) string {
		if errno == 0 {
			errno = linuxEPERM
		}
		if !slices.Contains(errnos, errno) {
			errnos = append(errnos, errno)
		}
		return answerStep(errno)
	}

	// The instruction set first: a program made for another one carries
	// other numbers than the ones of the table, so it is refused as a whole
	// before a single number is read.
	steps := []step{
		{code: bpfLoadWord, k: seccompArch},
		{code: bpfJumpIfEqual, k: r.audit, ifNot: stepDeny},
		{code: bpfLoadWord, k: seccompNumber},
	}
	if r.other32 != 0 {
		steps = append(steps, step{code: bpfJumpIfBits, k: r.other32, ifSo: stepDeny})
	}
	// The two calls that make a socket go to the rules for them, which read
	// the arguments; the rest of the list is read by number alone.
	steps = append(steps,
		step{code: bpfJumpIfEqual, k: uint32(r.socket.nr), ifSo: stepSocket},
		step{code: bpfJumpIfEqual, k: uint32(r.socket.pairNr), ifSo: stepPair},
	)
	var conditional []refusal
	for _, c := range r.refused {
		if c.flags != 0 {
			// A call that is refused by what its arguments hold has steps of
			// its own further down, named after the call.
			conditional = append(conditional, c)
			steps = append(steps, step{code: bpfJumpIfEqual, k: uint32(c.nr), ifSo: "flags-of-" + c.name})
			continue
		}
		steps = append(steps, step{code: bpfJumpIfEqual, k: uint32(c.nr), ifSo: answer(c.errno)})
	}
	// A call that is on no list of the above.
	steps = append(steps, step{code: bpfReturn, k: seccompAllow})
	steps = append(steps, step{at: stepDeny, code: bpfReturn, k: errnoAnswer(linuxEPERM)})
	for _, c := range conditional {
		steps = append(steps,
			step{at: "flags-of-" + c.name, code: bpfLoadWord, k: seccompArg(c.arg)},
			step{code: bpfJumpIfBits, k: c.flags, ifSo: answer(c.errno)},
			step{code: bpfReturn, k: seccompAllow},
		)
	}
	steps = append(steps, socketSteps(r.socket)...)
	for _, errno := range errnos {
		steps = append(steps, step{at: answerStep(errno), code: bpfReturn, k: errnoAnswer(errno)})
	}
	// The last step of all, because every jump of a filter goes forward:
	// what the rules above allow jumps here.
	steps = append(steps, step{at: stepAllow, code: bpfReturn, k: seccompAllow})
	return program(steps)
}

// socketSteps are the rules for socket and socketpair: the family, then the
// type, then the protocol. Each refusal answers what the kernel would
// answer for such a socket, so a program that falls back from one protocol
// to another reads what it expects: Go's net.Listen asks for multipath TCP
// first and falls back to plain TCP when it is refused.
func socketSteps(s socketRules) []step {
	steps := []step{
		{at: stepSocket, code: bpfLoadWord, k: seccompArg(0)},
		{code: bpfJumpIfEqual, k: afUnix, ifSo: stepOneOnly},
		{code: bpfJumpIfEqual, k: afNetlink, ifSo: stepOneOnly},
		{code: bpfJumpIfEqual, k: afInet, ifSo: stepIP},
		{code: bpfJumpIfEqual, k: afInet6, ifSo: stepIP},
		{code: bpfReturn, k: errnoAnswer(linuxEAFNOSUPPORT)},

		// A socket of the machine itself and a netlink socket: the one
		// protocol of the family. For netlink that one is NETLINK_ROUTE,
		// which the C library needs for the names and the interfaces of the
		// machine; sock_diag, which lists the sockets of every sandbox, is
		// one of the others and is refused.
		{at: stepOneOnly, code: bpfLoadWord, k: seccompArg(2)},
		{code: bpfJumpIfEqual, k: protoOne, ifSo: stepAllow},
		{code: bpfReturn, k: errnoAnswer(linuxEPROTONOSUPPORT)},

		{at: stepIP, code: bpfLoadWord, k: seccompArg(1)},
		{code: bpfAndWith, k: ^uint32(sockFlags)},
		{code: bpfJumpIfEqual, k: sockStream, ifSo: stepTCP},
	}
	if s.datagram {
		steps = append(steps, step{code: bpfJumpIfEqual, k: sockDgram, ifSo: stepUDP})
	}
	steps = append(steps,
		// A raw socket is refused here as well. The kernel refuses one to a
		// process without CAP_NET_RAW, which a sandbox has none of, so this
		// is the second of the two.
		step{code: bpfReturn, k: errnoAnswer(linuxESOCKTNOSUPPORT)},

		// TCP, and only TCP: multipath TCP is protocol 262 of this family
		// and this type, SCTP is 132, and Landlock governs neither.
		step{at: stepTCP, code: bpfLoadWord, k: seccompArg(2)},
		step{code: bpfJumpIfEqual, k: protoOne, ifSo: stepAllow},
		step{code: bpfJumpIfEqual, k: protoTCP, ifSo: stepAllow},
		step{code: bpfReturn, k: errnoAnswer(linuxEPROTONOSUPPORT)},
	)
	if s.datagram {
		steps = append(steps,
			step{at: stepUDP, code: bpfLoadWord, k: seccompArg(2)},
			step{code: bpfJumpIfEqual, k: protoOne, ifSo: stepAllow},
			step{code: bpfJumpIfEqual, k: protoUDP, ifSo: stepAllow},
			// The two protocols of ping, which needs no raw socket for them.
			// The kernel refuses the one that does not go with the family.
			step{code: bpfJumpIfEqual, k: protoICMP, ifSo: stepAllow},
			step{code: bpfJumpIfEqual, k: protoICMPv6, ifSo: stepAllow},
			step{code: bpfReturn, k: errnoAnswer(linuxEPROTONOSUPPORT)},
		)
	}
	// socketpair makes a pair of sockets of the machine itself, which is
	// what a program uses it for. No other family needs it.
	return append(steps,
		step{at: stepPair, code: bpfLoadWord, k: seccompArg(0)},
		step{code: bpfJumpIfEqual, k: afUnix, ifSo: stepAllow},
		step{code: bpfReturn, k: errnoAnswer(linuxEAFNOSUPPORT)},
	)
}

// program counts the jumps of the steps and returns the filter. It refuses
// a jump it cannot write: each one is one byte, so a step it goes to is at
// most 255 steps ahead, and it has to be a step of the program at all.
func program(steps []step) ([]sockFilter, error) {
	at := make(map[string]int, len(steps))
	for i, s := range steps {
		if s.at == "" {
			continue
		}
		if _, twice := at[s.at]; twice {
			return nil, fmt.Errorf("the seccomp filter has two steps named %q", s.at)
		}
		at[s.at] = i
	}
	out := make([]sockFilter, len(steps))
	for i, s := range steps {
		jump := func(name string) (uint8, error) {
			if name == "" {
				// The next step. A return takes no jump at all, and the
				// kernel reads neither of its jumps.
				return 0, nil
			}
			to, ok := at[name]
			if !ok {
				return 0, fmt.Errorf("the seccomp filter jumps to %q, which is no step of it", name)
			}
			// A jump is counted from the step after the one that jumps.
			off := to - i - 1
			if off < 0 {
				return 0, fmt.Errorf("the seccomp filter jumps back to %q, and every jump of a filter goes forward", name)
			}
			if off > 255 {
				return 0, fmt.Errorf("the seccomp filter jumps %d steps to %q, and a jump is written in one byte", off, name)
			}
			return uint8(off), nil
		}
		jt, err := jump(s.ifSo)
		if err != nil {
			return nil, err
		}
		jf, err := jump(s.ifNot)
		if err != nil {
			return nil, err
		}
		out[i] = sockFilter{code: s.code, jt: jt, jf: jf, k: s.k}
	}
	return out, nil
}
