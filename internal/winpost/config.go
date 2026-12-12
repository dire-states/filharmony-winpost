package winpost

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/filecoin-project/go-address"

	"github.com/dire-states/filharmony-common/config"
)

// Config is winpost.toml. Relative paths resolve against the file's directory.
type Config struct {
	Name     string `toml:"name"`
	StateDir string `toml:"state_dir"`
	// EnabledAtStart is the duty's switch when the state dir is new; after
	// that the persisted switch (pause/resume) wins. Default false: a miner
	// below the minimum power can't win anyway.
	EnabledAtStart *bool `toml:"enabled_at_start"`
	// PropagationDelay is how long after a base's timestamp the miner waits
	// for late blocks before mining on it. Default 6s.
	PropagationDelay string `toml:"propagation_delay"`

	Node    config.Node   `toml:"node"`
	Miner   MinerConfig   `toml:"miner"`
	Storage StorageConfig `toml:"storage"`
	// Tasks adds variables to the fm-* tasks' environment (GPU settings).
	Tasks   config.Tasks   `toml:"tasks"`
	Control config.Control `toml:"control"`

	actor            address.Address
	propagationDelay time.Duration
}

type MinerConfig struct {
	// Actor is the miner actor (t0…). Empty until the admin sealer created it;
	// the daemon idles until then.
	Actor string `toml:"actor"`
}

// StorageConfig locates the sectors and the task binaries.
type StorageConfig struct {
	// SectorsDirs are every sealer's sectors directory as mounted on this
	// host; each holds <n>/sealed and <n>/cache.
	SectorsDirs []string `toml:"sectors_dirs"`
	BinDir      string   `toml:"bin_dir"`
	ParamsDir   string   `toml:"params_dir"`
	ParentsDir  string   `toml:"parents_dir"`
}

// DefaultPropagationDelay is buildconstants.PropagationDelaySecs of Lotus on
// butterflynet, which the private network is built like (mainnet has 10 s).
const DefaultPropagationDelay = 6 * time.Second

// DefaultListen is where the control protocol listens unless configured.
const DefaultListen = "127.0.0.1:8702"

// LoadConfig reads and validates the config at path.
func LoadConfig(path string) (*Config, error) {
	c, err := loadConfig(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func loadConfig(path string) (*Config, error) {
	var c Config
	if err := config.Decode(path, &c); err != nil {
		return nil, err
	}
	if err := c.Tasks.Check(); err != nil {
		return nil, err
	}
	base := filepath.Dir(path)
	if err := c.Node.Check(base); err != nil {
		return nil, err
	}
	if err := config.Required("state_dir", c.StateDir, "storage.bin_dir", c.Storage.BinDir, "storage.params_dir", c.Storage.ParamsDir); err != nil {
		return nil, err
	}
	if len(c.Storage.SectorsDirs) == 0 {
		return nil, errors.New("missing required keys: storage.sectors_dirs")
	}
	ps := []*string{&c.StateDir, &c.Storage.BinDir, &c.Storage.ParamsDir, &c.Storage.ParentsDir}
	for i := range c.Storage.SectorsDirs {
		ps = append(ps, &c.Storage.SectorsDirs[i])
	}
	if err := config.Paths(base, ps...); err != nil {
		return nil, err
	}
	if c.Storage.ParentsDir == "" {
		c.Storage.ParentsDir = filepath.Join(c.StateDir, "parents")
	}
	if err := c.Control.Check(base, DefaultListen); err != nil {
		return nil, err
	}
	var err error
	if c.actor, err = config.Actor("miner.actor", c.Miner.Actor); err != nil {
		return nil, err
	}
	if c.EnabledAtStart == nil {
		c.EnabledAtStart = new(false)
	}
	c.propagationDelay = DefaultPropagationDelay
	if c.PropagationDelay != "" {
		if c.propagationDelay, err = time.ParseDuration(c.PropagationDelay); err != nil || c.propagationDelay < 0 {
			return nil, fmt.Errorf("propagation_delay: %q is not a duration of zero or more (e.g. \"6s\")", c.PropagationDelay)
		}
	}
	return &c, nil
}
