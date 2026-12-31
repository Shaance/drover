package engine

import (
	"fmt"
	"slices"

	"go.starlark.net/starlark"
)

// compose_replay.go holds the compose_tree() builtin and its replay path: the
// journal resolution of the receipts, the sidecar lookup and the pack-first
// persistence of a fresh composition.

// composeTree is the compose_tree() builtin: it composes the settled
// implement() packets named by receipts (implement() receipt dicts or
// run_id strings) into one deterministic commit and returns the frozen
// {commit, tree, base, sources} dict. The receipt dicts are read only for
// their run_id: every other field (base, worktree, tree, checks) is resolved
// from the engine's journal, so a script cannot forge a composition input.
func (h *host) composeTree(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("compose_tree() called while the module is loading; call it from main()"))
	}
	if h.r.cfg.DisableComposition {
		return nil, h.r.fail(fmt.Errorf("compose_tree() is disabled for this run (pre-v8 run); compose_tree() needs a v8 run"))
	}
	if h.r.cfg.Compose == nil {
		return nil, h.r.fail(fmt.Errorf("compose_tree() is unavailable: no composer is configured (engine Config.Compose)"))
	}
	if err := h.flowGuard(t, "compose_tree"); err != nil {
		return nil, err
	}
	if len(kwargs) > 0 {
		return nil, h.r.fail(fmt.Errorf("compose_tree: no keyword arguments accepted"))
	}
	if len(args) != 1 {
		return nil, h.r.fail(fmt.Errorf("compose_tree: want exactly one positional argument (receipts), got %d", len(args)))
	}
	seq, ok := asSequence(args[0])
	if !ok {
		return nil, h.r.fail(fmt.Errorf("compose_tree: receipts must be a list or tuple, got %s", args[0].Type()))
	}
	if seq.Len() == 0 {
		return nil, h.r.fail(fmt.Errorf("compose_tree: receipts must be a non-empty list"))
	}
	path := ts(t).next("compose")
	runIDs := make([]string, 0, seq.Len())
	for i := 0; i < seq.Len(); i++ {
		id, err := composeRunID(seq.Index(i), i)
		if err != nil {
			return nil, h.r.fail(err)
		}
		runIDs = append(runIDs, id)
	}
	sources, rootBase, err := h.r.resolveComposeSources(path, runIDs)
	if err != nil {
		return nil, h.r.fail(err)
	}
	return h.r.composeAndReplay(t, path, rootBase, sources)
}

// composeRunID reads one receipts element: either an implement() receipt dict
// carrying a non-empty string "run_id" or a non-empty run_id string itself.
func composeRunID(v starlark.Value, i int) (string, error) {
	switch v := v.(type) {
	case starlark.String:
		if string(v) == "" {
			return "", fmt.Errorf("compose_tree: receipts[%d] is an empty run_id", i)
		}
		return string(v), nil
	case *starlark.Dict:
		idv, found, _ := v.Get(starlark.String("run_id"))
		if !found {
			return "", fmt.Errorf("compose_tree: receipts[%d] is a dict without \"run_id\"; pass an implement() receipt or a run_id string", i)
		}
		id, ok := starlark.AsString(idv)
		if !ok || id == "" {
			return "", fmt.Errorf("compose_tree: receipts[%d] \"run_id\" must be a non-empty string, got %s", i, idv.Type())
		}
		return id, nil
	default:
		return "", fmt.Errorf("compose_tree: receipts[%d] must be an implement() receipt or a run_id string, got %s", i, v.Type())
	}
}

// resolveComposeSources resolves every run_id strictly against the runner's
// authoritative journal index under r.mu: each must name a settled, verified
// direct call (StatusOK with a passing scope-verified receipt carrying a
// TreeOID and a recorded worktree), duplicates are refused, and every source
// must share one common base commit. Nothing here is trusted from the
// script's dicts, so a forged receipt or an arbitrary run_id fails closed.
func (r *runner) resolveComposeSources(path string, runIDs []string) ([]ComposeSource, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// One snapshot of the journal index serves every run_id: a second
	// snapshot mid-loop could observe a sibling's settle and resolve the same
	// herder run under a different key halfway through the resolution.
	keys := r.j.keysSnapshot()
	sources := make([]ComposeSource, 0, len(runIDs))
	seenRun := map[string]bool{}
	seenKey := map[string]bool{}
	rootBase := ""
	for _, id := range runIDs {
		if seenRun[id] {
			return nil, "", fmt.Errorf("compose_tree: duplicate run_id %q", id)
		}
		seenRun[id] = true
		ks, key, ok, err := findSettledDirect(keys, id)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, "", fmt.Errorf("compose_tree: run_id %q is not a settled ok implement() call of this run", id)
		}
		if seenKey[key] {
			return nil, "", fmt.Errorf("compose_tree: duplicate source call %s (run_id %q)", ks.sett.Path, id)
		}
		seenKey[key] = true
		s := ks.sett
		if s.Status != StatusOK || s.Verify == nil || s.Verify.Verdict != "pass" || !s.Verify.ScopeOK || s.Verify.TreeOID == "" || s.Worktree == "" {
			return nil, "", fmt.Errorf("compose_tree: run_id %q (%s) has no verified content (verdict %q, tree %q); compose_tree needs a settled ok implement() packet", id, ks.sett.Path, verdictOf(s.Verify), treeOf(s.Verify))
		}
		base := r.sourceBase(ks)
		if rootBase == "" {
			rootBase = base
		} else if base != rootBase {
			return nil, "", fmt.Errorf("compose_tree: sources must share a common base commit")
		}
		files := slices.Clone(s.Verify.ChangedFiles)
		slices.Sort(files)
		var checks []string
		for _, c := range s.Verify.Checks {
			checks = append(checks, c.Cmd)
		}
		if len(checks) == 0 && ks.disp.Direct != nil {
			checks = slices.Clone(ks.disp.Direct.Checks)
		}
		slices.Sort(checks)
		sources = append(sources, ComposeSource{
			CallPath: s.Path, CallKey: key, Attempt: s.Attempt, HerderRunID: s.RunRef,
			BaseSHA: base, Worktree: s.Worktree, TreeOID: s.Verify.TreeOID,
			ChangedFiles: files, Checks: checks,
		})
	}
	return sources, rootBase, nil
}

// findSettledDirect returns the journal state of the settled direct call
// whose latest settle carries runID. keys is the journal index snapshot
// resolveComposeSources took once for the whole call. Two distinct call keys
// sharing one herder run ID are ambiguous — a herder run belongs to exactly
// one call — so the lookup fails closed instead of picking whichever key the
// map iteration reached first.
func findSettledDirect(keys map[string]keyState, runID string) (keyState, string, bool, error) {
	var match keyState
	var matchKey string
	for key, ks := range keys {
		if ks.disp.Kind != CallKindDirect || !ks.settled() || ks.sett.RunRef != runID {
			continue
		}
		if matchKey != "" && key != matchKey {
			return keyState{}, "", false, fmt.Errorf("compose_tree: two call keys share herder run %q (%s, %s); refusing an ambiguous source", runID, matchKey, key)
		}
		match, matchKey = ks, key
	}
	return match, matchKey, matchKey != "", nil
}

// sourceBase is the base commit a source packet was cut from: the call's
// journaled direct base when it carries one, else the run's configured base.
func (r *runner) sourceBase(ks keyState) string {
	if ks.disp.Direct != nil && ks.disp.Direct.BaseSHA != "" {
		return ks.disp.Direct.BaseSHA
	}
	return r.cfg.BaseSHA
}

func verdictOf(v *VerifyReceipt) string {
	if v == nil {
		return ""
	}
	return v.Verdict
}

func treeOf(v *VerifyReceipt) string {
	if v == nil {
		return ""
	}
	return v.TreeOID
}
