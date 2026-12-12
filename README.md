# filharmony-winpost

> **Experimental.** Built for a private test network. Not audited. It can lose funds and sectors, and nothing about its interfaces is stable. Do not use it on mainnet.

The block production daemon of the filharmony miner assembly (see `../common/README.md`). One per miner.

Every round it runs the miner's election on the current base (rounds without a new block are mined as null rounds on the same base, like Lotus). On a win it runs `fm-winpost` on the challenged sectors, creates the block through the node (`MinerCreateBlock`, signed by the worker) and submits it once its timestamp is reached. It follows Lotus `miner/miner.go` `mineOne`; the election code (`common/election`) is ported from Lotus and tested against its golden files.

A round becomes due `propagation_delay` (default 6 s) after the time of the round before it, so late blocks of that round can still join the base.

It starts paused (`enabled_at_start = false`): a miner wins only with power at least 900 epochs old (power lookback), and only once it is above the consensus minimum or fewer than 4 miners are.

Sector files are found as wdpost finds them: `[storage] sectors_dirs`.

The daemon signs with the worker key and submits blocks. It sends no message.

## What it refuses

These rules keep the miner from a consensus fault, which the chain penalises. None of them is configurable.

- **One block per round** (no double-fork mining). The round is recorded in `state.json`, synced to disk, before the block is submitted, and a recorded round is never mined again, also after a restart. If the record can't be written the block is not submitted. `winpost.lock` keeps a second daemon off the same state dir.
- **One block per parent set** (no time-offset mining). The parent tipset is recorded with the round, and no second block is made on the same parents at another height. When the parent set changes within a round (a late block joins the tipset), the round is already mined and stays that way.
- **Our own block among the parents** (no parent grinding). After a block of ours for round R, a tipset of height R is a base only if it holds a block of this miner. Lotus's slash filter refuses the same. Our block is recognised by its miner address, not its CID: the node returns the created block without its CID, and as there is one block per round at most, a block of ours at that height is that block. A round whose block was provably never handed to the node (paused or stopped while it waited for its time) is exempt. The outcome is `own_block_missing`.
- **A base behind the clock** (`node_behind`). When the node is not synced, or the base is more than 3 minutes old, nothing is mined: after an outage the chain catches up epoch by epoch from the old head, and a block at the clock's round on that head would be a fork far ahead of it.

A try that fails before anything is decided (the node has no beacon entry for the round yet, a failed RPC) doesn't forfeit the round: it is repeated on the next head polls, up to 5 times. From the recording of the round on nothing is repeated.

Pausing stops a block already won, too: the switch is read again right before the block is submitted.

## Requirements

- Linux and Go 1.27.3 or later.
- The `common` repo checked out next to this one: `go.mod` has `replace github.com/dire-states/filharmony-common => ../common`. The paths in the example config assume this layout:

  ```
  <root>/filharmony/common, wdpost, winpost, ...   the repos, side by side
  <root>/filharmony/run/tokens, params, parents    shared by the daemons
  <root>/filosophy                                 the fm-* binaries
  ```

- The fm-* binaries and the proof parameters, built in `<root>/filosophy` with `make` and `make params`.
- A Lotus node of the configured network and network version, and an API token of it with sign rights, in the file `[node] token_file` names. The miner's worker key, a BLS key, must be in the node's wallet: tickets and election proofs are signed with it.
- A control token, which the front ends present to this daemon. Any long random string in a file only its owner can read (the daemon refuses others):

  ```sh
  mkdir -p ../run/tokens
  openssl rand -hex 32 > ../run/tokens/winpost
  chmod 600 ../run/tokens/winpost
  ```

`[tasks] env` in the config adds variables to the environment of the fm-* tasks, over the daemon's own: the place for the proofs library's GPU settings, which `../filosophy/README.md` lists. The status shows their names. For GPU proving the fm-* binaries must be built with `make FEATURES=cuda`; a GPU build that can't use the card carries on with the CPU: the proof is good but slow, and the job record then has `gpu_fallback` with the library's warning (`job_status`, `job_list`).

## Run

```sh
make                                            # bin/filharmony-winpost
mkdir -p run
cp conf/winpost.example.toml run/winpost.toml   # then set [miner] actor and check the paths
bin/filharmony-winpost -config run/winpost.toml
```

`make test` runs `go vet` and the tests; it builds nothing into `bin/`. `deploy/filharmony-winpost.service` is a systemd user unit. The daemon can be restarted at any time.

## State

State lives in `state_dir`:

- `state.json`: the on/off switch, `mined_rounds` and `mined_parents` (the last 200 rounds a block was made for and their parent tipsets), and `unsent_rounds` (those of them whose block was never submitted). Never edit or remove it: it is what the rules above rest on.
- `winning.jsonl`: one JSON line per block submitted: `at`, `round`, `win_count`, `messages`, `proof_ms`.
- `jobs/`: one record per `fm-winpost` run, with the tail of its stderr when it failed. A proof process a killed daemon left behind is stopped by the next start.
- `winpost.lock`.

## Tools (control protocol v1)

| Tool | Kind | |
|---|---|---|
| `status` | read | enabled, watcher running, election counters, last mined rounds |
| `pause` | local, destructive | stop running elections and submitting blocks |
| `resume` | local | run the election every round again |

`status` has the last round's outcome in `stats.last_outcome`: `submitted`, `lost`, `ineligible`, `already_mined`, `own_block_missing`, `node_behind`, `paused` (won, but paused before the block was submitted), `won_not_submitted` or `error`, the last two with `stats.last_error`.
