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

func TestNextPortsGivesEachSandboxItsOwn(t *testing.T) {
	var boxes []*Box
	seen := map[int]bool{}
	for i := 0; i < 5; i++ {
		lo, hi, err := nextPorts(boxes)
		if err != nil {
			t.Fatal(err)
		}
		if hi-lo+1 != portSpan {
			t.Fatalf("the range %d to %d holds %d ports, want %d", lo, hi, hi-lo+1, portSpan)
		}
		if seen[lo] {
			t.Fatalf("the range at %d was given out twice", lo)
		}
		seen[lo] = true
		boxes = append(boxes, &Box{PortLo: lo, PortHi: hi})
	}
}

func TestNextPortsGivesBackWhatASandboxGaveUp(t *testing.T) {
	boxes := []*Box{{PortLo: firstPort}}
	lo, _, err := nextPorts(boxes)
	if err != nil {
		t.Fatal(err)
	}
	if lo != firstPort+portSpan {
		t.Fatalf("the range at %d was given out while a sandbox holds it", lo)
	}
	// The sandbox is gone: its range is the next one to give out again.
	if lo, _, err = nextPorts(nil); err != nil || lo != firstPort {
		t.Fatalf("the range of a sandbox that is gone was not given out again: %d, %v", lo, err)
	}
}

func TestNextPortsRunsOut(t *testing.T) {
	var boxes []*Box
	for lo := firstPort; lo+portSpan-1 <= lastPort; lo += portSpan {
		boxes = append(boxes, &Box{PortLo: lo})
	}
	_, _, err := nextPorts(boxes)
	if err == nil {
		t.Fatal("a range was given out where every one of them is held")
	}
	if !errors.Is(err, engine.ErrNoRoom) {
		t.Fatalf("running out of ranges of ports is %v, want a lack of room", err)
	}
	// The ceiling is said, so that an operator knows it.
	if !strings.Contains(err.Error(), "at most 1250 sandboxes") {
		t.Fatalf("running out of ranges of ports does not say how many sandboxes fit: %v", err)
	}
}
