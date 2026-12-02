package server

import (
	"context"
	"time"

	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/snapshot"
)

// StartSnapshotPrewarm keeps the newest snapshot of every builder server in the page cache (see snapshot.Prewarm). It does nothing unless the
// snapshot feature is enabled and prewarm_interval_minutes > 0, and it never blocks Wings: one goroutine, one snapshot at a time.
func StartSnapshotPrewarm(ctx context.Context) {
	cfg := config.Get().Docker.Snapshot
	if !cfg.Enabled || cfg.PrewarmIntervalMinutes <= 0 {
		return
	}
	go func() {
		t := time.NewTimer(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			prewarmOnce(ctx, cfg)
			t.Reset(time.Duration(cfg.PrewarmIntervalMinutes) * time.Minute)
		}
	}()
}

func prewarmOnce(ctx context.Context, cfg config.SnapshotConfiguration) {
	st, err := SnapshotStore()
	if err != nil {
		return
	}
	for _, sv := range cfg.Servers {
		if sv.Source != "" {
			continue // instances restore from their source's snapshot
		}
		list, err := st.List(sv.UUID)
		if err != nil || len(list) == 0 {
			continue
		}
		newest := list[0]
		for _, m := range list {
			if m.CreatedAt.After(newest.CreatedAt) {
				newest = m
			}
		}
		dir, err := st.Dir(newest.ServerUUID, newest.ID)
		if err != nil {
			continue
		}
		t0 := time.Now()
		n, err := snapshot.Prewarm(ctx, dir)
		if err != nil {
			return
		}
		log.WithFields(log.Fields{"server": sv.UUID, "snapshot": newest.ID, "mb": n >> 20, "seconds": time.Since(t0).Seconds()}).Debug("snapshot: page cache prewarmed")
	}
}
