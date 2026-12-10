//go:build linux && (amd64 || arm64)

package guest

// refusedCall is one system call the seccomp filter refuses, by the name
// the kernel knows it under and by its number on this instruction set. The
// name is there so that the two lists can be held against each other and
// so that a number is never read on its own; see confine_test.go.
type refusedCall struct {
	name string
	nr   int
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

// refusedCalls is every call the filter refuses on this instruction set.
func refusedCalls() []refusedCall {
	out := make([]refusedCall, 0, len(refusedHere)+len(commonRefused))
	out = append(out, refusedHere...)
	return append(out, commonRefused...)
}
