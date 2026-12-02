// Package source resolves refs on a repo's remote and checks out a fresh copy of one commit per
// job. Nothing is kept between jobs, so every checkout comes from the URL the catalog names now.
package source

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/cloudyhomelab/control-plane/internal/config"
)

var refRE = regexp.MustCompile(`^refs/(heads|tags|pull)/[A-Za-z0-9._/-]+$`)

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

type Source struct {
	repos map[string]*config.Repo
}

func New(repos map[string]*config.Repo) *Source {
	return &Source{repos: repos}
}

// ValidRef reports whether ref is a full branch, tag or pull ref that is safe to pass to git.
func ValidRef(ref string) bool {
	return refRE.MatchString(ref) && !strings.Contains(ref, "..") && !strings.HasSuffix(ref, "/") &&
		!strings.HasSuffix(ref, ".lock")
}

func (source *Source) DefaultRef(repo string) string {
	return source.repos[repo].DefaultRef
}

// Resolve asks the remote which commit ref points at.
func (source *Source) Resolve(ctx context.Context, repo, ref string) (string, error) {
	if !ValidRef(ref) {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	repoConfig, ok := source.repos[repo]
	if !ok {
		return "", fmt.Errorf("unknown repo %q", repo)
	}
	// An annotated tag points at a tag object; its peeled line (ref^{}) names the commit.
	peeled := ref + "^{}"
	out, err := source.git(ctx, repoConfig, "", "ls-remote", "--", repoConfig.URL, ref, peeled)
	if err != nil {
		return "", err
	}
	shas := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		sha, name, found := strings.Cut(line, "\t")
		if found && shaRE.MatchString(sha) {
			shas[name] = sha
		}
	}
	if sha, ok := shas[peeled]; ok {
		return sha, nil
	}
	if sha, ok := shas[ref]; ok {
		return sha, nil
	}
	return "", fmt.Errorf("%s not found on the remote", ref)
}

// Checkout fetches just sha from the remote into a new repository at dest and checks it out.
func (source *Source) Checkout(ctx context.Context, repo, sha, dest string) error {
	if !shaRE.MatchString(sha) {
		return fmt.Errorf("invalid commit %q", sha)
	}
	repoConfig, ok := source.repos[repo]
	if !ok {
		return fmt.Errorf("unknown repo %q", repo)
	}
	if err := os.MkdirAll(dest, 0o750); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--quiet", "--depth", "1", "--no-tags", "--", repoConfig.URL, sha},
		{"checkout", "--quiet", "--detach", sha},
	} {
		if _, err := source.git(ctx, repoConfig, dest, args...); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes a checkout.
func (source *Source) Remove(dest string) error {
	return os.RemoveAll(dest)
}

// Bounds the wait for git's helpers (ssh, index-pack) to let go of the output pipes once git
// itself was killed on cancel.
const gitWaitDelay = 10 * time.Second

// git runs git in dir. Commands that need no repository pass an empty dir and run in /, so
// git cannot pick up the config of a repository around the server's working directory.
func (source *Source) git(ctx context.Context, repoConfig *config.Repo, dir string, args ...string) (string, error) {
	if dir == "" {
		dir = "/"
	}
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if repoConfig.DeployKeyFile != "" {
		ssh := "ssh -i " + repoConfig.DeployKeyFile + " -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes"
		if repoConfig.KnownHostsFile != "" {
			ssh += " -o UserKnownHostsFile=" + repoConfig.KnownHostsFile
		}
		env = append(env, "GIT_SSH_COMMAND="+ssh)
	}
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	cmd.WaitDelay = gitWaitDelay
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), nil
}
