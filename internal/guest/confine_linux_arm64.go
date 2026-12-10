package guest

import "syscall"

// auditArch is how the kernel names programs of this instruction set to a
// seccomp filter. A program of any other is refused as a whole, because
// its calls carry other numbers than the ones the filter knows.
const auditArch = 0xc00000b7 // AUDIT_ARCH_AARCH64

// refusedHere are the calls the filter refuses whose number is this
// instruction set's own. Where the Go library names the call, its own
// number is used, so a name that is not a call of this kernel does not
// build. The rest carry the number of the kernel's table for this
// instruction set, which confine_test.go holds against the amd64 list.
//
// This instruction set has no call for the machine's ports or its
// descriptor tables, so the amd64 list's last three are not here.
var refusedHere = []refusedCall{
	// Reading or writing another process: a sandbox has no business in one.
	{"ptrace", syscall.SYS_PTRACE},
	{"process_vm_readv", syscall.SYS_PROCESS_VM_READV},
	{"process_vm_writev", syscall.SYS_PROCESS_VM_WRITEV},
	// Mounting, and the namespaces a mount would be hidden in. The rights
	// of the container refuse these already; the filter says so as well, so
	// that a sandbox does not rest on those rights alone.
	{"mount", syscall.SYS_MOUNT},
	{"umount2", syscall.SYS_UMOUNT2},
	{"pivot_root", syscall.SYS_PIVOT_ROOT},
	{"chroot", syscall.SYS_CHROOT},
	{"unshare", syscall.SYS_UNSHARE},
	{"setns", syscall.SYS_SETNS},
	// Putting code in the kernel, or starting another kernel.
	{"init_module", syscall.SYS_INIT_MODULE},
	{"finit_module", syscall.SYS_FINIT_MODULE},
	{"delete_module", syscall.SYS_DELETE_MODULE},
	{"kexec_load", syscall.SYS_KEXEC_LOAD},
	{"kexec_file_load", 294},
	// Programs that run in the kernel, and the kernel's own measurements.
	{"bpf", syscall.SYS_BPF},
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
	{"clock_adjtime", syscall.SYS_CLOCK_ADJTIME},
	{"adjtimex", syscall.SYS_ADJTIMEX},
	{"acct", syscall.SYS_ACCT},
	{"quotactl", syscall.SYS_QUOTACTL},
	{"syslog", syscall.SYS_SYSLOG},
	{"vhangup", syscall.SYS_VHANGUP},
	// Opening a file by its number in the filesystem, which would go
	// around every path Landlock was given.
	{"name_to_handle_at", syscall.SYS_NAME_TO_HANDLE_AT},
	{"open_by_handle_at", syscall.SYS_OPEN_BY_HANDLE_AT},
	// Handling a page fault in the sandbox's own code, which is a way to
	// hold the kernel still in the middle of its work.
	{"userfaultfd", 282},
}

// onlyHere are the calls of refusedHere that the other instruction set does
// not have. This one has none of its own.
var onlyHere []string
