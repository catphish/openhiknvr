package store

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Retention deletes the oldest complete segments while the storage volume has
// less than minFreeBytes free, or while segments are older than maxAge (0 =
// no age limit). It removes the media file and then the index rows; snapshot
// files older than the oldest remaining segment are removed too.
func (s *Store) Retention(ctx context.Context, storageDir string, minFreeBytes uint64, maxAge time.Duration) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seg, err := s.OldestSegment(ctx)
		if err != nil || seg == nil {
			return err
		}
		free, err := freeBytes(storageDir)
		if err != nil {
			return err
		}
		tooOld := maxAge > 0 && time.Since(time.UnixMilli(seg.EndMS)) > maxAge
		if free >= minFreeBytes && !tooOld {
			return nil
		}
		path := filepath.Join(storageDir, seg.Path)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := s.DeleteSegment(seg.ID); err != nil {
			return err
		}
		log.Printf("retention: removed %s (free %.1f GiB, age %s)", seg.Path, float64(free)/(1<<30), time.Since(time.UnixMilli(seg.StartMS)).Round(time.Minute))
		s.pruneSnapshots(ctx, storageDir, seg.Camera)
	}
}

// pruneSnapshots deletes snapshot files and event rows for a camera that are
// older than its oldest remaining recording.
func (s *Store) pruneSnapshots(ctx context.Context, storageDir, camera string) {
	var oldest int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(start_ms),0) FROM segments WHERE camera=?`, camera).Scan(&oldest)
	if err != nil || oldest == 0 {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, snapshot FROM events WHERE camera=? AND start_ms<? AND (end_ms<? OR end_ms=0)`, camera, oldest, oldest)
	if err != nil {
		return
	}
	type ev struct {
		id   int64
		snap string
	}
	var evs []ev
	for rows.Next() {
		var e ev
		if rows.Scan(&e.id, &e.snap) == nil {
			evs = append(evs, e)
		}
	}
	rows.Close()
	for _, e := range evs {
		if e.snap != "" {
			os.Remove(filepath.Join(storageDir, e.snap))
		}
		s.db.Exec(`DELETE FROM events WHERE id=?`, e.id)
	}
}

func freeBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
