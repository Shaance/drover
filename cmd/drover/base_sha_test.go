package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// twoCommitWorktree builds a scratch repo with an ancestor commit A and a later
// commit B adding b.txt, plus a worktree at A with an uncommitted edit: the
// decoupled case where a call's base (A) is not the run's pinned HEAD (B).
func twoCommitWorktree(t *testing.T) (wt, baseA, headB string) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, repo)
	initRepo(t, repo)
	baseA = strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	writeFile(t, filepath.Join(repo, "b.txt"), "b\n")
	git(t, repo, "add", "b.txt")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "commit B")
	headB = strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if baseA == headB {
		t.Fatal("commit B did not move HEAD")
	}
	wt = filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "--detach", wt, baseA)
	writeFile(t, filepath.Join(wt, "file.txt"), "changed\n")
	return wt, baseA, headB
}

// directDispatchLine is a direct-call dispatch line; base is the journaled
// direct.base_sha, empty for a legacy line carrying no direct key.
func directDispatchLine(key, path, tm, base string) string {
	direct := ""
	if base != "" {
		direct = fmt.Sprintf(`,"direct":{"base_sha":%q,"paths":["file.txt"],"checks":["true"]}`, base)
	}
	return fmt.Sprintf(`{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":1,`+
		`"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl",`+
		`"kind":"direct"%s}`, tm, key, path, direct)
}

// TestCallDiffUsesCallBaseSHA: both call-keyed diff views (drover logs --diff
// and GET /api/runs/<id>/calls/<path>/diff) diff and report against the call's
// OWN base commit, falling back to the run's pinned HEAD for a legacy journal.
func TestCallDiffUsesCallBaseSHA(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	wt, baseA, headB := twoCommitWorktree(t)
	for _, tc := range []struct {
		name, runID, journalBase, pin, want string
	}{
		{"journaled call base", "run-base", baseA, headB, baseA},
		{"legacy journal falls back to the pin", "run-legacy", "", baseA, baseA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			craftRun(t, e, tc.runID, &meta{Status: "ok", Repo: e.repo, Pin: checkout.Pin{Head: tc.pin}},
				directDispatchLine("k1", "main/implement0", now, tc.journalBase),
				obsSettle("k1", "main/implement0", now, 1, "ok", "h1", `,"worktree":`+fmt.Sprintf("%q", wt)),
			)
			// The CLI view prints the base it diffed against.
			stdout, stderr, code := e.run("logs", tc.runID, "--call", "impl", "--diff")
			if code != 0 {
				t.Fatalf("logs --diff exit %d\n%s", code, stderr)
			}
			if !strings.Contains(stdout, "tracked diff vs "+tc.want) {
				t.Errorf("stdout missing the diff header %q\n%s", "tracked diff vs "+tc.want, stdout)
			}
			// The web view reports it in base_head.
			srv := webTestServer(t, e)
			if code, _, body := webGet(t, srv, "/api/runs/"+tc.runID+"/calls/main%2Fimplement0/diff"); code != 200 {
				t.Fatalf("diff: status %d\n%s", code, body)
			} else {
				var d diffResponse
				if err := json.Unmarshal(body, &d); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if d.BaseHead != tc.want {
					t.Errorf("base_head = %q, want %q", d.BaseHead, tc.want)
				}
				if !strings.Contains(d.TrackedDiff, "+changed") || strings.Contains(d.TrackedDiff, "b.txt") {
					t.Errorf("tracked_diff must be the edit against the call base:\n%s", d.TrackedDiff)
				}
			}
			// A diff taken against B would report b.txt as deleted; it must not.
			if !strings.Contains(stdout, "+changed") || strings.Contains(stdout, "b.txt") {
				t.Errorf("stdout must be the edit against the call base:\n%s", stdout)
			}
		})
	}
}

// TestLandPacketWithAncestorBaseSHA: a packet whose journaled direct base is an
// ancestor commit A, while the run's pinned HEAD and the target HEAD are at
// commit B, composes as a 3-way from A onto B, and the base differing from the
// target forces combined verify.
func TestLandPacketWithAncestorBaseSHA(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "verify-ran")
	e := newCLIEnv(t, herdertest.Scenario{})
	baseA := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	writeFile(t, filepath.Join(e.repo, "later.txt"), "later\n")
	git(t, e.repo, "add", "later.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "commit B")
	headB := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	packets := []fakePacket{{
		id: "alpha", base: baseA, checks: []string{"touch " + marker, "test -f alpha.txt", "test -f later.txt"},
		setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
		},
	}}
	runDir, _, _ := fabricateLandRun(t, e, "land-ancestor-base", packets)
	// The run's pin is the target B while the packet's journaled base is A.
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Pin.Head = headB
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := e.run("land", "land-ancestor-base", "--commit")
	if code != 0 {
		t.Fatalf("land exit %d\n%s\n%s", code, stdout, stderr)
	}
	// A real 3-way from A onto B: both sides survive.
	if got, _ := os.ReadFile(filepath.Join(e.repo, "alpha.txt")); string(got) != "A\n" {
		t.Errorf("alpha.txt = %q, want the packet's addition", got)
	}
	if got, _ := os.ReadFile(filepath.Join(e.repo, "later.txt")); string(got) != "later\n" {
		t.Errorf("later.txt = %q, want commit B's file preserved by the 3-way", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("combined verify did not run for base %s vs target HEAD %s", shortSHA(baseA), shortSHA(headB))
	}
	if out := strings.TrimSpace(git(t, e.repo, "status", "--porcelain")); out != "" {
		t.Errorf("checkout dirty after --commit: %q", out)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD~1")); got != headB {
		t.Errorf("HEAD~1 = %s, want the target HEAD %s", got, headB)
	}
}

// TestLandBaseSHAResolution pins the shared rule and the pure selection
// projection: a packet's base is its journaled direct base, else the fallback,
// and the reported base is the one base all packets agree on.
func TestLandBaseSHAResolution(t *testing.T) {
	t.Parallel()

	const baseA, baseB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if got := callBaseSHA(engine.CallState{Direct: &engine.DirectSpecJSON{BaseSHA: baseA}}, baseB); got != baseA {
		t.Errorf("journaled base = %q, want %q", got, baseA)
	}
	for _, cs := range []engine.CallState{{}, {Direct: &engine.DirectSpecJSON{}}} {
		if got := callBaseSHA(cs, baseB); got != baseB {
			t.Errorf("no journaled base: %q, want the fallback %q", got, baseB)
		}
	}
	verify := func(files ...string) *engine.VerifyReceipt {
		return &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, ChangedFiles: files}
	}
	states := []engine.CallState{
		{Path: "main/implement0", Label: "a", Kind: engine.CallKindDirect, Status: engine.StatusOK, RunRef: "h-a", Worktree: "/wt/a",
			Verify: verify("a.txt"), Direct: &engine.DirectSpecJSON{BaseSHA: baseA}},
		{Path: "main/implement1", Label: "b", Kind: engine.CallKindDirect, Status: engine.StatusOK, RunRef: "h-b", Worktree: "/wt/b",
			Verify: verify("b.txt")},
	}
	got, err := selectPackets("", "finished", states, nil, nil, baseB)
	if err != nil {
		t.Fatalf("selectPackets: %v", err)
	}
	if len(got) != 2 || got[0].baseSHA != baseA || got[1].baseSHA != baseB {
		t.Errorf("packet bases = %q/%q, want %q (journaled) and %q (fallback)", got[0].baseSHA, got[1].baseSHA, baseA, baseB)
	}
	if b := sharedPacketBase([]landPacket{{baseSHA: baseA}, {baseSHA: baseA}}, baseB); b != baseA {
		t.Errorf("shared base = %q, want %q", b, baseA)
	}
	if b := sharedPacketBase(got, baseB); b != baseB {
		t.Errorf("mixed bases = %q, want the fallback %q", b, baseB)
	}
}
