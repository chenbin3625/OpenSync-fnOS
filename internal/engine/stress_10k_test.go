package engine

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestStressBidirectionalModel executes the high-volume parallel bidirectional
// sync stress gate across all 5 simulated provider profiles, rotating delete
// policies (DeletePropagate / DeleteTrashLocal) with ConflictKeepBothRenameLocal,
// multi-round concurrent local+remote mutations, and mid-run / mid-conflict
// crash injection.
//
// Set OPENSYNC_STRESS_SEEDS=10000 to run the full 10,000-seed release gate
// (defaults to 200 seeds for standard `go test` runs).
func TestStressBidirectionalModel(t *testing.T) {
	totalSeeds := 200
	if raw := strings.TrimSpace(os.Getenv("OPENSYNC_STRESS_SEEDS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			t.Fatalf("invalid OPENSYNC_STRESS_SEEDS=%q: must be a positive integer", raw)
		}
		totalSeeds = parsed
	}

	const (
		roundsPerSeed   = 5
		maxConvergePass = 16
	)

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > totalSeeds {
		workers = totalSeeds
	}

	start := time.Now()

	var (
		nextSeedIdx         atomic.Int64
		completedSeeds      atomic.Int64
		totalRounds         atomic.Int64
		totalCrashRecover   atomic.Int64
		totalMidConflictCrs atomic.Int64
		totalConflicts      atomic.Int64
		totalActions        atomic.Int64
		profileCounts       = make([]atomic.Int64, len(allSimProfiles))

		failed   atomic.Bool
		failMu   sync.Mutex
		failMsg  string
	)

	recordFailure := func(msg string) {
		if failed.CompareAndSwap(false, true) {
			failMu.Lock()
			failMsg = msg
			failMu.Unlock()
		}
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() {
					return
				}
				idx := int(nextSeedIdx.Add(1) - 1)
				if idx >= totalSeeds {
					return
				}

				pIdx := idx % len(allSimProfiles)
				profile := allSimProfiles[pIdx]

				// Rotate DeletePropagate and DeleteTrashLocal 50/50 within every profile.
				delPolicy := DeletePropagate
				if (idx/len(allSimProfiles))%2 == 1 {
					delPolicy = DeleteTrashLocal
				}

				seed := int64(20260000 + idx + 1)
				if err := runBidirectionalStressSeed(
					seed,
					profile,
					delPolicy,
					roundsPerSeed,
					maxConvergePass,
					&totalRounds,
					&totalCrashRecover,
					&totalMidConflictCrs,
					&totalConflicts,
					&totalActions,
				); err != nil {
					recordFailure(err.Error())
					return
				}

				profileCounts[pIdx].Add(1)
				completedSeeds.Add(1)
			}
		}()
	}
	wg.Wait()

	if failed.Load() {
		failMu.Lock()
		msg := failMsg
		failMu.Unlock()
		t.Fatal(msg)
	}

	elapsed := time.Since(start)
	var perProfile []string
	for i, p := range allSimProfiles {
		perProfile = append(perProfile, fmt.Sprintf("%s=%d", p.name, profileCounts[i].Load()))
	}

	t.Logf(
		"Stress gate PASSED: %d/%d seeds, %d rounds, %d crash recoveries (%d mid-conflict), %d conflicts resolved, %d actions executed across %d workers in %s [%s]",
		completedSeeds.Load(),
		totalSeeds,
		totalRounds.Load(),
		totalCrashRecover.Load(),
		totalMidConflictCrs.Load(),
		totalConflicts.Load(),
		totalActions.Load(),
		workers,
		elapsed.Round(time.Millisecond),
		strings.Join(perProfile, ", "),
	)
}

func runBidirectionalStressSeed(
	seed int64,
	profile simProfile,
	delPolicy DeletePolicy,
	roundsPerSeed int,
	maxConvergePass int,
	totalRounds *atomic.Int64,
	totalCrashRecover *atomic.Int64,
	totalMidConflictCrs *atomic.Int64,
	totalConflicts *atomic.Int64,
	totalActions *atomic.Int64,
) error {
	rng := rand.New(rand.NewSource(seed))
	eng := newSimEngine(profile, delPolicy)

	payloadSeq := 0
	nextPayload := func(side string, round int) ([]byte, string) {
		payloadSeq++
		tag := fmt.Sprintf("<<S:%d:%d:%s:%d>>", seed, round, side, payloadSeq)
		data := makePayload(rng, tag)
		if len(data) == 0 {
			return data, ""
		}
		return data, string(data)
	}

	for round := 0; round < roundsPerSeed; round++ {
		totalRounds.Add(1)

		localWritten := make(map[string]string)
		remoteWritten := make(map[string]string)

		// Apply 3..9 concurrent random mutations on LOCAL.
		nLocalOps := 3 + rng.Intn(7)
		for op := 0; op < nLocalOps; op++ {
			mutateLocal(rng, eng, localWritten, func() ([]byte, string) {
				return nextPayload("L", round)
			})
		}

		// Apply 3..9 concurrent random mutations on REMOTE.
		nRemoteOps := 3 + rng.Intn(7)
		for op := 0; op < nRemoteOps; op++ {
			mutateRemote(rng, eng, remoteWritten, func() ([]byte, string) {
				return nextPayload("R", round)
			})
		}

		expectedPayloads := make(map[string]string)
		for p, pl := range localWritten {
			if pl != "" {
				expectedPayloads[pl] = fmt.Sprintf("local:%s", p)
			}
		}
		for p, pl := range remoteWritten {
			if pl != "" {
				expectedPayloads[pl] = fmt.Sprintf("remote:%s", p)
			}
		}

		// Inject 0, 1, or 2 mid-run crashes (~60% of rounds crash, plus guaranteed crash on round 2).
		crashesToInject := 0
		if round == 2 || rng.Intn(100) < 60 {
			crashesToInject = 1 + rng.Intn(2)
		}

		// INVARIANT 4: Crash Recoverability — mid-run or mid-conflict crashes must
		// recover cleanly on subsequent passes without executor errors or non-convergence.
		converged := false
		for pass := 0; pass < maxConvergePass; pass++ {
			crashAt := -1
			crashMidConflict := 0
			if crashesToInject > 0 {
				crashesToInject--
				if rng.Intn(4) == 0 {
					crashMidConflict = 1 + rng.Intn(2)
				} else {
					crashAt = rng.Intn(5)
				}
			}

			res, crashed, err := eng.runPass(crashAt, crashMidConflict)
			if err != nil {
				locKeys := make([]string, 0, len(eng.local.nodes))
				for k := range eng.local.nodes {
					locKeys = append(locKeys, k)
				}
				remKeys := make([]string, 0, len(eng.remote.nodes))
				for _, n := range eng.remote.nodes {
					remKeys = append(remKeys, n.relPath)
				}
				return fmt.Errorf(
					"INVARIANT 4 (Crash Recoverability / Execution) VIOLATED seed=%d profile=%s del=%s round=%d pass=%d err=%v\nlocalNodes=%v\nremoteNodes=%v\nactions=%+v",
					seed, profile.name, delPolicy, round, pass, err, locKeys, remKeys, res.Actions,
				)
			}
			totalActions.Add(int64(len(res.Actions)))
			totalConflicts.Add(int64(len(res.Conflicts)))

			if crashed {
				totalCrashRecover.Add(1)
				if crashMidConflict > 0 {
					totalMidConflictCrs.Add(1)
				}
				// Simulate daemon restart recovery GC of orphaned engine temp staging files
				// (e.g. .opensync.tmp.swap.* left behind when a process crashes between swap legs).
				gcOrphanedTempFiles(eng)
				continue
			}
			// On a non-crashed pass, assert no stray engine temp files were left behind.
			if stray := findOrphanedTempFiles(eng); len(stray) > 0 {
				return fmt.Errorf(
					"INVARIANT 4 (No Stray Temp Files) VIOLATED seed=%d profile=%s del=%s round=%d pass=%d stray=%v actions=%+v",
					seed, profile.name, delPolicy, round, pass, stray, res.Actions,
				)
			}
			if len(res.Actions) == 0 && len(res.BaselineUpdates) == 0 && len(res.BaselineDeletes) == 0 {
				converged = true
				break
			}
		}
		if !converged {
			return fmt.Errorf(
				"INVARIANT 4 (Crash Recoverability / Convergence) VIOLATED seed=%d profile=%s del=%s round=%d did not converge within %d passes",
				seed, profile.name, delPolicy, round, maxConvergePass,
			)
		}

		// INVARIANT 1: Idempotency — follow-up diff MUST emit 0 actions, 0 conflicts,
		// 0 baseline updates, and 0 baseline deletes.
		followUp := ComputeDiff(eng.baseline, eng.local.scan(eng.ignore), eng.remote.scan(eng.ignore), eng.diffOpts())
		if len(followUp.Actions) != 0 || len(followUp.Conflicts) != 0 || len(followUp.BaselineUpdates) != 0 || len(followUp.BaselineDeletes) != 0 {
			return fmt.Errorf(
				"INVARIANT 1 (Idempotency) VIOLATED seed=%d profile=%s del=%s round=%d: actions=%+v conflicts=%+v upd=%+v del=%+v",
				seed, profile.name, delPolicy, round,
				followUp.Actions, followUp.Conflicts, followUp.BaselineUpdates, followUp.BaselineDeletes,
			)
		}

		// INVARIANT 2: Byte-for-Byte Convergence — non-ignored local & remote trees
		// and decrypted file contents must match 100%.
		locFiles, locDirs := snapshotPlaintextLocal(eng.local, eng.ignore)
		remFiles, remDirs, err := snapshotPlaintextRemote(eng.remote, eng.ignore)
		if err != nil {
			return fmt.Errorf(
				"INVARIANT 2 (Remote Decrypt) VIOLATED seed=%d profile=%s del=%s round=%d: %v",
				seed, profile.name, delPolicy, round, err,
			)
		}
		if !sameStringSet(locDirs, remDirs) {
			return fmt.Errorf(
				"INVARIANT 2 (Dir Convergence) VIOLATED seed=%d profile=%s del=%s round=%d: local=%v remote=%v",
				seed, profile.name, delPolicy, round, sortedKeys(locDirs), sortedKeys(remDirs),
			)
		}
		if len(locFiles) != len(remFiles) {
			return fmt.Errorf(
				"INVARIANT 2 (File Count Convergence) VIOLATED seed=%d profile=%s del=%s round=%d: local=%v remote=%v",
				seed, profile.name, delPolicy, round, sortedMapKeys(locFiles), sortedMapKeys(remFiles),
			)
		}
		for p, lb := range locFiles {
			rb, ok := remFiles[p]
			if !ok {
				return fmt.Errorf(
					"INVARIANT 2 (Missing Remote File) VIOLATED seed=%d profile=%s del=%s round=%d path=%q",
					seed, profile.name, delPolicy, round, p,
				)
			}
			if !bytes.Equal(lb, rb) {
				return fmt.Errorf(
					"INVARIANT 2 (Byte Convergence) VIOLATED seed=%d profile=%s del=%s round=%d path=%q localLen=%d remoteLen=%d",
					seed, profile.name, delPolicy, round, p, len(lb), len(rb),
				)
			}
		}

		// INVARIANT 3: Zero Silent Data Loss — every surviving unique payload written
		// during this round on either side MUST exist byte-for-byte in the converged tree.
		if len(expectedPayloads) > 0 {
			surviving := make(map[string]bool, len(locFiles))
			for _, b := range locFiles {
				surviving[string(b)] = true
			}
			for pl, origin := range expectedPayloads {
				if !surviving[pl] {
					prefix := pl
					if len(prefix) > 48 {
						prefix = prefix[:48]
					}
					return fmt.Errorf(
						"INVARIANT 3 (Zero Silent Data Loss) VIOLATED seed=%d profile=%s del=%s round=%d lost payload from %s (prefix=%q) surviving=%v",
						seed, profile.name, delPolicy, round, origin, prefix, sortedMapKeys(locFiles),
					)
				}
			}
		}
	}

	return nil
}

func isEngineTempPath(relPath string) bool {
	return strings.HasPrefix(path.Base(relPath), TempPrefix)
}

func gcOrphanedTempFiles(eng *simEngine) {
	for p := range eng.local.nodes {
		if isEngineTempPath(p) {
			delete(eng.local.nodes, p)
		}
	}
	for k, n := range eng.remote.nodes {
		if isEngineTempPath(n.relPath) {
			delete(eng.remote.nodes, k)
		}
	}
}

func findOrphanedTempFiles(eng *simEngine) []string {
	var stray []string
	for p := range eng.local.nodes {
		if isEngineTempPath(p) {
			stray = append(stray, "local:"+p)
		}
	}
	for _, n := range eng.remote.nodes {
		if isEngineTempPath(n.relPath) {
			stray = append(stray, "remote:"+n.relPath)
		}
	}
	return stray
}
