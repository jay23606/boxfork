package guest

// The system calls the seccomp filter of a sandbox reads, by the numbers of
// each instruction set. Both tables are here and built on every machine, so
// that a test on any machine can build the filter of either instruction set
// and run it (see confine_filter_test.go). The numbers are the kernel's own
// tables: arch/x86/entry/syscalls/syscall_64.tbl for amd64 and
// include/uapi/asm-generic/unistd.h for arm64. On Linux a test holds every
// number the Go library also knows against that library's, for the
// instruction set it runs on.

// refusedCall is one system call the seccomp filter refuses, by the name
// the kernel knows it under and by its number on one instruction set. The
// name is there so that the two tables can be held against each other and
// so that a number is never read on its own.
type refusedCall struct {
	name string
	nr   int
}

// callTable is what the filter needs to know about one instruction set.
type callTable struct {
	// arch is the instruction set's name, for a test to report.
	arch string
	// audit is how the kernel names programs of this instruction set to a
	// seccomp filter. A program of any other is refused as a whole, because
	// its calls carry other numbers than the ones the filter knows.
	audit uint32
	// other32 is the bit a call number carries on the 32-bit ABI that the
	// kernel names to a filter as this very instruction set; zero where
	// there is none. See filterRules.
	other32 uint32
	// The calls whose arguments the filter reads.
	socket, socketpair, clone, sendto, sendmsg, sendmmsg int
	// refused are the calls the filter refuses outright whose number is
	// this instruction set's own; commonRefused holds the rest.
	refused []refusedCall
	// only are the calls of refused that the other instruction set does not
	// have, so that the two tables can be held against each other.
	only []string
}

// The calls that are numbered the same on every instruction set. The
// kernel began giving a new call one number everywhere, so amd64 and arm64
// both have these under the numbers below.
//
//   - The three calls of io_uring: a wide way into the kernel that nothing
//     a sandbox is for needs.
//   - The newer calls that mount a filesystem, beside mount itself.
var commonRefused = []refusedCall{
	{"io_uring_setup", 425},
	{"io_uring_enter", 426},
	{"io_uring_register", 427},
	{"open_tree", 428},
	{"move_mount", 429},
	{"fsopen", 430},
	{"fsconfig", 431},
	{"fsmount", 432},
	{"fspick", 433},
	{"mount_setattr", 442},
}

// sysClone3 is the number of clone3, the same on amd64 and on arm64: it was
// added to the one numbering that both follow.
const sysClone3 = 435

// refusedCalls is every call the filter refuses outright on an instruction
// set.
func (t callTable) refusedCalls() []refusedCall {
	out := make([]refusedCall, 0, len(t.refused)+len(commonRefused))
	out = append(out, t.refused...)
	return append(out, commonRefused...)
}

// amd64Calls is the table of amd64.
var amd64Calls = callTable{
	arch:  "amd64",
	audit: 0xc000003e, // AUDIT_ARCH_X86_64
	// x32, the 32-bit ABI of this instruction set, is named to a filter as
	// this very instruction set, and an x32 call carries
	// __X32_SYSCALL_BIT in its number: x32 ptrace is 0x40000065, which is
	// none of the numbers below. The filter refuses every number that
	// carries the bit.
	other32: 0x40000000,
	// There is no socketcall here to read beside socket: that call is the
	// 32-bit instruction sets' own, and this one has no number for it.
	socket: 41, socketpair: 53, clone: 56,
	sendto: 44, sendmsg: 46, sendmmsg: 307,
	refused: []refusedCall{
		// Reading or writing another process: a sandbox has no business in
		// one.
		{"ptrace", 101},
		{"process_vm_readv", 310},
		{"process_vm_writev", 311},
		// Mounting, and the namespaces a mount would be hidden in. The
		// rights of the container refuse these already; the filter says so
		// as well, so that a sandbox does not rest on those rights alone.
		// clone and clone3 make namespaces too; see filterFor.
		{"mount", 165},
		{"umount2", 166},
		{"pivot_root", 155},
		{"chroot", 161},
		{"unshare", 272},
		{"setns", 308},
		// Putting code in the kernel, or starting another kernel.
		{"init_module", 175},
		{"finit_module", 313},
		{"delete_module", 176},
		{"kexec_load", 246},
		{"kexec_file_load", 320},
		// Programs that run in the kernel, and the kernel's own measurements.
		{"bpf", 321},
		{"perf_event_open", 298},
		// The kernel's keys, which are the machine's and not a sandbox's.
		{"add_key", 248},
		{"keyctl", 250},
		{"request_key", 249},
		// The machine itself: its swap, its clock, its accounting, its log.
		{"swapon", 167},
		{"swapoff", 168},
		{"reboot", 169},
		{"settimeofday", 164},
		{"clock_settime", 227},
		{"clock_adjtime", 305},
		{"adjtimex", 159},
		{"acct", 163},
		{"quotactl", 179},
		{"syslog", 103},
		{"vhangup", 153},
		// Opening a file by its number in the filesystem, which would go
		// around every path Landlock was given.
		{"name_to_handle_at", 303},
		{"open_by_handle_at", 304},
		// Handling a page fault in the sandbox's own code, which is a way to
		// hold the kernel still in the middle of its work.
		{"userfaultfd", 323},
		// The machine's ports and its descriptor tables. This instruction
		// set alone has these three.
		{"iopl", 172},
		{"ioperm", 173},
		{"modify_ldt", 154},
	},
	only: []string{"iopl", "ioperm", "modify_ldt"},
}

// arm64Calls is the table of arm64. This instruction set has no call for
// the machine's ports or its descriptor tables, so the amd64 table's last
// three are not here.
var arm64Calls = callTable{
	arch:  "arm64",
	audit: 0xc00000b7, // AUDIT_ARCH_AARCH64
	// No 32-bit ABI of this instruction set is named to a filter as this
	// one: the kernel names an AArch32 program AUDIT_ARCH_ARM, which the
	// filter refuses as a whole.
	other32: 0,
	socket:  198, socketpair: 199, clone: 220,
	sendto: 206, sendmsg: 211, sendmmsg: 269,
	refused: []refusedCall{
		{"ptrace", 117},
		{"process_vm_readv", 270},
		{"process_vm_writev", 271},
		{"mount", 40},
		{"umount2", 39},
		{"pivot_root", 41},
		{"chroot", 51},
		{"unshare", 97},
		{"setns", 268},
		{"init_module", 105},
		{"finit_module", 273},
		{"delete_module", 106},
		{"kexec_load", 104},
		{"kexec_file_load", 294},
		{"bpf", 280},
		{"perf_event_open", 241},
		{"add_key", 217},
		{"keyctl", 219},
		{"request_key", 218},
		{"swapon", 224},
		{"swapoff", 225},
		{"reboot", 142},
		{"settimeofday", 170},
		{"clock_settime", 112},
		{"clock_adjtime", 266},
		{"adjtimex", 171},
		{"acct", 89},
		{"quotactl", 60},
		{"syslog", 116},
		{"vhangup", 58},
		{"name_to_handle_at", 264},
		{"open_by_handle_at", 265},
		{"userfaultfd", 282},
	},
}
