// Command openhiknvr records Hikvision cameras and serves a web UI.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/catphish/openhiknvr/internal/config"
	"github.com/catphish/openhiknvr/internal/events"
	"github.com/catphish/openhiknvr/internal/recorder"
	"github.com/catphish/openhiknvr/internal/store"
	"github.com/catphish/openhiknvr/internal/web"
)

func main() {
	cfgPath := flag.String("config", "config.toml", "path to config file")
	backfill := flag.Bool("backfill-zooms", false, "generate zoomed thumbnails for past events, then exit")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := os.MkdirAll(cfg.StorageDir, 0o755); err != nil {
		log.Fatalf("storage: %v", err)
	}
	st, err := store.Open(filepath.Join(cfg.StorageDir, "index.db"))
	if err != nil {
		log.Fatalf("index: %v", err)
	}
	defer st.Close()
	if err := st.CompleteAllSegments(); err != nil {
		log.Fatalf("index: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *backfill {
		for _, cam := range cfg.Cameras {
			if err := events.New(cam, st, cfg.StorageDir).BackfillZooms(ctx); err != nil {
				log.Fatalf("backfill: %v", err)
			}
		}
		return
	}

	var wg sync.WaitGroup
	recorders := map[string]*recorder.Recorder{}
	collectors := map[string]*events.Collector{}
	for _, cam := range cfg.Cameras {
		rec := recorder.New(cam, st, cfg.StorageDir)
		recorders[cam.Name] = rec
		col := events.New(cam, st, cfg.StorageDir)
		collectors[cam.Name] = col
		wg.Add(2)
		go func() {
			defer wg.Done()
			rec.Run(ctx)
		}()
		go func() {
			defer wg.Done()
			col.Run(ctx)
		}()
	}

	// retention runs every minute
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			if err := st.Retention(ctx, cfg.StorageDir, uint64(cfg.MinFreeGiB*(1<<30)), time.Duration(cfg.RetentionDays)*24*time.Hour); err != nil && ctx.Err() == nil {
				log.Printf("retention: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()

	srv := web.New(cfg, st, recorders, collectors)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := srv.Run(ctx); err != nil {
			log.Printf("web: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Printf("shutting down")
	wg.Wait()
}
