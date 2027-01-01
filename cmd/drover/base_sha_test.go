package main

import (
	"context"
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
	stdout, stderr, code := e.run("land", "land-ancestor-base", "--commit", "--clean")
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
	// --clean re-verifies the worktree against the packet's OWN base A, not
	// the run's pin B: it must clean the packet instead of skipping it.
	if n := e.logCount("clean"); n != 1 {
		t.Errorf("herder clean ran %d times, want 1 for the ancestor-based packet", n)
	}
	if out := strings.TrimSpace(git(t, e.repo, "status", "--porcelain")); out != "" {
		t.Errorf("checkout dirty after --commit: %q", out)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD~1")); got != headB {
		t.Errorf("HEAD~1 = %s, want the target HEAD %s", got, headB)
	}
}

// landForkedRepo builds a repo whose checked-out branch is at commit B, a
// child of commit A, plus commit D on a "side" branch forked from A: A is an
// ancestor of B, D diverged from B.
func landForkedRepo(t *testing.T, e *cliEnv) (baseA, headB, sideD string) {
	t.Helper()
	baseA = strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	branch := strings.TrimSpace(git(t, e.repo, "symbolic-ref", "--short", "HEAD"))
	commit := func(msg, file string) string {
		writeFile(t, filepath.Join(e.repo, file), msg+"\n")
		git(t, e.repo, "add", file)
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", msg)
		return strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	}
	git(t, e.repo, "checkout", "-q", "-b", "side")
	sideD = commit("commit D", "side.txt")
	git(t, e.repo, "checkout", "-q", branch)
	headB = commit("commit B", "later.txt")
	return baseA, headB, sideD
}

// TestLandMixedBaseDrift: with packets cut from different bases, ancestry and
// the reported drift follow the PACKETS' bases, never the run's pin: a
// diverged packet base refuses without --allow-drift and reports diverged
// drift with it, a strict-ancestor packet base reports a fast-forward, and a
// target holding every packet base as an ancestor is not refused for a pin
// that is not one of them.
func TestLandMixedBaseDrift(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, wantDrift string
		args            []string
		// a, b are the packet bases; "" means the run's pinned HEAD.
		a, b string
		// pinBeyondTarget commits C on the checked-out branch after the run's
		// journal was fabricated, moving the pin off the target branch's head.
		pinBeyondTarget bool
		// refuse expects the landing to be refused, naming diverging base
		// rather than composing it.
		refuse string
	}{
		{name: "diverged packet base is refused without --allow-drift",
			args: []string{"--json"}, a: "", b: "side", refuse: "diverged"},
		{name: "diverged packet base composes under --allow-drift", wantDrift: "diverged-allowed",
			args: []string{"--allow-drift", "--json"}, a: "", b: "side"},
		// The packet AT the target's head comes first so ResolveTarget sees no
		// drift and the later strict-ancestor packet is what promotes it.
		{name: "strict ancestor packet base reports fast-forward", wantDrift: "fast-forward",
			args: []string{"--json"}, a: "", b: "A"},
		{name: "target holding every packet base is not refused for a pin beyond it", wantDrift: "fast-forward",
			args: []string{"--into", "at-b", "--json"}, a: "A", b: "B", pinBeyondTarget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			baseA, headB, sideD := landForkedRepo(t, e)
			git(t, e.repo, "branch", "at-b", headB)
			packet := func(id string, base string, file string) fakePacket {
				return fakePacket{id: id, base: base, checks: []string{"true"}, setup: func(t *testing.T, wt string) {
					writeFile(t, filepath.Join(wt, file), "x\n")
				}}
			}
			resolve := map[string]string{"": "", "A": baseA, "B": headB, "side": sideD}
			runDir, _, _ := fabricateLandRun(t, e, "land-mixed", []fakePacket{
				packet("alpha", resolve[tc.a], "alpha.txt"), packet("beta", resolve[tc.b], "beta.txt"),
			})
			if tc.pinBeyondTarget {
				// The run's pin advances past the target branch's head after
				// the calls were journaled: every packet base stays an ancestor
				// of --into at-b while the pin no longer is one.
				writeFile(t, filepath.Join(e.repo, "c.txt"), "c\n")
				git(t, e.repo, "add", "c.txt")
				git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "commit C")
				m, err := readMeta(runDir)
				if err != nil {
					t.Fatal(err)
				}
				m.Pin.Head = strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
				if err := writeMeta(runDir, m); err != nil {
					t.Fatal(err)
				}
			}
			stdout, stderr, code := e.run(append([]string{"land", "land-mixed"}, tc.args...)...)
			if tc.refuse != "" {
				if code != 1 || !strings.Contains(stderr, tc.refuse) || !strings.Contains(stderr, "beta") {
					t.Fatalf("exit %d stderr %q, want exit 1 naming the diverged packet", code, stderr)
				}
				return
			}
			if code != 0 {
				t.Fatalf("land exit %d\n%s", code, stderr)
			}
			var out struct {
				Drift string `json:"drift"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &out); err != nil {
				t.Fatalf("decoding --json output %q: %v", stdout, err)
			}
			if out.Drift != tc.wantDrift {
				t.Errorf("drift = %q, want %q", out.Drift, tc.wantDrift)
			}
		})
	}
}

// TestLandCreateBranchMixedBases: `--into <missing> --create-branch` seeds the
// new branch from the packets' own bases without depending on --packet order.
// With an ancestor/descendant pair the descendant is the only correct parent,
// so listing the ancestor first must land exactly like listing it last; with
// genuinely incomparable bases the landing refuses instead of silently
// inheriting whichever packet came first.
func TestLandCreateBranchMixedBases(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// a, b are the packet bases: "A" is an ancestor of "B", "side" forked
		// from A and diverged from B.
		a, b   string
		refuse string
	}{
		{name: "ancestor/descendant pair lands on the descendant base"},
		{name: "incomparable bases refuse", a: "B", b: "side", refuse: "incomparable bases"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, order := range [][2]string{{"alpha", "beta"}, {"beta", "alpha"}} {
				e := newCLIEnv(t, herdertest.Scenario{})
				baseA, headB, sideD := landForkedRepo(t, e)
				resolve := map[string]string{"A": baseA, "B": headB, "side": sideD}
				baseOf := map[string]string{"alpha": "A", "beta": "B"}
				if tc.a != "" {
					baseOf = map[string]string{"alpha": tc.a, "beta": tc.b}
				}
				packet := func(id, file string) fakePacket {
					return fakePacket{id: id, base: resolve[baseOf[id]], checks: []string{"true"},
						setup: func(t *testing.T, wt string) { writeFile(t, filepath.Join(wt, file), "x\n") }}
				}
				runID := "land-mixed-" + order[0] + "-" + order[1]
				fabricateLandRun(t, e, runID, []fakePacket{packet("alpha", "alpha.txt"), packet("beta", "beta.txt")})
				stdout, stderr, code := e.run("land", runID, "--into", "feature-"+order[0], "--create-branch",
					"--commit", "--packet", order[0], "--packet", order[1])
				if tc.refuse != "" {
					if code != 1 || !strings.Contains(stderr, tc.refuse) {
						t.Fatalf("order %v: exit %d stderr %q, want exit 1 refusing %q", order, code, stderr, tc.refuse)
					}
					continue
				}
				if code != 0 {
					t.Fatalf("order %v: land exit %d\n%s\n%s", order, code, stdout, stderr)
				}
				// The new branch sits on the descendant base B, carries both
				// packets' changes, and leaves the checked-out branch alone.
				target := "refs/heads/feature-" + order[0]
				if anc, err := checkout.IsAncestor(context.Background(), e.repo, headB, target); err != nil || !anc {
					t.Errorf("order %v: %s is not seeded at the descendant base %s (ancestor %v, err %v); the branch was created from the ancestor base instead",
						order, target, headB, anc, err)
				}
				tree := git(t, e.repo, "ls-tree", "--name-only", target)
				for _, f := range []string{"alpha.txt", "beta.txt", "later.txt"} {
					if !strings.Contains(tree, f+"\n") {
						t.Errorf("order %v: %s missing %s; tree:\n%s", order, target, f, tree)
					}
				}
				if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != headB {
					t.Errorf("order %v: checked-out branch moved: %s, want %s", order, got, headB)
				}
			}
		})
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
	m := &meta{Status: "finished", Pin: checkout.Pin{Head: baseB}}
	got, err := selectPackets(m, "", states, newLandedIndex(nil), nil, &composeDAG{m: m})
	if err != nil {
		t.Fatalf("selectPackets: %v", err)
	}
	if len(got) != 2 || got[0].baseSHA != baseA || got[1].baseSHA != baseB {
		t.Errorf("packet bases = %q/%q, want %q (journaled) and %q (fallback)", got[0].baseSHA, got[1].baseSHA, baseA, baseB)
	}
	if b := sharedPacketBase([]landPacket{{rootBase: baseA}, {rootBase: baseA}}, baseB); b != baseA {
		t.Errorf("shared base = %q, want %q", b, baseA)
	}
	if b := sharedPacketBase(got, baseB); b != baseB {
		t.Errorf("mixed bases = %q, want the fallback %q", b, baseB)
	}
}
