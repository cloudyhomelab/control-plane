package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudyhomelab/control-plane/internal/config"
	"github.com/cloudyhomelab/control-plane/internal/testutil"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestResolveCheckout(t *testing.T) {
	origin := testutil.NewTestRepo(t, map[string]string{"tf/main.tf": "# one\n"})
	first := git(t, origin, "rev-parse", "HEAD")
	git(t, origin, "tag", "-a", "-m", "v1", "v1")
	git(t, origin, "tag", "light")
	if err := os.WriteFile(filepath.Join(origin, "tf/main.tf"), []byte("# two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, origin, "commit", "--quiet", "-am", "two")
	second := git(t, origin, "rev-parse", "HEAD")

	source := New(map[string]*config.Repo{"infra": {URL: origin, DefaultRef: "refs/heads/main"}})
	ctx := context.Background()
	for ref, want := range map[string]string{"refs/heads/main": second, "refs/tags/v1": first, "refs/tags/light": first} {
		if sha, err := source.Resolve(ctx, "infra", ref); err != nil || sha != want {
			t.Errorf("resolve %s = %q, %v; want %s", ref, sha, err, want)
		}
	}
	if _, err := source.Resolve(ctx, "infra", "refs/heads/missing"); err == nil {
		t.Error("expected error for missing ref")
	}
	if _, err := source.Resolve(ctx, "nope", "refs/heads/main"); err == nil {
		t.Error("expected error for unknown repo")
	}

	// The older commit is no longer main's tip, as when a branch moves between submit and start.
	dest := filepath.Join(t.TempDir(), "jobs", "j1", "src")
	if err := source.Checkout(ctx, "infra", first, dest); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(dest, "tf/main.tf")); err != nil || string(content) != "# one\n" {
		t.Fatalf("checkout content = %q, %v", content, err)
	}
	if head := git(t, dest, "rev-parse", "HEAD"); head != first {
		t.Errorf("checkout HEAD = %s, want %s", head, first)
	}
	if err := source.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Error("checkout not removed")
	}

	if err := source.Checkout(ctx, "infra", strings.Repeat("0", 40), dest); err == nil {
		t.Error("expected error for a commit the remote does not have")
	}
	if err := source.Checkout(ctx, "infra", "--upload-pack=x", dest); err == nil {
		t.Error("expected error for an invalid commit")
	}
}

func TestCheckoutFollowsURL(t *testing.T) {
	first := testutil.NewTestRepo(t, map[string]string{"which": "first\n"})
	second := testutil.NewTestRepo(t, map[string]string{"which": "second\n"})
	ctx := context.Background()
	for _, origin := range []string{first, second} {
		source := New(map[string]*config.Repo{"infra": {URL: origin}})
		sha, err := source.Resolve(ctx, "infra", "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "src")
		if err := source.Checkout(ctx, "infra", sha, dest); err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join(origin, "which"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dest, "which"))
		if err != nil || string(got) != string(want) {
			t.Errorf("checkout of %s has %q, %v; want %q", origin, got, err, want)
		}
	}
}

func TestValidRef(t *testing.T) {
	ok := []string{"refs/heads/main", "refs/heads/feature/x-1", "refs/tags/v1.2.3", "refs/pull/12/merge"}
	bad := []string{"main", "refs/heads/../x", "refs/heads/a b", "--upload-pack=x", "refs/remotes/o/main", "refs/heads/x.lock", "refs/heads/"}
	for _, ref := range ok {
		if !ValidRef(ref) {
			t.Errorf("%q should be valid", ref)
		}
	}
	for _, ref := range bad {
		if ValidRef(ref) {
			t.Errorf("%q should be invalid", ref)
		}
	}
}
