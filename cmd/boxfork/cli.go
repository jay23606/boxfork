package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"boxfork/internal/client"
	"boxfork/internal/mcp"
	"boxfork/internal/sandbox"
)

// exitError ends the program with a status of its own and no message: the
// status of a command run in a sandbox is passed on as it is.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// command is one client subcommand.
type command struct {
	usage string
	about string
	// most is how many plain arguments the command takes at most; -1 is any
	// number.
	most int
	// commandAfter, if not zero, is how many plain arguments come before a
	// command line of its own: flags after that point belong to that command.
	commandAfter int
	// flags declares the command's own flags.
	flags func(fl *flag.FlagSet)
	run   func(ctx context.Context, c *client.Client, args []string, asJSON bool) error
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func table(header string, rows func(w io.Writer)) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, header)
	rows(w)
	w.Flush()
}

func expires(sb sandbox.Sandbox) string {
	switch {
	case sb.State == sandbox.StatePaused:
		return "paused"
	case sb.ExpiresAt == nil:
		return "never"
	}
	left := time.Until(*sb.ExpiresAt).Round(time.Second)
	if left <= 0 {
		return "now"
	}
	return "in " + left.String()
}

func gpuNames(sb sandbox.Sandbox) string {
	if len(sb.GPUs) == 0 {
		return "-"
	}
	return fmt.Sprintf("%d x %s", len(sb.GPUs), sb.GPUs[0].Name)
}

// printSandboxes lists sandboxes. WORKDIR is where a command starts when it
// names no directory; in the process isolation mode it is the sandbox's
// folder, the one place a file can be written besides its volumes.
func printSandboxes(list []sandbox.Sandbox) {
	table("ID\tIMAGE\tSTATE\tGPUS\tEXPIRES\tWORKDIR", func(w io.Writer) {
		for _, sb := range list {
			workDir := sb.WorkDir
			if workDir == "" {
				workDir = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", sb.ID, sb.Image, sb.State, gpuNames(sb), expires(sb), workDir)
		}
	})
}

func need(args []string, n int, what string) error {
	if len(args) < n {
		return errors.New("missing " + what)
	}
	return nil
}

// envFlag collects the repeated NAME=value flags: --env of the commands
// that take one, and --placement. A message about such a flag names it by
// its position and holds no part of its argument: a shell puts the whole
// value where the name belongs when the name is forgotten, and a token of
// GitHub, of Hugging Face, of npm or of Stripe has the form of a name.
//
// A refused flag writes its own message and gives the flag package no error,
// because that package puts the whole argument in the message it writes.
// runCommand reads refused and stops the command with the status of a wrong
// line.
type envFlag struct {
	// name is the flag as a person writes it, for the message.
	name string
	vars map[string]string
	n    int

	refused bool
}

func newEnvFlag(name string) *envFlag { return &envFlag{name: name, vars: map[string]string{}} }

const placementUsage = "through a control service, a label the cluster must have, such as region=eu-west-1; may be repeated; a daemon ignores it"

// mountFlag collects volumes to mount, each written name:/path[:ro].
type mountFlag []sandbox.Mount

func (m *mountFlag) String() string { return "" }
func (m *mountFlag) Set(v string) error {
	mt, err := sandbox.ParseMount(v)
	if err != nil {
		return err
	}
	*m = append(*m, mt)
	return nil
}

func (e *envFlag) String() string { return "" }
func (e *envFlag) Set(v string) error {
	e.n++
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		fmt.Fprintf(os.Stderr, "boxfork: the %s %s is not NAME=value; nothing of the argument is printed here, because such an argument can hold a secret\n", ordinal(e.n), e.name)
		e.refused = true
		return nil
	}
	e.vars[k] = val
	return nil
}

// Flag values, set while a command's flags are parsed.
var opt struct {
	image, snapshot, cwd string
	gpu, memoryMB, count int
	forkGPU              int
	size                 int
	cpus                 float64
	timeout              time.Duration
	noNetwork, stdin     bool
	tty, noTTY           bool
	cols, rows           int
	env                  *envFlag
	placement            *envFlag
	idle                 time.Duration
	suspendAfter         time.Duration
	maxSandboxes         int
	keep                 bool
	volumes              mountFlag
	// The flags of boxfork run. pass holds its --env, which is not the
	// --env of the other commands: see secrets in run.go.
	setup, dir, out   string
	fresh, noCopy, rm bool
	withGit           bool
	pass              *secrets
}

// refusedFlag reports whether a flag of this command refused its argument
// and wrote the message itself.
func refusedFlag() bool {
	return (opt.env != nil && opt.env.refused) ||
		(opt.placement != nil && opt.placement.refused) ||
		(opt.pass != nil && opt.pass.refused)
}

func secondsPtr(fl *flag.FlagSet, name string, d time.Duration) *float64 {
	set := false
	fl.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	if !set {
		return nil
	}
	s := d.Seconds()
	return &s
}

var commands = map[string]*command{}

// parsed is the flag set of the command that runs, for a command that must
// know whether a flag was given at all and not only its value. keep sets it
// while the flags are declared.
var parsed *flag.FlagSet

// order is the order commands are listed in.
var order = []string{"run", "create", "ls", "exec", "shell", "port-forward", "cp", "kill", "pause", "resume", "timeout", "snapshot", "snapshots", "rmsnapshot", "fork", "reset", "mkvolume", "volumes", "rmvolume", "pool", "pools", "rmpool", "gpus", "info"}

func init() {
	keep := func(fl *flag.FlagSet) { parsed = fl }

	commands["run"] = &command{
		usage: "run [flags] <recipe> [-- arguments...]", most: -1, commandAfter: 1,
		about: "put a coding agent (claude, codex) or any program in a fresh sandbox with a copy of this directory",
		flags: func(fl *flag.FlagSet) {
			keep(fl)
			opt.pass = &secrets{env: map[string]string{}}
			fl.StringVar(&opt.image, "image", "", "image to start from, in the place of a recipe; needs the program after --")
			fl.StringVar(&opt.setup, "setup", "", "one line of shell that installs the program in that image")
			fl.BoolVar(&opt.fresh, "fresh", false, "do the setup again and keep the result as one more snapshot; the snapshot that is there stays, the next run uses the newest, and boxfork rmsnapshot removes the others")
			fl.StringVar(&opt.dir, "dir", "", "directory to copy to /work (default: this directory)")
			fl.BoolVar(&opt.noCopy, "no-copy", false, "copy no directory into the sandbox")
			fl.Var(opt.pass, "env", "NAME passes that variable of this environment to the program, NAME=value passes that value; may be repeated. Nothing else of this environment reaches the sandbox")
			fl.StringVar(&opt.out, "out", "", "copy /work into this directory when the program ends; it must be empty or missing")
			fl.BoolVar(&opt.withGit, "with-git", false, "copy each git repository out of the sandbox as well; git then runs the programs that a config and a hook of the sandbox name")
			fl.BoolVar(&opt.rm, "rm", false, "remove the sandbox when the program ends (default: keep it)")
			fl.DurationVar(&opt.timeout, "timeout", 0, "lifetime of the sandbox, such as 2h; 0 never expires (default: 4h, or the most this daemon permits)")
			fl.IntVar(&opt.gpu, "gpu", 0, "whole GPUs to attach")
			fl.Float64Var(&opt.cpus, "cpus", 0, "CPU cores")
			fl.IntVar(&opt.memoryMB, "memory-mb", 0, "memory in MiB")
			fl.BoolVar(&opt.noNetwork, "no-network", false, "start without network access; an agent that calls a model then cannot reach it")
			fl.BoolVar(&opt.tty, "tty", false, "give the program a terminal (default: when this program's input is one)")
			fl.BoolVar(&opt.noTTY, "no-tty", false, "give the program no terminal; the end of this program's input ends its input")
			opt.cols, opt.rows = 0, 0
		},
		run: runRun,
	}
	commands["create"] = &command{
		usage: "create [flags]", about: "start a sandbox and print its id",
		flags: func(fl *flag.FlagSet) {
			keep(fl)
			opt.env = newEnvFlag("--env")
			fl.StringVar(&opt.image, "image", "", "image to start from (default: the daemon's)")
			fl.StringVar(&opt.snapshot, "snapshot", "", "snapshot to start from instead of an image")
			fl.IntVar(&opt.gpu, "gpu", 0, "whole GPUs to attach")
			fl.Float64Var(&opt.cpus, "cpus", 0, "CPU cores")
			fl.IntVar(&opt.memoryMB, "memory-mb", 0, "memory in MiB")
			fl.DurationVar(&opt.timeout, "timeout", 0, "lifetime, such as 30m; 0 never expires (default: the daemon's)")
			fl.BoolVar(&opt.noNetwork, "no-network", false, "start without network access")
			fl.DurationVar(&opt.suspendAfter, "suspend-after", 0, "suspend it after sitting idle this long, such as 10m: its files are kept, its GPUs freed, and its next use brings it back; 0 never (default: the daemon's)")
			fl.Var(opt.env, "env", "environment variable NAME=value; may be repeated")
			opt.volumes = nil
			fl.Var(&opt.volumes, "volume", "volume to mount, as name:/path, or name:/path:ro for read-only; may be repeated")
			opt.placement = newEnvFlag("--placement")
			fl.Var(opt.placement, "placement", placementUsage)
		},
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			o := client.CreateOptions{Volumes: opt.volumes, Image: opt.image, Snapshot: opt.snapshot, GPU: opt.gpu, CPUs: opt.cpus, MemoryMB: opt.memoryMB, Env: opt.env.vars, TimeoutSeconds: secondsPtr(parsed, "timeout", opt.timeout), SuspendAfterSeconds: secondsPtr(parsed, "suspend-after", opt.suspendAfter), Placement: opt.placement.vars}
			if opt.noNetwork {
				off := false
				o.Network = &off
			}
			sb, err := c.Create(ctx, o)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sb)
			}
			fmt.Println(sb.ID)
			return nil
		},
	}
	commands["ls"] = &command{
		usage: "ls", about: "list sandboxes",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			list, err := c.List(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			printSandboxes(list)
			return nil
		},
	}
	commands["exec"] = &command{
		usage: "exec [flags] <sandbox> <command> [args...]", most: -1, commandAfter: 1,
		about: "run a command, with its output and exit status; one argument is run by the shell",
		flags: func(fl *flag.FlagSet) {
			opt.env = newEnvFlag("--env")
			fl.StringVar(&opt.cwd, "cwd", "", "directory to run in")
			fl.DurationVar(&opt.timeout, "timeout", 0, "kill the command after this long")
			fl.BoolVar(&opt.stdin, "stdin", false, "send this program's standard input to the command")
			fl.Var(opt.env, "env", "environment variable NAME=value; may be repeated")
		},
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if err := need(args, 2, "the sandbox id and a command"); err != nil {
				return err
			}
			o := client.ExecOptions{Cwd: opt.cwd, Env: opt.env.vars, TimeoutSeconds: opt.timeout.Seconds()}
			if rest := args[1:]; len(rest) == 1 {
				o.Cmd = rest[0]
			} else {
				o.Argv = rest
			}
			if opt.stdin {
				in, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				// As bytes: input need not be text.
				if o.StdinBytes = in; len(in) == 0 {
					o.Stdin = new(string) // no input is still input: the command's stdin is closed
				}
			}
			exit, err := c.ExecStream(ctx, args[0], o, func(ev client.Event) {
				switch ev.Type {
				case "stdout":
					os.Stdout.Write(ev.Data)
				case "stderr":
					os.Stderr.Write(ev.Data)
				}
			})
			if err != nil {
				return err
			}
			switch {
			case exit.Error != "":
				// The text of the daemon holds a path, and that path came
				// from the sandbox.
				return errors.New("the command could not be started: " + shown(exit.Error))
			case exit.TimedOut:
				fmt.Fprintln(os.Stderr, "boxfork: the command was killed when its timeout ran out")
				return exitError(124)
			case exit.Signal != "":
				fmt.Fprintln(os.Stderr, "boxfork: the command was ended by signal", shown(exit.Signal))
				return exitError(1)
			case exit.ExitCode != nil && *exit.ExitCode != 0:
				return exitError(*exit.ExitCode)
			}
			return nil
		},
	}
	commands["shell"] = &command{
		usage: "shell [flags] <sandbox> [-- command...]", most: -1, commandAfter: 1,
		about: "open a terminal in a sandbox; without a command it starts the sandbox's own shell",
		flags: func(fl *flag.FlagSet) {
			opt.env = newEnvFlag("--env")
			fl.BoolVar(&opt.tty, "tty", false, "give the program a terminal (default: when this program's input is one)")
			fl.BoolVar(&opt.noTTY, "no-tty", false, "give the program no terminal; the end of this program's input ends its input")
			fl.IntVar(&opt.cols, "cols", 0, "columns of the terminal (default: this terminal's)")
			fl.IntVar(&opt.rows, "rows", 0, "rows of the terminal (default: this terminal's)")
			fl.StringVar(&opt.cwd, "cwd", "", "directory to start in")
			fl.Var(opt.env, "env", "environment variable NAME=value; may be repeated")
		},
		run: runShell,
	}
	commands["port-forward"] = &command{
		usage: "port-forward <sandbox> <ports>", most: 2,
		about: "reach a port in a sandbox from this machine; <ports> is [LOCAL_ADDR:]LOCAL_PORT:SANDBOX_PORT, or SANDBOX_PORT for a free local port",
		run:   runPortForward,
	}
	commands["cp"] = &command{
		usage: "cp [flags] <from> <to>", most: 2,
		about: "copy a file or a directory out of or into a sandbox; that side is written <sandbox>:<absolute path>",
		flags: func(fl *flag.FlagSet) {
			keep(fl)
			fl.BoolVar(&opt.withGit, "with-git", false, "copy each git repository out of the sandbox as well; git then runs the programs that a config and a hook of the sandbox name")
		},
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if len(args) != 2 {
				return errors.New("cp takes a source and a destination")
			}
			lim := copyBounds()
			lim.git = opt.withGit
			return copyFile(ctx, c, args[0], args[1], lim)
		},
	}
	commands["kill"] = &command{
		usage: "kill <sandbox>...", most: -1, about: "remove sandboxes and everything in them",
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if err := need(args, 1, "a sandbox id"); err != nil {
				return err
			}
			var failed error
			for _, id := range args {
				if err := c.Kill(ctx, id); err != nil {
					failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
					continue
				}
				fmt.Println(id)
			}
			return failed
		},
	}
	pauseOrResume := func(resume bool) func(context.Context, *client.Client, []string, bool) error {
		return func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 1, "a sandbox id"); err != nil {
				return err
			}
			do := c.Pause
			if resume {
				do = c.Resume
			}
			sb, err := do(ctx, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sb)
			}
			fmt.Println(sb.ID, sb.State)
			return nil
		}
	}
	commands["pause"] = &command{most: 1, usage: "pause <sandbox>", about: "freeze a sandbox; its timeout stops with it", run: pauseOrResume(false)}
	commands["resume"] = &command{most: 1, usage: "resume <sandbox>", about: "let a paused sandbox run again", run: pauseOrResume(true)}
	commands["timeout"] = &command{
		usage: "timeout <sandbox> <duration>", most: 2, about: "set how long a sandbox lives from now; 0 means no timeout",
		run: func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 2, "a sandbox id and a duration"); err != nil {
				return err
			}
			d, err := time.ParseDuration(args[1])
			if err != nil {
				return fmt.Errorf("duration %q: %w", args[1], err)
			}
			if d < 0 {
				return fmt.Errorf("duration %q must not be negative", args[1])
			}
			sb, err := c.SetTimeout(ctx, args[0], d)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sb)
			}
			fmt.Println(sb.ID, expires(sb))
			return nil
		},
	}
	commands["snapshot"] = &command{
		usage: "snapshot <sandbox>", most: 1, about: "save a sandbox's files and print the snapshot's id",
		run: func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 1, "a sandbox id"); err != nil {
				return err
			}
			snap, err := c.Snapshot(ctx, args[0], nil)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(snap)
			}
			fmt.Println(snap.ID)
			return nil
		},
	}
	commands["snapshots"] = &command{
		usage: "snapshots", about: "list snapshots",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			list, err := c.ListSnapshots(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			table("ID\tFROM\tIMAGE\tCREATED", func(w io.Writer) {
				for _, s := range list {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.ID, s.SandboxID, s.Image, s.CreatedAt.Local().Format("2006-01-02 15:04"))
				}
			})
			return nil
		},
	}
	commands["rmsnapshot"] = &command{
		usage: "rmsnapshot <snapshot>...", most: -1, about: "delete snapshots",
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if err := need(args, 1, "a snapshot id"); err != nil {
				return err
			}
			var failed error
			for _, id := range args {
				if err := c.DeleteSnapshot(ctx, id); err != nil {
					failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
					continue
				}
				fmt.Println(id)
			}
			return failed
		},
	}
	commands["fork"] = &command{
		usage: "fork [flags] <sandbox>", most: 1, about: "make copies of a sandbox, with its files, and print their ids",
		flags: func(fl *flag.FlagSet) {
			keep(fl)
			fl.IntVar(&opt.count, "n", 1, "how many copies")
			fl.IntVar(&opt.count, "count", 1, "the same as -n")
			fl.IntVar(&opt.forkGPU, "gpu", 0, "GPUs for each copy (default: as many as the original; 0 for none)")
			fl.DurationVar(&opt.timeout, "timeout", 0, "lifetime of each copy (default: the daemon's)")
		},
		run: func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 1, "a sandbox id"); err != nil {
				return err
			}
			o := client.ForkOptions{Count: opt.count, TimeoutSeconds: secondsPtr(parsed, "timeout", opt.timeout)}
			parsed.Visit(func(f *flag.Flag) {
				if f.Name == "gpu" {
					o.GPU = &opt.forkGPU
				}
			})
			f, err := c.Fork(ctx, args[0], o)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(f)
			}
			for _, sb := range f.Sandboxes {
				fmt.Println(sb.ID)
			}
			return nil
		},
	}
	commands["reset"] = &command{
		usage: "reset [flags] <sandbox> <snapshot>", most: 2, about: "give a sandbox the files of a snapshot under the same id; its processes stop",
		flags: func(fl *flag.FlagSet) {
			opt.env = newEnvFlag("--env")
			fl.Var(opt.env, "env", "environment variable NAME=value for the new container; may be repeated (default: the snapshot's)")
		},
		run: func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 2, "the sandbox id and the snapshot id"); err != nil {
				return err
			}
			sb, err := c.Reset(ctx, args[0], client.ResetOptions{Snapshot: args[1], Env: opt.env.vars})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(sb)
			}
			fmt.Println(sb.ID)
			return nil
		},
	}
	commands["mkvolume"] = &command{
		usage: "mkvolume <name>", most: 1, about: "make a volume: storage that outlives the sandboxes that mount it",
		run: func(ctx context.Context, c *client.Client, args []string, asJSON bool) error {
			if err := need(args, 1, "a name for the volume"); err != nil {
				return err
			}
			v, err := c.CreateVolume(ctx, args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(v)
			}
			fmt.Println(v.Name)
			return nil
		},
	}
	commands["volumes"] = &command{
		usage: "volumes", about: "list volumes and the sandboxes that mount them",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			list, err := c.ListVolumes(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			table("NAME\tCREATED\tMOUNTED BY", func(w io.Writer) {
				for _, v := range list {
					by := strings.Join(v.Sandboxes, ", ")
					if v.DefaultPath != "" {
						by = strings.TrimPrefix(by+"; every new sandbox, at "+v.DefaultPath, "; ")
					}
					if by == "" {
						by = "-"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\n", v.Name, v.CreatedAt.Local().Format("2006-01-02 15:04"), by)
				}
			})
			return nil
		},
	}
	commands["rmvolume"] = &command{
		usage: "rmvolume <volume>...", most: -1, about: "delete volumes and everything in them",
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if err := need(args, 1, "a volume name"); err != nil {
				return err
			}
			var failed error
			for _, name := range args {
				if err := c.DeleteVolume(ctx, name); err != nil {
					failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
					continue
				}
				fmt.Println(name)
			}
			return failed
		},
	}
	commands["pool"] = &command{
		usage: "pool [flags]", about: "keep sandboxes started and waiting, so that creating one like them takes no time; print the pool's id",
		flags: func(fl *flag.FlagSet) {
			fl.StringVar(&opt.image, "image", "", "image the sandboxes start from (default: the daemon's)")
			fl.StringVar(&opt.snapshot, "snapshot", "", "snapshot they start from instead of an image")
			fl.IntVar(&opt.size, "size", 0, "how many to keep ready; asking again for the same pool changes it")
			fl.Float64Var(&opt.cpus, "cpus", 0, "CPU cores of each")
			fl.IntVar(&opt.memoryMB, "memory-mb", 0, "memory of each in MiB")
			fl.BoolVar(&opt.noNetwork, "no-network", false, "keep them without network access")
			opt.placement = newEnvFlag("--placement")
			fl.Var(opt.placement, "placement", placementUsage)
		},
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			o := client.PoolOptions{Image: opt.image, Snapshot: opt.snapshot, Size: opt.size, CPUs: opt.cpus, MemoryMB: opt.memoryMB, Placement: opt.placement.vars}
			if opt.noNetwork {
				off := false
				o.Network = &off
			}
			p, err := c.SetPool(ctx, o)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(p)
			}
			fmt.Println(p.ID)
			return nil
		},
	}
	commands["pools"] = &command{
		usage: "pools", about: "list the pools of sandboxes kept ready",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			list, err := c.ListPools(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			table("ID\tFROM\tCPUS\tMEMORY\tNETWORK\tREADY\tPROBLEM", func(w io.Writer) {
				for _, p := range list {
					from, network, problem := p.Image, "yes", "-"
					if p.Snapshot != "" {
						from = p.Snapshot
					}
					if !p.Network {
						network = "no"
					}
					if p.LastError != "" {
						problem = p.LastError
					}
					fmt.Fprintf(w, "%s\t%s\t%g\t%d MiB\t%s\t%d/%d\t%s\n", p.ID, from, p.CPUs, p.MemoryMB, network, p.Ready, p.Size, problem)
				}
			})
			return nil
		},
	}
	commands["rmpool"] = &command{
		usage: "rmpool <pool>...", most: -1, about: "delete pools and the sandboxes waiting in them",
		run: func(ctx context.Context, c *client.Client, args []string, _ bool) error {
			if err := need(args, 1, "a pool id"); err != nil {
				return err
			}
			var failed error
			for _, id := range args {
				if err := c.DeletePool(ctx, id); err != nil {
					failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
					continue
				}
				fmt.Println(id)
			}
			return failed
		},
	}
	commands["gpus"] = &command{
		usage: "gpus", about: "list this host's GPUs and who has them",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			list, err := c.GPUs(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			if len(list) == 0 {
				fmt.Println("This host has no GPUs.")
				return nil
			}
			table("INDEX\tMODEL\tMEMORY\tUSED BY", func(w io.Writer) {
				for _, g := range list {
					by := "-"
					switch {
					case g.Missing && g.SandboxID != "":
						by = g.SandboxID + " (not answering)"
					case g.Missing:
						by = "nobody: not answering"
					case g.SandboxID != "":
						by = g.SandboxID
					case g.Busy:
						by = "another program"
					case g.Suspect:
						by = "- (the last sandbox given it could not use it)"
					}
					fmt.Fprintf(w, "%d\t%s\t%d MiB\t%s\n", g.Index, g.Name, g.MemoryMB, by)
				}
			})
			return nil
		},
	}
	commands["info"] = &command{
		usage: "info", about: "show what the daemon is running on",
		run: func(ctx context.Context, c *client.Client, _ []string, asJSON bool) error {
			info, err := c.Info(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(info)
			}
			yes := map[bool]string{true: "yes", false: "no"}
			table("", func(w io.Writer) {
				fmt.Fprintf(w, "daemon\t%s (version %s)\n", c.URL, info.Version)
				fmt.Fprintf(w, "engine\t%s %s\n", info.Engine, info.EngineVersion)
				fmt.Fprintf(w, "isolation\t%s\n", info.Isolation)
				if k := info.Kernel; k != nil {
					fmt.Fprintf(w, "kernel\t%s (Landlock ABI %d)\n", k.Release, k.LandlockABI)
					fmt.Fprintf(w, "sandboxes held to their own ports\t%s\n", yes[k.Ports])
					if k.PortsTo > 0 {
						fmt.Fprintf(w, "ports of sandboxes\t%d to %d\n", k.PortsFrom, k.PortsTo)
					}
				}
				fmt.Fprintf(w, "sandboxes kept apart on the network\t%s\n", yes[info.NetworkIsolated])
				fmt.Fprintf(w, "sandboxes kept from the cloud metadata service\t%s\n", yes[info.MetadataBlocked])
				fmt.Fprintf(w, "name servers for sandboxes\t%s\n", nameServerLine(info))
				fmt.Fprintf(w, "snapshot and fork\t%s\n", yes[info.Snapshots])
				fmt.Fprintf(w, "GPUs\t%d\n", info.GPUs)
				fmt.Fprintf(w, "sandboxes\t%d\n", info.Sandboxes)
			})
			return nil
		},
	}
}

// remote splits "sandbox:/path". A local path never has that shape: sandbox
// ids hold no slash, and the path after the colon is absolute.
func remote(arg string) (id, path string, ok bool) {
	id, path, found := strings.Cut(arg, ":")
	if !found || id == "" || strings.ContainsAny(id, `/\.`) || !strings.HasPrefix(path, "/") {
		return "", "", false
	}
	return id, path, true
}

// copyFile copies one file or one directory, in either direction. A
// directory goes in with the walk that boxfork run uses and comes out with
// the hardened copy of copyout.go: each command of boxfork that writes what
// a sandbox gave it writes it that way.
func copyFile(ctx context.Context, c *client.Client, src, dst string, lim copyLimits) error {
	srcID, srcPath, srcRemote := remote(src)
	dstID, dstPath, dstRemote := remote(dst)
	switch {
	case srcRemote == dstRemote:
		return errors.New("one side of a copy is a path on this machine and the other is <sandbox>:<absolute path>")
	case dstRemote:
		// os.Stat and not os.Lstat: the path that the person gave is the
		// person's own, so a link they made to a directory is the directory.
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			return copyTreeIn(ctx, c, src, dstID, dstPath)
		}
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.IsDir() {
			return fmt.Errorf("%s is a directory; cp copies one file", src)
		}
		if strings.HasSuffix(dstPath, "/") {
			dstPath += filepath.Base(src)
		}
		_, err = c.WriteFile(ctx, dstID, dstPath, uint32(st.Mode().Perm()), f)
		return err
	}
	// What the path of the sandbox is decides which copy runs, and the helper
	// is what says it: the type of this answer is the answer of the sandbox,
	// as a listing is. So the two copies have the same bounds and the same
	// modes, and neither of them is a way around the other (copyout.go).
	one, p := pace(ctx, lim.stall)
	e, err := c.Stat(one, srcID, srcPath)
	p.done()
	switch {
	case p.late.Load():
		return fmt.Errorf("the sandbox said nothing about %s for %v", shown(srcPath), lim.stall)
	case err != nil:
		return fmt.Errorf("reading %s of the sandbox: %s", shown(srcPath), fromSandbox(err))
	case e.Type == "dir":
		return copyTreeOut(ctx, c, srcID, srcPath, dst, lim)
	}
	return oneFileOut(ctx, c, srcID, srcPath, dst, lim)
}

// copyTreeIn copies a directory of this machine into a sandbox, with the
// walk, the bounds and the rules of boxfork run: the bytes of each file, no
// link followed and nothing that is not a file.
//
// A path of the sandbox that ends with a separator takes the directory with
// its own name, as it takes a file with its own name. Otherwise what is in
// the directory goes to that path.
func copyTreeIn(ctx context.Context, c *client.Client, dir, id, to string) error {
	from, err := resolvedDir(dir)
	if err != nil {
		return err
	}
	if strings.HasSuffix(to, "/") {
		to += filepath.Base(from)
	}
	t, err := walkTree(from, maxCopyFiles, maxCopyBytes)
	if err != nil {
		return err
	}
	// The directory itself, before the files: the helper makes the
	// directories of a path that arrives, so an empty directory would
	// otherwise reach no sandbox at all.
	if err := c.Mkdir(ctx, id, to); err != nil {
		return fmt.Errorf("making %s in the sandbox: %s", to, fromSandbox(err))
	}
	if err := copyIn(ctx, c, id, to, t); err != nil {
		return err
	}
	left := ""
	if t.skipped > 0 {
		left = fmt.Sprintf("; %d entries are not copied, because a symlink, a device, a pipe and a socket go nowhere", t.skipped)
	}
	fmt.Fprintf(os.Stderr, "boxfork: %s is in %s of %s: %d files, %d KiB%s\n",
		from, to, id, len(t.files), (t.bytes+1023)/1024, left)
	return nil
}

// copyTreeOut copies a directory of a sandbox to this machine. The
// directory of the copy must not exist or must hold nothing, and what comes
// out is what copyout.go permits: directories and regular files, with the
// modes of boxfork and the bounds of the whole tree.
func copyTreeOut(ctx context.Context, c *client.Client, id, from, to string, lim copyLimits) error {
	sum, err := copyOut(ctx, c, id, from, to, lim)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "boxfork: %s of %s is in %s: %d files, %d KiB\n", from, id, to, sum.files, (sum.bytes+1023)/1024)
	sayCopyOut(os.Stderr, sum, lim)
	return nil
}

// runCommand parses and runs a client subcommand.
func runCommand(name string, args []string) error {
	cmd := commands[name]
	fl := flag.NewFlagSet("boxfork "+name, flag.ContinueOnError)
	addr := fl.String("url", "", "daemon address (default: $BOXFORK_URL, then "+client.DefaultURL+")")
	key := fl.String("key", "", "API key (default: $BOXFORK_API_KEY, then the local daemon's key file)")
	asJSON := fl.Bool("json", false, "print the result as JSON")
	if cmd.flags != nil {
		cmd.flags(fl)
	}
	fl.Usage = func() {
		fmt.Fprintf(fl.Output(), "Usage: boxfork %s\n\n%s\n\nFlags:\n", cmd.usage, cmd.about)
		fl.PrintDefaults()
	}
	plain, err := parseArgs(fl, args, cmd.commandAfter)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitError(2)
	}
	// A flag whose argument can hold a secret writes its own message and
	// gives the flag package no error, because that package puts the whole
	// argument in the message it writes. The status of a wrong line is 2, as
	// it is for each flag that the flag package itself refuses.
	if refusedFlag() {
		return exitError(2)
	}
	if cmd.most >= 0 && len(plain) > cmd.most {
		return fmt.Errorf("unexpected argument %q; usage: boxfork %s", plain[cmd.most], cmd.usage)
	}
	c, err := client.New(*addr, *key)
	if err != nil {
		return err
	}
	// Each signal that would end this program ends the work of it instead,
	// so that a command which made something can take it away again.
	// boxfork run is that command: the sandbox it made holds a copy of the
	// person's project.
	//
	// A hangup is the one of the four that a person asks this program to
	// ignore: that is what nohup does, and a window that closes must then
	// leave the program alone. The other three are how a person stops a
	// command. A shell that puts a command in the background ignores the
	// interrupt and the quit for it, so that the Ctrl-C of the terminal
	// does not reach it, and a kill that names this process is a request to
	// stop all the same.
	catch := append([]os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT}, catchable(syscall.SIGHUP)...)
	ctx, stop := signal.NotifyContext(context.Background(), catch...)
	defer stop()
	return cmd.run(ctx, c, plain, *asJSON)
}

// catchable keeps the signals that this process may catch.
//
// A process that was started with a signal ignored passes that on to each
// child, and "nohup boxfork run" asks for a program that a hangup does not
// end. A signal that this program catches would also leave it with no way
// out of its own under nohup: the signal it sends itself is ignored too.
func catchable(sigs ...syscall.Signal) []os.Signal {
	kept := make([]os.Signal, 0, len(sigs))
	for _, sig := range sigs {
		if !signal.Ignored(sig) {
			kept = append(kept, sig)
		}
	}
	return kept
}

// parseArgs reads flags wherever they stand: before, between or after the
// plain arguments, which it returns. Everything after a "--" is plain.
//
// With commandAfter set, reading stops once that many plain arguments have
// been seen: what follows is a command line of its own, whose flags are not
// ours, and a "--" in front of it is dropped.
func parseArgs(fl *flag.FlagSet, args []string, commandAfter int) ([]string, error) {
	var plain []string
	for {
		if err := fl.Parse(args); err != nil {
			return nil, err
		}
		rest := fl.Args()
		// The flag package stops at the first plain argument or at "--",
		// which it swallows.
		atTerminator := len(args) > len(rest) && args[len(args)-len(rest)-1] == "--"
		if atTerminator || len(rest) == 0 {
			return append(plain, rest...), nil
		}
		plain, args = append(plain, rest[0]), rest[1:]
		if commandAfter > 0 && len(plain) == commandAfter {
			if len(args) > 0 && args[0] == "--" {
				args = args[1:]
			}
			return append(plain, args...), nil
		}
	}
}

// runMCP serves the sandbox tools to an agent over standard input and output.
func runMCP(args []string) error {
	fl := flag.NewFlagSet("boxfork mcp", flag.ContinueOnError)
	addr := fl.String("url", "", "daemon address (default: $BOXFORK_URL, then "+client.DefaultURL+")")
	key := fl.String("key", "", "API key (default: $BOXFORK_API_KEY, then the local daemon's key file)")
	fl.StringVar(&opt.image, "image", "", "image for the session's own sandbox (default: the daemon's)")
	fl.IntVar(&opt.gpu, "gpu", 0, "GPUs for the session's own sandbox")
	fl.DurationVar(&opt.idle, "idle-timeout", 30*time.Minute, "remove a sandbox the session started once it has gone unused this long")
	fl.IntVar(&opt.maxSandboxes, "max-sandboxes", 16, "most sandboxes the session may have at once (0 = no limit)")
	fl.BoolVar(&opt.keep, "keep", false, "leave the session's sandboxes running when it ends")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitError(2)
	}
	// The flag parser stops at the first word that is not a flag, and what
	// follows it would be dropped without a word.
	if fl.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: boxfork mcp takes flags only, and every flag after this word would have been ignored", fl.Arg(0))
	}
	if opt.idle <= 0 {
		return errors.New("--idle-timeout must be more than zero")
	}
	if opt.gpu < 0 {
		return errors.New("--gpu cannot be negative")
	}
	c, err := client.New(*addr, *key)
	if err != nil {
		return err
	}
	// Standard output carries the protocol and nothing else.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	session := &mcp.Session{Backend: c, Image: opt.image, GPU: opt.gpu, Idle: opt.idle, MaxSandboxes: opt.maxSandboxes, Keep: opt.keep}
	srv := &mcp.Server{Session: session, Version: version, Log: log}

	// However the agent goes, the session's sandboxes must not be left
	// behind: a closed terminal counts, and so does an agent that stops
	// reading while an answer is on its way. Unhandled, either would end
	// this process before the cleanup below.
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	serveErr := srv.Serve(ctx, os.Stdin, os.Stdout)

	// The agent has gone; its sandboxes go with it.
	closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, err := range session.Close(closeCtx) {
		log.Warn("a sandbox of this session could not be removed and is left to expire", "error", err)
	}
	return serveErr
}
