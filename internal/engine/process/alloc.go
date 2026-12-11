package process

import (
	"fmt"
	"strconv"
	"strings"

	"boxfork/internal/engine"
)

// The users of sandboxes are taken from a range of their own, away from the
// users that a Linux machine and its images give out themselves: the
// accounts of the system below 1000, the accounts of people from 1000 up,
// and the accounts that the distributions keep from 60000 up, such as
// nobody (65534). Whatever the range, a user or a group that an account of
// the machine has is never given to a sandbox; see accounts.
const (
	// firstUID is where the range starts where the machine maps it whole.
	firstUID = 500000
	// lastUID is where it ends.
	lastUID = 1500000
	// nsFirstUID and nsLastUID are the range where the machine maps fewer
	// users but this range whole: a container in a user namespace of
	// 65,536 users, as a container that a cloud rents often is. It is far
	// above the first accounts of people, which an image adds from 1000
	// up, and below the users that the distributions keep.
	nsFirstUID = 40000
	nsLastUID  = 59999
	// maxUID is the highest user a sandbox can have: the largest that both
	// the kernel's uid_t and an int of 32 bits hold, which also leaves out
	// (uid_t)-1, the user that means "no change" to setuid and its kin.
	maxUID = 1<<31 - 1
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
		if strings.TrimSpace(line) == "" {
			continue
		}
		// The kernel writes three users of 32 bits: the first inside, the
		// first outside, and how many. A line of anything else is not a map
		// this can read, and a window computed from part of it would be a
		// guess about which users exist.
		f := strings.Fields(line)
		var n [3]uint64
		ok := len(f) == 3
		for i := 0; ok && i < 3; i++ {
			var perr error
			n[i], perr = strconv.ParseUint(f[i], 10, 32)
			ok = perr == nil
		}
		if !ok {
			return 0, 0, fmt.Errorf("the map of users of this container, /proc/self/uid_map, holds the line %q, which is not three numbers of 32 bits", strings.TrimSpace(line))
		}
		inside, count := n[0], n[2]
		if count == 0 || inside > maxUID {
			// No user, or none a sandbox can have.
			continue
		}
		end := min(inside+count-1, maxUID)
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
	// The first of these ranges that the machine maps whole, where nothing
	// else puts a user. A map that holds neither is used as it is, from
	// lowUID up, and only the accounts of the machine are left out of it.
	for _, r := range []span{{firstUID, lastUID}, {nsFirstUID, nsLastUID}} {
		if lo <= r.lo && hi >= r.hi {
			return r.lo, r.hi, nil
		}
	}
	return lo, hi, nil
}

// userName is what a sandbox's user is called in the machine's own lists.
func userName(uid int) string { return fmt.Sprintf("boxfork%d", uid) }

// accounts are the users and the groups that the machine's own lists name,
// read from the text of /etc/passwd and /etc/group: the user and the group
// of each account, and the number of each group. A sandbox's group has the
// number of its user, so a number among them is not given to a sandbox as
// either. An account that an image keeps owns that image's files, and a
// sandbox that was given its user or its group would own them too.
//
// The lines this engine writes for its own sandboxes are left out: a line
// whose name is userName of its own number. Such a number is held by its
// box while the box is there, and one that a daemon left behind is free
// again, as the line is written anew for the next sandbox that gets it.
func accounts(passwd, group string) map[int]bool {
	out := map[int]bool{}
	read := func(list string, fields ...int) {
		for line := range strings.SplitSeq(list, "\n") {
			f := strings.Split(strings.TrimSpace(line), ":")
			if len(f) < 3 || strings.HasPrefix(f[0], "#") {
				continue
			}
			for _, i := range fields {
				if i >= len(f) {
					continue
				}
				n, err := strconv.Atoi(f[i])
				if err != nil || f[0] == userName(n) {
					continue
				}
				out[n] = true
			}
		}
	}
	read(passwd, 2, 3)
	read(group, 2)
	return out
}

// nextUID is the user to give the next sandbox: one that no box has, that
// no account of the machine has as its user or its group, and that no
// process of the machine runs as. The last part matters as much: a user
// given again while a process of the sandbox before still ran would hand
// that process's files and signals to the new sandbox.
//
// taken says which users have a process. It is asked only about a user the
// boxes and the accounts do not hold, so a machine with many processes is
// read once a user and not once a box.
func nextUID(lo, hi int, boxes []*Box, accounts map[int]bool, taken func(uid int) (bool, error)) (int, error) {
	held := make(map[int]bool, len(boxes))
	for _, b := range boxes {
		held[b.UID] = true
	}
	for uid := lo; uid <= hi; uid++ {
		if held[uid] || accounts[uid] {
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
	return 0, fmt.Errorf("%w: every user from %d to %d is taken by a sandbox, by an account of this machine or by a process of this machine", engine.ErrNoRoom, lo, hi)
}

// The ports of sandboxes come from one window, cut into a range for each.
// The window lies below the ports the kernel picks for itself: the local
// port of an outgoing connection, and a listener that asks for port 0. A
// port the kernel picked inside a sandbox's range would be in use when the
// sandbox's server asks for it, and a sandbox that asked for port 0 would
// get a port of another sandbox's range.
const (
	// windowStart is where the window starts, and windowEnd where it ends
	// at the latest: the kernel's default ephemeral ports start at 32768.
	windowStart = 10000
	windowEnd   = 32767
	// portSpan is how many ports one sandbox gets.
	portSpan = 32
	// minRanges is the fewest ranges a window must hold for the daemon to
	// start in the mode.
	minRanges = 16
)

// portWindow is the window the sandboxes' ranges come from, both ends
// included.
type portWindow struct{ lo, hi int }

// ranges is how many ranges, and so how many sandboxes at once, the window
// holds.
func (w portWindow) ranges() int { return (w.hi - w.lo + 1) / portSpan }

// localPortRange is where the kernel says which ports it picks for itself,
// for IPv4 and IPv6 alike.
const localPortRange = "/proc/sys/net/ipv4/ip_local_port_range"

// ephemeralStart reads the first port of the kernel's ephemeral range out
// of what localPortRange holds: two numbers, the first and the last.
func ephemeralStart(file string) (int, error) {
	f := strings.Fields(file)
	if len(f) != 2 {
		return 0, fmt.Errorf("%s holds %q, which is not two ports", localPortRange, file)
	}
	lo, err1 := strconv.Atoi(f[0])
	hi, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || lo < 1 || hi > 65535 || lo > hi {
		return 0, fmt.Errorf("%s holds %q, which is not a range of ports", localPortRange, file)
	}
	return lo, nil
}

// windowBelow is the window below an ephemeral range that starts at
// ephemeral: from windowStart to the lower of windowEnd and the port below
// ephemeral. It refuses a window of fewer than minRanges ranges.
func windowBelow(ephemeral int) (portWindow, error) {
	w := portWindow{lo: windowStart, hi: min(windowEnd, ephemeral-1)}
	if w.hi < w.lo || w.ranges() < minRanges {
		return portWindow{}, fmt.Errorf("the kernel picks its own ports from %d up (%s), which leaves %d ports below it from %d, and the process isolation mode needs at least %d for %d sandboxes of %d ports. Set net.ipv4.ip_local_port_range of this container to start at %d or above", ephemeral, localPortRange, max(0, w.hi-w.lo+1), windowStart, minRanges*portSpan, minRanges, portSpan, windowStart+minRanges*portSpan)
	}
	return w, nil
}

// nextPorts is the range of ports to give the next sandbox: the lowest
// range of the window that shares no port with a range a box holds. A box
// that a daemon of another window made keeps its range, so a range is held
// against every port of a box's range and not only against its first. A
// range is given again once the sandbox that had it is gone, which is after
// every process of its user has been seen to end.
func nextPorts(boxes []*Box, w portWindow) (lo, hi int, err error) {
	for lo := w.lo; lo+portSpan-1 <= w.hi; lo += portSpan {
		hi := lo + portSpan - 1
		free := true
		for _, b := range boxes {
			if lo <= b.PortHi && hi >= b.PortLo {
				free = false
				break
			}
		}
		if free {
			return lo, hi, nil
		}
	}
	return 0, 0, fmt.Errorf("%w: every range of %d ports from %d to %d is held by a sandbox, so this daemon holds at most %d sandboxes of the process isolation mode at once", engine.ErrNoRoom, portSpan, w.lo, w.hi, w.ranges())
}
