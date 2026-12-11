package process

import (
	"errors"
	"strings"
	"testing"

	"boxfork/internal/engine"
)

func TestUIDWindowWholeRange(t *testing.T) {
	// What a container outside a user namespace says: every user is mapped.
	lo, hi, err := uidWindow("         0          0 4294967295\n")
	if err != nil {
		t.Fatal(err)
	}
	if lo != firstUID || hi != lastUID {
		t.Fatalf("the users of sandboxes come from %d to %d, want %d to %d", lo, hi, firstUID, lastUID)
	}
}

func TestUIDWindowMappedRange(t *testing.T) {
	// What a container in a user namespace says: a window of its own.
	lo, hi, err := uidWindow("         0     100000      65536\n")
	if err != nil {
		t.Fatal(err)
	}
	if lo != lowUID || hi != 65535 {
		t.Fatalf("the users of sandboxes come from %d to %d, want %d to %d", lo, hi, lowUID, 65535)
	}
	if lo >= hi {
		t.Fatal("the window holds no user")
	}
}

func TestUIDWindowWidestSpan(t *testing.T) {
	lo, hi, err := uidWindow("0 0 1000\n2000 500000 50000\n60000 900000 10\n")
	if err != nil {
		t.Fatal(err)
	}
	if lo != 2000 || hi != 51999 {
		t.Fatalf("the users of sandboxes come from %d to %d, want 2000 to 51999", lo, hi)
	}
}

func TestUIDWindowTooFewUsers(t *testing.T) {
	// A namespace that maps only the users below the machine's own: there
	// is no user to give a sandbox, and the daemon must say so.
	if _, _, err := uidWindow("0 100000 10\n"); err == nil {
		t.Fatal("a map with no user above the machine's own was accepted")
	} else if !strings.Contains(err.Error(), "user namespace") {
		t.Fatalf("the refusal does not say what is wrong: %v", err)
	}
	if _, _, err := uidWindow("\n"); err == nil {
		t.Fatal("a machine that says nothing about its users was accepted")
	}
}

// TestUIDWindowRefusesAMapItCannotRead is a map whose numbers are not the
// 32-bit users the kernel writes there. The window is computed from those
// numbers, so a map that is not read whole is refused, and the refusal
// names the file and the line.
func TestUIDWindowRefusesAMapItCannotRead(t *testing.T) {
	for _, m := range []string{
		"0 0 99999999999\n",          // a count above 32 bits
		"4294967296 0 10\n",          // a first user above 32 bits
		"0 0 -1\n",                   // below zero
		"0 0 10\nx 0 10\n",           // not a number, beside a good line
		"0 0 4294967295 7\n",         // four fields
		"0 0\n",                      // two
		"9223372036854775808 0 10\n", // above even 64 bits signed
	} {
		_, _, err := uidWindow(m)
		if err == nil {
			t.Errorf("%q was read as a map of users", m)
			continue
		}
		if !strings.Contains(err.Error(), "/proc/self/uid_map") || !strings.Contains(err.Error(), strings.TrimSpace(strings.Split(strings.TrimSpace(m), "\n")[len(strings.Split(strings.TrimSpace(m), "\n"))-1])) {
			t.Errorf("%q was refused with %q, which does not name the file and the line", m, err)
		}
		if errors.Unwrap(err) != nil {
			t.Errorf("%q was refused with a wrapped error of the parser: %v", m, err)
		}
	}
	// The largest numbers the kernel writes are read: a span that starts at
	// the last user is above every user a sandbox can have and is left out.
	lo, hi, err := uidWindow("0 0 4294967295\n4294967295 4294967295 1\n")
	if err != nil || lo != firstUID || hi != lastUID {
		t.Errorf("a map of the kernel's largest numbers gave %d to %d (%v)", lo, hi, err)
	}
}

func TestNextUIDSkipsWhatIsHeld(t *testing.T) {
	boxes := []*Box{{UID: 1000}, {UID: 1001}}
	uid, err := nextUID(1000, 1010, boxes, func(int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	if uid != 1002 {
		t.Fatalf("user %d was given out while a sandbox holds it; want 1002", uid)
	}
}

func TestNextUIDSkipsAUserWithProcesses(t *testing.T) {
	// The record of a sandbox can be gone while a process of its user still
	// runs. Giving that user to a new sandbox would hand the process the
	// new sandbox's files and signals, so it is skipped.
	asked := 0
	uid, err := nextUID(1000, 1010, nil, func(uid int) (bool, error) {
		asked++
		return uid < 1003, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if uid != 1003 {
		t.Fatalf("user %d was given out while a process of it runs; want 1003", uid)
	}
	if asked != 4 {
		t.Fatalf("the machine was asked about %d users, want 4", asked)
	}
}

func TestNextUIDRunsOut(t *testing.T) {
	_, err := nextUID(1000, 1001, []*Box{{UID: 1000}, {UID: 1001}}, func(int) (bool, error) { return false, nil })
	if err == nil {
		t.Fatal("a user was given out where every one of them is taken")
	}
	// A limit the caller reached, which the API answers as such and not as
	// a failure of the daemon.
	if !errors.Is(err, engine.ErrNoRoom) {
		t.Fatalf("running out of users is %v, want a lack of room", err)
	}
}

// theWindow is the window of a machine whose ephemeral ports start at
// 32768, the kernel's default.
var theWindow = portWindow{lo: 10000, hi: 32767}

func TestNextPortsGivesEachSandboxItsOwn(t *testing.T) {
	var boxes []*Box
	seen := map[int]bool{}
	for i := 0; i < 5; i++ {
		lo, hi, err := nextPorts(boxes, theWindow)
		if err != nil {
			t.Fatal(err)
		}
		if hi-lo+1 != portSpan {
			t.Fatalf("the range %d to %d holds %d ports, want %d", lo, hi, hi-lo+1, portSpan)
		}
		if lo < theWindow.lo || hi > theWindow.hi {
			t.Fatalf("the range %d to %d is outside the window %d to %d", lo, hi, theWindow.lo, theWindow.hi)
		}
		if seen[lo] {
			t.Fatalf("the range at %d was given out twice", lo)
		}
		seen[lo] = true
		boxes = append(boxes, &Box{PortLo: lo, PortHi: hi})
	}
}

func TestNextPortsGivesBackWhatASandboxGaveUp(t *testing.T) {
	boxes := []*Box{{PortLo: theWindow.lo, PortHi: theWindow.lo + portSpan - 1}}
	lo, _, err := nextPorts(boxes, theWindow)
	if err != nil {
		t.Fatal(err)
	}
	if lo != theWindow.lo+portSpan {
		t.Fatalf("the range at %d was given out while a sandbox holds it", lo)
	}
	// The sandbox is gone: its range is the next one to give out again.
	if lo, _, err = nextPorts(nil, theWindow); err != nil || lo != theWindow.lo {
		t.Fatalf("the range of a sandbox that is gone was not given out again: %d, %v", lo, err)
	}
}

// TestNextPortsGivesNoRangeThatMeetsOneOfAnEarlierWindow is a sandbox that
// a daemon of another window made and this one found again: its range does
// not start where a range of this window starts, and no range given out
// may share a port with it.
func TestNextPortsGivesNoRangeThatMeetsOneOfAnEarlierWindow(t *testing.T) {
	w := portWindow{lo: 19984, hi: 20047}
	old := &Box{PortLo: 20000, PortHi: 20031}
	if _, _, err := nextPorts([]*Box{old}, w); !errors.Is(err, engine.ErrNoRoom) {
		t.Fatalf("a range was given out of a window whose two ranges both meet a sandbox's: %v", err)
	}
	lo, hi, err := nextPorts([]*Box{old}, portWindow{lo: 19984, hi: 20079})
	if err != nil {
		t.Fatal(err)
	}
	if lo <= old.PortHi && hi >= old.PortLo {
		t.Fatalf("the range %d to %d shares ports with a sandbox's range %d to %d", lo, hi, old.PortLo, old.PortHi)
	}
}

func TestNextPortsRunsOut(t *testing.T) {
	var boxes []*Box
	for lo := theWindow.lo; lo+portSpan-1 <= theWindow.hi; lo += portSpan {
		boxes = append(boxes, &Box{PortLo: lo, PortHi: lo + portSpan - 1})
	}
	if len(boxes) != theWindow.ranges() || len(boxes) != 711 {
		t.Fatalf("the window %d to %d holds %d ranges and says %d, want 711", theWindow.lo, theWindow.hi, len(boxes), theWindow.ranges())
	}
	_, _, err := nextPorts(boxes, theWindow)
	if err == nil {
		t.Fatal("a range was given out where every one of them is held")
	}
	if !errors.Is(err, engine.ErrNoRoom) {
		t.Fatalf("running out of ranges of ports is %v, want a lack of room", err)
	}
	// The ceiling is said, so that an operator knows it.
	if !strings.Contains(err.Error(), "at most 711 sandboxes") {
		t.Fatalf("running out of ranges of ports does not say how many sandboxes fit: %v", err)
	}
}

// TestTheWindowOfPortsIsBelowTheEphemeralPorts is the arithmetic of the
// window: from 10000 to the lower of 32767 and one below the first port the
// kernel picks for itself, so that no port the kernel picks is ever in a
// sandbox's range, and a refusal where that leaves too little.
func TestTheWindowOfPortsIsBelowTheEphemeralPorts(t *testing.T) {
	for _, c := range []struct {
		file   string
		lo, hi int
		ranges int
	}{
		{"32768\t60999\n", 10000, 32767, 711},
		{"40000 65535", 10000, 32767, 711},
		{"20000\t60999", 10000, 19999, 312},
		{"10512 65000", 10000, 10511, 16},
	} {
		lo, err := ephemeralStart(c.file)
		if err != nil {
			t.Fatalf("%q: %v", c.file, err)
		}
		w, err := windowBelow(lo)
		if err != nil {
			t.Fatalf("%q: %v", c.file, err)
		}
		if w.lo != c.lo || w.hi != c.hi || w.ranges() != c.ranges {
			t.Errorf("%q gives the window %d to %d with %d ranges, want %d to %d with %d", c.file, w.lo, w.hi, w.ranges(), c.lo, c.hi, c.ranges)
		}
		if w.hi >= lo {
			t.Errorf("%q: the window ends at %d, inside the ephemeral ports from %d", c.file, w.hi, lo)
		}
	}
	for _, file := range []string{"1024 65535", "10511 65000", "10000 60999"} {
		lo, err := ephemeralStart(file)
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		_, err = windowBelow(lo)
		if err == nil || !strings.Contains(err.Error(), "ip_local_port_range") {
			t.Errorf("%q left too little room and was answered %v, want a refusal that names the setting", file, err)
		}
	}
	for _, file := range []string{"", "x 60999", "32768", "60999 32768"} {
		if _, err := ephemeralStart(file); err == nil {
			t.Errorf("%q was read as a range of ephemeral ports", file)
		}
	}
}
