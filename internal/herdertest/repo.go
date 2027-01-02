package herdertest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// RepoTemplate describes a git repository tests copy instead of running
// git init/add/commit themselves: Files written before one commit.
type RepoTemplate struct {
	// Files are written before the single commit; paths are slash-separated,
	// nested directories are created.
	Files map[string]string
	// Branch is the initial branch name ("" keeps git's default).
	Branch string
	// UserName and UserEmail, when set, are recorded in the repository's own
	// config, so a later git command in the copy commits without -c flags.
	UserName  string
	UserEmail string
}

// CopyRepo writes a private copy of tpl into dir.
//
// The template of each shape is built once per test process and removed by
// RemoveBuildDirs; a test copies it with a pure file-system operation and a
// single index refresh. The refresh is required: the template's index records
// the stat data of the template's own files, so a copy's entries would read as
// not-uptodate and a two-tree `git read-tree -m -u` would refuse them.
func CopyRepo(tb TB, dir string, tpl RepoTemplate) {
	tb.Helper()
	src, err := templateRepo(tpl)
	if err != nil {
		tb.Fatalf("template repo: %v", err)
	}
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		tb.Fatalf("copy template repo into %s: %v", dir, err)
	}
	cmd := exec.Command("git", "-C", dir, "update-index", "--refresh")
	cmd.Env = cleanGitEnv(dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("git update-index --refresh: %v\n%s", err, out)
	}
}

var (
	templateMu    sync.Mutex
	templateRepos = map[string]string{}
)

// templateRepo builds the template repository for tpl once per test process.
func templateRepo(tpl RepoTemplate) (string, error) {
	names := make([]string, 0, len(tpl.Files))
	for name := range tpl.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	var key strings.Builder
	fmt.Fprintf(&key, "%s;%s;%s;", tpl.Branch, tpl.UserName, tpl.UserEmail)
	for _, name := range names {
		fmt.Fprintf(&key, "%q=%q;", name, tpl.Files[name])
	}

	templateMu.Lock()
	defer templateMu.Unlock()
	if dir, ok := templateRepos[key.String()]; ok {
		return dir, nil
	}
	dir, err := buildTemplateRepo(names, tpl)
	if err != nil {
		return "", err
	}
	templateRepos[key.String()] = dir
	return dir, nil
}

// buildTemplateRepo creates one template repository. Its caller holds
// templateMu, so two tests never build the same shape twice.
func buildTemplateRepo(names []string, tpl RepoTemplate) (string, error) {
	dir, err := os.MkdirTemp("", "drover-tpl-repo-")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	run := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = cleanGitEnv(dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w\n%s", args, err, out)
		}
		return nil
	}
	initArgs := []string{"init", "-q"}
	if tpl.Branch != "" {
		initArgs = append(initArgs, "-b", tpl.Branch)
	}
	if err := run(initArgs...); err != nil {
		return "", err
	}
	for _, name := range names {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(tpl.Files[name]), 0o644); err != nil {
			return "", err
		}
	}
	if tpl.UserName != "" {
		if err := run("config", "user.name", tpl.UserName); err != nil {
			return "", err
		}
	}
	if tpl.UserEmail != "" {
		if err := run("config", "user.email", tpl.UserEmail); err != nil {
			return "", err
		}
	}
	// Every commit and merge a copy makes must work on a machine whose global
	// config turns on commit.gpgsign: the repository's own config wins.
	if err := run("config", "commit.gpgsign", "false"); err != nil {
		return "", err
	}
	if err := run("-c", "user.email=t@example.com", "-c", "user.name=t", "add", "-A"); err != nil {
		return "", err
	}
	if err := run("-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "init"); err != nil {
		return "", err
	}
	ok = true
	return dir, nil
}

// cleanGitEnv returns os.Environ() with every GIT_* variable dropped and the
// caller's HOME, XDG_CONFIG_HOME, global config and system config replaced by
// what gitDir pins, so a template never observes the caller's git setup.
func cleanGitEnv(gitDir string) []string {
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "GIT_") || key == "HOME" || key == "XDG_CONFIG_HOME" {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"HOME="+gitDir,
		"XDG_CONFIG_HOME="+filepath.Join(gitDir, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
}
