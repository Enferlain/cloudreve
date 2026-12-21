package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/constants"
	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/workflows"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/spf13/cobra"
)

var (
	verifyHashPolicyID   int
	verifyHashApply      bool
	verifyHashReverify   bool
	verifyHashBatchSize  int
	verifyHashPauseMS    int
	verifyHashCursor     int
	verifyHashMaxBatches int
	verifyHashJSON       bool
)

func init() {
	rootCmd.AddCommand(verifyHashesCmd)
	verifyHashesCmd.Flags().IntVar(&verifyHashPolicyID, "policy-id", 0, "Required local storage policy ID to verify (explicit policy selection prevents accidental full-disk scans)")
	verifyHashesCmd.Flags().BoolVar(&verifyHashApply, "apply", false, "Opt-in: set hash_verified=true on exact matches and demote hash_verified=false on reverification mismatches (default is read-only dry-run)")
	verifyHashesCmd.Flags().BoolVar(&verifyHashReverify, "reverify", false, "Also re-verify entities already marked hash_verified=true")
	verifyHashesCmd.Flags().IntVar(&verifyHashBatchSize, "batch-size", workflows.HashVerifyDefaultBatchSize, "Entities per bounded slice (1-100)")
	verifyHashesCmd.Flags().IntVar(&verifyHashPauseMS, "pause-ms", 250, "Pause between slices in milliseconds to avoid I/O spikes")
	verifyHashesCmd.Flags().IntVar(&verifyHashCursor, "cursor", 0, "Resume after this entity ID (ascending cursor)")
	verifyHashesCmd.Flags().IntVar(&verifyHashMaxBatches, "max-batches", 0, "Stop after this many slices (0 = run until complete)")
	verifyHashesCmd.Flags().BoolVar(&verifyHashJSON, "json", false, "Print final verification state as JSON")
}

// verifyHashesCmd is an administrator-only offline maintenance CLI command that
// requires server configuration/database access (conf.ini) to run bounded,
// resumable SHA-256 verification against existing local entities.
var verifyHashesCmd = &cobra.Command{
	Use:   "verify-hashes",
	Short: "Administrator maintenance command to verify local entity SHA-256 hashes (dry-run by default)",
	Long: `Streams local unencrypted version entities for an explicit storage policy in
bounded, resumable batches to compare stored bytes against recorded SHA-256 hashes.

Defaults to read-only dry-run mode. Never modifies file contents and never
rewrites mismatching historical hashes. With --apply, exact matches are marked
hash_verified=true and reverification mismatches are demoted to hash_verified=false.`,
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(executeVerifyHashes())
	},
}

func executeVerifyHashes() int {
	if verifyHashPolicyID <= 0 {
		fmt.Fprintln(os.Stderr, "Error: --policy-id must be a positive local storage policy ID")
		return 2
	}
	if verifyHashBatchSize <= 0 || verifyHashBatchSize > workflows.HashVerifyMaxBatchSize {
		fmt.Fprintf(os.Stderr, "Error: --batch-size must be between 1 and %d\n", workflows.HashVerifyMaxBatchSize)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Use an ephemeral in-memory KV store so running offline never loads and
	// deletes the server's data/cache_persist.bin. Suppress info/warn logs on
	// stdout when --json is requested so stdout remains valid JSON.
	logLevel := logging.LevelWarning
	if verifyHashJSON {
		logLevel = logging.LevelError
	}
	logger := logging.NewConsoleLogger(logLevel)

	dep := dependency.NewDependency(
		dependency.WithConfigPath(confPath),
		dependency.WithProFlag(constants.IsProBool),
		dependency.WithRequiredDbVersion(constants.BackendVersion),
		dependency.WithLogger(logger),
		dependency.WithKV(cache.NewMemoStore("", logger)),
	)
	defer func() {
		if c := dep.DBClient(); c != nil {
			_ = c.Close()
		}
	}()

	policy, err := dep.StoragePolicyClient().GetPolicyByID(ctx, verifyHashPolicyID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: failed to load storage policy %d: %v\n", verifyHashPolicyID, err)
		return 1
	}
	if policy.Type != types.PolicyTypeLocal {
		fmt.Fprintf(os.Stderr, "Error: policy %d (%q) is type %q; only local policies are supported\n", policy.ID, policy.Name, policy.Type)
		return 1
	}
	if policy.Settings != nil && policy.Settings.Encryption {
		fmt.Fprintf(os.Stderr, "Error: policy %d (%q) uses at-rest encryption and is ineligible for plaintext hash verification\n", policy.ID, policy.Name)
		return 1
	}
	if policy.Status == storagepolicy.StatusSuspended {
		fmt.Fprintf(os.Stderr, "Error: policy %d (%q) is suspended\n", policy.ID, policy.Name)
		return 1
	}

	state, err := runVerifyHashes(ctx, dep, workflows.EntityHashVerifyState{
		PolicyID:     verifyHashPolicyID,
		Cursor:       verifyHashCursor,
		BatchSize:    verifyHashBatchSize,
		PauseMS:      max(verifyHashPauseMS, 0),
		MarkVerified: verifyHashApply,
		Reverify:     verifyHashReverify,
	}, verifyHashMaxBatches, func(s workflows.EntityHashVerifyState, batch int) {
		if !verifyHashJSON {
			fmt.Printf("batch=%d cursor=%d scanned=%d skipped=%d verified=%d would_verify=%d demoted=%d would_demote=%d mismatches=%d errors=%d\n",
				batch, s.Cursor, s.Scanned, s.Skipped, s.Verified, s.WouldVerify, s.DemotedCount, s.WouldDemote, s.MismatchCount, s.ErrorCount)
		}
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: hash verification failed: %v\n", err)
		return 1
	}

	if verifyHashJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(state)
	} else {
		mode := "DRY-RUN"
		if verifyHashApply {
			mode = "APPLY"
		}
		fmt.Printf("\n[%s] policy=%d (%s) cursor=%d scanned=%d skipped=%d verified=%d would_verify=%d demoted=%d would_demote=%d mismatches=%d errors=%d\n",
			mode, policy.ID, policy.Name, state.Cursor, state.Scanned, state.Skipped, state.Verified, state.WouldVerify, state.DemotedCount, state.WouldDemote, state.MismatchCount, state.ErrorCount)
		for _, mm := range state.Mismatches {
			fmt.Printf("  ISSUE entity=%d source=%q reason=%s expected_size=%d actual_size=%d expected_hash=%s actual_hash=%s\n",
				mm.EntityID, mm.Source, mm.Reason, mm.ExpectedSize, mm.ActualSize, mm.ExpectedHash, mm.ActualHash)
		}
		if state.Truncated {
			fmt.Printf("  (mismatch list truncated at %d entries)\n", workflows.HashVerifyMaxMismatchList)
		}
		if ctx.Err() != nil {
			fmt.Printf("Interrupted; resume with: --cursor %d\n", state.Cursor)
		}
	}

	if state.MismatchCount > 0 || state.ErrorCount > 0 {
		return 1
	}
	return 0
}

func runVerifyHashes(
	ctx context.Context,
	dep dependency.Dep,
	initial workflows.EntityHashVerifyState,
	maxBatches int,
	onBatch func(workflows.EntityHashVerifyState, int),
) (workflows.EntityHashVerifyState, error) {
	raw, err := json.Marshal(initial)
	if err != nil {
		return initial, err
	}
	model := &ent.Task{
		Type:         queue.EntityHashVerifyTaskType,
		PrivateState: string(raw),
		PublicState:  &types.TaskPublicState{},
	}
	vt := workflows.NewEntityHashVerifyTaskFromModel(model)
	runCtx := context.WithValue(ctx, dependency.DepCtx{}, dep)

	state := initial
	for batch := 1; ; batch++ {
		status, err := vt.Do(runCtx)
		if err != nil {
			return state, err
		}
		if err := json.Unmarshal([]byte(vt.State()), &state); err != nil {
			return state, err
		}
		if onBatch != nil {
			onBatch(state, batch)
		}
		if status == task.StatusCompleted || ctx.Err() != nil {
			break
		}
		if maxBatches > 0 && batch >= maxBatches {
			break
		}
		if initial.PauseMS > 0 {
			select {
			case <-ctx.Done():
				return state, nil
			case <-time.After(time.Duration(initial.PauseMS) * time.Millisecond):
			}
		}
	}
	return state, nil
}
