// Command filharmony-winpost runs the miner's elections and produces blocks.
// It serves control protocol v1.
//
//	filharmony-winpost [-config winpost.toml]
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-winpost/internal/winpost"
)

func main() {
	configPath := flag.String("config", "", "path to the config file (default winpost.toml next to the executable, in its parent dir, or in ../run)")
	flag.Parse()
	log.SetOutput(os.Stderr)
	log.SetPrefix("winpost: ")

	path := *configPath
	if path == "" {
		p, err := config.DefaultPath("winpost.toml")
		if err != nil {
			log.Fatal(err)
		}
		path = p
	}
	cfg, err := winpost.LoadConfig(path)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := winpost.Run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
