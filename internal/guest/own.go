package guest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// The first word of the one line "guest own" answers with.
const (
	// OwnDone is followed by how many volumes were handed to the sandbox's
	// user.
	OwnDone = "OK"
	// OwnKept means nothing was to be done: the sandbox's commands run as
	// root, to whom a new volume belongs already.
	OwnKept = "KEPT"
	// OwnErr is followed by why a volume could not be looked at or handed
	// over.
	OwnErr = "ERR"
)

// A new volume is an empty directory that belongs to root. An image whose
// commands run as another user could not write to it, and nothing a sandbox
// can run would change that: its commands run as that user. runOwn, run as
// root in a sandbox before any command of its own, gives each volume named
// that is still empty and still root's to the user the sandbox's commands
// run as. A volume that holds anything, or that somebody was already given,
// is left as it is.
func runOwn(paths []string, out io.Writer) int {
	fmt.Fprintln(out, giveVolumes(procSys{}, paths))
	return 0
}

type owner struct{ uid, gid uint32 }

// volSys is what giveVolumes asks of the system it runs on.
type volSys interface {
	// user is who the sandbox's commands run as.
	user() (owner, error)
	// dir reports who a directory belongs to and whether it is empty. A
	// path that is anything but a directory, a link to one included, is an
	// error.
	dir(path string) (o owner, empty bool, err error)
	give(path string, to owner) error
}

func giveVolumes(sys volSys, paths []string) string {
	who, err := sys.user()
	if err != nil {
		return OwnErr + " " + oneLine(err.Error())
	}
	if who.uid == 0 {
		return OwnKept
	}
	given := 0
	var failed []string
	for _, p := range paths {
		has, empty, err := sys.dir(p)
		if err == nil && (has.uid != 0 || has.gid != 0 || !empty) {
			continue
		}
		if err == nil {
			err = sys.give(p, who)
		}
		if err != nil {
			failed = append(failed, p+": "+err.Error())
			continue
		}
		given++
	}
	if len(failed) > 0 {
		return OwnErr + " " + oneLine(strings.Join(failed, "; "))
	}
	return fmt.Sprintf("%s %d", OwnDone, given)
}

// procSys is the sandbox itself.
type procSys struct{}

// The sandbox's first process is the helper's "init", started as the user
// the image names: the user every command of the sandbox's runs as.
func (procSys) user() (owner, error) {
	st, err := os.Stat("/proc/1")
	if err != nil {
		return owner{}, err
	}
	return ownerOf(st)
}

func ownerOf(st os.FileInfo) (owner, error) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return owner{}, errors.New("this system does not say who a file belongs to")
	}
	return owner{uint32(sys.Uid), uint32(sys.Gid)}, nil
}

func (procSys) dir(path string) (owner, bool, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return owner{}, false, err
	}
	if !st.IsDir() {
		return owner{}, false, errors.New("not a directory")
	}
	o, err := ownerOf(st)
	if err != nil {
		return owner{}, false, err
	}
	d, err := os.Open(path)
	if err != nil {
		return owner{}, false, err
	}
	defer d.Close()
	names, err := d.Readdirnames(1)
	if err != nil && err != io.EOF {
		return owner{}, false, err
	}
	return o, len(names) == 0, nil
}

func (procSys) give(path string, to owner) error {
	return os.Lchown(path, int(to.uid), int(to.gid))
}
