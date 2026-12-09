package winpost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

// baseAt is a tipset at height h, old enough that the next round's block
// time has passed. Its one block is the genesis miner's.
func baseAt(f *testchain.Fake, h abi.ChainEpoch) lotus.TipSet {
	f.Lock()
	defer f.Unlock()
	f.Height = h
	if f.Active[3] == nil {
		f.Active[3] = &miner.SectorOnChainInfo{SectorNumber: 3, SealProof: abi.RegisteredSealProof_StackedDrg2KiBV1_1, SealedCID: testchain.CommR("s3")}
	}
	base := f.Head()
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-36 * time.Second).Unix())
	return base
}

// After our block for round R, a tipset at height R without it is no base
// for us: a block on it would leave our own out (parent grinding). One that
// holds our block is.
func TestParentGrindingGuard(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := baseAt(f, 2000)
	if outcome, err := d.MineRound(ctx, &base, 2001, 0, 30*time.Second); err != nil || outcome != "submitted" {
		t.Fatalf("round 2001: %s %v", outcome, err)
	}

	// Height 2001 as another miner's block alone: for round 2002, and for
	// 2003 after a null round.
	without := baseAt(f, 2001)
	for nulls := abi.ChainEpoch(0); nulls < 2; nulls++ {
		outcome, err := d.MineRound(ctx, &without, 2002+nulls, nulls, 30*time.Second)
		if err != nil || outcome != "own_block_missing" || f.NumBlocks() != 1 {
			t.Fatalf("round %d on a base without our block: %s %v, %d blocks", 2002+nulls, outcome, err, f.NumBlocks())
		}
	}

	// The guard holds after a restart.
	d.Close()
	d2, err := New(d.cfg, d.ch)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if outcome, _ := d2.MineRound(ctx, &without, 2002, 0, 30*time.Second); outcome != "own_block_missing" || f.NumBlocks() != 1 {
		t.Fatalf("after a restart: %s, %d blocks", outcome, f.NumBlocks())
	}

	// The same height with our block in the tipset.
	with := without
	with.Cids = lotus.TSK{without.Cids[0], testchain.CID("ours")}
	ours := without.Blocks[0]
	ours.Miner = f.Miner
	with.Blocks = []lotus.BlockHeader{without.Blocks[0], ours}
	if outcome, err := d2.MineRound(ctx, &with, 2002, 0, 30*time.Second); err != nil || outcome != "submitted" || f.NumBlocks() != 2 {
		t.Fatalf("round 2002 on a base with our block: %s %v, %d blocks", outcome, err, f.NumBlocks())
	}

	// A height we mined nothing at is free.
	free := baseAt(f, 2005)
	if outcome, err := d2.MineRound(ctx, &free, 2006, 0, 30*time.Second); err != nil || outcome != "submitted" {
		t.Fatalf("round 2006: %s %v", outcome, err)
	}
}

func TestRoundOn(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	for _, tc := range []struct {
		after time.Duration
		nulls abi.ChainEpoch
		due   bool
	}{
		{0, 0, false}, {5 * time.Second, 0, false}, // propagation not over
		{6 * time.Second, 0, true}, {35 * time.Second, 0, true},
		{36 * time.Second, 1, true}, {65 * time.Second, 1, true}, // one null round
		{66 * time.Second, 2, true}, {10*30*time.Second + 6*time.Second, 10, true},
	} {
		nulls, due := roundOn(base, base.Add(tc.after), 6*time.Second, 30*time.Second)
		if nulls != tc.nulls || due != tc.due {
			t.Errorf("%s after the base: %d null rounds, due=%v; want %d, %v", tc.after, nulls, due, tc.nulls, tc.due)
		}
	}
	if _, due := roundOn(base, base.Add(time.Minute), 0, 0); due {
		t.Error("a round is due without a block delay")
	}
}

// settled waits until no round is in flight and cond holds.
func settled(t *testing.T, d *Daemon, cond func(Stats) bool) Stats {
	t.Helper()
	var st Stats
	for range 400 {
		d.mu.Lock()
		busy := d.inFlight
		st = d.st
		d.mu.Unlock()
		if !busy && cond(st) {
			return st
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("not settled: %+v", st)
	return st
}

// tipsetAged is a head whose block is age old.
func tipsetAged(f *testchain.Fake, age time.Duration) lotus.TipSet {
	base := baseAt(f, 2000)
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-age).Unix())
	return base
}

func enabledDaemon(t *testing.T, f *testchain.Fake) *Daemon {
	t.Helper()
	d := newTestDaemon(t, f)
	if err := d.SetEnabled(true, ""); err != nil {
		t.Fatal(err)
	}
	return d
}

// With no block for a round the next one is mined on the same base, as a
// null round: its height skips the empty one.
func TestTickMinesNullRound(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	base := tipsetAged(f, 64*time.Second) // round 2001 passed without a block
	d.tick(context.Background(), &base)
	st := settled(t, d, func(s Stats) bool { return s.Rounds == 1 })
	if st.LastOutcome != "submitted" || st.LastRound != 2002 || st.LastWinRound != 2002 || f.NumBlocks() != 1 {
		t.Fatalf("%+v, %d blocks", st, f.NumBlocks())
	}
	var blk struct{ Header struct{ Height int } }
	f.Lock()
	err := json.Unmarshal(f.Blocks[0], &blk)
	f.Unlock()
	if err != nil || blk.Header.Height != 2002 {
		t.Fatalf("block height %d (%v), want 2002", blk.Header.Height, err)
	}
	// The same base and round again: nothing.
	d.tick(context.Background(), &base)
	if st := settled(t, d, func(Stats) bool { return true }); st.Rounds != 1 || f.NumBlocks() != 1 {
		t.Fatalf("mined twice: %+v", st)
	}
	// Too early on a fresh base: nothing is due.
	fresh := tipsetAged(f, 2*time.Second)
	fresh.Cids = lotus.TSK{testchain.CID("fresh")}
	d.tick(context.Background(), &fresh)
	if st := settled(t, d, func(Stats) bool { return true }); st.Rounds != 1 {
		t.Fatalf("mined before the propagation delay: %+v", st)
	}
}

// The parent set changes mid-round (a late block joins the tipset): the round
// was mined on the first set and is not mined again on the second.
func TestParentsChangeMidRound(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := tipsetAged(f, 34*time.Second)
	d.tick(ctx, &base)
	settled(t, d, func(s Stats) bool { return s.Submitted == 1 })

	wider := base
	wider.Cids = lotus.TSK{base.Cids[0], testchain.CID("late")}
	wider.Blocks = []lotus.BlockHeader{base.Blocks[0], base.Blocks[0]}
	d.tick(ctx, &wider)
	st := settled(t, d, func(s Stats) bool { return s.Rounds == 2 })
	if st.LastOutcome != "already_mined" || st.Submitted != 1 || f.NumBlocks() != 1 {
		t.Fatalf("%+v, %d blocks", st, f.NumBlocks())
	}
}

func TestLostElection(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	base := baseAt(f, 2000)
	f.Lock()
	f.Override["MinerGetBaseInfo"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		return map[string]any{
			"MinerPower": "0", "NetworkPower": "1000000000", "Sectors": []any{}, "WorkerKey": testchain.Worker, "SectorSize": 2048,
			"PrevBeaconEntry": map[string]any{"Round": 1, "Data": testchain.Rand32("beacon")}, "BeaconEntries": []any{}, "EligibleForMining": true,
		}, nil
	}
	f.Unlock()
	outcome, err := d.MineRound(context.Background(), &base, 2001, 0, 30*time.Second)
	if err != nil || outcome != "lost" || f.NumBlocks() != 0 {
		t.Fatalf("%s %v, %d blocks", outcome, err, f.NumBlocks())
	}
	if st := d.Status(); len(st.MinedRounds) != 0 {
		t.Fatalf("a lost round recorded as mined: %v", st.MinedRounds)
	}
}

// An error before anything is decided (the node has no beacon entry for the
// round yet) doesn't forfeit the round: the next poll tries again.
func TestBaseInfoErrorIsRetried(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := tipsetAged(f, 34*time.Second)
	f.Lock()
	f.Override["MinerGetBaseInfo"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		delete(f.Override, "MinerGetBaseInfo") // once
		return nil, &lotus.RPCError{Code: 1, Message: "beacon entry not available yet"}
	}
	f.Unlock()
	d.tick(ctx, &base)
	st := settled(t, d, func(s Stats) bool { return s.Errors == 1 })
	if st.LastOutcome != "error" || st.Rounds != 0 || f.NumBlocks() != 0 {
		t.Fatalf("first try: %+v", st)
	}
	d.tick(ctx, &base)
	st = settled(t, d, func(s Stats) bool { return s.Rounds == 1 })
	if st.LastOutcome != "submitted" || st.LastRound != 2001 || f.NumBlocks() != 1 {
		t.Fatalf("second try: %+v, %d blocks", st, f.NumBlocks())
	}
}

// An error that stays is tried maxRoundTries times for a round, not on every
// poll.
func TestBaseInfoErrorGivesUp(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := tipsetAged(f, 34*time.Second)
	calls := 0
	f.Lock()
	f.Override["MinerGetBaseInfo"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		calls++
		return nil, &lotus.RPCError{Code: 1, Message: "no"}
	}
	f.Unlock()
	for range maxRoundTries + 3 {
		d.tick(ctx, &base)
		settled(t, d, func(Stats) bool { return true })
	}
	f.Lock()
	got := calls
	f.Unlock()
	if st := d.Status().Stats; got != maxRoundTries || st.Rounds != 1 || st.Errors != maxRoundTries {
		t.Fatalf("%d tries, %+v", got, st)
	}
}

// If the round can't be recorded, the block is not submitted: without the
// record a restart could make a second one.
func TestFailedStateSave(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := baseAt(f, 2000)
	if err := os.Chmod(d.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	outcome, err := d.MineRound(ctx, &base, 2001, 0, 30*time.Second)
	_ = os.Chmod(d.dir, 0o700)
	if err == nil || outcome != "won_not_submitted" || f.NumBlocks() != 0 {
		t.Fatalf("%s %v, %d blocks", outcome, err, f.NumBlocks())
	}
	// Not by a later try either.
	if outcome, _ := d.MineRound(ctx, &base, 2001, 0, 30*time.Second); outcome != "already_mined" || f.NumBlocks() != 0 {
		t.Fatalf("second try: %s, %d blocks", outcome, f.NumBlocks())
	}
}

// Pausing stops a block that is won but waits for its time. The round stays
// mined, and the block that never left is not missed in the next base.
func TestPauseBeforeSubmit(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	base := baseAt(f, 2000)
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-28 * time.Second).Unix()) // the block's time is 2 s away
	type result struct {
		outcome string
		err     error
	}
	done := make(chan result)
	go func() {
		outcome, err := d.MineRound(ctx, &base, 2001, 0, 30*time.Second)
		done <- result{outcome, err}
	}()
	// Paused once the round is recorded, that is, while the block waits.
	for range 200 {
		if len(d.Status().MinedRounds) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := d.SetEnabled(false, "test"); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.outcome != "paused" || f.NumBlocks() != 0 {
		t.Fatalf("%s %v, %d blocks", r.outcome, r.err, f.NumBlocks())
	}
	if err := d.SetEnabled(true, ""); err != nil {
		t.Fatal(err)
	}
	if outcome, _ := d.MineRound(ctx, &base, 2001, 0, 30*time.Second); outcome != "already_mined" {
		t.Fatalf("the paused round again: %s", outcome)
	}
	next := baseAt(f, 2001)
	if outcome, err := d.MineRound(ctx, &next, 2002, 0, 30*time.Second); err != nil || outcome != "submitted" {
		t.Fatalf("round 2002: %s %v", outcome, err)
	}
}

// health names a sectors dir that is not there; pause is marked destructive;
// the daemon may send no message at all.
func TestHealthAndTools(t *testing.T) {
	f := testchain.New(t)
	d := newTestDaemon(t, f)
	s := d.Server("tok")
	problems, _ := d.health(context.Background())
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, "sectors dir ") }) {
		t.Fatalf("problems: %v", problems)
	}
	if err := os.Mkdir(d.cfg.Storage.SectorsDirs[0], 0o755); err != nil {
		t.Fatal(err)
	}
	problems, _ = d.health(context.Background())
	if slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, "sectors dir ") }) {
		t.Fatalf("problems: %v", problems)
	}
	for _, tool := range s.Tools() {
		if tool.Destructive != (tool.Name == "pause") {
			t.Fatalf("tool %s: destructive=%v", tool.Name, tool.Destructive)
		}
	}
	for _, m := range []abi.MethodNum{actors.MethodSubmitWindowedPoSt, actors.MethodWithdrawBalance} {
		if err := d.ch.CheckTarget(f.Miner, m); err == nil {
			t.Fatalf("method %d allowed", m)
		}
	}
}

func TestPropagationDelayConfig(t *testing.T) {
	example, err := os.ReadFile(filepath.Join(testchain.RepoRoot(t), "conf", "winpost.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	load := func(line string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "winpost.toml")
		if err := os.WriteFile(p, []byte(line+"\n"+string(example)), 0o644); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(p)
	}
	if cfg, err := load(""); err != nil || cfg.propagationDelay != DefaultPropagationDelay {
		t.Fatalf("default: %v", err)
	}
	if cfg, err := load(`propagation_delay = "10s"`); err != nil || cfg.propagationDelay != 10*time.Second {
		t.Fatalf("10s: %v", err)
	}
	for _, bad := range []string{`"-1s"`, `"soon"`, `"6"`} {
		if _, err := load("propagation_delay = " + bad); err == nil {
			t.Fatalf("propagation_delay = %s accepted", bad)
		}
	}
}
