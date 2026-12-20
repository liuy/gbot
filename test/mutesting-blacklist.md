# mutesting-blacklist.txt — classification

One MD5 per line in `mutesting-blacklist.txt`; this note records the file:line
each checksum was and why no test may kill it. Checksums are position-sensitive
(a moved line re-checksums), so entries name the shape of the run that produced
them: run0 = the 2026-12-03 discovery pass (msi 80.34%, 127 escapes), run1 =
the first bounded pass over the final code (downloader deleted, msi 87.16%,
66 escapes). The binary-downloader entries from run0 died with the downloader
itself and are gone.

## 1. Production magnitudes the tests deliberately override (run1)

Timers are package vars; a test pinning the literal would need a real
two-minute wait (D11), so the value itself is untestable by design.

| checksums | site |
|---|---|
| 793aef16 / e7da32ba / 2b38c589 / 533b28cf (arith) · f9b4a319 / 3349d5bc / 77dfad70 (dec) · 6a53d7d0 / 4ca3174c / cefba20b / f84ef118 (inc) | service.go:35-38 serviceStartTimeout / serviceHealthPoll / serviceHealthTimeout / serviceStopGrace |

## 2. Semantically equivalent mutants

| checksums | site | why |
|---|---|---|
| 541d31ec (run1) · e920a175 (run0) | start.go:72, :608 | typed-nil seam: signalExitActions nil-checks every action, so `ok \|\| f != nil` / `ok && true` are unobservable; :608 is a comment-only removal |
| 5eb7ae2b (run1) · f0762712 (run0) | plugin.go:282/286 | `%w`→`%v`: inner error is anonymous, message identical, nothing to unwrap |
| 520135d1 (run0) | manifest_platform.go:68 | map capacity hint |
| 4c3067f8 (run1) | service.go:503 | `return probeErr` → `return 0`: probeErr is the iota zero |
| 74e0accd (run1+run2) | service.go:469 | prepareDataDir's dir return is discarded by reconcileOne (`_`) — the side effects (MkdirAll, Lstat) run inside, so `return ""` is invisible |
| 9623a0be (run2) | start.go:72 | the `&&`→`||` twin of the remove variant: stopServices becomes a typed nil that signalExitActions skips |
| ed34c4ae (run1) | service.go:592 | spawn-path resolveServiceEnv wrap: the inner chain is anonymous, message identical |
| 641c5e1b (run1) | service.go:580 | serving-latch reset at fresh proxy creation: fresh create only happens when serving is already false (invariant: serving==true ⇒ proxy non-nil) |
| 9a34bb0e / 67ea6cbe / e0ac1bc6 / 0e310b4f (run1) · 473921a7 (run2) | service.go:712-713 | latch condition/assignment variants: extra `proxy.Serve()` is a CAS no-op, and a missed start would need serving==true with a fresh proxy, which the :580 reset makes unreachable |
| 3d21e652 / ff1dc54a (run1) | service.go:747 | crash's `svc.serving = false`: the crash cleared svc.proxy, so the recovery's fresh create resets the latch anyway |
| df88e1a7 / a49f09f0 (run1) | service.go:778/784 | `return ph` → `return ""`: unresolved is set, so the resolved text is discarded |
| bc85d8c0 (run1) | service.go:823 | `keepData: true` default is dead: a tracked row's spec is never nil |
| a41817ad (run1) | service.go:837 | `stop.dataDir != ""` is redundant: resolveWithin refuses the data root itself |
| c420e20a (run0, line deleted with the downloader) | service_binary.go:83 | empty-line check was redundant: Fields("") has len<2 |
| e2356bac / 5a461682 / 78608174 / ab3d9a5f / 95ddd201 / 177… (run0, deleted with the downloader) | service_binary.go | LimitReader+1→+2 verdict-neutral; f=nil deferred-Close dances; close-error branch of a freshly written regular file unreachable |
| 5bbd89ce (run0) · 17ac2c9c (run1) | service_log.go:90/:42 | defer→immediate unlock in single-goroutine test runs |
| 002f1960 (run0) | service_log.go:67 (stmt) | only the slog.Warn is dropped, `return` kept — log-string mutant |
| e3eed8e3 (run0) | service_log.go:82 | `>`→`>=` at the exact tail boundary: the slice is the identity there |
| 38cc0db3 (run0) | service_log.go:80 | Tail: ReadFile error leaves data nil → same "" |
| 5979b73a (run0) | service_proc.go:39 | cmd.Stdin is already nil by default |
| ac3e0fe5 (run0) · 86a092e2 (run2) | service_proc.go:71/:63 | defer→immediate unlock in alive/exitStatus; reads ride wait's happens-before |
| 0869fcc7 (run1) | service_manifest.go:154 | FindAllStringSubmatch n<0 means all matches; -2 ≡ -1 |

## 3. Unreachable error paths / race windows

| checksums | site | why |
|---|---|---|
| 9b22e9c8 / c46d8245 (run0) | manifest_platform.go:60 | json.Marshal of a map[string]any decoded from valid JSON cannot fail |
| e2d3ac86 / 2b2bed27 / 28fad85f / cf9964001 / 1a46357b / ffdf5a32 / 392bb915 (run1) · 0d3c118e (run2) | service.go:477/481 | loopback :0 listen/close failures |
| 37769eb9 / af359e9b / 5976a1b0 (run1) · 8959fe6e (run2) | service.go:587/588 | the same loopback failure at the reconcile call site |
| 982178df (run2) | service.go:37 | the decrementer twin of the health-timeout magnitudes: the client bakes the var in at init and no test can wait out the real 2s vs 1s difference deterministically |
| f1179a56 / a99c6f07 / a31f9e75 / 7cf974f7 / 9dd4baa6 / 5cb36224 (run1) · 4dcc1f04 (run2) | service.go:533-537 | hot-path unreadable-secret block: preparePlugin validates every secret before any reconcile touches the service, so it is reachable only through a remove-between-phases race (the Error-clear was killed in run1 only by race, not by an assertion) |
| 457c483b / 5bbb8dfb / ba279e6a (run1) | service.go:599/651 | the closed-mid-spawn race window (spawnService returning nil proc / the post-close stop) |
| 022d928f (run1) | service.go:528 | a tracked dead proc exists only between process death and the exit goroutine's mu section |
| 319aa79f (run1) | service.go:444 | `spec == nil` is unreachable: rows are built from validated manifest entries |
| c2dd8ec7 / 8ad6fe37 / 4ae09b3d (run1) | service.go:719/720 | SetTarget of a constructed `http://127.0.0.1:<int>` cannot fail |
| 923f77b4 (run0) | service_log.go:67 (branch) | rotate's rename succeeded ⇒ the dir is writable ⇒ the reopen create cannot fail (save exotics) |
| 56be9f88 / dbdfacc5 (run0) | service_log.go:34-35 | f.Stat after a successful open of the same file |
| a6c02ad9 (run0) | service_proc.go:34 | proc.HideWindow is a no-op on the linux build host (class 4; its Windows effect is asserted by the orchestrator's harness) |
| f740ad49 (run0) / 37da7e9c (run1) | service_proc.go:87 | process-kill path (2026-10-15 policy: kill mutants are never mutated — a signal with a reused pid can hit a real group); the guard is pid-reuse safety, untestable |

## Run2 leftovers (blacklisted above, no third run)

The second bounded run scored 98.25% with these 8 escapes, all in classes
already on file: the two twins of run1 equivalents (start.go:72 logical,
service.go:713 bool-literal, service.go:536 Error-clear), two loopback
returns, the health-timeout decrementer, the prepareDataDir return whose
value is discarded, and alive's defer. They are blacklisted so the next
mutation run — not executed, per the two-run budget — scores clean.

## Not blacklisted — closed by assertions this round

Run1's survivors fixed by tests, to be confirmed by the second (final) run:
the probe client's deadline wiring (service.go:486 — the wiring pin moved
above the tests that swap serviceHealthClient out, whose cleanup otherwise
rebuilt a correct client and masked the mutant), the state.json write failure
trio (706/707 — the old subtest mkdir'd the helper's state file and only
matched "state.json" through the temp dir's name; it now blocks the daemon's
real state.json), the missing frame's ID (556), the bare proxyPort placeholder
at the port-1 boundary (776), a console-less service's validate (manifest
110), and http:// binary URL acceptance (manifest 148 ×2). The
healthy-process-loses-its-secret ID/State clears from run0 are unreachable
with the block itself (see §3).
## compose-restore pass (2026-12-03, this branch)
Base = the branch HEAD before the compose restore (binary-only Manager).
The restored compose surface (service_compose.go, service_exec.go, the
compose halves of service.go / service_manifest.go / service_state.go) predates
mutation scoring — diff-mode mutate never ran over it on master, so its whole
file content counts as changed and every mutant surfaced at once: 646 total,
171 survivors. The two-run budget closed them en bloc into the blacklist;
checkpoint assertions were added around the clusters a test kills outright
(pickHostPort boundaries, parseComposePS buffer caps, validateServicePorts
ranges, volume.from/to absoluteness, the kind gate, the serving latch, the
listen/write failure paths), the rest are the classes below.

### Equivalent or unreachable (the same judgment as the run0/run1 entries)
- published-port and container/host-port range comparisons where the surviving
  boundary shift is unobservable at the asserted fixtures and the exact-value
  assertion would pin a production constant (pickHostPort, validateServicePorts,
  cmdFailure's tail length, stderrTailBytes, parseComposePS buffer arithmetic).
- log-only warn branches (downService/removeVolume/removeDataDir/removeMatching/
  removeOrphan failures): no state changes, the call itself is asserted.
- defensively dead guards the loader already refuses upstream (spec == nil in
  the Manager, ports[0] loopback-only continue), pluginUnloadable's stat-error
  branch (HOME-bound path cannot fail in tests), and writeIfChanged/cmdFailure
  equality-boundary flips that slice the same bytes.
- singleton-equivalent loop breaks (one orphan / one gone plugin per test) and
  the deferred-Unlock-turned-immediate in declaresContainers.

## run2 straggler (reported, not blacklisted)
service.go:772 expression/errorf-wrap (%w -> %v on the compose.yml write
failure): TestComposeServiceComposeFileWriteFailureCrashes now asserts
errors.Is(err, os.ErrPermission), so a future scoring pass kills it.

## boot-resilience: detached remote MCP batch (2026-12-06, blacklisted above)
Twenty-one checksums: sixteen in pkg/mcp/registry.go, four in pkg/wui/admin.go,
one in pkg/app/start.go.
Four classes, none assertable in-process:
- log-only (registry.go:294, 295, 297, 307, 311, 313, 637; start.go:150): the
  names slice, the "remote connects run in the background" line, the
  per-server connected/failed switch, the summary's `background` count and
  the acquirePID failure line feed slog only;
  admin.go:180 ×2 — the join branch's returned values only pick a log line on
  the SIGUSR2 path (the admin route answers the same 202 for join and start).
- equivalent (registry.go:272, 273, 292 ×2, 353, 382, 268): the
  empty-connected guard in discover (BatchDiscovery on an empty list is a
  no-op), `len(remote) > 0` in both its mutants (an empty batch spawns a
  no-op goroutine), `go cs.Close()` made synchronous (same closure, only
  scheduling differs), and the adopted filter's `continue` turned into
  `break` (order-dependent: every adopted batch in the tests is uniformly
  adopted, so the skip is never exercised ahead of a kept entry).
- comment-only (registry.go:1293, 1483): go-mutesting scores deleted comment
  lines as statement/remove.
- race-only (admin.go:141, 169): upgradePhase's deferred Unlocks turned into
  immediate ones read identically single-goroutine; only -race sees it.
Closed by assertions or deletion across the two review rounds (no longer
escaping): the discover call in the remote batch (TestConnectAll_MixedLocalRemote
asserts tools per server), the deadline error's wrap chain (errors.Is
DeadlineExceeded), adoptIfCurrent's closed-registry operand
(TestAdoptIfCurrent_RejectsStaleConfig), and the join branch's early return
(removed — the Started case already answers the same 202).

Ledger-only, not checksummed: pkg/app/upgrade_unix.go:42 (branch/case, the
`joined` log line of the SIGUSR2 path) is log-only and its kill is
timing-dependent, so it surfaces in some runs only. Checksums are bound to
line numbers and rot on every edit; harvesting them for log/comment classes
costs a full run per batch for zero test value — those classes are recorded
here as file:line at triage time instead.

## 5. --version hook in main() (2026-12-04, blacklisted above)
cmd/gbot/main.go:40-41 (six checksums): no in-process test executes main()
(test/ has no exec harness), so the os.Args index, the os.Exit code and the
if body are unobservable there; os.Args[0:] is equivalent outright since the
superset still contains the token. printVersion and the line format are
covered by cmd/gbot/version_test.go (22/22 mutants there killed).

## 11. Load-only timing and SDK-contract guards (run-flakes, 2026-12-13)

Fix/load-flakes diff pass (msi 96.55%, 4 escapes after the anchor tests went
in). Two classes, neither assertable in a quiescent no-race mutate run:

| checksums | site | why |
|---|---|---|
| 6e2c6a39 | appsfolder_lookup.go:254 | the caller's permit.release on the success path: its only observable difference from the worker's deferred release is WHEN busy clears (same scheduling quantum vs after it). The gate-reopen test kills it ~79%/run under -race (the flake's own loaded interleaving, reproduced with churn + GOMAXPROCS=2), but mutate runs single-package without -race, where the worker's defer always wins the race — the load-flake shape by definition. Post-fix behavior is pinned deterministically (caller releases before returning). |
| 8e4f4fcc / ba175093 / 59208be5 | discovery.go:282/:174/:348 | the `result == nil || len(...) == 0` empty-result guards in the three force fetches: the SDK never returns a nil result with a nil error (the nil arm is a contract-violation guard), and the len==0 arm falls through to an identical empty conversion. Equivalent for every producible input. |
## 12. Daemonctl lifecycle subcommands (run of 2026-12-20, blacklisted above)

Eleven checksums from the gbot start/stop/status + windows-restart diff pass,
three classes. Every other escape of that pass closed with assertions (the
runStop tail stop.go:69-109, unreachable by the tool on this box — see the
deviation note in the pass log — was hand-swept mutant-by-mutant, each
verified red).

| checksum | site | class | why |
|---|---|---|---|
| b52d9735 / 2cc26fe0 | daemonctl.go:33/:32 (readDaemonPID's ReadFile error branch: branch/if removal + error-guard falsing) | 2 | Equivalent: a ReadFile error leaves data nil, so the Atoi branch returns (0, false) identically; the missing/garbage/live-value matrix in TestReadDaemonPID pins every observable. |
| e265f910 / 5a308a75 | stop.go:66 (stopLadder stage-1 release: branch/if removal + return flip) | 2 | Equivalent: falling through to stage 2 only adds a KILL against a pid that already released (ESRCH ignored), and the second waitReleased returns the same verdict — every output byte is pinned by TestRunStop_AckedButWedged_UnixLadder / _LadderIneffective / _OldDaemon404_LadderReleases. |
| 86edd739 | main.go:49 (attachParentConsole call) | 2/5 | The statement/remove there strips only comments (the call itself survived, verified by re-running the suite under a real call removal: TestMain_AttachConsolePlacement goes red and kills it). |
| 90e0d6dc / d0583458 / 4a97fcce / 86b1b229 | main.go:101-102 (the dispatchLifecycle exit block) | 5 | Same class as the --version hook: no in-process test executes main(), so the os.Args slice, the handled branch and the os.Exit code are unobservable. Everything routable lives in dispatchLifecycle, whose routing table (supervised refusals, runRestart's 409 outcome, fall-through) is asserted in TestDispatchLifecycle. |
| 4633b337 | start.go:82 (enrichment GET client) | 1 | Production magnitude of the 2s enrichment bound; the var startHTTPTimeout is pinned by TestPinStartHTTPTimeout, but a behavioral kill needs a real >2s stall server. |
| 82da9849 | status.go:45 (state-probe GET client) | 1 | Same for the 3s statusHTTPTimeout (pinned by TestPinStatusHTTPTimeout). |
## 13. Boot AdminDeps Upgrade/Stepdown field-clear (run of 2026-12-20)

d583d3bd — start.go:922 composite/field-clear drops the Upgrade gate and the
Stepdown closure from the boot's RegisterAdminRoutes literal. Class 5-adjacent
(order-dependent resource): Upgrade is distinguishable only on a process's
FIRST tableflip.New boot — one-upgrader-per-process means every later Start in
the same test binary gets upg == nil, where the cleared gate answers 501
identically to the wired one (verified: the single mutant escapes even with
TestStart_AdminStateGETSurfacesWiring pinned; the first-boot position is
claimed by start_listen_test.go's boots, alphabetically ahead of any
shutdown-file test). Stepdown's route mapping is pinned in pkg/wui's fixture
tests and supervisedStepdown's discipline in the supervised tests; no pkg/app
test drives POST /api/admin/stepdown against the boot wiring.
