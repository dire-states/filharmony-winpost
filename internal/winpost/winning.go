package winpost

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/crypto"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/election"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/post"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
)

// ticketRandomnessLookback is buildconstants.TicketRandomnessLookback.
const ticketRandomnessLookback = 1

// maxRoundTries is how often a round is tried on one base when the tries
// fail for a reason that may pass (the node not having the round's beacon
// entry yet, an RPC that failed). The head watcher's polls are the retries.
const maxRoundTries = 5

// roundOn returns how many null rounds lie between a base with timestamp
// baseTime and the round due on it at now, or false while none is due: a
// round is due once propagation has passed since its predecessor's time.
func roundOn(baseTime, now time.Time, propagation, delay time.Duration) (nulls abi.ChainEpoch, due bool) {
	elapsed := now.Sub(baseTime) - propagation
	if elapsed < 0 || delay <= 0 {
		return 0, false
	}
	return abi.ChainEpoch(elapsed / delay), true
}

// tick decides whether a round is due on base and, if so, mines it in the
// background. Rounds with no new block are mined as null rounds on the same
// base, like Lotus.
func (d *Daemon) tick(ctx context.Context, base *lotus.TipSet) {
	if !d.enabled() || len(base.Blocks) == 0 {
		return
	}
	p, err := d.ch.NetworkParams(ctx)
	if err != nil {
		return
	}
	delay := time.Duration(p.BlockDelaySecs) * time.Second
	baseTime := time.Unix(int64(minTimestamp(base)), 0)
	nulls, due := roundOn(baseTime, time.Now(), d.cfg.propagationDelay, delay)
	if !due {
		return
	}
	round := base.Height + nulls + 1
	key := fmt.Sprintf("%v/%d", base.Cids, round)

	d.mu.Lock()
	skip := d.attempted[key] || d.inFlight
	d.mu.Unlock()
	if skip {
		return
	}
	// Never mine on a base that is behind the clock. After the machines
	// slept, the chain catches up one epoch after the other from the old
	// head; a block at the clock's round on that head would be a fork far
	// ahead of it, and if it won, the epochs in between, with our Window
	// PoSt deadlines in them, would pass without a block. The price: if
	// every other miner is gone for longer than MaxHeadAge, we don't carry
	// the chain on alone.
	behind := ""
	if age := time.Since(baseTime); age > chain.MaxHeadAge {
		behind = fmt.Sprintf("the base (height %d) is %s old", base.Height, age.Round(time.Second))
	} else if _, err := d.ch.CheckNode(ctx); err != nil {
		behind = err.Error()
	}
	if behind != "" {
		d.mu.Lock()
		d.st.LastRound, d.st.LastOutcome, d.st.LastError = round, "node_behind", behind
		d.mu.Unlock()
		return
	}

	d.mu.Lock()
	d.inFlight = true
	d.mu.Unlock()

	go func() {
		outcome, final, err := d.mineRound(ctx, base, round, nulls, delay)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.inFlight = false
		// A round is done with only when its try was final. One that failed
		// before anything was decided is tried again on the next polls: no
		// block exists for it, so nothing can come of that but the one block.
		if !final {
			d.tries[key]++
			final = d.tries[key] >= maxRoundTries
		}
		if final {
			if len(d.attempted) > 1000 {
				d.attempted, d.tries = map[string]bool{}, map[string]int{}
			}
			d.attempted[key] = true
			delete(d.tries, key)
			d.st.Rounds++
			switch outcome {
			case "ineligible":
				d.st.Ineligible++
			case "submitted":
				d.st.Wins++
				d.st.Submitted++
				d.st.LastWinRound = round
			case "won_not_submitted", "paused":
				d.st.Wins++
			}
		}
		d.st.LastRound, d.st.LastOutcome = round, outcome
		if err != nil {
			d.st.Errors++
			d.st.LastError = fmt.Sprintf("round %d: %v", round, err)
			if ctx.Err() == nil {
				log.Printf("round %d: %v", round, err)
			}
		}
	}()
}

func minTimestamp(ts *lotus.TipSet) uint64 {
	m := ts.Blocks[0].Timestamp
	for _, b := range ts.Blocks[1:] {
		m = min(m, b.Timestamp)
	}
	return m
}

// MineRound runs one election on base for round and, on a win, produces and
// submits a block. It follows Lotus miner/miner.go mineOne.
func (d *Daemon) MineRound(ctx context.Context, base *lotus.TipSet, round, nulls abi.ChainEpoch, delay time.Duration) (string, error) {
	outcome, _, err := d.mineRound(ctx, base, round, nulls, delay)
	return outcome, err
}

// mineRound is MineRound. final is false when the try failed for a reason
// that may pass and nothing has been decided: the same round may then be
// tried again on the same base. Everything from the recording of the round
// on is final, whatever happens.
func (d *Daemon) mineRound(ctx context.Context, base *lotus.TipSet, round, nulls abi.ChainEpoch, delay time.Duration) (outcome string, final bool, err error) {
	maddr, err := d.ch.Actor()
	if err != nil {
		return "no_miner", true, nil
	}

	// Parent grinding: after our block A at height h, a block of ours on a
	// tipset of height h that holds A's siblings but not A is a consensus
	// fault (Lotus chain/vm/syscalls.go, VerifyConsensusFault (c)), and
	// Lotus's slash filter refuses it the same way (chain/gen/slashfilter:
	// MinedBlock is called with the base's height as the parent epoch). So
	// if we mined base.Height, the base must hold our block. Our block is
	// told by its miner address, not its CID: MinerCreateBlock returns the
	// block without its CID, and since we never make two blocks at one
	// height, a block of ours at that height is that block.
	d.mu.Lock()
	minedBase := slices.Contains(d.state.MinedRounds, base.Height) && !slices.Contains(d.state.UnsentRounds, base.Height)
	d.mu.Unlock()
	if minedBase && !slices.ContainsFunc(base.Blocks, func(b lotus.BlockHeader) bool { return b.Miner == maddr }) {
		return "own_block_missing", true, nil
	}

	mbi, err := d.ch.Node.MinerGetBaseInfo(ctx, maddr, round, base.Cids)
	if err != nil {
		return "error", false, fmt.Errorf("mining base info: %w", err)
	}
	if mbi == nil || !mbi.EligibleForMining {
		return "ineligible", true, nil
	}

	rbase := mbi.PrevBeaconEntry
	if n := len(mbi.BeaconEntries); n > 0 {
		rbase = mbi.BeaconEntries[n-1]
	}
	ent, err := actors.AddrEntropy(maddr)
	if err != nil {
		return "error", true, err
	}

	// Ticket: VRF over the beacon, the round before and the parent's min ticket.
	minBlk := base.MinTicketBlock()
	if minBlk == nil {
		return "error", true, errors.New("base has no ticket")
	}
	tInput := election.DrawRandomness(rbase.Data, crypto.DomainSeparationTag_TicketProduction, round-ticketRandomnessLookback, append(slices.Clone(ent), minBlk.Ticket.VRFProof...))
	ticketVRF, err := d.vrf(ctx, mbi.WorkerKey, tInput)
	if err != nil {
		return "error", false, fmt.Errorf("ticket: %w", err)
	}

	// Election.
	eInput := election.DrawRandomness(rbase.Data, crypto.DomainSeparationTag_ElectionProofProduction, round, ent)
	electionVRF, err := d.vrf(ctx, mbi.WorkerKey, eInput)
	if err != nil {
		return "error", false, fmt.Errorf("election: %w", err)
	}
	wins := election.ComputeWinCount(electionVRF, chain.ToGo(mbi.MinerPower), chain.ToGo(mbi.NetworkPower))
	if wins < 1 {
		return "lost", true, nil
	}

	// Never two blocks at one height, nor two on the same parents (at
	// different heights that is time-offset mining, a fault as well).
	parents := fmt.Sprint(base.Cids)
	mined := func() bool {
		return slices.Contains(d.state.MinedRounds, round) || slices.Contains(d.state.MinedParents, parents)
	}
	d.mu.Lock()
	dup := mined()
	d.mu.Unlock()
	if dup {
		return "already_mined", true, nil
	}

	postRand := election.DrawRandomness(rbase.Data, crypto.DomainSeparationTag_WinningPoStChallengeSeed, round, ent)
	mid, err := address.IDFromAddress(maddr)
	if err != nil {
		return "error", true, err
	}
	var sectors []post.SectorReq
	var sealProof abi.RegisteredSealProof
	for _, si := range mbi.Sectors {
		r, err := d.sectors.Req(si.SectorNumber, si.SealedCID, si.SectorKey != nil)
		if err != nil {
			return "won_not_submitted", true, err
		}
		sectors = append(sectors, r)
		sealProof = si.SealProof
	}
	// The block is worthless once its round is over, and a proof that hangs
	// must not hold up the rounds after it. A proof that failed is not made
	// again for the round: what it failed on (a sector it can't read) is
	// mostly still there.
	ts := minTimestamp(base) + uint64((nulls+1)*abi.ChainEpoch(delay/time.Second))
	pctx, cancel := context.WithDeadline(ctx, time.Unix(int64(ts), 0).Add(delay))
	defer cancel()
	j, err := d.jobs.Run(pctx, "fm-winpost", nil, map[string]any{
		"post_proof": post.WinningProof(sealProof), "miner_id": mid, "randomness": hex.EncodeToString(postRand), "sectors": sectors,
	}, runner.PrioPoSt)
	if err != nil {
		return "won_not_submitted", true, err
	}
	if j.State != runner.Done {
		return "won_not_submitted", true, fmt.Errorf("winning PoSt (job %s): %v", j.ID, j.Error)
	}
	proofs, err := post.DecodeProofs(j.Result)
	if err != nil {
		return "won_not_submitted", true, err
	}

	msgs, err := d.ch.Node.MpoolSelect(ctx, base.Cids, election.TicketQuality(ticketVRF))
	if err != nil {
		return "won_not_submitted", false, fmt.Errorf("selecting messages: %w", err)
	}
	blk, err := d.ch.Node.MinerCreateBlock(ctx, &lotus.BlockTemplate{
		Miner:            maddr,
		Parents:          base.Cids,
		Ticket:           &lotus.Ticket{VRFProof: ticketVRF},
		Eproof:           &lotus.ElectionProof{WinCount: wins, VRFProof: electionVRF},
		BeaconValues:     mbi.BeaconEntries,
		Messages:         msgs,
		Epoch:            round,
		Timestamp:        ts,
		WinningPoStProof: proofs,
	})
	if err != nil {
		return "won_not_submitted", false, fmt.Errorf("creating block: %w", err)
	}

	// The point of no return: the round is recorded (and synced to disk)
	// before the block is submitted, so neither a crash nor a retry can lead
	// to a second block for it. Up to here no block of this round has left
	// this function, which is why the tries before may be repeated.
	d.mu.Lock()
	if mined() {
		d.mu.Unlock()
		return "already_mined", true, nil
	}
	d.state.MinedRounds = append(d.state.MinedRounds, round)
	if n := len(d.state.MinedRounds); n > keepMinedRounds {
		d.state.MinedRounds = d.state.MinedRounds[n-keepMinedRounds:]
	}
	d.state.MinedParents = append(d.state.MinedParents, parents)
	if n := len(d.state.MinedParents); n > keepMinedRounds {
		d.state.MinedParents = d.state.MinedParents[n-keepMinedRounds:]
	}
	err = d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		// The round stays mined in memory: without the record on disk the
		// block is not submitted, now or by a later try.
		return "won_not_submitted", true, fmt.Errorf("recording round: %w", err)
	}

	if wait := time.Until(time.Unix(int64(ts), 0)); wait > 0 {
		select {
		case <-ctx.Done():
			d.unsent(round)
			return "won_not_submitted", true, ctx.Err()
		case <-time.After(wait):
		}
	}
	// Paused while the proof was made or the block waited for its time: a
	// paused miner submits nothing.
	if !d.enabled() {
		d.unsent(round)
		return "paused", true, nil
	}
	if err := d.ch.Node.SyncSubmitBlock(ctx, blk); err != nil {
		return "won_not_submitted", true, fmt.Errorf("submitting block: %w", err)
	}
	_ = store.AppendJSONL(d.path("winning.jsonl"), map[string]any{
		"at": time.Now().UTC(), "round": round, "win_count": wins, "messages": len(msgs), "proof_ms": j.DurationMs,
	})
	log.Printf("submitted a block for round %d (win count %d, %d messages)", round, wins, len(msgs))
	return "submitted", true, nil
}

// unsent notes that the block of a mined round was never handed to the node.
// If the note is lost the round counts as one with a block, which only costs
// rounds (the parent-grinding guard is stricter than it need be).
func (d *Daemon) unsent(round abi.ChainEpoch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.UnsentRounds = append(d.state.UnsentRounds, round)
	if n := len(d.state.UnsentRounds); n > keepMinedRounds {
		d.state.UnsentRounds = d.state.UnsentRounds[n-keepMinedRounds:]
	}
	if err := d.saveLocked(); err != nil {
		log.Printf("round %d: recording that its block was not submitted: %v", round, err)
	}
}

// vrf signs input with the worker key; the signature must be BLS.
func (d *Daemon) vrf(ctx context.Context, worker address.Address, input []byte) ([]byte, error) {
	sig, err := d.ch.Node.WalletSign(ctx, worker, input)
	if err != nil {
		return nil, err
	}
	if sig.Type != crypto.SigTypeBLS {
		return nil, errors.New("the worker key is not a BLS key")
	}
	return sig.Data, nil
}
