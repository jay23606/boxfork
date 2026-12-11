#!/usr/bin/env python3
# Drives "boxfork shell" through a real pseudo-terminal, so that
# scripts/proof/shell.sh can check what a person at a terminal sees. It does
# no checks of its own: it prints lines of "<key>=<value>" on its standard
# output, and shell.sh checks them.
#
#   BOXFORK_URL=http://127.0.0.1:7070 BOXFORK_API_KEY=abx_... \
#     python3 -I shell_pty.py <check> <sandbox>
#
# The checks are size, notty, errfile, closedout, resize, winch, interrupt,
# restore, exitcode and killed. The client runs in a session of its own with the pseudo-terminal
# as its controlling terminal, as it does for a person, so a change of the
# size gives it SIGWINCH from the kernel.
#
# Needs the boxfork command, in $BOXFORK or on the path. Exits 1 if a check
# could not be carried out, and says why on its standard error.

import fcntl
import os
import pty
import re
import select
import shutil
import struct
import subprocess
import sys
import tempfile
import termios
import time

BOXFORK = os.environ.get("BOXFORK", "boxfork")
# Each wait is bounded: a check that hangs is a failure, not a run that
# never ends.
WAIT = float(os.environ.get("PTY_WAIT", "60"))
# A prompt of sh or bash at the end of what the terminal showed.
PROMPT = r"[$#] [^\n]*$"


def set_size(fd, cols, rows):
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


def own_terminal():
    """Make this process a session of its own, on the terminal it was given.

    It runs in the child, between the fork and the program, so that the
    pseudo-terminal is the client's controlling terminal. The kernel then
    gives it SIGWINCH when the terminal changes size.
    """
    os.setsid()
    fcntl.ioctl(0, termios.TIOCSCTTY, 0)


class Session:
    """One "boxfork shell" on a pseudo-terminal of its own."""

    def __init__(self, args, cols, rows, keep_slave=False):
        self.master, self.slave = pty.openpty()
        set_size(self.slave, cols, rows)
        self.proc = subprocess.Popen(
            [BOXFORK, "shell"] + args,
            stdin=self.slave, stdout=self.slave, stderr=self.slave,
            close_fds=True, preexec_fn=own_terminal,
        )
        if not keep_slave:
            # With the slave closed here, a read of the master ends when the
            # client does.
            os.close(self.slave)
            self.slave = -1
        self.seen = ""

    def add(self, chunk):
        """Keep what the terminal showed, with every line ending as "\\n".

        A terminal ends a line with a carriage return and a line feed, and
        it uses a carriage return of its own to go back to the start of a
        line. Both become a line feed here, so that a check can look for a
        line the sandbox printed.
        """
        text = chunk.decode("utf-8", "replace")
        self.seen += text.replace("\r\n", "\n").replace("\r", "\n")

    def send(self, text):
        os.write(self.master, text.encode())

    def line(self, text):
        self.send(text + "\n")

    def read_until(self, pattern, wait=None):
        """Read until the pattern is in what the terminal showed."""
        rx = re.compile(pattern)
        end = time.monotonic() + (WAIT if wait is None else wait)
        while not rx.search(self.seen):
            left = end - time.monotonic()
            if left <= 0:
                raise TimeoutError("waited for %r; the terminal showed %r" % (pattern, self.seen[-800:]))
            ready, _, _ = select.select([self.master], [], [], min(left, 0.5))
            if not ready:
                continue
            try:
                chunk = os.read(self.master, 65536)
            except OSError:
                chunk = b""
            if not chunk:
                raise TimeoutError("the terminal ended before %r; it showed %r" % (pattern, self.seen[-800:]))
            self.add(chunk)
        return self.seen

    def drain(self, seconds):
        """Read whatever arrives for a moment."""
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            ready, _, _ = select.select([self.master], [], [], 0.1)
            if not ready:
                continue
            try:
                chunk = os.read(self.master, 65536)
            except OSError:
                return
            if not chunk:
                return
            self.add(chunk)

    def wait(self, wait=None):
        """Wait for the client to end and return its exit status."""
        end = time.monotonic() + (WAIT if wait is None else wait)
        while self.proc.poll() is None:
            if time.monotonic() > end:
                self.proc.kill()
                self.proc.wait()
                raise TimeoutError("boxfork shell did not end; it showed %r" % self.seen[-800:])
            self.drain(0.2)
        self.drain(0.5)
        return self.proc.returncode

    def close(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()
        for fd in (self.master, self.slave):
            if fd < 0:
                continue
            try:
                os.close(fd)
            except OSError as err:
                # The purpose here is that the descriptor is closed, and a
                # descriptor that is closed already meets it.
                sys.stderr.write("closing a terminal: %s\n" % err)


def marked(key, value):
    """A command of the shell that prints the line "<key>:<value>".

    printf joins the key and the colon in the sandbox, so the echo of the
    command, which the terminal shows first, never holds the line.
    """
    return 'printf "%%s:%%s\\n" %s "%s"' % (key, value)


def read_marked(session, key):
    """Wait for the whole line "<key>:<value>" and return the last value.

    The line is looked for wherever it starts. A shell draws its prompt and
    the line it was given again when the size of its terminal changes, also
    in the moment it takes that line, and what the command prints then
    follows the line drawn again, with no line break between them.
    """
    rx = re.escape(key) + r":([^\n]*)\n"
    session.read_until(rx)
    return re.findall(rx, session.seen)[-1].rstrip(" \t")


def ask(session, key, command):
    """Have the shell print one marked line, and return its value.

    What the terminal showed before is forgotten first, so that the answer
    is this one and not an answer of the same shape from an earlier ask.
    """
    session.seen = ""
    session.line(marked(key, "$(%s)" % command))
    return read_marked(session, key)


def ask_until(session, key, command, want, tries=40, pause=0.5):
    """Ask again, a bounded number of times, until the answer is want."""
    got = ""
    for _ in range(tries):
        got = ask(session, key, command)
        if got == want:
            return got
        time.sleep(pause)
    return got


def out(key, value):
    print("%s=%s" % (key, value))


def check_size(sandbox):
    """The size the client asked for is the size inside, on a real terminal."""
    # This program's terminal is 80 by 24; the flags ask for another size,
    # and that is the size the sandbox must have.
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        out("tty", ask(session, "T", "tty"))
        out("size", ask(session, "S", "stty size"))
        out("kernel", ask(session, "K", "uname -r"))
        out("term", ask(session, "E", "echo $TERM"))
        out("isatty", ask(session, "A", "test -t 0 && echo yes || echo no"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_resize(sandbox):
    """A change of the client's terminal reaches the sandbox."""
    # No size in the flags: the client reads it from its own terminal.
    session = Session([sandbox], 90, 30)
    try:
        session.read_until(PROMPT)
        out("before", ask(session, "S", "stty size"))
        set_size(session.master, 120, 45)
        # The kernel gives the client SIGWINCH; the sandbox has the new size
        # a moment later.
        out("after", ask_until(session, "S", "stty size", "45 120"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_winch(sandbox):
    """The program in the sandbox gets SIGWINCH itself."""
    session = Session([sandbox], 90, 30)
    try:
        session.read_until(PROMPT)
        # A shell that waits in a builtin runs its trap when the signal
        # arrives.
        session.line("trap '%s' WINCH; %s; while :; do read -t 1 x; done" % (marked("W", "$(stty size)"), marked("R", "ready")))
        read_marked(session, "R")
        set_size(session.master, 111, 41)
        out("winch", read_marked(session, "W"))
    finally:
        session.close()


def check_interrupt(sandbox):
    """Ctrl-C ends the program in the sandbox, not the client."""
    session = Session([sandbox], 100, 40)
    try:
        session.read_until(PROMPT)
        session.seen = ""
        # The program prints the mark itself. The shell gives the terminal to
        # the program before it starts it, so from the mark on, Ctrl-C goes
        # to the program. A mark that the shell prints before it starts the
        # program leaves a moment in which the key goes to the shell. Bash
        # then draws its prompt again without waiting for the program, the
        # program takes the terminal from it, and bash ends at its next read
        # of the terminal: the session ends with "exit".
        session.line("sh -c '%s; exec sleep 600'" % marked("B", "begin"))
        read_marked(session, "B")
        # A new prompt within seconds means the shell is back, so the sleep
        # of ten minutes is gone. Nothing is typed before that prompt: a
        # shell that handles the interrupt drops what was typed.
        session.seen = ""
        start = time.monotonic()
        session.send("\x03")
        session.read_until(PROMPT)
        out("back_in_seconds", "%.1f" % (time.monotonic() - start))
        out("client_running", "yes" if session.proc.poll() is None else "no")
        # The session still carries what is typed.
        out("alive", ask(session, "A", "echo alive"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_restore(sandbox):
    """The client puts the settings of its terminal back when it ends."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24, keep_slave=True)
    try:
        before = termios.tcgetattr(session.slave)
        session.read_until(PROMPT)
        during = termios.tcgetattr(session.slave)
        # The check means something only if raw mode was really entered: the
        # echo of the client's own terminal is off while the session is open.
        out("raw_during", "yes" if not during[3] & termios.ECHO else "no")
        session.line("exit 0")
        out("status", session.wait())
        after = termios.tcgetattr(session.slave)
        out("restored", "yes" if after == before else "no")
    finally:
        session.close()


def check_exitcode(sandbox):
    """The status of the client is the status of the program."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        session.line("exit 42")
        out("status", session.wait())
    finally:
        session.close()


def check_killed(sandbox):
    """A sandbox that is killed under an open session ends it."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        subprocess.run([BOXFORK, "kill", sandbox], check=True, stdout=subprocess.DEVNULL)
        out("status", session.wait(wait=60))
        # Either end is a clean one. The engine may still keep the exec of
        # the container it removed, and then it reports that the program was
        # killed; where it does not, the client says the session was cut
        # short. Both tell the person the session is over.
        if "ended before the program did" in session.seen:
            out("end", "cut-short")
        else:
            out("end", "killed")
    finally:
        session.close()


def check_notty(sandbox):
    """--no-tty at a keyboard leaves the terminal of the person alone.

    The program in the sandbox has no terminal, so the line discipline of
    the person must stay: it echoes what is typed, and Ctrl-D ends the
    input. "ssh -T" leaves the terminal alone for the same reason.
    """
    session = Session(["--no-tty", sandbox], 80, 24, keep_slave=True)
    try:
        before = termios.tcgetattr(session.slave)
        # A command of the shell that prints nothing. What the terminal
        # shows of it is thus the echo of the line discipline.
        session.send(": marker9\n")
        session.read_until("marker9", wait=20)
        during = termios.tcgetattr(session.slave)
        out("echo_during", "yes" if during[3] & termios.ECHO else "no")
        out("cooked_during", "yes" if during == before else "no")
        # Ctrl-D at the start of a line is the end of the input, which the
        # shell in the sandbox reads as the end of its own.
        session.send("\x04")
        out("status", session.wait(wait=30))
        out("restored", "yes" if termios.tcgetattr(session.slave) == before else "no")
    finally:
        session.close()


def check_err_file(sandbox):
    """The documented example at a keyboard: the error output in a file.

    "boxfork shell --no-tty <sandbox> -- make 2> errors.txt", typed as the
    guide and the CLI reference print it. The input of the client is a
    terminal and its error output is a file, so --no-tty is what keeps the
    two outputs of the program apart. The program here stands for make: it
    writes one line to each of its two outputs. Without the flag the session
    has a terminal, that terminal joins the two outputs, and the file stays
    empty.
    """
    work = tempfile.mkdtemp()
    out_path = os.path.join(work, "out.txt")
    err_path = os.path.join(work, "errors.txt")
    master, slave = pty.openpty()
    set_size(slave, 80, 24)
    before = termios.tcgetattr(slave)
    program = 'printf "O:%s\\n" out; printf "E:%s\\n" err >&2; exit 2'
    with open(out_path, "wb") as out_file, open(err_path, "wb") as err_file:
        proc = subprocess.Popen(
            [BOXFORK, "shell", "--no-tty", sandbox, "--", "/bin/sh", "-c", program],
            stdin=slave, stdout=out_file, stderr=err_file,
            close_fds=True, preexec_fn=own_terminal,
        )
    try:
        end = time.monotonic() + WAIT
        while proc.poll() is None:
            if time.monotonic() > end:
                raise TimeoutError("boxfork shell did not end")
            time.sleep(0.1)
        out("status", proc.returncode)
        out("raw_at_the_end", "no" if termios.tcgetattr(slave) == before else "yes")
        with open(err_path) as f:
            out("err", f.read().replace("\r", "").replace("\n", " ").strip())
        with open(out_path) as f:
            out("out", f.read().replace("\r", "").replace("\n", " ").strip())
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        for fd in (master, slave):
            os.close(fd)
        shutil.rmtree(work, ignore_errors=True)


def check_closed_output(sandbox):
    """The client ends when the reader of its output goes away.

    "boxfork shell sbx | head -1" on a program that draws all the time. The
    client must put the settings of the terminal back and end: it must not
    wait for a write of its own that can never finish.
    """
    master, slave = pty.openpty()
    read_fd, write_fd = os.pipe()
    set_size(slave, 80, 24)
    before = termios.tcgetattr(slave)
    # The error output stays on the terminal, as it does for a person who
    # writes "boxfork shell sbx | head -1": only the output is the pipe.
    proc = subprocess.Popen(
        [BOXFORK, "shell", sandbox],
        stdin=slave, stdout=write_fd, stderr=slave,
        close_fds=True, preexec_fn=own_terminal,
    )
    os.close(write_fd)
    try:
        seen = ""
        end = time.monotonic() + WAIT
        while not re.search(PROMPT, seen):
            if time.monotonic() > end:
                raise TimeoutError("no prompt on the output; it showed %r" % seen[-800:])
            seen += os.read(read_fd, 65536).decode("utf-8", "replace").replace("\r\n", "\n")
        # The program writes all the time from here.
        os.write(master, b"yes\n")
        os.read(read_fd, 65536)
        # And the reader of the output goes away, as "head -1" does.
        os.close(read_fd)
        read_fd = -1
        ended = time.monotonic() + 15
        while proc.poll() is None:
            if time.monotonic() > ended:
                raise TimeoutError("boxfork shell still runs 15s after its output was closed")
            time.sleep(0.1)
        out("status", proc.returncode)
        out("restored", "yes" if termios.tcgetattr(slave) == before else "no")
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        for fd in (master, slave, read_fd):
            if fd >= 0:
                os.close(fd)


CHECKS = {
    "size": check_size,
    "notty": check_notty,
    "errfile": check_err_file,
    "closedout": check_closed_output,
    "resize": check_resize,
    "winch": check_winch,
    "interrupt": check_interrupt,
    "restore": check_restore,
    "exitcode": check_exitcode,
    "killed": check_killed,
}


def main(argv):
    if len(argv) != 2 or argv[0] not in CHECKS:
        sys.stderr.write("usage: shell_pty.py <%s> <sandbox>\n" % "|".join(sorted(CHECKS)))
        return 2
    try:
        CHECKS[argv[0]](argv[1])
    except Exception as err:  # the check could not be made; shell.sh says FAIL
        sys.stderr.write("shell_pty.py %s: %s\n" % (argv[0], err))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
