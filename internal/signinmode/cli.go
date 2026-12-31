package signinmode

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// agySignIn runs in a terminal of its own, which script makes: agy -p does not sign in while its stdin is a pipe. Without
// echo, so that the code never lands in the transcript.
const agySignIn = `stty -echo && exec agy --no-server --output-format text -p "Reply with OK"`

// commandOf is the login of harness and its whole environment. The home is all that it knows of this container: no token,
// no address of the platform, and no proxy. It dials directly, as in the runner of qits-system, so qits-egress, whose
// credentials the variables of a proxy may carry, sees nothing of the sign-in.
func commandOf(harness, home string, getenv func(string) string) *exec.Cmd {
	cmd := exec.Command("claude", "auth", "login")
	own := []string{
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_FULL_SIGN_IN_LINK=1",
	}
	if harness == harnessAgy {
		cmd = exec.Command("script", "-qec", agySignIn, "/dev/null")
		own = []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true", "SHELL=/bin/sh"}
	}
	cmd.Env = append(own, "HOME="+home, "TMPDIR="+filepath.Join(home, "tmp"))
	for _, name := range []string{"PATH", "LANG", "LC_ALL", "TZ", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		if value := getenv(name); value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// newHome is an empty directory below root that only this user can enter.
func newHome(root string) (string, error) {
	home, err := os.MkdirTemp(root, "qits-sign-in-*")
	if err != nil {
		return "", err
	}
	for _, dir := range []string{home, filepath.Join(home, ".claude"), filepath.Join(home, "tmp")} {
		if dir != home {
			err = os.Mkdir(dir, 0o700)
		}
		if err == nil {
			err = os.Chmod(dir, 0o700) // whatever the umask is
		}
		if err != nil {
			return "", errors.Join(err, removeHome(home))
		}
	}
	return home, nil
}

func removeHome(home string) error {
	if os.RemoveAll(home) == nil {
		return nil
	}
	// A directory without the right to write keeps its files.
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(home)
}

// cli is a running login and every process that it started.
type cli struct {
	cmd    *exec.Cmd
	stdin  *os.File
	output *os.File
	before map[int]bool // the children of this process that are not the CLI's: the image's hook leaves one

	// exited gets the exit code, once the whole tree is gone and the output is read to its end.
	exited chan int
	done   chan struct{} // closed right after
	kill   sync.Mutex
}

// start starts cmd. output is called with each chunk of its stdout and stderr, from one goroutine.
func start(cmd *exec.Cmd, output func([]byte)) (*cli, error) {
	// A process that leaves its parent becomes a child of this one, so that none gets out of sight.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, err
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdin, ok := stdinPipe.(*os.File)
	if !ok {
		return nil, errors.New("the pipe to the CLI is no file")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	c := &cli{cmd: cmd, stdin: stdin, output: r, before: map[int]bool{}, exited: make(chan int, 1), done: make(chan struct{})}
	for pid, p := range processes() {
		if p.parent == os.Getpid() {
			c.before[pid] = true
		}
	}
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		return nil, errors.Join(err, r.Close())
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		buffer := make([]byte, 4096)
		for {
			n, err := r.Read(buffer)
			if n > 0 {
				output(buffer[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(c.done)
		_ = cmd.Wait()
		c.killAll()
		<-read // it ends, as nobody is left who could write
		_ = r.Close()
		c.exited <- cmd.ProcessState.ExitCode()
	}()
	return c, nil
}

// write gives the CLI a line. One that does not read takes some lines all the same, but not without end.
func (c *cli) write(line string, atMost time.Duration) error {
	if err := c.stdin.SetWriteDeadline(time.Now().Add(atMost)); err != nil {
		return err
	}
	_, err := c.stdin.WriteString(line)
	return err
}

// stop kills the CLI and all that it started, and reports whether nothing is left.
func (c *cli) stop() bool {
	gone := c.killAll()
	select {
	case <-c.done:
	case <-time.After(stopTimeout):
		return false
	}
	return gone
}

func (c *cli) killAll() bool {
	c.kill.Lock()
	defer c.kill.Unlock()
	none := 0
	for end := time.Now().Add(stopTimeout); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		left := c.left()
		if len(left) == 0 {
			// Twice, as one that is started while the list is read can be missing from it.
			if none++; none == 2 {
				return true
			}
			continue
		}
		none = 0
		for pid, p := range left {
			switch {
			case !p.dead:
				_ = syscall.Kill(pid, syscall.SIGKILL)
			case p.parent == os.Getpid() && pid != c.cmd.Process.Pid: // that one is cmd.Wait's
				_, _ = syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
			}
		}
	}
	_ = c.output.SetReadDeadline(time.Now()) // whoever is left holds the output open
	return false
}

type process struct {
	parent int
	dead   bool // and not yet waited for
}

// left are the processes of the CLI: every descendant of this process but those from before.
func (c *cli) left() map[int]process {
	all := processes()
	left := map[int]process{}
	for pid, p := range all {
		for at, steps := pid, 0; steps < len(all); steps++ {
			if c.before[at] {
				break
			}
			parent := all[at].parent
			if parent == os.Getpid() {
				left[pid] = p
				break
			}
			if _, known := all[parent]; !known {
				break
			}
			at = parent
		}
	}
	return left
}

// processes reads /proc.
func processes() map[int]process {
	all := map[int]process{}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (name) state parent ..., where the name can hold anything
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) < 2 {
			continue
		}
		parent, _ := strconv.Atoi(fields[1])
		all[pid] = process{parent: parent, dead: fields[0] == "Z" || fields[0] == "X"}
	}
	return all
}
