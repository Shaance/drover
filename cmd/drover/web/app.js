(() => {
  'use strict';

  const params = new URLSearchParams(location.search);
  const DEMO_MODE = location.protocol === 'file:' || params.get('demo') === '1';

  const STATE_RANK = {
    unresolved: 0, failed: 1, verify_failed: 1, correcting: 2,
    running: 3, queued: 4, ok: 5, schema_null: 6
  };
  const STATE_GLYPH = {
    running: '●', correcting: '◐', ok: '✓', schema_null: '◌',
    failed: '✗', verify_failed: '✗', unresolved: '!', queued: '…'
  };
  const CHECK_SVG = '<svg class="check-svg" viewBox="0 0 12 12" aria-hidden="true"><path d="M2.2 6.3 4.8 8.9 9.8 3.4"/></svg>';

  // ── Plain-English Actor & Activity Translation ───────────────────────────
  function shortActor(call) {
    const m = typeof call?.route === 'string' ? call.route : (call?.route?.model || '');
    if (m.includes('astra')) return 'astra';
    if (m.includes('opus')) return 'opus';
    if (m.includes('flash')) return 'flash';
    if (m.includes('sonnet')) return 'sonnet';
    if (m.includes('codex')) return 'codex';
    return call?.label || 'worker';
  }

  function humanActivity(call) {
    if (!call) return '';
    if (call.state === 'correcting') {
      return call.kind === 'direct' ? 'repairing verification' : 'fixing output format';
    }
    if (call.state === 'queued') return 'waiting for open slot';
    const raw = String(call.last_activity || '').trim();
    const target = call.activity_target || '';
    if (!raw) return 'working';
    const lower = raw.toLowerCase();
    if (lower.includes('read_file') || lower === 'read') return target ? `reading ${target}` : 'reading files';
    if (lower.includes('edit') || lower.includes('write_file')) return target ? `editing ${target}` : 'editing files';
    if (lower.includes('bash') || lower.includes('shell')) return target ? `running ${target}` : 'running checks';
    if (lower.includes('grep') || lower.includes('search')) return target ? `searching ${target}` : 'searching code';
    if (lower.includes('schema.repair')) return 'fixing output format';
    if (lower === 'reasoning' || lower === 'thinking') return target ? `reviewing ${target}` : 'reasoning through changes';
    return target ? `${raw} ${target}` : raw;
  }

  // ── Demo Dataset (Strict Slot Invariant: 8/8 Full While Queued > 0) ──────
  function makeEvalCalls() {
    // 32 total: 20 ok, 7 running, 1 correcting, 4 queued => 8/8 slots full
    const calls = [];
    for (let i = 0; i < 32; i++) {
      const lbl = `H${String(Math.floor(i / 2) + 1).padStart(2, '0')}-${i % 2 ? 'treatment' : 'control'}`;
      const st = i < 20 ? 'ok' : i < 27 ? 'running' : i === 27 ? 'correcting' : 'queued';
      const picks = [
        ['file_system.bash', `eval_case.py --case ${lbl}`],
        ['file_system.read_file', `fixtures/${lbl.toLowerCase()}.md`],
        ['file_system.bash', 'pytest tests/test_principles.py'],
        ['reasoning', 'scoring rubric invariants']
      ];
      const pick = picks[i % picks.length];
      calls.push({
        path: `main/parallel0[${i}]/agent0`,
        key: `ev${String(i).padStart(2, '0')}a4`,
        label: lbl,
        phase: 'solve',
        route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' },
        attempt: 1,
        state: st,
        state_label: st,
        elapsed_s: st === 'queued' ? 14 : st === 'running' ? +(28 + (i - 20) * 5.2).toFixed(1) : st === 'correcting' ? 49 : +(21.5 + ((i * 7.1) % 34)).toFixed(1),
        herder_run_id: st === 'queued' ? '' : `20261228-2344${String(10 + i).padStart(2, '0')}-${(1000 + i * 137).toString(16).slice(0, 4)}`,
        request_id: (st === 'running' || st === 'correcting') ? `req-dc7f-${i}-a1` : '',
        last_activity: st === 'running' ? pick[0] : st === 'correcting' ? 'schema.repair' : '',
        activity_target: st === 'running' ? pick[1] : '',
        quiet_s: st === 'running' ? +(2 + (i % 5) * 2).toFixed(1) : st === 'correcting' ? 9 : null,
        superseded: false,
        tokens: st === 'ok' ? 18400 + ((i * 1913) % 11800) : null,
        cost_usd: st === 'ok' ? 0 : null,
        _tail: st === 'running' ? [
          { ts: '23:49:10', kind: 'think', name: 'reasoning', summary: `Checking benchmark invariant on ${lbl} against frozen fixture.` },
          { ts: '23:49:14', kind: 'tool', name: 'file_system.read_file', summary: `fixtures/${lbl.toLowerCase()}.md`, status: 'ok', duration_ms: 40 },
          { ts: '23:49:19', kind: 'tool', name: 'file_system.bash', summary: `python3 eval_case.py --case ${lbl}`, status: 'running', duration_ms: 6200 },
          { ts: '23:49:25', kind: 'message', name: 'message', summary: 'Fixture passed 6/6 assertions; formatting verdict payload…' }
        ] : st === 'correcting' ? [
          { ts: '23:49:02', kind: 'message', name: 'message', summary: 'Initial output omitted required field `score_delta`.' },
          { ts: '23:49:15', kind: 'think', name: 'reasoning', summary: 'Re-emitting JSON conforming to schema v2 without rerunning tools.' }
        ] : st === 'ok' ? [
          { ts: '23:46:01', kind: 'tool', name: 'file_system.bash', summary: `python3 eval_case.py --case ${lbl}`, status: 'ok', duration_ms: 812 },
          { ts: '23:46:02', kind: 'message', name: 'message', summary: 'Settled ok: score=0.94, latency_ms=812.' }
        ] : [],
        _report: st === 'ok' ? `## Case ${lbl}\n\n- **Outcome:** pass (\`0.94\`)\n- **Assertions:** 6/6 passed` : '',
        _value: st === 'ok' ? { case: lbl, passed: true, score: 0.94, assertions: 6 } : null
      });
    }
    return calls;
  }

  function buildSampleRuns() {
    const ago = (mins) => new Date(Date.now() - mins * 60000).toISOString();
    return {
      '20261228-234851-60c0': {
        meta: {
          run_id: '20261228-234851-60c0',
          title: 'Shipping pipeline tree & multi-run status',
          repo: '/Users/dev/projects/drover',
          repo_name: 'drover',
          script_name: 'ship.star',
          workflow: 'ship',
          status: 'running',
          live: true,
          cap: 8,
          started: ago(9.6),
          pin: { Head: '96ea0b9e3cd5db7aaf87c9c4186c9d0d1d7fc7fd' }
        },
        plan: [
          { name: 'implement', optional: false },
          { name: 'review', optional: false },
          { name: 'fix', optional: true },
          { name: 'recheck', optional: true }
        ],
        snapshot: {
          run_id: '20261228-234851-60c0', script: 'ship.star', status: 'running', alive: true, pid: 41209,
          elapsed_s: 575, slots_used: 2, slots_cap: 8, stalled: false,
          counts: { queued: 0, running: 2, correcting: 0, ok: 1, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 0 },
          recommended_action: 'wait (2 calls running)',
          phases: [
            { name: 'implement', done: 1, seen: 1, failed: 0, queued: 0, complete: true, wall_s: 318 },
            { name: 'review', done: 0, seen: 2, failed: 0, queued: 0, complete: false, wall_s: 257 }
          ],
          calls: [
            {
              path: 'main/parallel0[0]/implement0', key: 'a0192b83', label: 'plan-tree-and-cap8', phase: 'implement',
              route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 318,
              herder_run_id: '20261228-234851-91f0', worktree: '/tmp/wt/91f0',
              superseded: false, tokens: 14220400, cost_usd: 0,
              _tail: [
                { ts: '23:54:04', kind: 'tool', text: 'file_system.bash  go test -race -count=1 ./cmd/drover ./internal/engine' },
                { ts: '23:54:08', kind: 'message', text: 'ok  github.com/Shaance/drover/cmd/drover  3.412s' }
              ],
              _report: '## Implementation Summary\n\nAdded upfront `plan([...])` journal event, raised default `--cap` to 8, and aligned phase columns.',
              _verify: { verdict: 'pass', scope_ok: true, checks: [{ cmd: 'go vet ./...', exit_code: 0, passed: true }, { cmd: 'go test -race -count=1 ./cmd/drover ./internal/engine', exit_code: 0, passed: true }] },
              _value: { status: 'ok', changed_files: ['cmd/drover/render.go', 'cmd/drover/snapshot.go', 'internal/engine/plan.go'] },
              _diff: {
                worktree_source: 'recorded at settle', base_head: '96ea0b9e3cd5db7aaf87c9c4186c9d0d1d7fc7fd',
                files: [{
                  path: 'cmd/drover/snapshot.go', additions: 7, deletions: 0,
                  hunks: [
                    '@@ -148,6 +148,13 @@ type snapshot struct {',
                    ' \tRoutes []string `json:"routes"`',
                    '+\tPlan   []planStage `json:"plan,omitempty"`',
                    ' \tPhases []*phaseView `json:"phases"`',
                    '+type planStage struct {',
                    '+\tName     string `json:"name"`',
                    '+\tOptional bool   `json:"optional,omitempty"`',
                    '+}',
                    ' }'
                  ]
                }],
                untracked: [{
                  path: 'internal/engine/plan.go', kind: 'text', size: 420, truncated: false,
                  content: 'package engine\n\n// PlanStage records one declared pipeline stage.\ntype PlanStage struct {\n\tName     string `json:"name"`\n\tOptional bool   `json:"optional,omitempty"`\n}\n'
                }]
              }
            },
            {
              path: 'main/parallel1[0]/parallel0[0]/agent0', key: 'b8234a10', label: 'review-astra', phase: 'review',
              route: { executor: 'vibe', model: 'gpt-6.3-astra', effort: 'high' }, attempt: 1,
              state: 'running', state_label: 'running', elapsed_s: 257,
              herder_run_id: '20261228-235409-3ac2', last_activity: 'file_system.read_file', activity_target: 'cmd/drover/render.go', quiet_s: 2,
              superseded: false, _linkedWorktreeCall: '20261228-234851-91f0',
              _tail: [
                { ts: '23:55:44', kind: 'hook', name: 'checkpoint', summary: 'Hook builtin:session_start_context continued' },
                { ts: '23:55:49', kind: 'tool', name: 'file_system.read_file', summary: 'Read cmd/drover/render.go:180-260', detail: 'cmd/drover/render.go:180-260 (81 lines)', status: 'ok', duration_ms: 120 },
                { ts: '23:55:56', kind: 'think', name: 'reasoning', summary: 'Verifying display-cell padding on multibyte labels.', detail: 'Verifying display-cell padding on multibyte labels.\n\nWidths come from rune counts in the fallback path; check whether the compact column pads with utf8.RuneCountInString instead of display cells.' },
                { ts: '23:56:01', kind: 'todo', name: 'vibe.todo', summary: 'Plan updated', detail: 'completed Read the review contract\nin_progress Verify display-cell padding\npending Report findings', status: 'ok' },
                { ts: '23:56:04', kind: 'tool', name: 'file_system.bash', summary: "go test -run TestRenderAlign ./cmd/drover", detail: "go test -run TestRenderAlign ./cmd/drover\nok  \tgithub.com/Shaance/drover/cmd/drover\t0.412s", status: 'running', duration_ms: 14200 }
              ]
            },
            {
              path: 'main/parallel1[0]/parallel0[1]/agent0', key: 'c1093d81', label: 'review-opus', phase: 'review',
              route: { executor: 'vibe', model: 'claude-opus-5-5-custom', effort: 'high' }, attempt: 1,
              state: 'running', state_label: 'running', elapsed_s: 257,
              herder_run_id: '20261228-235409-77d1', last_activity: 'reasoning', activity_target: 'internal/engine/journal.go', quiet_s: 24,
              superseded: false, _linkedWorktreeCall: '20261228-234851-91f0',
              _tail: [
                { ts: '23:52:55', kind: 'tool', name: 'file_system.read_file', summary: 'Read internal/engine/journal.go:150-220', status: 'ok', duration_ms: 90 },
                { ts: '23:52:58', kind: 'think', name: 'reasoning', summary: 'Cross-checking resume compatibility with type=plan events.', detail: 'Cross-checking resume compatibility with type=plan events.\n\nA plan event emitted after a settle line must not shift replay keys; the fixed-slot parallel() rule covers it.' }
              ]
            }
          ],
          total_tokens: 14220400, total_cost_usd: 1.84, tokens_partial: true, cost_partial: true
        },
        landed: [], has_result: false, result_json: null
      },

      '20261228-234434-dc7f': {
        meta: {
          run_id: '20261228-234434-dc7f',
          title: 'Calibrating Herder AGENTS.md principles',
          repo: '/Users/dev/projects/herder',
          repo_name: 'herder',
          script_name: 'ab_eval.star',
          workflow: 'ab_eval',
          status: 'running',
          live: true,
          cap: 8,
          started: ago(5.2),
          pin: { Head: '8a41b2c9917e0d41a82e003491c4e9b2f7e0a112' }
        },
        plan: [
          { name: 'solve', optional: false },
          { name: 'score', optional: false },
          { name: 'summarize', optional: true }
        ],
        snapshot: {
          run_id: '20261228-234434-dc7f', script: 'ab_eval.star', status: 'running', alive: true, pid: 98900,
          elapsed_s: 312, slots_used: 8, slots_cap: 8, stalled: false,
          counts: { queued: 4, running: 7, correcting: 1, ok: 20, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 0 },
          recommended_action: 'wait (7 running, 1 correcting, 4 queued)',
          phases: [{ name: 'solve', done: 20, seen: 32, failed: 0, queued: 4, complete: false, wall_s: 312 }],
          calls: makeEvalCalls(), total_tokens: 492100, total_cost_usd: 0, tokens_partial: true, cost_partial: false
        },
        landed: [], has_result: false, result_json: null
      },

      '20261228-231729-680d': {
        meta: {
          run_id: '20261228-231729-680d',
          title: 'Migrating CLI to Kong + human UX',
          repo: '/Users/dev/projects/drover',
          repo_name: 'drover',
          script_name: 'ship.star',
          workflow: 'ship',
          status: 'ok',
          live: false,
          cap: 4,
          started: ago(18),
          finished: ago(12),
          pin: { Head: '060933261d94fbb0c97ad7e63293839b957ea51f' }
        },
        plan: [
          { name: 'implement', optional: false },
          { name: 'review', optional: false },
          { name: 'fix', optional: true },
          { name: 'recheck', optional: true }
        ],
        snapshot: {
          run_id: '20261228-231729-680d', script: 'ship.star', status: 'ok', alive: false, pid: 0,
          elapsed_s: 418, slots_used: 0, slots_cap: 4, stalled: false,
          counts: { queued: 0, running: 0, correcting: 0, ok: 5, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 0 },
          phases: [
            { name: 'implement', done: 1, seen: 1, failed: 0, queued: 0, complete: true, wall_s: 194 },
            { name: 'review', done: 2, seen: 2, failed: 0, queued: 0, complete: true, wall_s: 92 },
            { name: 'fix', done: 1, seen: 1, failed: 0, queued: 0, complete: true, wall_s: 88 },
            { name: 'recheck', done: 1, seen: 1, failed: 0, queued: 0, complete: true, wall_s: 44 }
          ],
          calls: [
            {
              path: 'main/parallel0[0]/implement0', key: '5e7aaafe', label: 'kong-cli-and-human-ux', phase: 'implement',
              route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 194,
              herder_run_id: '20261228-231729-15ba', worktree: '/tmp/wt/15ba', superseded: false, tokens: 29345040, cost_usd: 0,
              _tail: [
                { ts: '23:33:04', kind: 'tool', name: 'file_system.bash', summary: 'go test -race -count=1 ./cmd/drover', status: 'ok', duration_ms: 3412 },
                { ts: '23:33:10', kind: 'message', name: 'message', summary: 'Migrated CLI parsing to Kong v1.17.0 and added compact TTY status.', detail: 'Migrated CLI parsing to Kong v1.17.0 and added compact TTY status.\n\nAll 41 tests pass under -race.' }
              ],
              _report: '## Summary\n\nMigrated `cmd/drover` CLI parsing to Kong v1.17.0 and introduced compact TTY frames.',
              _verify: { verdict: 'pass', scope_ok: true, checks: [{ cmd: 'go vet ./cmd/drover', exit_code: 0, passed: true }, { cmd: 'go test -race -count=1 ./cmd/drover', exit_code: 0, passed: true }] },
              _value: { status: 'ok', scope_ok: true, changed_files: ['cmd/drover/cli.go', 'cmd/drover/ls.go', 'cmd/drover/cli_kong_test.go'] },
              _diff: {
                worktree_source: 'recorded at settle', base_head: '060933261d94fbb0c97ad7e63293839b957ea51f',
                files: [
                  {
                    path: 'cmd/drover/cli.go', additions: 4, deletions: 1,
                    hunks: [
                      '@@ -196,9 +196,12 @@ func preProcessArgs(cmd string, args []string) ([]string, error) {',
                      ' \tseen := map[string]bool{}',
                      ' \tfor _, arg := range args {',
                      '+\t\tif arg == "--" { break }',
                      '-\t\tif !strings.HasPrefix(arg, "--") { continue }',
                      '+\t\tname, ok := canonicalFlagName(cmd, arg)',
                      '+\t\tif !ok { continue }',
                      ' \t\tif seen[name] && !repeatable[name] { return nil, fmt.Errorf("duplicate flag %s", name) }',
                      ' \t\tseen[name] = true',
                      ' \t}',
                      ' \treturn args, nil',
                      ' }'
                    ]
                  },
                  {
                    path: 'cmd/drover/ls.go', additions: 1, deletions: 1,
                    hunks: [
                      '@@ -218,6 +218,8 @@ func printLSRows(w io.Writer, rows []runRow, stripStar bool) {',
                      '-\t\tscript := workflowDisplayName(r.Script)',
                      '+\t\tscript := displayName(r.Script, stripStar)',
                      ' \t\tfmt.Fprintf(w, "%-22s %-18s\\n", r.RunID, oneLine(script, 18))'
                    ]
                  }
                ],
                untracked: [{
                  path: 'cmd/drover/workflows_ux_test.go', kind: 'text', size: 1315, truncated: false,
                  content: 'package main\n\nimport "testing"\n\nfunc TestVerboseRestoresFullDiagnostics(t *testing.T) {\n\t// Exercises -v and --verbose via cmdStatus.\n}\n'
                }]
              }
            },
            {
              path: 'main/parallel1[0]/parallel0[0]/agent0', key: 'ea5600c2', label: 'review-astra', phase: 'review',
              route: { executor: 'vibe', model: 'gpt-6.3-astra', effort: 'high' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 92, herder_run_id: '20261228-233310-d7c3',
              superseded: false, tokens: 2468344, cost_usd: 2.17, _linkedWorktreeCall: '20261228-231729-15ba',
              _tail: [{ ts: '23:38:08', kind: 'message', text: 'Verdict: changes_requested (2 P1 blocking, 2 backlog).' }],
              _findings: [
                { id: 'F1', severity: 'P1', blocking: true, location: 'cmd/drover/cli.go:199-217', summary: 'Short aliases (-w, -v) bypass duplicate-flag rejection in preProcessArgs.' },
                { id: 'F2', severity: 'P1', blocking: true, location: 'cmd/drover/ls.go:224-225', summary: 'printLSRows unconditionally strips .star in non-TTY fallback output.' },
                { id: 'F3', severity: 'P2', blocking: false, location: 'cmd/drover/cli_kong_test.go:75-84', summary: 'Unknown-short-flag test should assert stderr names -z.' },
                { id: 'F4', severity: 'P3', blocking: false, location: 'cmd/drover/render.go:216-236', summary: 'Long labels at 80 cols clip trailing active gloss.' }
              ],
              _report: '## Verdict: changes requested\n\nTwo P1 compatibility regressions need fixes before landing.\n\n| Check | Result |\n| --- | --- |\n| USD validation | Exact-literal validator intact |\n| Help & exit codes | Operational exit 1 and failed-call exit 3 unchanged |',
              _value: { verdict: 'changes_requested', findings_count: 4, blocking: 2 }
            },
            {
              path: 'main/parallel1[0]/parallel0[1]/agent0', key: 'e9c88a71', label: 'review-opus', phase: 'review',
              route: { executor: 'vibe', model: 'claude-opus-5-5-custom', effort: 'high' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 81, herder_run_id: '20261228-233310-181f',
              superseded: false, tokens: 1560749, cost_usd: 6.52, _linkedWorktreeCall: '20261228-231729-15ba',
              _tail: [{ ts: '23:37:04', kind: 'message', text: 'Verdict: approve_with_notes (1 P2 backlog).' }],
              _findings: [{ id: 'F1', severity: 'P2', blocking: false, location: 'cmd/drover/cli.go:127-143', summary: 'Subcommand --help repeats root description.' }],
              _report: '## Verdict: approve with notes\n\nNo blocking regressions found.',
              _value: { verdict: 'approve', findings_count: 1, blocking: 0 }
            },
            {
              path: 'main/parallel2[0]/implement0', key: '431a5b78', label: 'fix-kong-cli', phase: 'fix',
              route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 88, herder_run_id: '20261228-233810-b43f',
              worktree: '/tmp/wt/b43f', superseded: false, tokens: 2712881, cost_usd: 0,
              _tail: [{ ts: '23:44:07', kind: 'message', text: 'Fixed F1 and F2; race suite green.' }],
              _report: '## Fix Summary\n\nNormalized short aliases and added `stripStar` parameter.',
              _verify: { verdict: 'pass', scope_ok: true, checks: [{ cmd: 'go test -race -count=1 ./cmd/drover', exit_code: 0, passed: true }] },
              _value: { status: 'ok', addressed: ['F1', 'F2'] },
              _diff: {
                worktree_source: 'recorded at settle', base_head: '060933261d94fbb0c97ad7e63293839b957ea51f',
                files: [{
                  path: 'cmd/drover/cli.go', additions: 4, deletions: 1,
                  hunks: [
                    '@@ -196,6 +196,9 @@ func preProcessArgs(cmd string, args []string) ([]string, error) {',
                    '-\t\tif !strings.HasPrefix(arg, "--") { continue }',
                    '+\t\tcanon := canonicalShortOrLong(cmd, arg)',
                    '+\t\tif canon == "" { continue }',
                    '+\t\tseen[canon] = true'
                  ]
                }],
                untracked: []
              }
            },
            {
              path: 'main/parallel3[0]/parallel0[0]/agent0', key: '23bb11ca', label: 'recheck-astra', phase: 'recheck',
              route: { executor: 'vibe', model: 'gpt-6.3-astra', effort: 'high' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 44, herder_run_id: '20261228-234407-45c3',
              superseded: false, tokens: 762888, cost_usd: 0.73, _linkedWorktreeCall: '20261228-233810-b43f',
              _tail: [{ ts: '23:46:14', kind: 'message', text: 'Verdict: approve — F1 and F2 verified resolved.' }],
              _findings: [],
              _report: '## Recheck Verdict: approve\n\nBoth P1 blocking findings resolved.',
              _value: { verdict: 'approve', findings: [] }
            }
          ],
          total_tokens: 36849902, total_cost_usd: 9.42, tokens_partial: false, cost_partial: false
        },
        landed: [{ packet_id: 'fix-kong-cli', commit: '96ea0b9e3cd5db7aaf87c9c4186c9d0d1d7fc7fd', target_ref: 'refs/heads/master', landed_at: ago(12), status: 'landed' }],
        has_result: true,
        result_json: {
          ready: ['kong-cli-and-human-ux'], blocked: [], overlaps: [],
          packets: [{
            id: 'kong-cli-and-human-ux', status: 'ready', fixed: true,
            blocking_findings: [], backlog_findings: [{ id: 'F3', severity: 'P2', blocking: false, location: 'cmd/drover/cli_kong_test.go:75', summary: 'Unknown-short-flag test should assert stderr names -z.' }],
            missing_members: [], inconsistent_members: [],
            initial_receipt: { status: 'ok', changed_files: ['cmd/drover/cli.go', 'cmd/drover/ls.go', 'cmd/drover/cli_kong_test.go'] },
            final_receipt: { status: 'ok', changed_files: ['cmd/drover/cli.go', 'cmd/drover/ls.go', 'cmd/drover/cli_kong_test.go'] }
          }]
        },
        result_loaded: true
      },

      '20261228-232116-1ba8': {
        meta: {
          run_id: '20261228-232116-1ba8',
          title: 'Reviewing composable Starlark spec',
          repo: '/Users/dev/projects/drover',
          repo_name: 'drover',
          script_name: 'council.star',
          workflow: 'council',
          status: 'ok',
          live: false,
          cap: 4,
          started: ago(42),
          finished: ago(35),
          pin: { Head: '060933261d94fbb0c97ad7e63293839b957ea51f' }
        },
        plan: [{ name: 'review', optional: false }, { name: 'challenge', optional: true }],
        snapshot: {
          run_id: '20261228-232116-1ba8', script: 'council.star', status: 'ok', alive: false, pid: 0,
          elapsed_s: 418, slots_used: 0, slots_cap: 4, stalled: false,
          counts: { queued: 0, running: 0, correcting: 0, ok: 2, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 0 },
          phases: [{ name: 'review', done: 2, seen: 2, failed: 0, queued: 0, complete: true, wall_s: 418 }],
          calls: [
            {
              path: 'main/parallel0[0]/agent0', key: '28aa6d31', label: 'gpt-6.3-astra', phase: 'review',
              route: { executor: 'vibe', model: 'gpt-6.3-astra', effort: 'high' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 418, herder_run_id: '20261228-232116-150c',
              superseded: false, tokens: 3260552, cost_usd: 2.99,
              _tail: [{ ts: '23:28:14', kind: 'message', text: 'Emitted 3 structured findings (2 P1 blocking, 1 P2 backlog).' }],
              _findings: [
                { id: 'F1', severity: 'P1', blocking: true, location: 'SPEC.md:10,42', summary: 'Version-gate journals using new persisted plan features before resume mutates metadata.' },
                { id: 'F2', severity: 'P1', blocking: true, location: 'SPEC.md:37-42', summary: 'Pin complete module graph by canonical origin-qualified identities.' },
                { id: 'F3', severity: 'P2', blocking: false, location: 'SPEC.md:19-31', summary: 'Use display-cell widths instead of rune counts for TTY padding.' }
              ],
              _report: '## Design Review: Composable Starlark\n\nIdentified blocking invariants around journal compatibility and module freezing.',
              _value: { verdict: 'changes_requested', findings_count: 3 }
            },
            {
              path: 'main/parallel0[1]/agent0', key: '99661d57', label: 'claude-opus-5-5-custom', phase: 'review',
              route: { executor: 'vibe', model: 'claude-opus-5-5-custom', effort: 'high' }, attempt: 1,
              state: 'ok', state_label: 'ok', elapsed_s: 260, herder_run_id: '20261228-232116-0a56',
              superseded: false, tokens: 2397499, cost_usd: 9.85,
              _tail: [{ ts: '23:25:37', kind: 'message', text: 'Found 1 P0 concurrency hazard in unfrozen Starlark globals.' }],
              _findings: [{ id: 'F1', severity: 'P0', blocking: true, location: 'internal/engine/host.go:129-146', summary: 'Unfrozen shared Starlark globals race under parallel goroutines.' }],
              _report: '## Design Review: Concurrency Boundaries\n\nFreeze module globals before sharing across goroutines.',
              _value: { verdict: 'changes_requested', findings_count: 1 }
            }
          ],
          total_tokens: 5658051, total_cost_usd: 12.84, tokens_partial: false, cost_partial: false
        },
        landed: [], has_result: true,
        result_json: {
          gate: { status: 'block', blocking: ['C1', 'C2', 'C3'], backlog: ['C4'], refuted: [], unchecked: [] },
          members: [
            { model: 'gpt-6.3-astra', status: 'ok', verdict: 'changes_requested', counts: { p0: 0, p1: 2, p2: 1 }, consistent: true, artifact: null },
            { model: 'claude-opus-5-5-custom', status: 'ok', verdict: 'changes_requested', counts: { p0: 1, p1: 0, p2: 0 }, consistent: true, artifact: null }
          ],
          findings: [
            { author: 'gpt-6.3-astra', cid: 'C1', id: 'F1', severity: 'P1', location: 'SPEC.md:10,42', summary: 'Version-gate journals using new persisted plan features before resume mutates metadata.', blocking: true, gate: 'block', survives: true },
            { author: 'gpt-6.3-astra', cid: 'C2', id: 'F2', severity: 'P1', location: 'SPEC.md:37-42', summary: 'Pin complete module graph by canonical origin-qualified identities.', blocking: true, gate: 'block', survives: true },
            { author: 'claude-opus-5-5-custom', cid: 'C3', id: 'F1', severity: 'P0', location: 'internal/engine/host.go:129-146', summary: 'Unfrozen shared Starlark globals race under parallel goroutines.', blocking: true, gate: 'block', survives: true },
            { author: 'gpt-6.3-astra', cid: 'C4', id: 'F3', severity: 'P2', location: 'SPEC.md:19-31', summary: 'Use display-cell widths instead of rune counts for TTY padding.', blocking: false, gate: 'backlog', survives: true }
          ]
        },
        result_loaded: true
      },

      '20261228-221438-a10a': {
        meta: {
          run_id: '20261228-221438-a10a',
          title: 'Adding partial token ledger accounting',
          repo: '/Users/dev/projects/drover',
          repo_name: 'drover',
          script_name: 'ship.star',
          workflow: 'ship',
          status: 'error',
          live: false,
          cap: 4,
          started: ago(110),
          finished: ago(106),
          pin: { Head: '41c8810aa9e10023c84a2f7e904d211b9081ff12' }
        },
        plan: [
          { name: 'implement', optional: false },
          { name: 'review', optional: false },
          { name: 'fix', optional: true },
          { name: 'recheck', optional: true }
        ],
        snapshot: {
          run_id: '20261228-221438-a10a', script: 'ship.star', status: 'error', alive: false, pid: 0,
          elapsed_s: 204, slots_used: 0, slots_cap: 4, stalled: false,
          counts: { queued: 0, running: 0, correcting: 0, ok: 0, schema_null: 0, failed: 0, verify_failed: 1, unresolved: 0 },
          recommended_action: 'inspect failed verification worktree: drover status 20261228-221438-a10a',
          phases: [{ name: 'implement', done: 0, seen: 1, failed: 1, queued: 0, complete: false, wall_s: 204 }],
          calls: [{
            path: 'main/parallel0[0]/implement0', key: 'vf01', label: 'usage-ledger-v2', phase: 'implement',
            route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1,
            state: 'verify_failed', state_label: 'verify failed', elapsed_s: 204,
            herder_run_id: '20261228-221438-f901', worktree: '/tmp/wt/f901',
            error: 'check failed (exit 1): go test -race -count=1 ./internal/engine — TestUsagePartialTotals',
            superseded: false, tokens: 8140200, cost_usd: 0,
            _verify: {
              verdict: 'fail', scope_ok: false,
              changed_files: ['internal/engine/usage.go', 'internal/engine/usage_test.go', 'docs/notes.md'],
              out_of_scope: ['docs/notes.md'],
              checks: [{ cmd: 'go vet ./...', exit_code: 0, passed: true }, { cmd: 'go test -race -count=1 ./internal/engine', exit_code: 1, passed: false, output: '--- FAIL: TestUsagePartialTotals (0.02s)\n    usage_test.go:88: expected TokensPartial=true\nFAIL\nFAIL\tgithub.com/Shaance/drover/internal/engine\t0.412s' }]
            },
            _tail: [
              { ts: '22:17:58', kind: 'tool', name: 'file_system.bash', summary: 'go test -race -count=1 ./internal/engine', detail: 'go test -race -count=1 ./internal/engine\n--- FAIL: TestUsagePartialTotals (0.02s)\n    usage_test.go:88: expected TokensPartial=true', status: 'error', duration_ms: 4180 },
              { ts: '22:18:02', kind: 'error', name: 'verification', summary: 'FAIL: TestUsagePartialTotals — expected TokensPartial=true', detail: 'exit 1\n--- FAIL: TestUsagePartialTotals (0.02s)\n    usage_test.go:88: expected TokensPartial=true', status: 'error' }
            ],
            _report: '## Verification Failure\n\n`TestUsagePartialTotals` failed under `-race`; worktree preserved.'
          }],
          total_tokens: 8140200, total_cost_usd: 0, tokens_partial: false, cost_partial: false
        },
        landed: [], has_result: false, result_json: null
      },

      '20261228-234252-418d': {
        meta: {
          run_id: '20261228-234252-418d',
          title: 'Running sandbox benchmark baseline',
          repo: '/Users/dev/projects/sandbox',
          repo_name: 'sandbox',
          script_name: 'ab_eval.star',
          workflow: 'ab_eval',
          status: 'orphaned',
          live: false,
          cap: 8,
          started: ago(165),
          pin: { Head: '8a41b2c9917e0d41a82e003491c4e9b2f7e0a112' }
        },
        plan: [{ name: 'solve', optional: false }, { name: 'score', optional: false }],
        snapshot: {
          run_id: '20261228-234252-418d', script: 'ab_eval.star', status: 'orphaned', alive: false, pid: 0,
          elapsed_s: 91, slots_used: 0, slots_cap: 8, stalled: false,
          counts: { queued: 0, running: 0, correcting: 0, ok: 6, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 1 },
          recommended_action: 'herder status req-418d-04-a1 (1 call interrupted mid-launch)',
          phases: [{ name: 'solve', done: 6, seen: 7, failed: 1, queued: 0, complete: false, wall_s: 88 }],
          calls: [
            { path: 'main/parallel0[4]/agent0', key: 'orph4', label: 'H03-control', phase: 'solve', route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1, state: 'unresolved', state_label: 'interrupted', elapsed_s: 12, request_id: 'req-418d-04-a1', superseded: false, error: 'drover exited mid-launch before herder returned run_ref' },
            { path: 'main/parallel0[0]/agent0', key: 'orph0', label: 'H01-control', phase: 'solve', route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1, state: 'ok', state_label: 'ok', elapsed_s: 31.4, herder_run_id: '20261228-234253-aa10', superseded: false, tokens: 21400, cost_usd: 0 }
          ],
          total_tokens: 85100, total_cost_usd: 0, tokens_partial: false, cost_partial: false
        },
        landed: [], has_result: false, result_json: null
      }
    };
  }

  // ── Application State & Formatters ───────────────────────────────────────
  const state = {
    view: 'overview', runId: null, runs: DEMO_MODE ? buildSampleRuns() : {},
    phaseFilter: null, swarmMode: 'table', swarmFilter: 'all',
    filters: { q: '', status: 'all' },
    simRunning: DEMO_MODE, conn: DEMO_MODE ? 'live' : 'connecting',
    prevStageStatus: new Map(), prevHeartbeat: new Map(),
    justDoneStages: new Set(), swappedHeartbeats: new Set(),
    liveCache: new Map(), diffCounts: new Map(), sse: null,
    limits: null, limitsLoaded: false,
    drawer: {
      open: false, mode: 'call', callKey: null, tab: 'tail', resultTab: 'summary',
      tailRaw: false, findingFilter: 'all', highlightFile: null, diffRenderKey: null,
      activityFilter: 'activity', activityOpen: new Set(), planOpen: false
    }
  };

  const esc = (s) => String(s ?? '').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
  // oneLine collapses whitespace so every timeline row stays one moving line.
  const oneLine = (s, max) => {
    const flat = String(s ?? '').replace(/\s+/g, ' ').trim();
    const n = max || 120;
    return flat.length > n ? `${flat.slice(0, n - 1)}…` : flat;
  };
  const fmtTok = (n, p) => n == null ? '—' : (n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e3 ? (n / 1e3).toFixed(1) + 'k' : String(n)) + (p ? '+' : '') + ' tok';
  const fmtUSD = (v, p) => v == null ? '—' : '$' + v.toFixed(2) + (p ? '+' : '');

  function fmtDur(s) {
    if (s == null || isNaN(s)) return '—';
    s = Math.max(0, Math.round(s));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60), r = s % 60;
    return m < 60 ? (r ? `${m}m${String(r).padStart(2, '0')}s` : `${m}m`) : `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`;
  }

  function fmtRel(iso) {
    if (!iso) return '—';
    const d = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
    if (d < 60) return 'just now';
    if (d < 3600) return `${Math.floor(d / 60)}m ago`;
    if (d < 86400) return `${Math.floor(d / 3600)}h ago`;
    return `${Math.floor(d / 86400)}d ago`;
  }

  function badgeClass(st) {
    if (st === 'running' || st === 'live') return 'b-live';
    if (st === 'ok' || st === 'landed') return 'b-ok';
    if (st === 'correcting' || st === 'orphaned' || st === 'interrupted') return 'b-warn';
    if (st === 'failed' || st === 'verify_failed' || st === 'unresolved' || st === 'error') return 'b-fail';
    return 'b-muted';
  }

  function runTitle(run) {
    const m = run?.meta || {};
    if (m.title) return m.title;
    const wf = m.workflow || (m.script_name || 'run').replace(/\.star$/, '');
    const repo = m.repo_name || (m.repo ? m.repo.split('/').pop() : '');
    return repo ? `${wf} on ${repo}` : wf;
  }

  function toast(msg) {
    const el = document.getElementById('toast');
    el.textContent = msg;
    el.classList.add('show');
    clearTimeout(toast._t);
    toast._t = setTimeout(() => el.classList.remove('show'), 1800);
  }

  function copyText(text, label) {
    if (navigator.clipboard) navigator.clipboard.writeText(text).catch(() => {});
    toast(`Copied ${label || text}`);
  }

  function computeStages(run) {
    const phases = run?.snapshot?.phases || run?.summary?.phases || [];
    const byName = Object.fromEntries(phases.map((p) => [p.name, p]));
    const plan = run?.plan?.length ? run.plan : phases.map((p) => ({ name: p.name, optional: false }));
    let lastIdx = -1;
    plan.forEach((st, i) => { if (byName[st.name]) lastIdx = i; });
    return plan.map((st, i) => {
      const p = byName[st.name];
      let status = 'pending';
      if (p) status = p.failed > 0 ? 'failed' : p.complete ? 'done' : 'active';
      else if (st.optional && (i < lastIdx || (!run.meta.live && run.meta.status === 'ok'))) status = 'skipped';
      return { name: st.name, optional: !!st.optional, status, done: p ? p.done : 0, seen: p ? p.seen : 0, failed: p ? p.failed : 0, queued: p ? p.queued : 0, wall_s: p ? p.wall_s : null };
    });
  }

  function detectMotionTransitions() {
    state.justDoneStages.clear();
    state.swappedHeartbeats.clear();
    Object.values(state.runs).forEach((run) => {
      const id = run.meta.run_id;
      computeStages(run).forEach((st) => {
        const key = `${id}:${st.name}`;
        const prev = state.prevStageStatus.get(key);
        if (prev && prev !== 'done' && st.status === 'done') state.justDoneStages.add(key);
        state.prevStageStatus.set(key, st.status);
      });
      if (run.meta.live) {
        const hb = buildHeartbeatText(run).key;
        const prev = state.prevHeartbeat.get(id);
        if (prev && prev !== hb) state.swappedHeartbeats.add(id);
        state.prevHeartbeat.set(id, hb);
      }
    });
  }

  function positionIndicator(container, indSel, actSel, instant = false) {
    if (!container) return;
    const ind = container.querySelector(indSel);
    const active = container.querySelector(actSel);
    if (!ind || !active) return;
    if (instant) ind.classList.add('no-anim');
    ind.style.width = `${active.offsetWidth}px`;
    ind.style.transform = `translateX(${active.offsetLeft}px)`;
    if (instant) {
      ind.getBoundingClientRect();
      ind.classList.remove('no-anim');
    }
  }

  // ── Live Localhost HTTP API + SSE ────────────────────────────────────────
  function normalizeRunSummary(row) {
    const prev = state.runs[row.run_id];
    const meta = {
      run_id: row.run_id, title: row.title || prev?.meta?.title || '',
      repo: row.repo || prev?.meta?.repo || '',
      repo_name: row.repo_name || (row.repo ? row.repo.split('/').pop() : ''),
      script_name: row.script || prev?.meta?.script_name || '',
      workflow: row.workflow || (row.script || '').replace(/\.star$/, ''),
      status: row.status, live: !!row.live, started: row.started, finished: row.finished,
      pin: prev?.meta?.pin || { Head: '' }
    };
    // Only a finished run that stays finished in the same incarnation may
    // reuse the previously loaded detail snapshot. A live run, or one that
    // just transitioned live -> finished, always takes the overview row's
    // fresh fields (phases, counts, elapsed, stall, active_call — absence
    // included) as authoritative.
    const keepDetail = !row.live && !prev?.meta?.live && Boolean(prev?.snapshot?.calls?.length) &&
      prev?.meta?.started === row.started && prev?.meta?.finished === row.finished;
    const sameFinish = !row.live && row.status === 'ok' && prev?.meta?.started === row.started && prev?.meta?.finished === row.finished && prev?.result_loaded;
    const snapshot = row.live
      ? {
          ...(prev?.snapshot || {}),
          run_id: row.run_id, script: row.script, status: row.status, alive: true,
          elapsed_s: row.elapsed_s ?? 0, slots_used: row.slots_used ?? 0, slots_cap: row.slots_cap ?? 0,
          counts: { queued: row.queued ?? 0, running: row.running ?? 0, correcting: row.correcting ?? 0, ok: row.done ?? 0, failed: row.failed ?? 0, verify_failed: 0, unresolved: 0, schema_null: 0 },
          stalled: !!row.stalled, stall_age_s: row.stall_age_s ?? 0, phases: row.phases || [],
          active_call: row.active_call || null,
          calls: prev?.snapshot?.calls || [],
          total_tokens: row.total_tokens ?? null, total_cost_usd: row.total_cost_usd ?? null
        }
      : keepDetail
        ? {
            ...prev.snapshot, status: row.status, alive: false,
            elapsed_s: row.elapsed_s ?? 0, stalled: !!row.stalled, stall_age_s: row.stall_age_s ?? 0,
            phases: row.phases || [], active_call: null
          }
        : {
            run_id: row.run_id, script: row.script, status: row.status, alive: false,
            elapsed_s: row.elapsed_s ?? 0, slots_used: 0, slots_cap: 0,
            counts: { queued: 0, running: 0, correcting: 0, ok: row.done ?? 0, failed: row.failed ?? 0, verify_failed: 0, unresolved: 0, schema_null: 0 },
            stalled: !!row.stalled, stall_age_s: row.stall_age_s ?? 0, phases: row.phases || [], calls: [],
            active_call: null,
            total_tokens: null, total_cost_usd: null
          };
    return {
      meta, plan: row.plan || prev?.plan || [], snapshot,
      landed: row.landed || prev?.landed || [],
      has_result: row.has_result ?? prev?.has_result ?? (row.status === 'ok' && !row.live),
      result_json: sameFinish ? prev.result_json : null,
      result_loaded: sameFinish,
      summary: row
    };
  }

  async function apiGet(url) {
    const res = await fetch(url, { headers: { Accept: 'application/json' } });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    return res.json();
  }

  // loadLimitsFromAPI reads the read-only /api/limits projection: the cached
  // gateway limits plus the live per-model slot pool. A failure leaves the
  // strip empty instead of failing the page.
  async function loadLimitsFromAPI() {
    try {
      state.limits = await apiGet('/api/limits');
    } catch {
      state.limits = null;
    }
    state.limitsLoaded = true;
  }

  async function loadRunsFromAPI() {
    if (!state.limitsLoaded) await loadLimitsFromAPI();
    const data = await apiGet('/api/runs');
    const next = {};
    (data.runs || []).forEach((row) => { next[row.run_id] = normalizeRunSummary(row); });
    state.runs = next;
    detectMotionTransitions();
    renderTopbar();
    if (state.view === 'overview') renderOverview();
  }

  async function loadRunDetailFromAPI(id) {
    const payload = await apiGet(`/api/runs/${encodeURIComponent(id)}`);
    if (!payload.meta.repo_name && payload.meta.repo) payload.meta.repo_name = payload.meta.repo.split('/').pop();
    const prev = state.runs[id];
    if (prev && prev.result_loaded && !payload.meta.live && payload.meta.status === 'ok' && prev.meta?.started === payload.meta.started && prev.meta?.finished === payload.meta.finished) {
      payload.result_json = prev.result_json;
      payload.result_loaded = true;
    }
    state.runs[id] = payload;
    detectMotionTransitions();
    renderTopbar();
    if (state.view === 'run' && state.runId === id) {
      document.title = `${runTitle(payload)} · drover`;
      renderRunDetail();
    }
  }

  // tabCacheKey returns the shared liveCache key for a call's report/json
  // data. Both tabs read the same /report endpoint, so they share one key.
  // attempt and state are part of the key so an in-flight call refreshes
  // automatically upon settlement (state changes => new key => refetch).
  function tabCacheKey(runId, c, tab) {
    const sel = c.herder_run_id || c.path;
    const effective = (tab === 'json') ? 'report' : tab;
    return `${runId}:${sel}:${c.attempt}:${c.state}:${effective}`;
  }

  async function loadCallTabFromAPI(run, call, tab) {
    const sel = encodeURIComponent(call.herder_run_id || call.path);
    const base = `/api/runs/${encodeURIComponent(run.meta.run_id)}/calls/${sel}`;
    const cacheKey = tabCacheKey(run.meta.run_id, call, tab);
    if (tab !== 'tail' && state.liveCache.has(cacheKey)) return state.liveCache.get(cacheKey);
    try {
      const url = tab === 'tail' ? `${base}/tail?lines=120` : tab === 'diff' ? `${base}/diff` : `${base}/report`;
      const data = await apiGet(url);
      state.liveCache.set(cacheKey, data);
      return data;
    } catch (err) {
      return { error: err.message };
    }
  }

  function connectSSE() {
    if (DEMO_MODE) return;
    if (state.sse) { state.sse.close(); state.sse = null; }
    const q = new URLSearchParams();
    if (state.view === 'run' && state.runId) q.set('run', state.runId);
    if (state.drawer.open && state.drawer.mode === 'call' && state.drawer.callKey) {
      const c = state.runs[state.runId]?.snapshot?.calls?.find((x) => x.key === state.drawer.callKey);
      if (c) q.set('call', c.herder_run_id || c.path);
    }
    const es = new EventSource(`/api/events${q.toString() ? '?' + q.toString() : ''}`);
    state.sse = es;
    es.onopen = () => { state.conn = 'live'; renderTopbar(); };
    es.onerror = () => { state.conn = 'reconnecting'; renderTopbar(); };
    es.addEventListener('runs', (e) => {
      try {
        const p = JSON.parse(e.data), next = {};
        (Array.isArray(p) ? p : p.runs || []).forEach((row) => { next[row.run_id] = normalizeRunSummary(row); });
        state.runs = next;
        detectMotionTransitions();
        renderTopbar();
        if (state.view === 'overview') renderOverview({ preserveSearchFocus: true });
        refreshLimitsStrip();
      } catch {}
    });
    es.addEventListener('snapshot', (e) => {
      try {
        const p = JSON.parse(e.data), id = p?.meta?.run_id || state.runId;
        if (!id) return;
        const prev = state.runs[id];
        if (prev && prev.result_loaded && !p.meta?.live && p.meta?.status === 'ok' && prev.meta?.started === p.meta?.started && prev.meta?.finished === p.meta?.finished) {
          p.result_json = prev.result_json;
          p.result_loaded = true;
        }
        state.runs[id] = p;
        detectMotionTransitions();
        renderTopbar();
        if (state.view === 'run' && state.runId === id) {
          renderRunDetail();
          if (state.drawer.open && state.drawer.mode === 'call') {
            const c = p?.snapshot?.calls?.find((x) => x.key === state.drawer.callKey);
            if (c && state.drawer.tab !== 'tail' && !state.liveCache.has(tabCacheKey(id, c, state.drawer.tab))) {
              loadCallTabFromAPI(p, c, state.drawer.tab).then(() => {
                if (state.drawer.open && state.drawer.callKey === c.key) renderDrawer();
              });
            }
            renderDrawer({ fromSSE: true });
          }
        }
      } catch {}
    });
    es.addEventListener('tail', (e) => {
      try {
        if (state.drawer.open && state.drawer.tab === 'tail' && state.drawer.callKey) {
          const c = state.runs[state.runId]?.snapshot?.calls?.find((x) => x.key === state.drawer.callKey);
          if (c) state.liveCache.set(tabCacheKey(state.runId, c, 'tail'), JSON.parse(e.data));
          renderDrawer({ fromSSE: true });
        }
      } catch {}
    });
  }

  // ── Topbar ───────────────────────────────────────────────────────────────
  function renderTopbar() {
    const liveCount = Object.values(state.runs).filter((r) => r.meta.live).length;
    const pill = document.getElementById('liveCountPill');
    const sep = document.getElementById('crumbSep');
    const crumb = document.getElementById('crumbTitle');
    const simBtn = document.getElementById('simToggle');
    const dot = document.getElementById('connDot');
    const label = document.getElementById('connLabel');

    if (state.view === 'overview') {
      sep.hidden = true;
      crumb.hidden = true;
      pill.hidden = liveCount === 0;
      if (liveCount > 0) pill.innerHTML = `<span class="dot dot-live"></span>${liveCount} live`;
    } else {
      pill.hidden = true;
      sep.hidden = false;
      crumb.hidden = false;
      crumb.textContent = state.runs[state.runId] ? runTitle(state.runs[state.runId]) : state.runId;
    }

    simBtn.hidden = !DEMO_MODE;
    if (DEMO_MODE) {
      simBtn.classList.toggle('running', state.simRunning);
      simBtn.setAttribute('aria-pressed', String(state.simRunning));
      simBtn.textContent = state.simRunning ? '⏸ Pause' : '▶ Simulate';
    }

    if (DEMO_MODE && !state.simRunning) { dot.className = 'pulse-dot paused'; label.textContent = 'Paused'; }
    else if (state.conn === 'reconnecting') { dot.className = 'pulse-dot reconnecting'; label.textContent = 'Reconnecting'; }
    else { dot.className = 'pulse-dot'; label.textContent = 'Live'; }
  }

  // ── Overview ─────────────────────────────────────────────────────────────
  // leadHeartbeatCall mirrors the server's leadActiveCall: a live overview row
  // carries the lead in-flight call as summary.active_call, so the card has a
  // real heartbeat before the run's snapshot has ever loaded.
  function leadHeartbeatCall(run) {
    // On the overview the /api/runs row is authoritative: its active_call (or
    // its absence) is fresher than any cached detail snapshot's calls, so a
    // settled call can never show as still running there.
    const summaryCall = run?.summary?.active_call || null;
    if (state.view === 'overview' && run?.summary) return summaryCall;
    const calls = run?.snapshot?.calls || [];
    const live = calls.filter((c) => !c.superseded && (c.state === 'running' || c.state === 'correcting'));
    const correcting = live.filter((c) => c.state === 'correcting');
    if (correcting.length) return correcting[0];
    return live.sort((a, b) => (b.elapsed_s || 0) - (a.elapsed_s || 0))[0] || summaryCall || null;
  }

  function buildHeartbeatText(run) {
    const s = run.snapshot;
    if (s.stalled) {
      // A missing stall_age_s omits the duration rather than printing a dash.
      const age = s.stall_age_s;
      const dur = age > 0 ? fmtDur(age) : '';
      return { tone: 'warn', key: 'stalled', html: `<span class="heartbeat-actor">Stalled</span> — no progress${dur ? ` for ${esc(dur)}` : ''}` };
    }
    const lead = leadHeartbeatCall(run);
    if (!lead) {
      const done = (s.phases || []).reduce((a, p) => a + p.done, 0);
      const seen = (s.phases || []).reduce((a, p) => a + p.seen, 0);
      return { tone: 'live', key: `settled-${done}-${seen}`, html: `${done}/${seen} settled` };
    }
    const actor = shortActor(lead), verb = humanActivity(lead);
    const quiet = lead.quiet_s != null ? `${fmtDur(lead.quiet_s)} ago` : 'active';
    return {
      tone: lead.quiet_s != null && lead.quiet_s >= 180 ? 'warn' : 'live',
      key: `${actor}:${verb}`,
      html: `<span class="heartbeat-actor">${esc(actor)}</span> · ${esc(verb)} · <span class="heartbeat-time num">${esc(quiet)}</span>`
    };
  }

  function renderStepper(run) {
    return `<div class="stepper" aria-label="Pipeline stages">${computeStages(run).map((st) => {
      const pct = st.seen > 0 ? Math.min(1, st.done / st.seen) : 0;
      const justDone = state.justDoneStages.has(`${run.meta.run_id}:${st.name}`);
      const nodeInner = st.status === 'done' ? CHECK_SVG : st.status === 'active' ? '<span class="dot dot-live"></span>' : st.status === 'failed' ? '×' : '';
      const sub = st.status === 'active' && st.seen > 0 ? `${st.done}/${st.seen}`
        : st.status === 'done' && st.wall_s ? fmtDur(st.wall_s)
        : st.status === 'failed' ? 'failed'
        : st.optional && st.status === 'pending' ? 'if needed' : '';
      return `
        <div class="step ${st.status}">
          <div class="step-track">
            <span class="step-node ${justDone ? 'just-done' : ''}">${nodeInner}</span>
            <span class="step-connector"><span class="step-connector-fill" style="--pct:${(0.18 + pct * 0.72).toFixed(2)}"></span></span>
          </div>
          <div class="step-meta">
            <div class="step-name">${esc(st.name)}</div>
            ${sub ? `<div class="step-sub num">${esc(sub)}</div>` : ''}
            ${st.status === 'active' && st.seen > 1 ? `<div class="step-prog-bar"><div class="step-prog-fill" style="transform:scaleX(${Math.max(0.06, pct).toFixed(3)})"></div></div>` : ''}
          </div>
        </div>`;
    }).join('')}</div>`;
  }

  function renderStageDots(run) {
    const stages = computeStages(run);
    return `<div class="stage-dots" aria-label="Stages">${stages.map((st, idx) => {
      const tip = st.seen > 0 ? `${st.name}: ${st.done}/${st.seen}` : `${st.name}: ${st.status}`;
      const line = idx < stages.length - 1 ? `<span class="sdot-line ${st.status === 'done' ? 'done' : ''}"></span>` : '';
      return `<span class="sdot-wrap"><span class="sdot ${st.status}" title="${esc(tip)}"></span>${line}</span>`;
    }).join('')}</div>`;
  }

  function renderOutcome(run) {
    const s = run.snapshot;
    const phaseDone = (s.phases || []).reduce((a, p) => a + p.done, 0);
    const phaseSeen = (s.phases || []).reduce((a, p) => a + p.seen, 0);
    const done = phaseSeen > 0 ? phaseDone : (run.summary?.done ?? s.counts?.ok ?? 0);
    const seen = phaseSeen > 0 ? phaseSeen : (run.summary?.seen ?? done);
    const failed = (s.counts?.failed || 0) + (s.counts?.verify_failed || 0) + (s.counts?.unresolved || 0);
    if (run.landed?.length) return '<span class="outcome-cell outcome-ok">landed</span>';
    if (run.meta.status === 'interrupted' || run.meta.status === 'orphaned') {
      const label = run.meta.status === 'orphaned' ? 'orphaned' : 'interrupted';
      return `<span class="outcome-cell outcome-warn">${failed > 0 ? `!${failed} ` : ''}${label}</span>`;
    }
    if (failed > 0 || run.meta.status === 'error') {
      const label = run.meta.status === 'ok' ? 'partial / failed' : 'failed';
      return `<span class="outcome-cell outcome-fail">!${Math.max(1, failed)} ${label}</span>`;
    }
    if (seen === 0 && done === 0) return '<span class="outcome-cell outcome-ok">ok</span>';
    return `<span class="outcome-cell outcome-ok num">${done}/${seen || done}</span>`;
  }

  function filterRecentRuns() {
    const q = state.filters.q.trim().toLowerCase();
    const runFailed = (r) => {
      const s = r.snapshot;
      return (s?.counts?.failed || 0) + (s?.counts?.verify_failed || 0) + (s?.counts?.unresolved || 0);
    };
    return Object.values(state.runs).filter((r) => {
      if (r.meta.live) return false;
      const failed = runFailed(r);
      if (state.filters.status === 'ok' && (r.meta.status !== 'ok' || failed > 0)) return false;
      if (state.filters.status === 'failed' && !['error', 'failed', 'orphaned', 'interrupted'].includes(r.meta.status) && !(r.meta.status === 'ok' && failed > 0)) return false;
      return !q || `${runTitle(r)} ${r.meta.workflow} ${r.meta.repo_name}`.toLowerCase().includes(q);
    });
  }

  function renderRecentRowsHTML(list) {
    if (!list.length) return '<tr class="empty-row"><td colspan="5">No runs match this filter.</td></tr>';
    return list.map((r) => `
      <tr data-open-run="${esc(r.meta.run_id)}" tabindex="0">
        <td>
          <div class="run-row-title">${esc(runTitle(r))}</div>
          <div class="meta-tag"><span class="wf">${esc(r.meta.workflow)}</span><span>·</span><span>${esc(r.meta.repo_name)}</span></div>
        </td>
        <td>${renderStageDots(r)}</td>
        <td>${renderOutcome(r)}</td>
        <td class="col-right muted-cell num">${fmtDur(r.snapshot.elapsed_s)}</td>
        <td class="col-right rel-cell">${fmtRel(r.meta.finished || r.meta.started)}</td>
      </tr>`).join('');
  }

  function wireRunOpeners(root) {
    root.querySelectorAll('[data-open-run]').forEach((el) => {
      el.addEventListener('click', () => openRun(el.dataset.openRun));
      if (el.tagName === 'TR') {
        el.addEventListener('keydown', (e) => {
          if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openRun(el.dataset.openRun); }
        });
      }
    });
  }

  // visibleLimitRows keeps only models that are actually busy: active flock
  // slots or a live 429 cooldown. An idle pool renders nothing at all.
  function visibleLimitRows() {
    const rows = state.limits?.models || [];
    return rows.filter((m) => (m.active_slots || 0) > 0 || (m.cooldown_s || 0) > 0);
  }

  // refreshLimitsStrip re-reads /api/limits after a runs tick and repaints the
  // overview only when the strip's content actually changed, so SSE stays
  // quiet while the slot pool is idle.
  async function refreshLimitsStrip() {
    if (state.view !== 'overview') return;
    const before = renderSlotsStrip();
    await loadLimitsFromAPI();
    if (state.view !== 'overview') return;
    if (renderSlotsStrip() !== before) renderOverview({ preserveSearchFocus: true });
  }

  function renderSlotsStrip() {
    const rows = visibleLimitRows();
    if (!rows.length) return '';
    const items = rows.map((m) => {
      const cap = m.max_concurrent > 0 ? m.max_concurrent : '∞';
      const rpm = m.rpm_limit > 0 ? `${m.rpm_limit} RPM` : '';
      const cooldown = m.cooldown_s > 0 ? `<span class="slot-flag warn">${esc(m.cooldown_s)}s cooldown</span>` : '';
      const r429 = m.recent_429s > 0 ? `<span class="slot-flag fail">${esc(m.recent_429s)} × 429</span>` : '';
      return `<span class="slot-chip ${m.cooldown_s > 0 ? 'cooling' : ''}">
        <span class="slot-model">${esc(m.model)}</span>
        <span class="slot-count num">${esc(m.active_slots)}/${esc(cap)}</span>
        ${rpm ? `<span class="slot-rpm num">${esc(rpm)}</span>` : ''}
        ${cooldown}${r429}
      </span>`;
    }).join('');
    return `<section class="slots-strip" aria-label="Model slots">${items}</section>`;
  }

  function renderOverview(opts = {}) {
    const app = document.getElementById('app');
    const prevFocus = opts.preserveSearchFocus && document.activeElement?.id === 'fSearch';
    const selStart = prevFocus ? document.activeElement.selectionStart : null;
    const live = Object.values(state.runs).filter((r) => r.meta.live);
    const filtered = filterRecentRuns();

    const liveHTML = live.length ? `
      <section class="live-section" aria-label="Live runs">
        <div class="section-header">
          <div class="section-label">Active <span class="count-chip num">${live.length}</span></div>
        </div>
        <div class="live-grid">
          ${live.map((r) => {
            const s = r.snapshot, hb = buildHeartbeatText(r);
            const swapped = state.swappedHeartbeats.has(r.meta.run_id);
            const queued = s.counts?.queued || 0;
            const showQueue = queued > 0 && s.slots_cap > 0 && s.slots_used >= s.slots_cap;
            return `
              <button class="live-card ${s.stalled ? 'stalled' : ''}" type="button" data-open-run="${esc(r.meta.run_id)}">
                <div class="lc-head">
                  <div class="lc-title-wrap">
                    <h2 class="lc-title">${esc(runTitle(r))}</h2>
                    <div class="meta-tag"><span class="wf">${esc(r.meta.workflow)}</span><span>·</span><span>${esc(r.meta.repo_name)}</span></div>
                  </div>
                  <span class="lc-timer num">${fmtDur(s.elapsed_s)}</span>
                </div>
                ${renderStepper(r)}
                <div class="lc-foot">
                  <span class="heartbeat-line">
                    <span class="dot ${hb.tone === 'warn' ? 'dot-warn' : 'dot-live'}"></span>
                    <span class="heartbeat-text ${swapped ? 'swap' : ''}">${hb.html}</span>
                  </span>
                  <span class="lc-foot-right">
                    ${showQueue ? `<span class="queue-badge num">${queued} queued</span>` : ''}
                  </span>
                </div>
              </button>`;
          }).join('')}
        </div>
      </section>` : '';

    const recentHTML = `
      <section aria-label="Recent runs">
        <div class="section-header">
          <div class="section-label">Recent <span class="count-chip num">${filtered.length}</span></div>
        </div>
        <div class="recent-toolbar">
          <input class="search-input" id="fSearch" type="search" placeholder="Search runs…" value="${esc(state.filters.q)}" aria-label="Search recent runs">
          <div class="seg-pill" id="fStatus" role="tablist" aria-label="Filter by outcome">
            <span class="seg-indicator" aria-hidden="true"></span>
            ${[['all', 'All'], ['ok', 'OK'], ['failed', 'Failed']].map(([k, lbl]) =>
              `<button class="seg-item ${state.filters.status === k ? 'active' : ''}" type="button" role="tab" aria-selected="${state.filters.status === k}" data-st="${k}">${lbl}</button>`
            ).join('')}
          </div>
        </div>
        <div class="recent-card">
          <table class="recent-table">
            <thead>
              <tr>
                <th>Run</th>
                <th>Stages</th>
                <th>Outcome</th>
                <th class="col-right">Duration</th>
                <th class="col-right">When</th>
              </tr>
            </thead>
            <tbody>${renderRecentRowsHTML(filtered)}</tbody>
          </table>
        </div>
      </section>`;

    app.innerHTML = renderSlotsStrip() + liveHTML + recentHTML;
    wireRunOpeners(app);

    const search = document.getElementById('fSearch');
    if (search) {
      search.addEventListener('input', (e) => { state.filters.q = e.target.value; updateRecentRowsOnly(); });
      if (prevFocus) { search.focus(); if (selStart != null) search.setSelectionRange(selStart, selStart); }
    }

    const seg = document.getElementById('fStatus');
    positionIndicator(seg, '.seg-indicator', '.seg-item.active', true);
    seg?.querySelectorAll('.seg-item').forEach((btn) => {
      btn.addEventListener('click', () => {
        if (state.filters.status === btn.dataset.st) return;
        state.filters.status = btn.dataset.st;
        seg.querySelectorAll('.seg-item').forEach((b) => {
          const on = b.dataset.st === state.filters.status;
          b.classList.toggle('active', on);
          b.setAttribute('aria-selected', String(on));
        });
        positionIndicator(seg, '.seg-indicator', '.seg-item.active', false);
        updateRecentRowsOnly();
      });
    });
  }

  function updateRecentRowsOnly() {
    const filtered = filterRecentRuns();
    const tbody = document.querySelector('.recent-table tbody');
    const chip = document.querySelector('section[aria-label="Recent runs"] .count-chip');
    if (chip) chip.textContent = String(filtered.length);
    if (!tbody) return;
    tbody.innerHTML = renderRecentRowsHTML(filtered);
    wireRunOpeners(tbody);
  }

  // ── Run Detail ───────────────────────────────────────────────────────────
  function renderRunDetail() {
    const r = state.runs[state.runId];
    if (!r) return;
    const s = r.snapshot, stages = computeStages(r);
    const done = (s.phases || []).reduce((a, p) => a + p.done, 0);
    const seen = (s.phases || []).reduce((a, p) => a + p.seen, 0);
    const showAction = ['orphaned', 'error'].includes(r.meta.status) ||
      (s.counts?.unresolved || 0) > 0 || (s.counts?.verify_failed || 0) > 0 || s.stalled;
    const visible = state.phaseFilter ? stages.filter((st) => st.name === state.phaseFilter) : stages;

    const app = document.getElementById('app');
    app.innerHTML = `
      <section class="detail-header">
        <div class="dh-top">
          <div>
            <div class="dh-title-line">
              <h1 class="dh-title">${esc(runTitle(r))}</h1>
              <span class="badge ${badgeClass(r.meta.status)}">${r.meta.live ? '<span class="dot dot-live"></span>' : ''}${esc(r.meta.status)}</span>
            </div>
            <div class="dh-sub">
              <span class="meta-tag"><span class="wf">${esc(r.meta.workflow)}</span><span>·</span><span>${esc(r.meta.repo_name)}</span></span>
              ${r.meta.pin?.Head ? `<span class="mono" style="color:var(--ink-3)">${esc(r.meta.pin.Head.slice(0, 7))}</span>` : ''}
              <button class="copy-id-btn" id="copyRunId" type="button" title="Copy run ID for drover land / resume">${esc(r.meta.run_id)} ⧉</button>
            </div>
          </div>
          <div class="dh-actions">
            ${r.has_result ? '<button class="btn btn-primary" id="openRunResult" type="button">Result JSON</button>' : ''}
          </div>
        </div>
        <div class="dh-stats num">
          <div class="dh-stat"><span class="dh-stat-label">Elapsed</span><span class="dh-stat-val">${fmtDur(s.elapsed_s)}</span></div>
          <div class="dh-stat"><span class="dh-stat-label">Calls</span><span class="dh-stat-val">${done} / ${seen}</span>${r.meta.live ? `<span class="dh-stat-sub">${s.counts?.running || 0} running${s.counts?.correcting ? ` · ${s.counts.correcting} correcting` : ''}${s.counts?.queued ? ` · ${s.counts.queued} queued` : ''}</span>` : ''}</div>
          ${s.slots_cap > 0 && r.meta.live ? `<div class="dh-stat"><span class="dh-stat-label">Slots</span><span class="dh-stat-val">${s.slots_used} / ${s.slots_cap}</span></div>` : ''}
          ${s.total_tokens != null ? `<div class="dh-stat"><span class="dh-stat-label">Tokens</span><span class="dh-stat-val">${fmtTok(s.total_tokens, s.tokens_partial)}</span></div>` : ''}
          ${s.total_cost_usd > 0 ? `<div class="dh-stat"><span class="dh-stat-label">Spend</span><span class="dh-stat-val">${fmtUSD(s.total_cost_usd, s.cost_partial)}</span></div>` : ''}
        </div>
        ${r.landed?.length ? `<div class="callout ok"><span><strong>Landed</strong> on <code class="mono">${esc(r.landed[0].target_ref)}</code> at <code class="mono">${esc(r.landed[0].commit ? r.landed[0].commit.slice(0, 7) : 'staged')}</code></span>${r.landed[0].commit ? '<button class="btn" id="copyCommit" type="button">Copy SHA</button>' : ''}</div>` : ''}
        ${showAction ? `<div class="callout warn"><span class="mono" style="font-size:12px">${esc(s.recommended_action)}</span><button class="btn" id="copyRec" type="button">Copy command</button></div>` : ''}
      </section>
      <div class="detail-grid">
        <aside class="plan-rail" aria-label="Pipeline stages">
          <div class="plan-rail-head">
            <span>Pipeline</span>
            ${state.phaseFilter ? '<button class="link-btn" id="resetPhase" type="button">All</button>' : ''}
          </div>
          <div class="plan-list">
            ${stages.map((st) => {
              const g = st.status === 'done' ? CHECK_SVG : st.status === 'active' ? '●' : st.status === 'failed' ? '×' : '';
              const m = st.seen > 0 ? `${st.done}/${st.seen}` : st.optional ? 'optional' : 'pending';
              return `
                <button class="plan-btn ${st.status} ${state.phaseFilter === st.name ? 'selected' : ''}" type="button" data-phase="${esc(st.name)}">
                  <span class="plan-btn-left">
                    <span class="plan-dot ${st.status}">${g}</span>
                    <span class="plan-name">${esc(st.name)}</span>
                  </span>
                  <span class="plan-meta num">${esc(m)}</span>
                </button>`;
            }).join('')}
          </div>
        </aside>
        <div class="phases-stack">${visible.map((st) => renderPhaseCard(r, st)).join('')}</div>
      </div>`;

    document.getElementById('copyRunId')?.addEventListener('click', () => copyText(r.meta.run_id, 'run ID'));
    document.getElementById('copyCommit')?.addEventListener('click', () => copyText(r.landed[0].commit || 'staged', 'commit SHA'));
    document.getElementById('copyRec')?.addEventListener('click', () => copyText(`drover status ${r.meta.run_id}`, 'CLI command'));
    document.getElementById('openRunResult')?.addEventListener('click', () => openRunResultDrawer(r));
    document.getElementById('resetPhase')?.addEventListener('click', () => { state.phaseFilter = null; renderRunDetail(); });
    app.querySelectorAll('[data-phase]').forEach((b) => b.addEventListener('click', () => { state.phaseFilter = state.phaseFilter === b.dataset.phase ? null : b.dataset.phase; renderRunDetail(); }));
    app.querySelectorAll('[data-open-call]').forEach((el) => el.addEventListener('click', () => openCallDrawer(r, el.dataset.openCall)));
    app.querySelectorAll('[data-swarm-filter]').forEach((b) => b.addEventListener('click', () => { state.swarmFilter = b.dataset.swarmFilter; renderRunDetail(); }));
    app.querySelectorAll('[data-swarm-mode]').forEach((b) => b.addEventListener('click', () => { state.swarmMode = b.dataset.swarmMode; renderRunDetail(); }));
    app.querySelectorAll('.swarm-seg').forEach((seg) => positionIndicator(seg, '.seg-indicator', '.seg-item.active', true));
  }

  function renderPhaseCard(r, st) {
    const calls = (r.snapshot.calls || []).filter((c) => (c.phase || '(default)') === st.name && !c.superseded)
      .sort((a, b) => ((STATE_RANK[a.state] ?? 9) - (STATE_RANK[b.state] ?? 9)) || a.path.localeCompare(b.path));
    const tone = st.status === 'done' ? 'b-ok' : st.status === 'active' ? 'b-live' : st.status === 'failed' ? 'b-fail' : 'b-muted';
    let body = '';
    if (!calls.length) {
      body = `<div class="phase-empty">${st.status === 'skipped' ? 'Optional stage skipped.' : st.optional ? 'Runs only if needed.' : 'Waiting for prior stage.'}</div>`;
    } else if (calls.length > 8) {
      const openN = calls.filter((c) => ['running', 'correcting', 'queued'].includes(c.state)).length;
      const okN = calls.filter((c) => c.state === 'ok' || c.state === 'schema_null').length;
      const shown = calls.filter((c) => state.swarmFilter === 'open' ? ['running', 'correcting', 'queued'].includes(c.state) : state.swarmFilter === 'ok' ? (c.state === 'ok' || c.state === 'schema_null') : true);
      const bar = `
        <div class="swarm-bar">
          <div class="seg-pill swarm-seg">
            <span class="seg-indicator" aria-hidden="true"></span>
            <button class="seg-item ${state.swarmFilter === 'all' ? 'active' : ''}" type="button" data-swarm-filter="all">All (${calls.length})</button>
            <button class="seg-item ${state.swarmFilter === 'open' ? 'active' : ''}" type="button" data-swarm-filter="open">In flight (${openN})</button>
            <button class="seg-item ${state.swarmFilter === 'ok' ? 'active' : ''}" type="button" data-swarm-filter="ok">Done (${okN})</button>
          </div>
          <div class="seg-pill swarm-seg">
            <span class="seg-indicator" aria-hidden="true"></span>
            <button class="seg-item ${state.swarmMode === 'table' ? 'active' : ''}" type="button" data-swarm-mode="table">Table</button>
            <button class="seg-item ${state.swarmMode === 'cards' ? 'active' : ''}" type="button" data-swarm-mode="cards">Cards</button>
          </div>
        </div>`;
      body = state.swarmMode === 'table'
        ? bar + `<table class="worker-table"><thead><tr><th>Worker</th><th>State</th><th>Activity</th><th class="col-right">Elapsed</th></tr></thead><tbody>${shown.map((c) => {
            const sel = state.drawer.open && state.drawer.callKey === c.key;
            const act = (c.state === 'running' || c.state === 'correcting') ? `${humanActivity(c)} · ${fmtDur(c.quiet_s)} ago` : c.state === 'queued' ? 'waiting for slot' : 'done';
            const diag = verifyDiagHTML(c, 'row');
            return `<tr class="${sel ? 'selected' : ''}" data-open-call="${esc(c.key)}"><td style="font-weight:580">${esc(c.label)}</td><td><span class="badge ${badgeClass(c.state)}">${STATE_GLYPH[c.state]} ${esc(c.state_label || c.state)}</span></td><td style="color:var(--ink-2)">${esc(act)}</td><td class="col-right mono num">${fmtDur(c.elapsed_s)}</td></tr>`
              + (diag ? `<tr class="diag-row"><td colspan="4">${diag}</td></tr>` : '');
          }).join('')}</tbody></table>`
        : bar + `<div class="worker-grid">${shown.map(renderWorkerCard).join('')}</div>`;
    } else {
      body = `<div class="worker-grid">${calls.map(renderWorkerCard).join('')}</div>`;
    }
    return `
      <section class="phase-card">
        <div class="phase-head">
          <div class="phase-head-left">
            <span class="badge ${tone}">${esc(st.status)}</span>
            <span class="phase-title">${esc(st.name)}</span>
          </div>
          <div class="phase-head-right num">
            ${st.seen > 0 ? `<span>${st.done}/${st.seen}</span>` : ''}
            ${st.wall_s ? `<span>${fmtDur(st.wall_s)}</span>` : ''}
          </div>
        </div>
        ${body}
      </section>`;
  }

  // callVerify reads the verification receipt off a call: the live snapshot's
  // projected field, or the demo fixtures' _verify.
  function callVerify(c) {
    return c?.verify || c?._verify || null;
  }

  // outputTail bounds a failing check's captured output to its last bytes so
  // a huge log cannot flood the drawer; the full string stays in the JSON tab.
  function outputTail(s, cap = 4000) {
    const t = String(s ?? '');
    return t.length > cap ? `…${t.slice(t.length - cap)}` : t;
  }

  // verifyDiagHTML renders a verify_failed call's receipt as visible
  // diagnostics: the out-of-scope files (or the empty-scope verdict) and every
  // failing check with its exit badge. Shown on worker rows/cards and at the
  // top of the drawer's Report tab, so a failure reads without opening JSON.
  function verifyDiagHTML(c, variant = 'card', verifyOverride = null) {
    const v = c.state === 'verify_failed' ? (verifyOverride || callVerify(c)) : null;
    if (!v) return '';
    const oos = v.out_of_scope || [];
    // A timeout is its own verdict: render the timeout callout, never an
    // "out of scope" inference from an absent diff.
    if (v.verdict === 'timeout') {
      const err = c.error ? `<div class="vd-check"><span class="wrap-anywhere">${esc(c.error)}</span><span class="badge b-fail">timeout</span></div>` : '<div class="vd-check"><span class="wrap-anywhere">verification timed out</span><span class="badge b-fail">timeout</span></div>';
      return `<div class="vd-block ${variant === 'card' ? 'vd-card' : ''}">${err}</div>`;
    }
    const failed = (v.checks || []).filter((ch) => !ch.passed);
    // Only an explicit out_of_scope list names files; otherwise the receipt's
    // own error is the honest message (an absent changed_files proves nothing).
    const scope = oos.length
      ? `<div class="vd-scope"><span class="vd-label">Out of scope</span>${oos.map((f) => `<code>${esc(f)}</code>`).join('')}</div>`
      : !v.scope_ok
        ? `<div class="vd-scope"><span class="vd-label">Scope check failed</span>${c.error ? `<span class="wrap-anywhere">${esc(c.error)}</span>` : ''}</div>`
        : '';
    if (!scope && !failed.length) return '';
    const checks = failed.map((ch) => {
      const badge = ch.exit_code == null ? 'killed' : `exit ${ch.exit_code}`;
      // A failing check's captured output (additive CheckResult.output): the
      // drawer gets a bounded, wrapped tail block; cards and rows get a
      // one-line preview so the callout stays glanceable.
      const out = typeof ch.output === 'string' ? ch.output.trim() : '';
      const tail = out
        ? variant === 'drawer'
          ? `<pre class="vd-output">${esc(outputTail(out))}</pre>`
          : `<div class="vd-output-line">${esc(oneLine(out, 160))}</div>`
        : '';
      return `<div class="vd-check"><span class="wrap-anywhere">✗ ${esc(ch.cmd)}</span><span class="badge b-fail">${esc(badge)}</span></div>${tail}`;
    }).join('');
    return `<div class="vd-block ${variant === 'card' ? 'vd-card' : ''}">${scope}${checks}</div>`;
  }

  function renderWorkerCard(c) {
    const sel = state.drawer.open && state.drawer.callKey === c.key;
    const fl = c.state === 'running' || c.state === 'correcting';
    const qw = fl && c.quiet_s != null && c.quiet_s >= 180;
    const hb = fl
      ? (qw ? `<span class="dot dot-warn"></span> quiet for ${fmtDur(c.quiet_s)}` : `<span class="dot dot-live"></span> ${esc(humanActivity(c))} · ${fmtDur(c.quiet_s)} ago`)
      : c.state === 'queued' ? 'waiting for open slot'
      : c._findings?.length ? `${c._findings.length} findings${c._findings.filter((f) => f.blocking).length ? ` · <strong style="color:var(--fail)">${c._findings.filter((f) => f.blocking).length} blocking</strong>` : ''}`
      : c.worktree ? 'worktree diff ready' : 'settled';
    // The receipt's diag block already names the failing checks and scope, so
    // the raw error callout only renders when no diag exists: side by side
    // they would print the same failing command twice.
    const diag = verifyDiagHTML(c);
    return `
      <button class="worker-card state-${esc(c.state)} ${sel ? 'selected' : ''}" type="button" data-open-call="${esc(c.key)}">
        <div class="wc-top">
          <span class="wc-label">${esc(c.label || c.path)}</span>
          <span class="badge ${badgeClass(c.state)}">${STATE_GLYPH[c.state]} ${esc(c.state_label || c.state)}</span>
        </div>
        <div class="wc-mid num">
          <span>${esc(c.route?.model || '')}${c.route?.effort ? ` · ${esc(c.route.effort)}` : ''}</span>
          <span style="font-weight:600;color:var(--ink)">${fmtDur(c.elapsed_s)}</span>
        </div>
        ${c.error && !diag ? `<div class="wc-error">${esc(c.error)}</div>` : ''}
        ${diag}
        <div class="wc-bottom">
          <span class="wc-hb ${qw ? 'quiet-warn' : ''}">${hb}</span>
        </div>
      </button>`;
  }

  // ── Slide-Over Worker Drawer ─────────────────────────────────────────────
  function openCallDrawer(run, callKey, forceTab) {
    const c = (run.snapshot.calls || []).find((x) => x.key === callKey);
    if (!c) return;
    const def = (c.state === 'running' || c.state === 'correcting') ? 'tail' : c._findings?.length ? 'report' : c._diff ? 'diff' : 'report';
    const wasOpen = state.drawer.open;
    state.drawer = { ...state.drawer, open: true, mode: 'call', callKey, highlightFile: null, tab: forceTab || def, diffRenderKey: null, activityRenderKey: null, activityOpen: new Set() };
    renderRunDetail();
    renderDrawer({ instantTab: !wasOpen });
    if (!DEMO_MODE) {
      connectSSE();
      loadCallTabFromAPI(run, c, state.drawer.tab).then(() => {
        if (state.drawer.open && state.drawer.callKey === callKey) renderDrawer();
      });
    }
  }

  async function openRunResultDrawer(run) {
    const id = run.meta.run_id;
    state.drawer = { ...state.drawer, open: true, mode: 'run-result', callKey: null, resultTab: 'summary' };
    renderDrawer({ instantTab: true });
    if (!DEMO_MODE && !state.runs[id]?.result_loaded) {
      try {
        const res = await apiGet(`/api/runs/${encodeURIComponent(id)}/result`);
        const cur = state.runs[id] || run;
        cur.result_json = res;
        cur.result_loaded = true;
        state.runs[id] = cur;
        renderDrawer();
      } catch (err) {
        document.getElementById('drawerBody').innerHTML = `<div class="phase-empty">Could not load result.json (${esc(err.message)}).</div>`;
      }
    }
  }

  function closeDrawer() {
    if (!state.drawer.open) return;
    state.drawer.open = false;
    document.getElementById('drawer').classList.remove('open');
    document.getElementById('drawerBackdrop').classList.remove('open');
    document.getElementById('drawer').setAttribute('aria-hidden', 'true');
    if (state.view === 'run') renderRunDetail();
    if (!DEMO_MODE) connectSSE();
  }

  function renderDrawer(opts = {}) {
    if (!state.drawer.open) return;
    const drawerEl = document.getElementById('drawer');
    drawerEl.classList.add('open');
    document.getElementById('drawerBackdrop').classList.add('open');
    drawerEl.setAttribute('aria-hidden', 'false');
    const r = state.runs[state.runId];
    if (!r) return;
    const tabsEl = document.getElementById('drawerTabs');
    const body = document.getElementById('drawerBody');

    if (state.drawer.mode === 'run-result') {
      document.getElementById('drawerBadges').innerHTML = '<span class="badge b-ok">result.json</span>';
      document.getElementById('drawerTitle').textContent = runTitle(r);
      document.getElementById('drawerMeta').innerHTML = `<span>${esc(r.meta.run_id)}</span>`;
      tabsEl.style.display = 'none';
      if (!r.result_loaded) { body.innerHTML = '<div class="phase-empty">Loading result.json…</div>'; return; }
      const schema = resultSchema(r.result_json);
      if (!schema) state.drawer.resultTab = 'json';
      const pills = schema ? `
        <div class="seg-pill res-tab-pill" role="tablist" aria-label="Result view">
          ${[['summary', 'Summary'], ['json', 'Raw JSON']].map(([k, l]) =>
            `<button class="seg-item ${state.drawer.resultTab === k ? 'active' : ''}" type="button" role="tab" aria-selected="${state.drawer.resultTab === k}" data-result-tab="${k}">${l}</button>`
          ).join('')}
        </div>` : '';
      const showSummary = schema && state.drawer.resultTab === 'summary';
      let summaryHTML = '';
      if (showSummary) {
        // A malformed or unfamiliar result must never break the drawer: fall
        // back to Raw JSON when the summary renderer throws.
        try {
          summaryHTML = renderResultSummary(schema, r.result_json);
        } catch {
          state.drawer.resultTab = 'json';
          summaryHTML = `<div class="json-tree">${renderJsonNode('result', r.result_json, true)}</div>`;
        }
      } else {
        summaryHTML = `<div class="json-tree">${renderJsonNode('result', r.result_json, true)}</div>`;
      }
      body.innerHTML = `
        <div class="res-toolbar">
          <span style="font-size:12px;color:var(--ink-2)">Persisted run output</span>
          ${pills}
          <button class="btn" id="copyJsonBtn" type="button">Copy JSON</button>
        </div>
        ${summaryHTML}`;
      document.getElementById('copyJsonBtn')?.addEventListener('click', () => copyText(JSON.stringify(r.result_json, null, 2), 'result.json'));
      body.querySelectorAll('[data-result-tab]').forEach((b) => b.addEventListener('click', () => {
        state.drawer.resultTab = b.dataset.resultTab;
        renderDrawer({ instantTab: true });
      }));
      return;
    }

    tabsEl.style.display = 'flex';
    const c = (r.snapshot.calls || []).find((x) => x.key === state.drawer.callKey);
    if (!c) return;
    document.getElementById('drawerBadges').innerHTML = `
      <span class="badge ${badgeClass(c.state)}">${STATE_GLYPH[c.state]} ${esc(c.state_label || c.state)}</span>
      <span class="badge b-muted">${esc(c.phase)}</span>`;
    document.getElementById('drawerTitle').textContent = c.label || c.path;
    document.getElementById('drawerMeta').innerHTML = `
      <span>${esc(c.route?.model || '')}${c.route?.effort ? ` · ${esc(c.route.effort)}` : ''}</span>
      <span>·</span>
      <span class="num">${fmtDur(c.elapsed_s)}</span>
      ${c.tokens != null ? `<span>·</span><span class="num">${fmtTok(c.tokens)}</span>` : ''}
      ${c.cost_usd > 0 ? `<span>·</span><span class="num">${fmtUSD(c.cost_usd)}</span>` : ''}
      ${c.herder_run_id ? `<span>·</span><button class="copy-id-btn" id="copyHerder" type="button">${esc(c.herder_run_id)} ⧉</button>` : ''}`;
    document.getElementById('copyHerder')?.addEventListener('click', () => copyText(c.herder_run_id, 'herder run ID'));

    const hasDiff = DEMO_MODE ? (!!c._diff || !!c._linkedWorktreeCall) : (!!c.worktree || c.phase === 'implement' || c.phase === 'fix');
    const diffChip = document.getElementById('diffCountChip');
    if (diffChip) {
      const known = state.diffCounts.get(`${r.meta.run_id}:${c.key}`);
      diffChip.textContent = known ? String(known) : '';
      diffChip.hidden = !known;
    }
    tabsEl.querySelectorAll('.tab-btn').forEach((b) => {
      const on = b.dataset.tab === state.drawer.tab;
      b.classList.toggle('active', on);
      b.setAttribute('aria-selected', String(on));
      b.disabled = b.dataset.tab === 'diff' && !hasDiff;
    });
    positionIndicator(tabsEl, '.tab-indicator', '.tab-btn.active', !!opts.instantTab);

    if (state.drawer.tab !== 'diff') state.drawer.diffRenderKey = null;
    if (state.drawer.tab !== 'tail') state.drawer.activityRenderKey = null;
    if (state.drawer.tab === 'tail') {
      // An SSE tick that changes nothing about the stream must not rebuild the
      // Activity body: a rebuild would drop the user's scroll position and
      // re-run the expand toggles they opened.
      const ident = activityRenderKey(r, c);
      if (opts.fromSSE && state.drawer.activityRenderKey === ident) return;
      state.drawer.activityRenderKey = ident;
      renderTabTail(body, r, c);
    }
    else if (state.drawer.tab === 'report') renderTabReport(body, r, c);
    else if (state.drawer.tab === 'diff') {
      // An SSE or demo tick that changes nothing about the diff must not rebuild
      // the body: a rebuild would reset the user's manual collapse overrides.
      const ck = tabCacheKey(r.meta.run_id, c, 'diff');
      const loaded = DEMO_MODE ? 1 : (state.liveCache.has(ck) ? 1 : 0);
      const ident = `${r.meta.run_id}:${state.drawer.callKey}:${ck}:${loaded}:${state.drawer.highlightFile || ''}`;
      if (opts.fromSSE && state.drawer.diffRenderKey === ident) return;
      state.drawer.diffRenderKey = ident;
      renderTabDiff(body, r, c);
    } else renderTabJson(body, r, c);
  }

  // ── Activity drawer: the story of one worker, not a log dump ─────────────
  // Activity events arrive either from herder's structured tail.events or from
  // the demo dataset's _tail rows; normalizeTailEvent maps both onto one shape.
  const ACT_KIND_LABEL = {
    tool: 'Tool', think: 'Think', message: 'Msg', todo: 'Plan',
    error: 'Error', lifecycle: 'Run', hook: 'Hook', log: 'Log'
  };
  const ACT_TOOL_LABEL = [
    ['bash', 'Bash'], ['read', 'Read'], ['edit', 'Edit'], ['write', 'Edit'],
    ['todo', 'Plan'], ['web_search', 'Web'], ['search', 'Search'], ['grep', 'Search']
  ];
  const ACT_TALLY_KEY = [['bash', 'bash'], ['read', 'reads'], ['search', 'searches'], ['edit', 'edits']];

  // activityToolLabel is the row's short human badge ("Bash", "Read", "Think").
  function activityToolLabel(ev) {
    const src = String(ev.name || ev.summary || '').toLowerCase();
    for (const [needle, label] of ACT_TOOL_LABEL) {
      if (src.includes(needle) || src.includes(needle.replace('_', ' '))) return label;
    }
    return ev.kind === 'tool' ? 'Tool' : (ACT_KIND_LABEL[ev.kind] || 'Step');
  }

  function activityTallyKey(ev) {
    const src = String(`${ev.name || ''} ${ev.summary || ''}`).toLowerCase();
    for (const [needle, key] of ACT_TALLY_KEY) {
      if (src.includes(needle)) return key;
    }
    return '';
  }

  // normalizeTailEvent accepts the server's tail.events shape and the demo
  // dataset's compact _tail rows, so both render through one timeline.
  function normalizeTailEvent(o) {
    const kind = o.kind === 'reasoning' ? 'think' : (o.kind || 'log');
    const detail = o.detail != null ? String(o.detail) : (o.text != null ? String(o.text) : '');
    const summary = String(o.summary || o.text || '');
    const name = o.name || (kind === 'tool' ? summary.split(/\s+/)[0] : kind);
    return {
      ts: o.ts || o.time || '',
      kind, name, summary, detail,
      status: o.status || '',
      duration_ms: typeof o.duration_ms === 'number' ? o.duration_ms : null
    };
  }

  function activityDuration(ev) {
    if (ev.duration_ms == null) return '';
    const s = ev.duration_ms / 1000;
    if (s < 0.05) return '<50ms';
    return s < 10 ? `${s.toFixed(1)}s` : fmtDur(s);
  }

  function activityStatusGlyph(ev) {
    if (ev.status === 'running') return '<span class="act-st act-run" aria-label="running">…</span>';
    if (ev.status === 'error') return '<span class="act-st act-err" aria-label="error">✗</span>';
    if (ev.status === 'ok') return '<span class="act-st act-ok" aria-label="done">✓</span>';
    return '';
  }

  // activityPlanItems parses a todo event's checklist (one item per line)
  // into rows for the Agent plan card. Herder's bracket markers ([x] done,
  // [~] in progress, [ ] pending) and the legacy "status content" word
  // prefixes both parse; anything else reads as pending.
  function activityPlanItems(ev) {
    const rows = [];
    String(ev.detail || ev.summary || '').split('\n').forEach((ln) => {
      const trimmed = ln.trim();
      if (!trimmed) return;
      const bracket = trimmed.match(/^\[([x~ ])\]\s*(.*)$/i);
      if (bracket) {
        const mark = bracket[1].toLowerCase();
        rows.push({ status: mark === 'x' ? 'completed' : mark === '~' ? 'in_progress' : 'pending', text: bracket[2] });
        return;
      }
      const m = trimmed.match(/^(completed|done|in_progress|pending|failed|cancelled)\s+(.*)$/i);
      if (m) rows.push({ status: m[1].toLowerCase(), text: m[2] });
      else rows.push({ status: 'pending', text: trimmed });
    });
    return rows;
  }

  function activityPlanGlyph(status) {
    if (status === 'completed' || status === 'done') return '✓';
    if (status === 'in_progress') return '◐';
    if (status === 'failed' || status === 'cancelled') return '✗';
    return '○';
  }

  // activityRenderKey fingerprints everything the Activity tab draws: the
  // whole bounded tail payload plus the displayed call state, so an SSE tick
  // that changed none of it leaves the DOM (and the user's scroll) alone,
  // while any event change (a running row settling, a mid-stream summary
  // edit) re-renders instead of hiding behind a length-and-last-row check.
  function activityRenderKey(run, c) {
    const api = state.liveCache.get(tabCacheKey(run.meta.run_id, c, 'tail'));
    const tail = !DEMO_MODE && api ? api : { events: c._tail || [] };
    return JSON.stringify({
      run: run.meta.run_id, call: c.key, tab: state.drawer.tab,
      callStatus: `${c.state}:${c.error || ''}`,
      filter: state.drawer.activityFilter, rawMode: !!state.drawer.tailRaw,
      planOpen: !!state.drawer.planOpen, open: [...state.drawer.activityOpen].sort(),
      tail
    });
  }

  function renderTabTail(body, run, c) {
    if (!c.herder_run_id) { body.innerHTML = '<div class="phase-empty">Queued — no worker stream yet.</div>'; return; }
    const apiData = state.liveCache.get(tabCacheKey(run.meta.run_id, c, 'tail'));
    let evs = (c._tail || []).map(normalizeTailEvent);
    let hooksHidden = 0;
    if (!DEMO_MODE && apiData) {
      if (apiData.no_stream) { body.innerHTML = `<div class="phase-empty">${esc(apiData.message || 'Live stream unavailable.')}</div>`; return; }
      hooksHidden = apiData.hooks_hidden || 0;
      evs = (apiData.events || []).map(normalizeTailEvent);
    }
    const hookEvents = evs.filter((e) => e.kind === 'hook').length;
    const errCount = evs.filter((e) => e.kind === 'error' || e.status === 'error').length;
    const raw = activityRawJsonl(evs, apiData);

    // Filter pills persist in state.drawer.activityFilter across SSE ticks.
    // The All pill is offered only when hook rows are actually in the
    // payload, so a persisted 'all' clamps back to 'activity' when there
    // are none (herder's hooks_hidden rows are counted, never listed).
    let filter = state.drawer.activityFilter;
    if (filter === 'all' && hookEvents === 0) {
      filter = 'activity';
      state.drawer.activityFilter = filter;
    }
    const shown = evs.filter((e) => {
      if (filter === 'all') return true;
      if (filter === 'errors') return e.kind === 'error' || e.status === 'error';
      return e.kind !== 'hook';
    });

    const hiddenBadge = Math.max(0, hooksHidden - (filter === 'all' ? hookEvents : 0));
    const header = `
      <div class="act-bar">
        <div class="act-bar-left">
          ${c.state === 'running' || c.state === 'correcting'
            ? '<span class="dot dot-live"></span><span>Live</span>'
            : '<span class="dot dot-muted"></span><span>Settled</span>'}
          <span class="act-count num">${shown.length}${shown.length !== evs.length ? ` / ${evs.length}` : ''}</span>
          ${hiddenBadge > 0 ? `<span class="act-count num" title="Hook plumbing events herder counted but hid from the timeline">+${hiddenBadge} hooks hidden</span>` : ''}
        </div>
        <div class="act-bar-right">
          ${activityFiltersHTML(filter, errCount, hookEvents)}
          <button class="btn act-btn" id="toggleRaw" type="button" title="Raw JSONL">${state.drawer.tailRaw ? 'Activity' : 'Raw JSONL'}</button>
          <button class="btn act-btn" id="copyTail" type="button" title="Copy stream">Copy</button>
        </div>
      </div>`;

    if (state.drawer.tailRaw) {
      body.innerHTML = header + `<pre class="tail-raw">${esc(raw)}</pre>`;
      bindActivityChrome(body, raw);
      return;
    }
    const pinned = activityPinnedHTML(c, evs);
    const scroll = body.scrollTop;
    body.innerHTML = header + pinned + `<div class="act-timeline" id="actTimeline">${shown.length
      ? shown.map((e) => activityRowHTML(e, activityRowKey(e))).join('')
      : '<div class="phase-empty" style="padding:12px 4px">No activity matches this filter.</div>'}</div>`;
    body.scrollTop = scroll;
    bindActivityChrome(body, raw);
  }

  function activityFiltersHTML(filter, errCount, hookEvents) {
    const pills = [['activity', 'Activity'], ['errors', `Errors${errCount ? ` (${errCount})` : ''}`]];
    if (hookEvents > 0) pills.push(['all', `All (+${hookEvents} hooks)`]);
    return `<div class="act-filters" role="group" aria-label="Activity filter">${pills.map(([k, l]) =>
      `<button class="act-filter ${filter === k ? 'active' : ''}" type="button" data-act-filter="${k}" aria-pressed="${filter === k}">${esc(l)}</button>`
    ).join('')}</div>`;
  }

  // activityPinnedHTML is the top strip that answers "moving or stuck?".
  function activityPinnedHTML(c, evs) {
    const isLive = c.state === 'running' || c.state === 'correcting';
    const failed = c.state === 'failed' || c.state === 'verify_failed' || c.state === 'unresolved';
    const parts = [];
    if (isLive) {
      const cur = activityActiveEvent(evs);
      const tally = activityTallyHTML(evs);
      if (cur || tally) {
        const verb = cur?.status === 'running' ? 'Running' : (c.state === 'correcting' ? 'Correcting' : 'Last step');
        parts.push(`<div class="act-pin act-pin-live">${cur
          ? `<span class="act-now"><span class="dot dot-live"></span><span class="act-now-tool">${esc(verb)} ${esc(activityToolLabel(cur))}</span><span class="act-now-sum">· ${esc(oneLine(cur.summary, 68))}</span>${cur.duration_ms != null ? `<span class="act-now-dur num">· ${esc(activityDuration(cur))}</span>` : ''}</span>`
          : ''}${tally}</div>`);
      }
    }
    if (failed && c.error) {
      parts.push(`<div class="act-fail" role="alert"><span class="act-fail-tag">Failure</span><span class="act-fail-text">${esc(c.error)}</span></div>`);
    }
    const plan = activityLatestTodo(evs);
    if (plan) parts.push(activityPlanHTML(plan));
    return parts.join('');
  }

  // activityActiveEvent is the latest non-hook step: what the worker did or
  // is doing right now. Only that latest step can read as running; an older
  // row's stale running marker is never searched past a completed or errored
  // latest step.
  function activityActiveEvent(evs) {
    const steps = evs.filter((e) => e.kind !== 'hook');
    return steps.length ? steps[steps.length - 1] : null;
  }

  function activityTallyHTML(evs) {
    const counts = new Map();
    evs.filter((e) => e.kind === 'tool').forEach((e) => {
      const key = activityTallyKey(e);
      if (key) counts.set(key, (counts.get(key) || 0) + 1);
    });
    if (!counts.size) return '';
    const bits = ACT_TALLY_KEY.filter(([, key]) => counts.has(key))
      .map(([, key]) => `${counts.get(key)} ${key}`);
    return `<span class="act-tally num">${esc(bits.join(' · '))}</span>`;
  }

  function activityLatestTodo(evs) {
    for (let i = evs.length - 1; i >= 0; i--) {
      if (evs[i].kind === 'todo') return evs[i];
    }
    return null;
  }

  function activityPlanHTML(ev) {
    const items = activityPlanItems(ev);
    if (!items.length) return '';
    const done = items.filter((i) => i.status === 'completed' || i.status === 'done').length;
    return `
      <details class="act-plan" ${state.drawer.planOpen ? 'open' : ''}>
        <summary class="act-plan-head">
          <span class="act-plan-title">Agent plan</span>
          <span class="act-plan-count num">${done}/${items.length}</span>
        </summary>
        <ul class="act-plan-list">${items.map((i) =>
          `<li class="act-plan-item s-${esc(i.status)}"><span class="act-plan-glyph" aria-hidden="true">${activityPlanGlyph(i.status)}</span><span>${esc(i.text)}</span></li>`
        ).join('')}</ul>
      </details>`;
  }

  // fmtActTs renders an event timestamp as a single-line HH:MM:SS: an ISO-8601
  // instant keeps its full string for the title tooltip, and an already-short
  // demo HH:MM:SS passes through untouched.
  function fmtActTs(ts) {
    const s = String(ts ?? '');
    const m = s.match(/T(\d{2}:\d{2}:\d{2})/);
    return m ? { short: m[1], full: s } : { short: s, full: s };
  }

  // activityRowHTML is one crisp timeline line; the row is a button so
  // clicking toggles its detail panel without re-rendering the drawer.
  function activityRowHTML(ev, key) {
    const open = state.drawer.activityOpen.has(key);
    const hasDetail = Boolean(ev.detail) || ev.kind === 'think' || ev.kind === 'message';
    const badge = activityToolLabel(ev);
    const ts = fmtActTs(ev.ts);
    return `
      <div class="act-row ${open ? 'open' : ''} kind-${esc(ev.kind)}" data-act-row="${esc(key)}">
        <button class="act-row-main" type="button" ${hasDetail ? `data-act-toggle="${esc(key)}" aria-expanded="${open}"` : 'disabled'}>
          <span class="act-ts num"${ts.short !== ts.full ? ` title="${esc(ts.full)}"` : ''}>${esc(ts.short)}</span>
          <span class="act-badge b-${esc(ev.kind)}">${esc(badge)}</span>
          <span class="act-sum">${esc(oneLine(ev.summary, 120))}</span>
          <span class="act-dur num">${esc(activityDuration(ev))}</span>
          <span class="act-status">${activityStatusGlyph(ev)}</span>
        </button>
        ${open && hasDetail ? `<div class="act-detail ${ev.kind === 'think' || ev.kind === 'message' ? 'prose' : ''}">${esc(ev.detail || ev.summary)}</div>` : ''}
      </div>`;
  }

  // activityRowKey names a row by its content, not its index: herder's tail
  // window slides forward, and a surviving event keeps its expanded state.
  function activityRowKey(ev) {
    return `${ev.ts}|${ev.kind}|${ev.name}|${ev.summary}`;
  }

  function activityRawJsonl(evs, apiData) {
    if (!DEMO_MODE && apiData && Array.isArray(apiData.lines) && apiData.lines.length) {
      return apiData.lines.join('\n');
    }
    return evs.map((e, i) => JSON.stringify({ seq: i + 1, time: e.ts, type: e.kind, summary: e.summary })).join('\n');
  }

  function bindActivityChrome(body, raw) {
    document.getElementById('toggleRaw')?.addEventListener('click', () => { state.drawer.tailRaw = !state.drawer.tailRaw; renderDrawer(); });
    document.getElementById('copyTail')?.addEventListener('click', () => copyText(raw, 'activity'));
    body.querySelectorAll('[data-act-filter]').forEach((b) => b.addEventListener('click', () => {
      state.drawer.activityFilter = b.dataset.actFilter;
      renderDrawer();
    }));
    body.querySelectorAll('[data-act-toggle]').forEach((b) => b.addEventListener('click', () => {
      const key = b.dataset.actToggle;
      if (state.drawer.activityOpen.has(key)) state.drawer.activityOpen.delete(key);
      else state.drawer.activityOpen.add(key);
      renderDrawer();
    }));
    const plan = body.querySelector('.act-plan');
    plan?.addEventListener('toggle', () => { state.drawer.planOpen = plan.open; });
  }

  function renderTabReport(body, run, c) {
    const apiData = state.liveCache.get(tabCacheKey(run.meta.run_id, c, 'report'));
    const markdown = DEMO_MODE ? c._report : (apiData?.markdown || '');
    const findings = DEMO_MODE ? (c._findings || []) : (apiData?.value?.findings || []);
    const diag = verifyDiagHTML(c, 'drawer', apiData?.verify || null);
    let fHTML = '';
    if (findings.length) {
      const f = state.drawer.findingFilter, blkN = findings.filter((x) => x.blocking).length;
      const shown = findings.filter((x) => f === 'all' ? true : f === 'blocking' ? !!x.blocking : f === 'backlog' ? !x.blocking : x.severity === f);
      fHTML = `
        <div class="findings-strip">
          <div class="findings-head">
            <div style="font-size:12.5px;font-weight:620;display:flex;align-items:center;gap:6px">
              Findings <span class="count-chip num">${findings.length}</span>
              ${blkN ? `<span class="badge b-fail">${blkN} blocking</span>` : '<span class="badge b-ok">0 blocking</span>'}
            </div>
            <div class="seg-pill finding-seg">
              <span class="seg-indicator" aria-hidden="true"></span>
              ${[['all', 'All'], ['blocking', 'Blocking'], ['backlog', 'Backlog'], ['P0', 'P0'], ['P1', 'P1'], ['P2', 'P2'], ['P3', 'P3']].map(([k, l]) =>
                `<button class="seg-item ${f === k ? 'active' : ''}" type="button" data-ff="${k}">${l}</button>`
              ).join('')}
            </div>
          </div>
          ${shown.length ? shown.map((fi) => `
            <div class="finding-item">
              <div class="finding-top">
                <div class="finding-badges">
                  <span class="mono" style="font-weight:700;font-size:12px">${esc(fi.id)}</span>
                  <span class="sev sev-${esc(fi.severity)}">${esc(fi.severity)}</span>
                  <span class="${fi.blocking ? 'gate-block' : 'gate-backlog'}">${fi.blocking ? 'blocking' : 'backlog'}</span>
                </div>
                ${fi.location ? `<button class="loc-jump" type="button" data-jump-loc="${esc(fi.location)}">↗ ${esc(fi.location)}</button>` : ''}
              </div>
              <div class="finding-summary">${esc(fi.summary)}</div>
            </div>`).join('')
          : '<div class="phase-empty" style="padding:10px 4px">No findings match this filter.</div>'}
        </div>`;
    }
    body.innerHTML = diag + fHTML + (markdown ? `<div class="md-body">${renderMd(markdown)}</div>` : '<div class="phase-empty">No report recorded yet.</div>');
    positionIndicator(body.querySelector('.finding-seg'), '.seg-indicator', '.seg-item.active', true);
    body.querySelectorAll('[data-ff]').forEach((b) => b.addEventListener('click', () => { state.drawer.findingFilter = b.dataset.ff; renderDrawer(); }));
    body.querySelectorAll('[data-jump-loc]').forEach((b) => b.addEventListener('click', () => {
      const file = b.dataset.jumpLoc.split(':')[0];
      const tgt = c._diff ? c : (run.snapshot.calls || []).find((x) => x.herder_run_id === c._linkedWorktreeCall);
      if (tgt?._diff?.files.some((df) => df.path === file)) {
        state.drawer.highlightFile = file;
        state.drawer.tab = 'diff';
        renderDrawer();
      } else {
        copyText(b.dataset.jumpLoc, b.dataset.jumpLoc);
      }
    }));
  }

  function parseUnifiedDiff(diffText) {
    if (!diffText) return [];
    const files = [];
    let cur = null;
    diffText.split('\n').forEach((ln) => {
      if (ln.startsWith('diff --git ')) {
        const m = ln.match(/ b\/(.+)$/);
        cur = { path: m ? m[1] : ln, additions: 0, deletions: 0, hunks: [] };
        files.push(cur);
      } else if (cur && (ln.startsWith('@@') || ln.startsWith('+') || ln.startsWith('-') || ln.startsWith(' '))) {
        if (ln.startsWith('+++') || ln.startsWith('---')) return;
        cur.hunks.push(ln);
        if (ln.startsWith('+')) cur.additions++;
        else if (ln.startsWith('-')) cur.deletions++;
      }
    });
    return files;
  }

  // ── Diff Highlighting (vendored highlight.js + jsdiff) ───────────────────
  const LANG_BY_EXT = {
    py: 'python', star: 'python', bzl: 'python', go: 'go', rs: 'rust',
    ts: 'typescript', tsx: 'typescript', js: 'javascript', jsx: 'javascript', mjs: 'javascript',
    sh: 'bash', bash: 'bash', zsh: 'bash', yml: 'yaml', yaml: 'yaml', json: 'json',
    toml: 'ini', ini: 'ini', css: 'css', html: 'xml', xml: 'xml', svg: 'xml',
    md: 'markdown', sql: 'sql', swift: 'swift', c: 'c', h: 'c', cpp: 'cpp', cc: 'cpp',
    hpp: 'cpp', rb: 'ruby', java: 'java', kt: 'kotlin'
  };

  function langForPath(path) {
    const m = String(path || '').match(/\.([A-Za-z0-9]+)$/);
    return m ? (LANG_BY_EXT[m[1].toLowerCase()] || '') : '';
  }

  // hlSyntax renders one code fragment with highlight.js, falling back to
  // escaped plain text when the library is absent or the language unknown.
  function hlSyntax(code, language) {
    if (code === '' || !language || !window.hljs) return esc(code);
    try {
      return window.hljs.highlight(code, { language, ignoreIllegals: true }).value;
    } catch {
      return esc(code);
    }
  }

  // wordDiffPair marks the changed words between one deleted line and its
  // paired added line. Both sides are highlighted first, then the per-side
  // changed text is wrapped: the marked spans are escaped text, never markup,
  // so highlighting survives the intra-line diff.
  function wordDiffPair(oldRaw, newRaw, language) {
    if (!window.Diff?.diffWordsWithSpace) return null;
    const parts = window.Diff.diffWordsWithSpace(oldRaw, newRaw);
    const oldParts = [], newParts = [];
    parts.forEach((p) => {
      if (p.added) newParts.push({ text: p.value, changed: true });
      else if (p.removed) oldParts.push({ text: p.value, changed: true });
      else { oldParts.push({ text: p.value, changed: false }); newParts.push({ text: p.value, changed: false }); }
    });
    const markSide = (segs, cls) => segs.map((sg) => sg.changed && sg.text
      ? `<span class="${cls}">${hlSyntax(sg.text, language)}</span>`
      : hlSyntax(sg.text, language)).join('');
    return { oldHTML: markSide(oldParts, 'diff-word-del'), newHTML: markSide(newParts, 'diff-word-add') };
  }

  // simpleHash is a cheap content fingerprint for the Viewed tracker: the
  // localStorage key changes whenever the diff text does, so a new attempt
  // resets the checkbox without a server round trip.
  function simpleHash(text) {
    let h = 5381;
    const s = String(text || '');
    for (let i = 0; i < s.length; i++) h = ((h << 5) + h + s.charCodeAt(i)) >>> 0;
    return h.toString(36);
  }

  function readViewed(key) {
    try { return localStorage.getItem(`drover:viewed:${key}`) === '1'; } catch { return false; }
  }
  function writeViewed(key, on) {
    try {
      if (on) localStorage.setItem(`drover:viewed:${key}`, '1');
      else localStorage.removeItem(`drover:viewed:${key}`);
    } catch {}
  }

  // diffSourceLabel drops raw plumbing out of worktree_source for humans:
  // "live (herder run.json, worktree_managed)" reads as "live worktree" and
  // the settle/journal spellings all read "worktree", never leaking internals.
  function diffSourceLabel(src) {
    const raw = String(src || '').trim();
    if (!raw) return 'worktree';
    const lower = raw.toLowerCase();
    if (lower.startsWith('live')) return 'live worktree';
    if (lower === 'journal' || lower === 'settled' || lower.includes('settle') || lower.includes('herder run.json')) return 'worktree';
    return raw;
  }

  function renderTabDiff(body, run, c) {
    let diff = null, notice = '';
    if (DEMO_MODE) {
      diff = c._diff;
      if (!diff && c._linkedWorktreeCall) {
        const parent = (run.snapshot.calls || []).find((x) => x.herder_run_id === c._linkedWorktreeCall);
        if (parent?._diff) {
          diff = parent._diff;
          notice = `<div class="callout" style="margin:0 0 12px"><span>Reviewed worktree from <strong class="mono">${esc(parent.label)}</strong></span></div>`;
        }
      }
    } else {
      const apiData = state.liveCache.get(tabCacheKey(run.meta.run_id, c, 'diff'));
      if (apiData && !apiData.error) {
        diff = {
          base_head: apiData.base_head || '',
          worktree_source: apiData.worktree_source || 'worktree',
          files: parseUnifiedDiff(apiData.tracked_diff || ''),
          untracked: apiData.untracked || []
        };
      }
    }
    if (!diff) { body.innerHTML = '<div class="phase-empty">No worktree diff available for this worker.</div>'; return; }
    const add = diff.files.reduce((a, f) => a + f.additions, 0);
    const del = diff.files.reduce((a, f) => a + f.deletions, 0);
    const entries = [
      ...diff.files.map((f) => ({ path: f.path, tracked: true, ops: `+${f.additions} −${f.deletions}`, node: f })),
      ...diff.untracked.map((u) => ({ path: u.path, tracked: false, ops: `${u.size} B · ${u.kind}`, node: u }))
    ];
    const total = entries.length;
    entries.forEach((en) => {
      const content = en.tracked
        ? `${en.node.hunks.join('\n')}\u0000${en.node.additions}:${en.node.deletions}`
        : `${en.node.kind}:${en.node.size}:${en.node.content || en.node.target || ''}`;
      // attempt and herder run ID join the key so a retried attempt or a
      // changed binary/truncated file never inherits a prior Viewed check.
      en.key = `${run.meta.run_id}:${c.key}:${c.attempt ?? ''}:${c.herder_run_id || ''}:${en.path}:${simpleHash(content)}`;
      en.viewed = readViewed(en.key);
    });
    const viewedN = entries.filter((en) => en.viewed).length;
    body.innerHTML = `
      ${notice}
      <div class="diff-meta-bar">
        <span class="mono">${diff.base_head ? `base ${esc(diff.base_head.slice(0, 7))} · ` : ''}${esc(diffSourceLabel(diff.worktree_source))}</span>
        <span class="mono num"><strong>${diff.files.length}</strong> tracked (<span style="color:var(--ok)">+${add}</span> <span style="color:var(--fail)">−${del}</span>)${diff.untracked.length ? ` · <strong>${diff.untracked.length}</strong> new` : ''}</span>
        <span class="diff-bar-tools">
          <span class="diff-viewed-count num" id="diffViewedCount">Viewed ${viewedN}/${total}</span>
          <button class="btn diff-all-btn" id="diffCollapseAll" type="button">Collapse all</button>
        </span>
      </div>
      <div class="diff-pills">
        ${entries.map((en) => `<button class="diff-pill ${state.drawer.highlightFile === en.path ? 'highlight' : ''} ${en.viewed ? 'viewed' : ''}" type="button" data-sf="${esc(en.path)}" data-key="${esc(en.key)}">${en.tracked ? '' : '+ '}${en.viewed ? '✓ ' : ''}${esc(en.path)}</button>`).join('')}
      </div>
      ${entries.map((en) => renderDiffEntry(en)).join('')}`;
    wireDiffInteractions(body, run, c, entries);
    if (state.drawer.highlightFile) body.querySelector(`[data-fa="${CSS.escape(state.drawer.highlightFile)}"]`)?.scrollIntoView({ behavior: 'smooth', block: 'start' });
  }

  function renderDiffEntry(en) {
    const lang = langForPath(en.path);
    const collapsed = en.viewed;
    const bodyHTML = en.tracked
      ? renderDiffHunks(en.node.hunks, lang)
      : (en.node.kind === 'text'
        ? `<div class="diff-code">${(en.node.content || '').replace(/\n$/, '').split('\n').map((ln, i) => `<div class="diff-line"><span class="diff-ln">${i + 1}</span><span class="diff-ln"></span><span class="diff-txt">${hlSyntax(ln, lang)}</span></div>`).join('')}</div>`
        : `<pre class="diff-code" style="padding:10px 12px">${esc(en.node.target || `<${en.node.kind} file, ${en.node.size} bytes>`)}</pre>`);
    return `
      <div class="diff-card ${collapsed ? 'collapsed' : ''}" data-fa="${esc(en.path)}" data-diff-key="${esc(en.key)}">
        <div class="diff-card-head">
          <button class="diff-chev" type="button" data-diff-toggle aria-label="Toggle ${esc(en.path)}" aria-expanded="${!collapsed}">▾</button>
          <button class="diff-name" type="button" data-diff-toggle>${en.tracked ? '' : '+ '}${esc(en.path)}</button>
          <span class="diff-ops num">${esc(en.ops)}</span>
          <label class="diff-viewed"><input type="checkbox" data-diff-viewed ${en.viewed ? 'checked' : ''}> Viewed</label>
        </div>
        <div class="diff-body">${bodyHTML}</div>
      </div>`;
  }

  // renderDiffHunks renders one file's hunk lines, pairing adjacent deleted and
  // added runs of equal length (<= 8 lines) for an intra-line word diff.
  function renderDiffHunks(hunks, lang) {
    let o = 1, n = 1;
    const out = [];
    const paired = new Map();
    let i = 0;
    while (i < hunks.length) {
      if (hunks[i].startsWith('-')) {
        let j = i;
        while (j < hunks.length && hunks[j].startsWith('-')) j++;
        let k = j;
        while (k < hunks.length && hunks[k].startsWith('+')) k++;
        const delN = j - i, addN = k - j;
        if (delN === addN && delN <= 8) {
          for (let d = 0; d < delN; d++) {
            const pair = wordDiffPair(hunks[i + d].slice(1), hunks[j + d].slice(1), lang);
            if (pair) { paired.set(i + d, pair.oldHTML); paired.set(j + d, pair.newHTML); }
          }
        }
        // Consume the whole maximal -/+ run whether or not it paired, so the
        // outer loop never rescans its additions as a fresh deletion block.
        i = k;
        continue;
      }
      i++;
    }
    hunks.forEach((ln, idx) => {
      if (ln.startsWith('@@')) {
        const m = ln.match(/@@ -(\d+)(?:,\d+)? \+(\d+)/);
        if (m) { o = +m[1]; n = +m[2]; }
        out.push(`<div class="diff-line hunk"><span class="diff-ln">…</span><span class="diff-ln">…</span><span class="diff-txt">${esc(ln)}</span></div>`);
        return;
      }
      if (ln.startsWith('+')) {
        const html = paired.get(idx) ?? hlSyntax(ln.slice(1), lang);
        out.push(`<div class="diff-line add"><span class="diff-ln"></span><span class="diff-ln">${n++}</span><span class="diff-txt">${html}</span></div>`);
        return;
      }
      if (ln.startsWith('-')) {
        const html = paired.get(idx) ?? hlSyntax(ln.slice(1), lang);
        out.push(`<div class="diff-line del"><span class="diff-ln">${o++}</span><span class="diff-ln"></span><span class="diff-txt">${html}</span></div>`);
        return;
      }
      out.push(`<div class="diff-line"><span class="diff-ln">${o++}</span><span class="diff-ln">${n++}</span><span class="diff-txt">${hlSyntax(ln.slice(1), lang)}</span></div>`);
    });
    return `<div class="diff-code">${out.join('')}</div>`;
  }

  function wireDiffInteractions(body, run, c, entries) {
    const byKey = new Map(entries.map((en) => [en.key, en]));
    const updateCount = () => {
      const n = entries.filter((en) => en.viewed).length;
      const el = body.querySelector('#diffViewedCount');
      if (el) el.textContent = `Viewed ${n}/${entries.length}`;
      const allBtn = body.querySelector('#diffCollapseAll');
      if (allBtn) allBtn.textContent = entries.every((en) => en.collapsed) ? 'Expand all' : 'Collapse all';
    };
    const setCollapsed = (card, en, on) => {
      en.collapsed = on;
      card.classList.toggle('collapsed', on);
      card.querySelector('[data-diff-toggle]')?.setAttribute('aria-expanded', String(!on));
    };
    entries.forEach((en) => {
      en.collapsed = en.viewed;
      const card = body.querySelector(`[data-diff-key="${CSS.escape(en.key)}"]`);
      if (!card) return;
      card.querySelectorAll('[data-diff-toggle]').forEach((t) => t.addEventListener('click', () => {
        setCollapsed(card, en, !en.collapsed);
        updateCount();
      }));
      card.querySelector('[data-diff-viewed]')?.addEventListener('change', (ev) => {
        en.viewed = ev.target.checked;
        writeViewed(en.key, en.viewed);
        if (en.viewed) setCollapsed(card, en, true);
        const pill = body.querySelector(`.diff-pill[data-key="${CSS.escape(en.key)}"]`);
        if (pill) {
          pill.classList.toggle('viewed', en.viewed);
          pill.textContent = `${en.tracked ? '' : '+ '}${en.viewed ? '✓ ' : ''}${en.path}`;
        }
        updateCount();
      });
    });
    body.querySelectorAll('[data-sf]').forEach((b) => b.addEventListener('click', () => {
      const el = body.querySelector(`[data-fa="${CSS.escape(b.dataset.sf)}"]`);
      if (!el) return;
      const en = byKey.get(el.dataset.diffKey);
      if (en?.collapsed) setCollapsed(el, en, false);
      el.scrollIntoView({ behavior: 'smooth', block: 'start' });
      el.classList.add('flash');
      setTimeout(() => el.classList.remove('flash'), 1200);
    }));
    body.querySelector('#diffCollapseAll')?.addEventListener('click', () => {
      const collapse = !entries.every((en) => en.collapsed);
      entries.forEach((en) => {
        const card = body.querySelector(`[data-diff-key="${CSS.escape(en.key)}"]`);
        if (card) setCollapsed(card, en, collapse);
      });
      updateCount();
    });
    updateCount();
    state.diffCounts.set(`${run.meta.run_id}:${c.key}`, entries.length);
    const chip = document.getElementById('diffCountChip');
    if (chip) { chip.textContent = entries.length ? String(entries.length) : ''; chip.hidden = entries.length === 0; }
  }

  function renderTabJson(body, run, c) {
    const apiData = state.liveCache.get(tabCacheKey(run.meta.run_id, c, 'json'));
    const verify = DEMO_MODE ? c._verify : apiData?.verify;
    const value = DEMO_MODE ? c._value : apiData?.value;
    const payload = {
      call: {
        path: c.path, label: c.label, phase: c.phase, attempt: c.attempt, state: c.state,
        herder_run_id: c.herder_run_id || null, route: c.route, elapsed_s: c.elapsed_s,
        tokens: c.tokens ?? null, cost_usd: c.cost_usd ?? null
      },
      verify: verify !== undefined ? verify : null,
      value: value !== undefined ? value : null
    };
    const vBox = verify ? `
      <div class="verify-box ${verify.verdict === 'fail' ? 'fail' : ''}">
        <div style="font-size:12px;font-weight:620;margin-bottom:6px">
          Verification: <span class="mono">${esc(verify.verdict)}</span>${verify.scope_ok != null ? ` · scope_ok=${String(verify.scope_ok)}` : ''}
        </div>
        ${(verify.checks || []).map((ch) => `
          <div class="verify-check">
            <span class="wrap-anywhere">${ch.passed ? '✓' : '✗'} ${esc(ch.cmd)}</span>
            <span class="badge ${ch.passed ? 'b-ok' : 'b-fail'}">exit ${ch.exit_code}</span>
          </div>`).join('')}
      </div>` : '';
    body.innerHTML = `
      ${vBox}
      <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:10px">
        <span style="font-size:12px;color:var(--ink-2)">Settled payload</span>
        <button class="btn" id="copyCallJson" type="button">Copy JSON</button>
      </div>
      <div class="json-tree">${renderJsonNode('result', payload, true)}</div>`;
    document.getElementById('copyCallJson')?.addEventListener('click', () => copyText(JSON.stringify(payload, null, 2), 'result JSON'));
  }

  // ── Run Result Summary Cards ─────────────────────────────────────────────
  // resultSchema recognises the three built-in workflow result schemas from
  // their real shapes (workflows/lib/council.star, workflows/ship.star,
  // workflows/ab_eval.star). Anything else falls back to raw JSON.
  function resultSchema(r) {
    if (!r || typeof r !== 'object') return null;
    if (r.gate && typeof r.gate === 'object' && Array.isArray(r.members) && Array.isArray(r.findings)) return 'council';
    if (Array.isArray(r.packets) && Array.isArray(r.ready) && Array.isArray(r.blocked)) return 'ship';
    if (r.summary && typeof r.summary.cases === 'number' && Array.isArray(r.rows)) return 'ab_eval';
    return null;
  }

  // asObjects keeps the array-of-objects entries a result.json field may hold
  // (guarding null/non-object rows), empty when the field is absent or not an
  // array, so a malformed custom result cannot break summary rendering.
  const asObjects = (v) => (Array.isArray(v) ? v : []).filter((x) => x && typeof x === 'object');

  function chipRow(items) {
    const shown = items.filter((x) => x != null);
    return shown.length ? `<div class="res-chips">${shown.join('')}</div>` : '';
  }
  const chip = (cls, text) => `<span class="res-chip ${cls}">${esc(text)}</span>`;
  const countChip = (cls, label, n) => `<span class="res-chip ${cls}">${esc(label)} <b class="num">${esc(n)}</b></span>`;

  function renderResultSummary(schema, r) {
    if (schema === 'council') return renderCouncilResult(r);
    if (schema === 'ship') return renderShipResult(r);
    return renderAbEvalResult(r);
  }

  function renderCouncilResult(r) {
    if (!r || typeof r !== 'object') return '';
    const g = r.gate || {};
    const tone = g.status === 'pass' ? 'b-ok' : g.status === 'block' ? 'b-fail' : 'b-warn';
    const members = asObjects(r.members).map((m) => {
      const c = m.counts || {};
      const counts = m.counts ? `P0=${c.p0 ?? 0} P1=${c.p1 ?? 0} P2=${c.p2 ?? 0}` : '—';
      return `<tr>
        <td class="mono">${esc(m.model)}</td>
        <td>${esc(m.verdict || m.status || '—')}</td>
        <td class="num mono">${esc(counts)}</td>
        <td>${m.consistent == null ? '—' : m.consistent ? '<span class="res-ok">yes</span>' : '<span class="res-bad">no</span>'}</td>
      </tr>`;
    }).join('');
    const findingsList = asObjects(r.findings);
    const findings = findingsList.map((f) => `
      <div class="res-finding">
        <span class="mono" style="font-weight:700">${esc(f.cid || f.id)}</span>
        <span class="sev sev-${esc(f.severity)}">${esc(f.severity)}</span>
        <span class="${f.gate === 'block' ? 'gate-block' : 'gate-backlog'}">${esc(f.gate || (f.blocking ? 'block' : 'backlog'))}</span>
        <span class="res-finding-body"><span class="mono">${esc(f.location || '')}</span> ${esc(f.summary || '')}</span>
      </div>`).join('');
    return `
      <div class="res-card">
        <div class="res-card-head">
          <span class="res-title">Council gate</span>
          <span class="badge ${tone}">${esc(g.status)}</span>
        </div>
        ${chipRow([
          countChip('b-fail', 'blocking', (g.blocking || []).length),
          countChip('', 'backlog', (g.backlog || []).length),
          countChip('', 'refuted', (g.refuted || []).length),
          (g.unchecked || []).length ? countChip('b-warn', 'unchecked', g.unchecked.length) : null,
        ])}
        <div class="res-table-wrap"><table class="res-table"><thead><tr><th>Member</th><th>Verdict</th><th>Counts</th><th>Consistent</th></tr></thead><tbody>${members}</tbody></table></div>
      </div>
      ${findings ? `<div class="res-card"><div class="res-card-head"><span class="res-title">Findings</span><span class="count-chip num">${findingsList.length}</span></div>${findings}</div>` : ''}`;
  }

  function renderShipResult(r) {
    if (!r || typeof r !== 'object') return '';
    // A null-prototype map keeps packet ids like "constructor" or
    // "__proto__" out of Object.prototype's own properties.
    const overlapsByPacket = Object.create(null);
    asObjects(r.overlaps).forEach((o) => (o.packets || []).forEach((p) => {
      overlapsByPacket[p] = (overlapsByPacket[p] || []).concat(o.files || []);
    }));
    const packets = asObjects(r.packets);
    const rows = packets.map((p) => `<tr>
      <td class="mono">${esc(p.id)}</td>
      <td><span class="badge ${p.status === 'ready' ? 'b-ok' : 'b-fail'}">${esc(p.status)}</span></td>
      <td>${p.fixed ? '<span class="res-ok">yes</span>' : '—'}</td>
      <td class="num mono">${(p.blocking_findings || []).length} / ${(p.backlog_findings || []).length}</td>
      <td class="mono">${(p.missing_members || []).length ? esc((p.missing_members || []).join(', ')) : '—'}</td>
      <td class="mono">${(overlapsByPacket[p.id] || []).length ? esc([...new Set(overlapsByPacket[p.id])].join(', ')) : '—'}</td>
    </tr>`).join('');
    const readyN = (Array.isArray(r.ready) ? r.ready : []).length;
    const blockedN = (Array.isArray(r.blocked) ? r.blocked : []).length;
    return `
      <div class="res-card">
        <div class="res-card-head"><span class="res-title">Ship packets</span></div>
        ${chipRow([
          chip('b-ok', `ready ${readyN}`),
          chip(blockedN ? 'b-fail' : '', `blocked ${blockedN}`),
        ])}
      </div>
      <div class="res-card">
        <div class="res-table-wrap"><table class="res-table">
          <thead><tr><th>Packet</th><th>Status</th><th>Fixed</th><th class="num">Block / Backlog</th><th>Missing</th><th>Overlaps</th></tr></thead>
          <tbody>${rows}</tbody>
        </table></div>
      </div>`;
  }

  function renderAbEvalResult(r) {
    if (!r || typeof r !== 'object') return '';
    const s = r.summary || {};
    const rows = asObjects(r.rows).map((row) => {
      const c = row.control || {}, t = row.treatment || {};
      return `<tr>
        <td class="mono">${esc(row.id)}</td>
        <td>${esc(row.winner ?? '—')}</td>
        <td>${esc(row.outcome ?? '—')}</td>
        <td>${row.consistent == null ? '—' : row.consistent ? '<span class="res-ok">yes</span>' : '<span class="res-bad">no</span>'}</td>
        <td class="num mono">${esc(c.score ?? '—')}</td>
        <td class="num mono">${esc(t.score ?? '—')}</td>
      </tr>`;
    }).join('');
    return `
      <div class="res-card">
        <div class="res-card-head"><span class="res-title">A/B scorecard</span><span class="count-chip num">${esc(s.cases)} cases</span></div>
        ${chipRow([
          countChip('b-ok', 'treatment wins', s.treatment_wins),
          countChip('', 'control wins', s.control_wins),
          countChip('', 'ties', s.ties),
          s.regressions ? countChip('b-fail', 'regressions', s.regressions) : null,
        ])}
        <div class="res-score-row num">
          <span>control <b>${esc(s.control_total ?? '—')}</b></span>
          <span>treatment <b>${esc(s.treatment_total ?? '—')}</b></span>
          <span>max <b>${esc(s.max_score ?? '—')}</b></span>
          <span>delta <b>${esc(s.delta ?? '—')}</b></span>
        </div>
      </div>
      <div class="res-card">
        <div class="res-table-wrap"><table class="res-table"><thead><tr><th>Case</th><th>Winner</th><th>Outcome</th><th>Consistent</th><th class="num">Control</th><th class="num">Treatment</th></tr></thead><tbody>${rows}</tbody></table></div>
      </div>`;
  }

  function renderJsonNode(k, v, open) {
    const kh = k != null ? `<span class="j-key">"${esc(k)}"</span>: ` : '';
    if (v === null) return `<div>${kh}<span class="j-null">null</span></div>`;
    if (typeof v === 'boolean') return `<div>${kh}<span class="j-bool">${v}</span></div>`;
    if (typeof v === 'number') return `<div>${kh}<span class="j-num">${v}</span></div>`;
    if (typeof v === 'string') return `<div>${kh}<span class="j-str">"${esc(v)}"</span></div>`;
    if (Array.isArray(v)) return v.length ? `<details ${open ? 'open' : ''}><summary>${kh}[<span style="color:var(--ink-3)">${v.length}</span>]</summary>${v.map((x, i) => renderJsonNode(null, x, i < 2)).join('')}</details>` : `<div>${kh}[]</div>`;
    const e = Object.entries(v);
    return e.length ? `<details ${open ? 'open' : ''}><summary>${kh}{<span style="color:var(--ink-3)">${e.length}</span>}</summary>${e.map(([kk, vv]) => renderJsonNode(kk, vv, open && e.length <= 8)).join('')}</details>` : `<div>${kh}{}</div>`;
  }

  function renderMd(md) {
    const inl = (s) => esc(s).replace(/`([^`]+)`/g, '<code>$1</code>').replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    return md.trim().split(/\n\n+/).map((b) => {
      if (b.startsWith('```')) return `<pre><code>${esc(b.replace(/^```[^\n]*\n?/, '').replace(/\n?```$/, ''))}</code></pre>`;
      if (b.startsWith('## ')) return `<h2>${inl(b.slice(3))}</h2>`;
      if (b.startsWith('### ')) return `<h3>${inl(b.slice(4))}</h3>`;
      if (b.startsWith('|')) {
        const ls = b.split('\n').filter(Boolean), pr = (l) => l.replace(/^\||\|$/g, '').split('|').map((x) => x.trim());
        return `<table><thead><tr>${pr(ls[0]).map((h) => `<th>${inl(h)}</th>`).join('')}</tr></thead><tbody>${ls.slice(2).map((r) => `<tr>${pr(r).map((x) => `<td>${inl(x)}</td>`).join('')}</tr>`).join('')}</tbody></table>`;
      }
      if (b.split('\n').every((l) => l.startsWith('- '))) return `<ul>${b.split('\n').map((l) => `<li>${inl(l.slice(2))}</li>`).join('')}</ul>`;
      return `<p>${inl(b).replace(/\n/g, '<br>')}</p>`;
    }).join('');
  }

  // ── Navigation, Shortcuts & Simulation ───────────────────────────────────
  function parseRunFromLocation() {
    const m = location.pathname.match(/^\/runs\/([^/]+)$/);
    if (m) {
      try { return decodeURIComponent(m[1]); } catch { return null; }
    }
    return new URLSearchParams(location.search).get('run');
  }

  function syncHistory(runId) {
    if (location.protocol === 'file:') return;
    const base = runId ? `/runs/${encodeURIComponent(runId)}` : '/';
    const search = DEMO_MODE ? '?demo=1' : '';
    const next = base + search;
    if (location.pathname + location.search !== next) {
      history.pushState({ runId: runId || null }, '', next);
    }
  }

  function openRun(id, { push = true } = {}) {
    state.view = 'run'; state.runId = id; state.phaseFilter = null; state.swarmFilter = 'all';
    if (push) syncHistory(id);
    const title = state.runs[id] ? runTitle(state.runs[id]) : null;
    document.title = title ? `${title} · drover` : 'drover';
    closeDrawer(); renderTopbar(); renderRunDetail(); window.scrollTo({ top: 0 });
    if (!DEMO_MODE) {
      loadRunDetailFromAPI(id).catch((err) => {
        if (state.view === 'run' && state.runId === id && !state.runs[id]) {
          document.getElementById('app').innerHTML = `
            <div class="callout warn" style="margin:24px auto;max-width:520px;display:flex;flex-direction:column;gap:12px;align-items:flex-start">
              <strong>Run not found: ${esc(id)}</strong>
              <span style="font-size:13px;color:var(--ink-2)">${esc(err.message)}</span>
              <button class="btn btn-primary" id="backToOverview" type="button">Back to all runs</button>
            </div>`;
          document.getElementById('backToOverview')?.addEventListener('click', () => openHome());
        }
      });
      connectSSE();
    }
  }

  function openHome({ push = true } = {}) {
    state.view = 'overview'; state.runId = null;
    if (push) syncHistory(null);
    document.title = 'drover';
    closeDrawer(); renderTopbar(); renderOverview(); window.scrollTo({ top: 0 });
    if (!DEMO_MODE) connectSSE();
  }

  window.addEventListener('popstate', () => {
    const id = parseRunFromLocation();
    if (id && (DEMO_MODE ? Boolean(state.runs[id]) : true)) openRun(id, { push: false });
    else openHome({ push: false });
  });

  function stepDrawer(dir) {
    if (!state.drawer.open || state.drawer.mode !== 'call') return;
    const r = state.runs[state.runId]; if (!r) return;
    const cs = (r.snapshot.calls || []).filter((c) => !c.superseded);
    const i = cs.findIndex((c) => c.key === state.drawer.callKey);
    if (i >= 0) openCallDrawer(r, cs[(i + dir + cs.length) % cs.length].key, state.drawer.tab);
  }

  function selectDrawerTab(tab) {
    const btn = document.querySelector(`#drawerTabs [data-tab="${tab}"]`);
    if (!btn || btn.disabled) return;
    state.drawer.tab = tab;
    renderDrawer({ instantTab: false });
    if (!DEMO_MODE) {
      const r = state.runs[state.runId], c = r?.snapshot?.calls?.find((x) => x.key === state.drawer.callKey);
      if (r && c) loadCallTabFromAPI(r, c, tab).then(() => renderDrawer());
    }
  }

  let simTicks = 0;
  const SHIP_HEARTBEATS = [
    ['file_system.read_file', 'cmd/drover/render.go'],
    ['file_system.bash', 'go test ./cmd/drover'],
    ['file_system.read_file', 'internal/engine/plan.go'],
    ['reasoning', 'resume compatibility']
  ];

  function tickSimulation() {
    if (!DEMO_MODE || !state.simRunning) return;
    simTicks++;

    const ship = state.runs['20261228-234851-60c0'];
    if (ship?.meta.live) {
      ship.snapshot.elapsed_s += 1;
      const revCalls = ship.snapshot.calls.filter((c) => c.phase === 'review');
      revCalls.forEach((c) => {
        if (c.state === 'running') {
          c.elapsed_s += 1;
          c.quiet_s = (c.quiet_s ?? 0) + 1;
          if (c.key === 'b8234a10' && simTicks % 4 === 0) {
            const pick = SHIP_HEARTBEATS[(simTicks / 4) % SHIP_HEARTBEATS.length];
            c.last_activity = pick[0]; c.activity_target = pick[1]; c.quiet_s = 1;
          }
        }
      });
      if (simTicks === 6) {
        const opus = revCalls.find((c) => c.key === 'c1093d81');
        if (opus?.state === 'running') {
          opus.state = 'ok'; opus.state_label = 'ok';
          ship.snapshot.counts.running = 1; ship.snapshot.counts.ok = 2; ship.snapshot.slots_used = 1;
          ship.snapshot.phases[1].done = 1;
        }
      } else if (simTicks === 10) {
        const astra = revCalls.find((c) => c.key === 'b8234a10');
        if (astra?.state === 'running') {
          astra.state = 'ok'; astra.state_label = 'ok';
          ship.snapshot.phases[1].done = 2; ship.snapshot.phases[1].complete = true;
          ship.snapshot.phases.push({ name: 'fix', done: 0, seen: 1, failed: 0, queued: 0, complete: false, wall_s: 1 });
          ship.snapshot.calls.push({
            path: 'main/parallel2[0]/implement0', key: 'fix99', label: 'fix-plan-tree', phase: 'fix',
            route: { executor: 'vibe', model: 'mistral-5-0-flash', effort: 'max' }, attempt: 1,
            state: 'running', state_label: 'running', elapsed_s: 1,
            herder_run_id: '20261228-235812-fe01', last_activity: 'file_system.edit', activity_target: 'cmd/drover/render.go', quiet_s: 1,
            superseded: false, _tail: [{ ts: '23:58:12', kind: 'tool', text: 'file_system.edit  cmd/drover/render.go' }]
          });
          ship.snapshot.counts.running = 1; ship.snapshot.counts.ok = 3; ship.snapshot.slots_used = 1;
        }
      }
    }

    const ev = state.runs['20261228-234434-dc7f'];
    if (ev?.meta.live) {
      ev.snapshot.elapsed_s += 1;
      const calls = ev.snapshot.calls;
      calls.forEach((c) => {
        if (c.state === 'running' || c.state === 'correcting') {
          c.elapsed_s += 1;
          c.quiet_s = ((c.quiet_s ?? 0) + 1) % 9;
        }
      });
      if (simTicks % 5 === 0) {
        const active = calls.find((c) => c.state === 'correcting') || calls.find((c) => c.state === 'running');
        if (active) {
          active.state = 'ok'; active.state_label = 'ok'; active.tokens = 21400;
          const nextQ = calls.find((c) => c.state === 'queued');
          if (nextQ) {
            nextQ.state = 'running'; nextQ.state_label = 'running';
            nextQ.herder_run_id = `20261228-2358${String(simTicks).padStart(2, '0')}-ab12`;
            nextQ.last_activity = 'file_system.bash';
            nextQ.activity_target = `eval_case.py --case ${nextQ.label}`;
            nextQ.quiet_s = 1;
          }
          const runN = calls.filter((c) => c.state === 'running').length;
          const corN = calls.filter((c) => c.state === 'correcting').length;
          const qN = calls.filter((c) => c.state === 'queued').length;
          const okN = calls.filter((c) => c.state === 'ok').length;
          ev.snapshot.counts = { queued: qN, running: runN, correcting: corN, ok: okN, schema_null: 0, failed: 0, verify_failed: 0, unresolved: 0 };
          ev.snapshot.slots_used = runN + corN;
          ev.snapshot.phases[0].done = okN;
          ev.snapshot.phases[0].queued = qN;
          if (okN === calls.length) ev.snapshot.phases[0].complete = true;
        }
      }
    }

    detectMotionTransitions();
    renderTopbar();
    if (state.view === 'overview') renderOverview({ preserveSearchFocus: true });
    else if (state.view === 'run' && state.runs[state.runId]?.meta.live) {
      renderRunDetail();
      if (state.drawer.open && state.drawer.mode === 'call') renderDrawer({ fromSSE: true });
    }
  }

  document.getElementById('navHome').addEventListener('click', () => openHome());
  document.getElementById('drawerClose').addEventListener('click', closeDrawer);
  document.getElementById('drawerBackdrop').addEventListener('click', closeDrawer);
  document.getElementById('drawerPrev').addEventListener('click', () => stepDrawer(-1));
  document.getElementById('drawerNext').addEventListener('click', () => stepDrawer(1));
  document.getElementById('simToggle').addEventListener('click', () => { state.simRunning = !state.simRunning; renderTopbar(); });
  document.querySelectorAll('#drawerTabs .tab-btn').forEach((b) => b.addEventListener('click', () => selectDrawerTab(b.dataset.tab)));

  document.addEventListener('keydown', (e) => {
    if (['INPUT', 'SELECT', 'TEXTAREA'].includes(e.target.tagName)) return;
    if (e.key === 'Escape' && state.drawer.open) { closeDrawer(); return; }
    if (state.drawer.open && state.drawer.mode === 'call') {
      if (e.key === '1') selectDrawerTab('tail');
      else if (e.key === '2') selectDrawerTab('report');
      else if (e.key === '3') selectDrawerTab('diff');
      else if (e.key === '4') selectDrawerTab('json');
      else if (e.key === 'j') stepDrawer(1);
      else if (e.key === 'k') stepDrawer(-1);
    }
  });

  window.addEventListener('resize', () => {
    positionIndicator(document.getElementById('fStatus'), '.seg-indicator', '.seg-item.active', true);
    if (state.drawer.open) positionIndicator(document.getElementById('drawerTabs'), '.tab-indicator', '.tab-btn.active', true);
  });

  detectMotionTransitions();
  renderTopbar();
  const initCall = params.get('call');
  const initTab = params.get('tab');
  const effectiveInitRun = parseRunFromLocation();
  if (DEMO_MODE) {
    if (effectiveInitRun && state.runs[effectiveInitRun]) {
      openRun(effectiveInitRun, { push: false });
      if (initCall) openCallDrawer(state.runs[effectiveInitRun], initCall, initTab || undefined);
    } else {
      renderOverview();
    }
    setInterval(tickSimulation, 1000);
  } else {
    loadRunsFromAPI().then(() => {
      if (effectiveInitRun) openRun(effectiveInitRun, { push: false });
    }).catch((err) => {
      // Live mode: never silently substitute fake data. Show an honest
      // error banner with a Retry button.
      state.conn = 'reconnecting';
      renderTopbar();
      const app = document.getElementById('app');
      app.innerHTML = `
        <div class="callout warn" style="margin:24px auto;max-width:520px;display:flex;flex-direction:column;gap:12px;align-items:flex-start">
          <strong>Could not load runs from the drover server.</strong>
          <span style="font-size:13px;color:var(--ink-2)">${esc(err.message)}</span>
          <button class="btn btn-primary" id="retryLoadRuns" type="button">Retry</button>
        </div>`;
      document.getElementById('retryLoadRuns')?.addEventListener('click', () => {
        loadRunsFromAPI().then(() => {
          if (effectiveInitRun) openRun(effectiveInitRun, { push: false });
          else renderOverview();
        }).catch(() => {});
      });
    });
    connectSSE();
  }
})();
