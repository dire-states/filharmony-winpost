package winpost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

func newTestDaemon(t *testing.T, f *testchain.Fake) *Daemon {
	t.Helper()
	dir := t.TempDir()
	bin := t.TempDir()
	// fm-winpost stand-in: checks it was asked for the 2KiB Winning PoSt.
	script := `#!/bin/sh
read req; case "$req" in *'"post_proof":0,'*) ;; *) echo "bad request $req" >&2; exit 3;; esac
echo '{"ok":true,"proofs":[{"post_proof":0,"proof":"AAAA"}]}'
`
	if err := os.WriteFile(filepath.Join(bin, "fm-winpost"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{StateDir: dir, EnabledAtStart: new(false), propagationDelay: DefaultPropagationDelay,
		Storage: StorageConfig{SectorsDirs: []string{filepath.Join(dir, "sectors")}, BinDir: bin, ParamsDir: dir, ParentsDir: dir}}
	ch := &chain.Chain{Node: f.Client(), Network: testchain.Network, Version: testchain.Version, WaitTimeout: time.Second, Confidence: 1, Now: time.Now, Methods: []abi.MethodNum{}}
	ch.SetActor(f.Miner)
	d, err := New(cfg, ch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

// With all the power the election is all but certain: a block is made, and
// never a second one for the same round, even after a restart.
func TestMineRound(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	f.Lock()
	f.Active[3] = &miner.SectorOnChainInfo{SectorNumber: 3, SealProof: abi.RegisteredSealProof_StackedDrg2KiBV1_1, SealedCID: testchain.CommR("s3")}
	base := f.Head()
	f.Unlock()
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-36 * time.Second).Unix())

	outcome, err := d.MineRound(ctx, &base, base.Height+1, 0, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != "submitted" || len(f.Blocks) != 1 {
		t.Fatalf("mining: %s, %d blocks", outcome, len(f.Blocks))
	}
	var blk struct{ Header struct{ Height, Proofs int } }
	if err := json.Unmarshal(f.Blocks[0], &blk); err != nil || blk.Header.Height != int(base.Height+1) || blk.Header.Proofs != 1 {
		t.Fatalf("block: %s", f.Blocks[0])
	}
	if outcome, _ := d.MineRound(ctx, &base, base.Height+1, 0, 30*time.Second); outcome != "already_mined" {
		t.Fatalf("second block for the same round: %s", outcome)
	}

	d.Close()
	d2, err := New(d.cfg, d.ch)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if outcome, _ := d2.MineRound(ctx, &base, base.Height+1, 0, 30*time.Second); outcome != "already_mined" {
		t.Fatalf("after a restart: %s", outcome)
	}
}

func TestIneligible(t *testing.T) {
	f := testchain.New(t)
	d := newTestDaemon(t, f)
	f.Lock()
	f.Override["MinerGetBaseInfo"] = func([]json.RawMessage) (any, *lotus.RPCError) { return map[string]any{"EligibleForMining": false}, nil }
	base := f.Head()
	f.Unlock()
	if outcome, err := d.MineRound(context.Background(), &base, base.Height+1, 0, 30*time.Second); err != nil || outcome != "ineligible" {
		t.Fatalf("%s %v", outcome, err)
	}
}

func TestStartsPausedAndResumes(t *testing.T) {
	f := testchain.New(t)
	d := newTestDaemon(t, f)
	s := d.Server("tok")
	if d.Status().Enabled {
		t.Fatal("enabled by default")
	}
	if _, err := s.Call(context.Background(), "resume", nil); err != nil || !d.Status().Enabled {
		t.Fatal("resume")
	}
}

func TestSecondInstanceRefused(t *testing.T) {
	f := testchain.New(t)
	d := newTestDaemon(t, f)
	if _, err := New(d.cfg, d.ch); err == nil {
		t.Fatal("second daemon on the same state dir")
	}
}

func TestExampleConfigLoads(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(testchain.RepoRoot(t), "conf", "winpost.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "winpost.toml")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if *cfg.EnabledAtStart || cfg.Control.Listen != "127.0.0.1:8702" || cfg.propagationDelay != 6*time.Second ||
		cfg.Name != "host1" || cfg.Control.TokenFile != filepath.Join(dir, "../../run/tokens/winpost") {
		t.Fatalf("%+v", cfg)
	}
}

// tick refuses a base that is behind the clock (the chain catching up after
// the machines slept) and mines on a fresh one.
func TestTickRefusesStaleBase(t *testing.T) {
	f := testchain.New(t)
	d := newTestDaemon(t, f)
	ctx := context.Background()
	if err := d.SetEnabled(true, ""); err != nil {
		t.Fatal(err)
	}
	f.Lock()
	f.Active[3] = &miner.SectorOnChainInfo{SectorNumber: 3, SealProof: abi.RegisteredSealProof_StackedDrg2KiBV1_1, SealedCID: testchain.CommR("s3")}
	f.HeadAge = 12 * time.Hour
	stale := f.Head()
	f.Unlock()
	d.tick(ctx, &stale)
	time.Sleep(200 * time.Millisecond)
	if st := d.Status(); st.Stats.LastOutcome != "node_behind" || st.Stats.Rounds != 0 || f.NumBlocks() != 0 {
		t.Fatalf("stale base: %+v, %d blocks", st.Stats, f.NumBlocks())
	}

	f.Lock()
	f.HeadAge = 34 * time.Second // past the block time of the next round, so nothing waits
	fresh := f.Head()
	f.Unlock()
	d.tick(ctx, &fresh)
	for range 100 {
		if d.Status().Stats.Submitted == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := d.Status(); st.Stats.Submitted != 1 || st.Stats.LastRound != fresh.Height+1 || f.NumBlocks() != 1 {
		t.Fatalf("fresh base: %+v", st.Stats)
	}
}

// A second block on the same parents is refused even at another height.
func TestNoSecondBlockOnSameParents(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	ctx := context.Background()
	f.Lock()
	f.Active[3] = &miner.SectorOnChainInfo{SectorNumber: 3, SealProof: abi.RegisteredSealProof_StackedDrg2KiBV1_1, SealedCID: testchain.CommR("s3")}
	base := f.Head()
	f.Unlock()
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-36 * time.Second).Unix())
	if outcome, err := d.MineRound(ctx, &base, base.Height+1, 0, 30*time.Second); err != nil || outcome != "submitted" {
		t.Fatalf("%s %v", outcome, err)
	}
	if outcome, _ := d.MineRound(ctx, &base, base.Height+2, 1, 30*time.Second); outcome != "already_mined" || f.NumBlocks() != 1 {
		t.Fatalf("second block on the same parents: %s, %d blocks", outcome, f.NumBlocks())
	}
}

// Winning PoSt reads an upgraded sector from its update replica too.
func TestUpgradedSectorProvenFromUpdate(t *testing.T) {
	f := testchain.New(t)
	d := enabledDaemon(t, f)
	winpost := filepath.Join(d.cfg.Storage.BinDir, "fm-winpost")
	script := "#!/bin/sh\ncat > \"$0.req\"; echo '{\"ok\":true,\"proofs\":[{\"post_proof\":0,\"proof\":\"AAAA\"}]}'\n"
	if err := os.WriteFile(winpost, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.Lock()
	key := testchain.CommR("key")
	f.Active[3] = &miner.SectorOnChainInfo{SectorNumber: 3, SealProof: abi.RegisteredSealProof_StackedDrg2KiBV1_1, SealedCID: testchain.CommR("updated"), SectorKeyCID: &key}
	base := f.Head()
	f.Unlock()
	base.Blocks[0].Timestamp = uint64(time.Now().Add(-36 * time.Second).Unix())
	if outcome, err := d.MineRound(context.Background(), &base, base.Height+1, 0, 30*time.Second); err != nil || outcome != "submitted" {
		t.Fatalf("mining: %s %v", outcome, err)
	}
	raw, err := os.ReadFile(winpost + ".req")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `/3/update"`) || !strings.Contains(string(raw), `/3/update-cache"`) {
		t.Fatalf("request: %s", raw)
	}
}
