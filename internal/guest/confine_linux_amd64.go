package guest

import "syscall"

// auditArch is how the kernel names programs of this instruction set to a
// seccomp filter. A program of any other is refused as a whole, because
// its calls carry other numbers than the ones the filter knows.
const auditArch = 0xc000003e // AUDIT_ARCH_X86_64

// refusedHere are the calls the filter refuses whose number is this
// instruction set's own. Where the Go library names the call, its own
// number is used, so a name that is not a call of this kernel does not
// build. The rest carry the number of the kernel's table for this
// instruction set, which confine_test.go holds against the arm64 list.
var refusedHere = []refusedCall{
	// Reading or writing another process: a sandbox has no business in one.
	{"ptrace", syscall.SYS_PTRACE},
	{"process_vm_readv", 310},
	{"process_vm_writev", 311},
	// Mounting, and the namespaces a mount would be hidden in. The rights
	// of the container refuse these already; the filter says so as well, so
	// that a sandbox does not rest on those rights alone.
	{"mount", syscall.SYS_MOUNT},
	{"umount2", syscall.SYS_UMOUNT2},
	{"pivot_root", syscall.SYS_PIVOT_ROOT},
	{"chroot", syscall.SYS_CHROOT},
	{"unshare", syscall.SYS_UNSHARE},
	{"setns", 308},
	// Putting code in the kernel, or starting another kernel.
	{"init_module", syscall.SYS_INIT_MODULE},
	{"finit_module", 313},
	{"delete_module", syscall.SYS_DELETE_MODULE},
	{"kexec_load", syscall.SYS_KEXEC_LOAD},
	{"kexec_file_load", 320},
	// Programs that run in the kernel, and the kernel's own measurements.
	{"bpf", 321},
	{"perf_event_open", syscall.SYS_PERF_EVENT_OPEN},
	// The kernel's keys, which are the machine's and not a sandbox's.
	{"add_key", syscall.SYS_ADD_KEY},
	{"keyctl", syscall.SYS_KEYCTL},
	{"request_key", syscall.SYS_REQUEST_KEY},
	// The machine itself: its swap, its clock, its accounting, its log.
	{"swapon", syscall.SYS_SWAPON},
	{"swapoff", syscall.SYS_SWAPOFF},
	{"reboot", syscall.SYS_REBOOT},
	{"settimeofday", syscall.SYS_SETTIMEOFDAY},
	{"clock_settime", syscall.SYS_CLOCK_SETTIME},
	{"clock_adjtime", 305},
	{"adjtimex", syscall.SYS_ADJTIMEX},
	{"acct", syscall.SYS_ACCT},
	{"quotactl", syscall.SYS_QUOTACTL},
	{"syslog", syscall.SYS_SYSLOG},
	{"vhangup", syscall.SYS_VHANGUP},
	// Opening a file by its number in the filesystem, which would go
	// around every path Landlock was given.
	{"name_to_handle_at", 303},
	{"open_by_handle_at", 304},
	// Handling a page fault in the sandbox's own code, which is a way to
	// hold the kernel still in the middle of its work.
	{"userfaultfd", 323},
	// The machine's ports and its descriptor tables. This instruction set
	// alone has these three.
	{"iopl", syscall.SYS_IOPL},
	{"ioperm", syscall.SYS_IOPERM},
	{"modify_ldt", syscall.SYS_MODIFY_LDT},
}

// onlyHere are the calls of refusedHere that the other instruction set does
// not have, so that the two lists can be held against each other.
var onlyHere = []string{"iopl", "ioperm", "modify_ldt"}
