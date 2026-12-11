package process

import (
	"fmt"
	"strconv"
	"strings"

	"boxfork/internal/engine"
)

// The users of sandboxes are taken from a range of their own, well above
// the users a Linux machine gives out itself.
const (
	// firstUID is where the range starts where the machine lets it.
	firstUID = 500000
	// lastUID is where it ends. A machine whose own range of users is
	// smaller gets what fits; see uidWindow.
	lastUID = 1500000
	// lowUID is the lowest user this engine will ever give a sandbox. Below
	// it are the machine's own users, and a sandbox must never be one of
	// them.
	lowUID = 1000
)

// uidWindow is the range of users this engine may give sandboxes on a
// machine whose users are mapped as uidMap says.
//
// A container that runs in a user namespace sees only the users that
// namespace maps, and asking to become one outside it fails. The map is
// read from /proc/self/uid_map, whose lines are the first user inside, the
// first user outside, and how many. A container that is not in such a
// namespace maps every user and gets the whole range above.
func uidWindow(uidMap string) (lo, hi int, err error) {
	type span struct{ lo, hi int }
	var spans []span
	for line := range strings.SplitSeq(strings.TrimSpace(uidMap), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		inside, errIn := strconv.ParseInt(f[0], 10, 64)
		count, errCount := strconv.ParseInt(f[2], 10, 64)
		if errIn != nil || errCount != nil || count < 1 {
			continue
		}
		end := inside + count - 1
		if end > 1<<31 {
			end = 1 << 31
		}
		spans = append(spans, span{int(inside), int(end)})
	}
	if len(spans) == 0 {
		return 0, 0, fmt.Errorf("this machine says nothing about which users it maps, so no user can be given to a sandbox")
	}
	// The widest span that has room above the machine's own users. Sandboxes
	// are given users from one span, so that the range is one range.
	best := span{}
	for _, s := range spans {
		if s.lo < lowUID {
			s.lo = lowUID
		}
		if s.hi-s.lo > best.hi-best.lo {
			best = s
		}
	}
	if best.hi-best.lo < 1 {
		return 0, 0, fmt.Errorf("this machine maps no user above %d, so no user can be given to a sandbox; it is a container in a user namespace that maps too few users", lowUID)
	}
	lo, hi = best.lo, best.hi
	// Where the machine maps the usual whole range, the users of sandboxes
	// sit where nothing else puts a user.
	if lo <= firstUID && hi >= lastUID {
		return firstUID, lastUID, nil
	}
	return lo, hi, nil
}

// nextUID is the user to give the next sandbox: one that no box has and
// that no process of the machine runs as. The second part matters most: a
// user given again while a process of the sandbox before still ran would
// hand that process's files and signals to the new sandbox.
//
// taken says which users have a process. It is asked only about a user the
// boxes do not hold, so a machine with many processes is read once a user
// and not once a box.
func nextUID(lo, hi int, boxes []*Box, taken func(uid int) (bool, error)) (int, error) {
	held := make(map[int]bool, len(boxes))
	for _, b := range boxes {
		held[b.UID] = true
	}
	for uid := lo; uid <= hi; uid++ {
		if held[uid] {
			continue
		}
		busy, err := taken(uid)
		if err != nil {
			return 0, err
		}
		if !busy {
			return uid, nil
		}
	}
	return 0, fmt.Errorf("%w: every user from %d to %d is taken by a sandbox or by a process of this machine", engine.ErrNoRoom, lo, hi)
}

// The ports of sandboxes come from one window, cut into a range for each.
const (
	// firstPort is where the window starts and lastPort where it ends.
	firstPort = 20000
	lastPort  = 60000
	// portSpan is how many ports one sandbox gets.
	portSpan = 32
)

// nextPorts is the range of ports to give the next sandbox: the lowest
// range of the window that no box holds. A range is given again once the
// sandbox that had it is gone, which is after every process of its user
// has been seen to end.
func nextPorts(boxes []*Box) (lo, hi int, err error) {
	held := make(map[int]bool, len(boxes))
	for _, b := range boxes {
		held[b.PortLo] = true
	}
	for lo := firstPort; lo+portSpan-1 <= lastPort; lo += portSpan {
		if !held[lo] {
			return lo, lo + portSpan - 1, nil
		}
	}
	return 0, 0, fmt.Errorf("%w: every range of %d ports from %d to %d is held by a sandbox, so this daemon holds at most %d sandboxes of the process isolation mode at once", engine.ErrNoRoom, portSpan, firstPort, lastPort, (lastPort-firstPort+1)/portSpan)
}
