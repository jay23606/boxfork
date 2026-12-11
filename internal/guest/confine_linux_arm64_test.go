package guest

import "syscall"

// goNumbers are the calls of the arm64 table that the Go library names,
// with the library's numbers for them.
var goNumbers = map[string]int{
	"socket": syscall.SYS_SOCKET, "socketpair": syscall.SYS_SOCKETPAIR, "clone": syscall.SYS_CLONE,
	"sendto": syscall.SYS_SENDTO, "sendmsg": syscall.SYS_SENDMSG, "sendmmsg": syscall.SYS_SENDMMSG,
	"ptrace": syscall.SYS_PTRACE, "process_vm_readv": syscall.SYS_PROCESS_VM_READV,
	"process_vm_writev": syscall.SYS_PROCESS_VM_WRITEV, "mount": syscall.SYS_MOUNT,
	"umount2": syscall.SYS_UMOUNT2, "pivot_root": syscall.SYS_PIVOT_ROOT, "chroot": syscall.SYS_CHROOT,
	"unshare": syscall.SYS_UNSHARE, "setns": syscall.SYS_SETNS, "init_module": syscall.SYS_INIT_MODULE,
	"finit_module": syscall.SYS_FINIT_MODULE, "delete_module": syscall.SYS_DELETE_MODULE,
	"kexec_load": syscall.SYS_KEXEC_LOAD, "bpf": syscall.SYS_BPF, "perf_event_open": syscall.SYS_PERF_EVENT_OPEN,
	"add_key": syscall.SYS_ADD_KEY, "keyctl": syscall.SYS_KEYCTL, "request_key": syscall.SYS_REQUEST_KEY,
	"swapon": syscall.SYS_SWAPON, "swapoff": syscall.SYS_SWAPOFF, "reboot": syscall.SYS_REBOOT,
	"settimeofday": syscall.SYS_SETTIMEOFDAY, "clock_settime": syscall.SYS_CLOCK_SETTIME,
	"clock_adjtime": syscall.SYS_CLOCK_ADJTIME, "adjtimex": syscall.SYS_ADJTIMEX, "acct": syscall.SYS_ACCT,
	"quotactl": syscall.SYS_QUOTACTL, "syslog": syscall.SYS_SYSLOG, "vhangup": syscall.SYS_VHANGUP,
	"name_to_handle_at": syscall.SYS_NAME_TO_HANDLE_AT, "open_by_handle_at": syscall.SYS_OPEN_BY_HANDLE_AT,
}
