// Package winpost is the block production daemon: every round it runs the
// miner's election and, on a win, produces a block with a Winning PoSt.
package winpost

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/post"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
)

// Version is reported in /v1/status.
const Version = "0.1.0-experimental"

// Experimental is logged once at start-up.
const Experimental = "experimental software: built for a private test network, not audited; do not use on mainnet"

const keepMinedRounds = 200

// state is state.json.
type state struct {
	Winning post.Switch `json:"winning"`
	// MinedRounds are the rounds we produced a block for, so we never make
	// two blocks at one height (equivocation).
	MinedRounds []abi.ChainEpoch `json:"mined_rounds,omitempty"`
	// MinedParents are the parent tipsets of those blocks.
	MinedParents []string `json:"mined_parents,omitempty"`
	// UnsentRounds are the mined rounds whose block was never handed to the
	// node (paused or stopped before its time came). They stay mined: no
	// second block is made for them. But a tipset at their height can't be
	// missing a block of ours (see the parent-grinding guard in MineRound).
	UnsentRounds []abi.ChainEpoch `json:"unsent_rounds,omitempty"`
}

// Stats are counters for the status tool.
type Stats struct {
	Rounds       int64          `json:"rounds_checked"`
	Ineligible   int64          `json:"rounds_ineligible"`
	Wins         int64          `json:"wins"`
	Submitted    int64          `json:"blocks_submitted"`
	Errors       int64          `json:"errors"`
	LastRound    abi.ChainEpoch `json:"last_round,omitempty"`
	LastOutcome  string         `json:"last_outcome,omitempty"`
	LastError    string         `json:"last_error,omitempty"`
	LastWinRound abi.ChainEpoch `json:"last_win_round,omitempty"`
}

// Daemon produces blocks.
type Daemon struct {
	cfg     *Config
	ch      *chain.Chain
	jobs    *runner.Runner
	sectors post.Sectors
	dir     string
	lock    *os.File

	mu        sync.Mutex
	state     state
	running   bool
	head      *lotus.TipSet
	headAt    time.Time
	st        Stats
	attempted map[string]bool // base+round done with
	tries     map[string]int  // base+round tries that may be repeated
	inFlight  bool
}

// New opens the state dir (taking its lock) and loads the state.
func New(cfg *Config, ch *chain.Chain) (*Daemon, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return nil, err
	}
	lock, err := store.Lock(filepath.Join(cfg.StateDir, "winpost.lock"))
	if err != nil {
		return nil, err
	}
	jobs, err := runner.New(cfg.Storage.BinDir, cfg.Storage.ParamsDir, cfg.Storage.ParentsDir, filepath.Join(cfg.StateDir, "jobs"))
	if err != nil {
		lock.Close()
		return nil, err
	}
	jobs.SetEnv(cfg.Tasks.Env)
	d := &Daemon{cfg: cfg, ch: ch, jobs: jobs, sectors: post.Sectors{Dirs: cfg.Storage.SectorsDirs}, dir: cfg.StateDir, lock: lock, attempted: map[string]bool{}, tries: map[string]int{}}
	err = store.ReadJSON(d.path("state.json"), &d.state)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d.state.Winning.Enabled = *cfg.EnabledAtStart
	case err != nil:
		lock.Close()
		return nil, err
	}
	if _, err := d.jobs.MarkInterrupted(); err != nil {
		lock.Close()
		return nil, err
	}
	return d, d.saveLocked()
}

// Close releases the state dir.
func (d *Daemon) Close() { d.lock.Close() }

func (d *Daemon) path(name string) string { return filepath.Join(d.dir, name) }

func (d *Daemon) saveLocked() error { return store.WriteJSON(d.path("state.json"), &d.state) }

func (d *Daemon) enabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.Winning.Enabled
}

// SetEnabled pauses or resumes block production.
func (d *Daemon) SetEnabled(on bool, reason string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.Winning.Set(on, reason)
	return d.saveLocked()
}

// Run watches the head and mines every round until ctx ends.
func (d *Daemon) Run(ctx context.Context) {
	d.mu.Lock()
	d.running = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
	}()
	post.Watch(ctx, d.ch.Node, func(ts *lotus.TipSet) {
		d.mu.Lock()
		d.head, d.headAt = ts, time.Now()
		d.mu.Unlock()
	}, func(base *lotus.TipSet) { d.tick(ctx, base) })
}

// Status is the status tool's result and /v1/status detail.
type Status struct {
	Actor       string           `json:"actor,omitempty"`
	Enabled     bool             `json:"enabled"`
	Switch      post.Switch      `json:"switch"`
	Running     bool             `json:"watcher_running"`
	HeadHeight  abi.ChainEpoch   `json:"head_height,omitempty"`
	HeadSeenAgo string           `json:"head_seen_ago,omitempty"`
	Stats       Stats            `json:"stats"`
	MinedRounds []abi.ChainEpoch `json:"mined_rounds,omitempty"`
	TaskEnv     []string         `json:"task_env,omitempty"` // names of the [tasks] env variables, not their values
}

// Status reports the duty's state.
func (d *Daemon) Status() *Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := &Status{Enabled: d.state.Winning.Enabled, Switch: d.state.Winning, Running: d.running, Stats: d.st, TaskEnv: d.cfg.Tasks.EnvKeys()}
	if a, err := d.ch.Actor(); err == nil {
		st.Actor = a.String()
	}
	if d.head != nil {
		st.HeadHeight = d.head.Height
		st.HeadSeenAgo = time.Since(d.headAt).Round(time.Second).String()
	}
	if n := len(d.state.MinedRounds); n > 0 {
		st.MinedRounds = d.state.MinedRounds[max(0, n-10):]
	}
	return st
}

func (d *Daemon) health(ctx context.Context) ([]string, any) {
	st := d.Status()
	var problems []string
	if st.Actor == "" {
		problems = append(problems, "no miner actor configured ([miner] actor)")
	}
	if !st.Running {
		problems = append(problems, "the head watcher is not running")
	}
	switch {
	case st.Enabled:
	case st.Switch.ChangedAt == nil:
		problems = append(problems, "block production is off: it starts disabled (enabled_at_start = false); turn it on with resume")
	case st.Switch.PausedReason == "":
		problems = append(problems, "block production is paused (no reason given)")
	default:
		problems = append(problems, "block production is paused: "+st.Switch.PausedReason)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := d.ch.CheckNode(cctx); err != nil {
		problems = append(problems, "node: "+err.Error())
	}
	for _, dir := range d.cfg.Storage.SectorsDirs {
		if _, err := os.Stat(dir); err != nil {
			problems = append(problems, fmt.Sprintf("sectors dir %s: %v", dir, err))
		}
	}
	if _, err := os.Stat(filepath.Join(d.cfg.Storage.BinDir, "fm-winpost")); err != nil {
		problems = append(problems, "fm-winpost missing in "+d.cfg.Storage.BinDir)
	}
	return problems, st
}

type pauseInput struct {
	Reason string `json:"reason,omitempty" jsonschema:"why it is paused (kept in status)"`
}

// Server returns the control server with the daemon's tools.
func (d *Daemon) Server(token string) *control.Server {
	s := control.NewServer("winpost", d.cfg.Name, Version, token)
	s.Health = d.health
	control.Add(s, "status", "Block production status",
		"Whether block production is enabled and the head watcher runs, election counters, and the last rounds we produced a block for.",
		control.Read, func(context.Context, control.NoInput) (any, error) { return d.Status(), nil })
	control.Add(s, "pause", "Pause block production", "Stop running elections. Forgoes block rewards; nothing else is affected. A block already won but not yet submitted is not submitted either.",
		control.Local, func(_ context.Context, in pauseInput) (any, error) { return d.Status(), d.SetEnabled(false, in.Reason) })
	s.MarkDestructive("pause")
	control.Add(s, "resume", "Resume block production", "Run the election every round again. Winning needs power that is at least 900 epochs old.",
		control.Local, func(context.Context, control.NoInput) (any, error) { return d.Status(), d.SetEnabled(true, "") })
	return s
}

// Run starts the daemon from cfg and serves until ctx ends.
func Run(ctx context.Context, cfg *Config) error {
	log.Print(Experimental)
	ch, err := chain.New(cfg.Node, config.Wait{}, cfg.actor)
	if err != nil {
		return err
	}
	// Block production signs and submits blocks, but sends no message.
	ch.Methods = []abi.MethodNum{}
	token, err := config.ReadToken(cfg.Control.TokenFile)
	if err != nil {
		return fmt.Errorf("control token: %w", err)
	}
	d, err := New(cfg, ch)
	if err != nil {
		return err
	}
	defer d.Close()
	l, err := control.Listen(cfg.Control.Listen)
	if err != nil {
		return err
	}
	if cfg.actor == address.Undef {
		log.Printf("no miner actor configured; idle until [miner] actor is set")
	} else {
		log.Printf("miner %s, sectors in %v, enabled=%v", cfg.actor, cfg.Storage.SectorsDirs, d.enabled())
	}
	go d.Run(ctx)
	return d.Server(token).Serve(ctx, l)
}
