package workspacemode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/follower"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

// The platform has one delivery desk, that of the project PlatformProject, and it serves every
// project (qits-5058). So the workspace of that project's agents also holds a checkout of each
// other project: its wrapper with its submodules, read-only, at the newest released version.
const (
	// PlatformProject is the slug of the platform's own project.
	PlatformProject = "qits"
	// OtherProjectsDir holds one checkout per other project, <dir>/<slug>. It is on the
	// container's own disk and outside /workspace: anything put there could stop that checkout
	// from following its releases. The delivery desk's brief in qits-projects names this path. In a
	// workspace that was filled before the start they are beside its own, /workspace/base/<slug>.
	OtherProjectsDir = "/var/tmp/qits-projects"
	// OtherProjectsInterval is how soon a project that is new or gone is noticed. The releases of
	// a known one are followed as they come.
	OtherProjectsInterval = 5 * time.Minute

	// otherProjectMarker, inside a clone's .git, says that this code made the clone, and of which
	// project. A directory without it is never followed, replaced or deleted.
	otherProjectMarker = "qits-other-project"
	// unfinishedPrefix starts the name of a clone that is still being made. No slug starts so.
	unfinishedPrefix = ".new-"

	listProjectsTimeout = time.Minute
)

// projectSlug is a slug that is safe as the name of a directory.
var projectSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// OtherProjectsConfig configures OtherProjects.
type OtherProjectsConfig struct {
	Dir string
	// OwnProjectID is the project whose checkout is /workspace.
	OwnProjectID string
	GitBaseURL   string
	// Binary is the qits CLI; qits when blank.
	Binary    string
	Interval  time.Duration
	TermGrace time.Duration
	Log       func(level, message string)
	// Passed is called after each pass that made or looked at the checkouts.
	Passed func()
}

// OtherProjects keeps the checkouts of the other projects. Whatever fails in it is logged and
// tried again at the next pass: it stops neither the desk nor the checkout of /workspace.
type OtherProjects struct {
	cfg  OtherProjectsConfig
	stop chan struct{}

	mu        sync.Mutex
	stopped   bool
	followers map[string]*follower.CheckoutFollower
}

// NewOtherProjects fills the defaults in; Start begins.
func NewOtherProjects(cfg OtherProjectsConfig) *OtherProjects {
	if cfg.Binary == "" {
		cfg.Binary = follower.DefaultCheckoutBinary
	}
	if cfg.Interval <= 0 {
		cfg.Interval = OtherProjectsInterval
	}
	return &OtherProjects{cfg: cfg, stop: make(chan struct{}), followers: map[string]*follower.CheckoutFollower{}}
}

// Start runs a pass now and every interval, in the background.
func (o *OtherProjects) Start() {
	go func() {
		t := time.NewTicker(o.cfg.Interval)
		defer t.Stop()
		for {
			o.pass()
			select {
			case <-o.stop:
				return
			case <-t.C:
			}
		}
	}()
}

// Stop ends the followers. A clone that is still running is not waited for: it ends with the
// container, and the next start removes what it left.
func (o *OtherProjects) Stop() {
	o.mu.Lock()
	if o.stopped {
		o.mu.Unlock()
		return
	}
	o.stopped = true
	close(o.stop)
	running := o.followers
	o.followers = map[string]*follower.CheckoutFollower{}
	o.mu.Unlock()
	var wg sync.WaitGroup
	for _, f := range running {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.Stop()
		}()
	}
	wg.Wait()
}

func (o *OtherProjects) ended() bool {
	select {
	case <-o.stop:
		return true
	default:
		return false
	}
}

// pass removes the checkouts of the projects that are gone, then makes and follows the others'.
func (o *OtherProjects) pass() {
	defer func() {
		if r := recover(); r != nil {
			o.log("ERROR", "the checkouts of the other projects: "+daemonlog.Panic(r))
		}
	}()
	projects, err := o.projects()
	if err != nil {
		o.log("WARN", "the projects could not be read, so the checkouts of the other projects stay as they are: "+err.Error())
		return
	}
	if err := os.MkdirAll(o.cfg.Dir, 0o755); err != nil {
		o.log("WARN", "no checkouts of the other projects: "+err.Error())
		return
	}
	o.removeGone(projects)
	for slug, id := range projects {
		if o.ended() {
			return
		}
		if err := o.keep(slug, id); err != nil {
			o.log("WARN", "no checkout of project "+slug+"; tried again in "+o.cfg.Interval.String()+": "+err.Error())
		}
	}
	if o.cfg.Passed != nil {
		o.cfg.Passed()
	}
}

// projects are the other projects' ids by slug. An answer without this container's own project is
// no answer: acting on it would delete every checkout.
func (o *OtherProjects) projects() (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), listProjectsTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.cfg.Binary, "projects", "list", "-o", "json")
	cmd.Env = secrets.ScrubDaemon(os.Environ())
	cmd.WaitDelay = time.Second
	var said strings.Builder
	cmd.Stderr = &said
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("qits projects list: %w: %s", err, gitsWord(said.String()))
	}
	var answer struct {
		Entries []struct {
			Project struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			} `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("qits projects list: %w", err)
	}
	out, own := map[string]string{}, false
	for _, e := range answer.Entries {
		switch p := e.Project; {
		case p.ID == "":
		case p.ID == o.cfg.OwnProjectID:
			own = true
		case projectSlug.MatchString(p.Slug):
			out[p.Slug] = p.ID
		default:
			o.log("WARN", fmt.Sprintf("no checkout of project %s: its slug %q names no directory", p.ID, p.Slug))
		}
	}
	if !own {
		return nil, fmt.Errorf("the answer lacks this container's own project")
	}
	return out, nil
}

// madeFor is the project the clone in dir was made for; "" for a directory this code did not make.
func madeFor(dir string) string {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return ""
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ".git", otherProjectMarker))
	return strings.TrimSpace(string(raw))
}

// filledFor tells whether dir is the checkout of env's wrapper that was there before the daemon
// (filled.go). It is followed like one made here, and never deleted here.
func filledFor(dir string, env ProvisionEnv) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && hasGit(dir) &&
		repoOriginURL(dir) == RootURL(TrimTrailingSlash(strings.TrimSpace(env.GitBaseURL)), env)
}

// removeGone deletes the checkouts whose project is gone, also when a new one took its slug, and
// the clones an earlier process did not finish.
func (o *OtherProjects) removeGone(projects map[string]string) {
	entries, err := os.ReadDir(o.cfg.Dir)
	if err != nil {
		o.log("WARN", "the checkouts of the other projects could not be listed: "+err.Error())
		return
	}
	for _, e := range entries {
		dir := filepath.Join(o.cfg.Dir, e.Name())
		if !strings.HasPrefix(e.Name(), unfinishedPrefix) {
			made := madeFor(dir)
			if made == "" || projects[e.Name()] == made {
				continue
			}
			if worktree := worktreeFrom(dir); worktree != "" {
				// Without the clone git could not tell what is in it, nor push it.
				o.log("WARN", "project "+e.Name()+" is gone; its checkout "+dir+" stays, as "+worktree+" is a worktree of it")
				continue
			}
			o.mu.Lock()
			f := o.followers[e.Name()]
			delete(o.followers, e.Name())
			o.mu.Unlock()
			if f != nil {
				f.Stop()
			}
			o.log("INFO", "project "+e.Name()+" is gone; removing its checkout "+dir)
		}
		if err := os.RemoveAll(dir); err != nil {
			o.log("WARN", "could not remove "+dir+": "+err.Error())
		}
	}
}

// keep makes the project's checkout when there is none and follows its releases.
func (o *OtherProjects) keep(slug, id string) error {
	dir := filepath.Join(o.cfg.Dir, slug)
	env := ProvisionEnv{ProjectID: id, RepoName: slug + "-" + slug, GitBaseURL: o.cfg.GitBaseURL}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		if err := o.clone(dir, env); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if madeFor(dir) != id && !filledFor(dir, env) {
		return fmt.Errorf("%s is there and is not its checkout; it is left alone", dir)
	}

	o.mu.Lock()
	running := o.followers[slug]
	o.mu.Unlock()
	if running != nil {
		select {
		case <-running.Done():
			// It gave up; a pass is a fresh start.
		default:
			return nil
		}
	}
	// Before the follower starts: two gits at once would meet at a lock.
	MaterializeMissingSubmodules(TrimTrailingSlash(o.cfg.GitBaseURL), env, dir, o.emit(slug))
	f := follower.NewCheckoutFollower(follower.CheckoutFollowerConfig{
		Enabled: true, Binary: o.cfg.Binary, CheckoutPath: dir, GitBase: o.cfg.GitBaseURL,
		RunReset: follower.DefaultFollowerRunReset, TermGrace: o.cfg.TermGrace,
		Emit: func(level, message string) { o.log(level, dir+": "+message) },
	})
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return nil
	}
	o.followers[slug] = f
	f.Start()
	return nil
}

// clone makes the checkout beside its place and moves it there whole, so that a clone that broke
// off is never taken for one. It is at the head of main, where a wrapper without a release stays.
func (o *OtherProjects) clone(dir string, env ProvisionEnv) error {
	unfinished := filepath.Join(filepath.Dir(dir), unfinishedPrefix+filepath.Base(dir))
	if err := os.RemoveAll(unfinished); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(unfinished) }()
	var failure string
	emit := o.emit(filepath.Base(dir))
	if !ProvisionDir(unfinished, env, func(m Message) {
		if f, ok := m.(ProvisionFailed); ok {
			failure = V(f.Message)
		}
		emit(m)
	}) {
		return fmt.Errorf("%s", failure)
	}
	if err := os.WriteFile(filepath.Join(unfinished, ".git", otherProjectMarker), []byte(env.ProjectID+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.Rename(unfinished, dir); err != nil {
		return err
	}
	o.log("INFO", "project "+filepath.Base(dir)+" is checked out at "+dir)
	return nil
}

// emit passes the provisioner's warnings on. Its other messages speak of the workspace itself, and
// a ProvisionFailed from here would read as the desk's own.
func (o *OtherProjects) emit(slug string) func(Message) {
	return func(m Message) {
		if l, ok := m.(DaemonLog); ok && V(l.Level) != "INFO" {
			o.log(V(l.Level), "project "+slug+": "+V(l.Message))
		}
	}
}

func (o *OtherProjects) log(level, message string) {
	if o.cfg.Log != nil {
		o.cfg.Log(level, message)
	}
}
