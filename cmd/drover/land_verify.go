package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/checkout"
)

const (
	landCheckTail = 400
	landTermGrace = 2 * time.Second
)

// combinedVerify re-runs the deduplicated union of the selected packets'
// checks in an ephemeral detached worktree of the composed commit. All checks
// share ONE overall deadline; the worktree is removed under a fresh
// uncancelled context so a cancelled verify still unregisters it.
func combinedVerify(ctx context.Context, m *meta, commit string, sel []landPacket) error {
	deadline, err := positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	tmp, err := os.MkdirTemp("", "drover-land-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	wt := filepath.Join(tmp, "wt")
	if err := checkout.AddDetached(ctx, m.Repo, wt, commit); err != nil {
		return err
	}
	defer func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer rcancel()
		if err := checkout.RemoveWorktree(rctx, m.Repo, wt); err != nil {
			fmt.Fprintf(os.Stderr, "drover: removing verify worktree %s: %v\n", wt, err)
		}
	}()
	seen := map[string]bool{}
	for _, p := range sel {
		for _, c := range p.checks {
			if seen[c] {
				continue
			}
			seen[c] = true
			if err := runLandCheck(ctx, wt, c); err != nil {
				return fmt.Errorf("packet %s check %q: %w", p.id, c, err)
			}
		}
	}
	return nil
}

// runLandCheck runs one check via sh -c in dir, bounded by the caller's
// context. stdout/stderr go to an unlinked temp file — never a pipe — so a
// grandchild inheriting the descriptor cannot hang Wait past the deadline;
// on timeout the process group gets SIGTERM, a grace period, then SIGKILL.
func runLandCheck(ctx context.Context, dir, command string) error {
	out, err := os.CreateTemp("", "land-check-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(stripLandCheckEnv(os.Environ()), "PYTHONDONTWRITEBYTECODE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		return fmt.Errorf("%v: %s", err, readTail(out, landCheckTail))
	case <-ctx.Done():
		pgid := cmd.Process.Pid
		syscall.Kill(-pgid, syscall.SIGTERM)
		deadline := time.Now().Add(landTermGrace)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(-pgid, 0); err != nil && err != syscall.EPERM {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
		return fmt.Errorf("timed out: %s", readTail(out, landCheckTail))
	}
}

// readTail reads up to the last n bytes of the check's output file.
func readTail(f *os.File, n int) string {
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := int64(0)
	if fi.Size() > int64(n) {
		off = fi.Size() - int64(n)
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return ""
	}
	return strings.TrimSpace(string(buf))
}

// stripLandCheckEnv removes repo-selecting GIT_* variables from a check's
// environment so a git-aware check inspects the ephemeral verify worktree.
func stripLandCheckEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_NAMESPACE", "GIT_PREFIX":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// herderClean asks herder to clean one landed packet's run.
func herderClean(m *meta, runRef string) error {
	cmd := exec.Command(m.HerderBin, "--json", "clean", runRef)
	cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+m.HerderStateDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// cleanLanded runs herder clean per landed packet, but only after
// re-verifying each packet worktree's current snapshot tree still matches
// the tree that was landed — refusing to delete a worktree modified during
// or after combined verification.
func cleanLanded(ctx context.Context, m *meta, base string, sel []landPacket, stderr io.Writer) []string {
	cleaned := []string{}
	for _, p := range sel {
		if p.verify != nil && p.verify.TreeOID != "" && p.treeOID != "" {
			tree, _, err := checkout.Snapshot(ctx, checkout.LandPacket{ID: p.id, Worktree: p.worktree, BaseSHA: base, ChangedFiles: p.files})
			if err != nil {
				fmt.Fprintf(stderr, "drover: skipping clean for %s: re-snapshot failed: %v\n", p.runRef, err)
				continue
			}
			if tree != p.treeOID {
				fmt.Fprintf(stderr, "drover: skipping clean for %s: worktree changed after landing (tree %s, landed %s)\n",
					p.runRef, shortSHA(tree), shortSHA(p.treeOID))
				continue
			}
		}
		if err := herderClean(m, p.runRef); err != nil {
			fmt.Fprintf(stderr, "drover: landing succeeded but herder clean failed for %s: %v\n", p.runRef, err)
		} else {
			cleaned = append(cleaned, p.runRef)
		}
	}
	return cleaned
}

func recordKey(r landedRecord) string {
	if r.CallPath != "" {
		return r.CallPath
	}
	return r.PacketID
}

// reconcilePending resolves a crashed previous landing: a "pending" record
// whose planned commit already sits at its target ref published but died
// before finalizing; mark it landed and record each packet. A pending record
// whose commit never arrived is dropped for a clean retry.
func reconcilePending(ctx context.Context, m *meta, landed []landedRecord, stderr io.Writer) ([]landedRecord, error) {
	out := make([]landedRecord, 0, len(landed))
	for _, r := range landed {
		if r.Status != "pending" {
			out = append(out, r)
			continue
		}
		at, err := refOIDOrHead(ctx, m.Repo, r.TargetRef)
		if err != nil {
			return nil, err
		}
		if at != r.PlannedCommit {
			fmt.Fprintf(stderr, "drover: dropping stale pending landing onto %s\n", r.TargetRef)
			continue
		}
		fmt.Fprintf(stderr, "drover: reconciling pending landing onto %s at %s\n", r.TargetRef, shortSHA(at))
		r.Status = "landed"
		out = append(out, r)
		for _, pid := range r.Packets {
			out = append(out, landedRecord{PacketID: pid, Commit: r.PlannedCommit, TargetRef: r.TargetRef,
				LandedAt: r.LandedAt, Status: "landed", TreeOID: r.TreeOID})
		}
	}
	return out, nil
}

func refOIDOrHead(ctx context.Context, repo, ref string) (string, error) {
	if ref == "HEAD" {
		return checkout.HeadRev(ctx, repo)
	}
	b, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		return "", fmt.Errorf("unsupported target ref %q", ref)
	}
	oid, found, err := checkout.RefOID(ctx, repo, b)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return oid, nil
}
