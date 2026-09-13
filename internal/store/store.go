// Package store is the SQLite index of recordings and events.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Segment is one recording file (fragmented MP4).
type Segment struct {
	ID        int64  `json:"id"`
	Camera    string `json:"camera"`
	Track     string `json:"track"` // "video" or "audio"
	Path      string `json:"path"`  // relative to storage dir
	StartMS   int64  `json:"start_ms"`
	EndMS     int64  `json:"end_ms"`
	InitSize  int64  `json:"init_size"`
	Timescale int    `json:"timescale"`
	Codec     string `json:"codec"` // MSE codec string, e.g. hvc1.1.6.L150.B0
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Complete  bool   `json:"complete"`
}

// Fragment is one moof+mdat pair inside a segment.
type Fragment struct {
	SegmentID  int64 `json:"segment_id"`
	Seq        int   `json:"seq"`
	StartMS    int64 `json:"start_ms"`
	DurationMS int64 `json:"duration_ms"`
	Offset     int64 `json:"offset"`
	Size       int64 `json:"size"`
	TFDT       int64 `json:"tfdt"` // baseMediaDecodeTime in track timescale
	Keyframe   bool  `json:"keyframe"`
}

// Event is one camera event (alarm start/stop, detection, ...).
type Event struct {
	ID       int64  `json:"id"`
	Camera   string `json:"camera"`
	StartMS  int64  `json:"start_ms"`
	EndMS    int64  `json:"end_ms"` // 0 while active
	Type     string `json:"type"`
	Target   string `json:"target,omitempty"`
	Detail   string `json:"detail,omitempty"` // JSON blob with rects etc.
	Snapshot string `json:"snapshot,omitempty"`
	Raw      string `json:"-"`
}

// Open opens (creating if needed) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: one writer, serialize everything for simplicity
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS segments(
	id INTEGER PRIMARY KEY,
	camera TEXT NOT NULL,
	track TEXT NOT NULL,
	path TEXT NOT NULL UNIQUE,
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL,
	init_size INTEGER NOT NULL,
	timescale INTEGER NOT NULL,
	codec TEXT NOT NULL,
	width INTEGER NOT NULL DEFAULT 0,
	height INTEGER NOT NULL DEFAULT 0,
	complete INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS segments_time ON segments(camera, track, start_ms);
CREATE TABLE IF NOT EXISTS fragments(
	segment_id INTEGER NOT NULL REFERENCES segments(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	start_ms INTEGER NOT NULL,
	duration_ms INTEGER NOT NULL,
	offset INTEGER NOT NULL,
	size INTEGER NOT NULL,
	tfdt INTEGER NOT NULL,
	keyframe INTEGER NOT NULL,
	PRIMARY KEY(segment_id, seq)
);
CREATE INDEX IF NOT EXISTS fragments_time ON fragments(segment_id, start_ms);
CREATE TABLE IF NOT EXISTS events(
	id INTEGER PRIMARY KEY,
	camera TEXT NOT NULL,
	start_ms INTEGER NOT NULL,
	end_ms INTEGER NOT NULL DEFAULT 0,
	type TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	snapshot TEXT NOT NULL DEFAULT '',
	raw TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_time ON events(camera, start_ms);
`)
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// InsertSegment creates a segment row and returns its id.
func (s *Store) InsertSegment(seg *Segment) error {
	res, err := s.db.Exec(`INSERT INTO segments(camera,track,path,start_ms,end_ms,init_size,timescale,codec,width,height,complete)
		VALUES(?,?,?,?,?,?,?,?,?,?,0)`,
		seg.Camera, seg.Track, seg.Path, seg.StartMS, seg.EndMS, seg.InitSize, seg.Timescale, seg.Codec, seg.Width, seg.Height)
	if err != nil {
		return err
	}
	seg.ID, err = res.LastInsertId()
	return err
}

// AddFragment appends a fragment and extends the segment end time.
func (s *Store) AddFragment(f *Fragment) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO fragments(segment_id,seq,start_ms,duration_ms,offset,size,tfdt,keyframe) VALUES(?,?,?,?,?,?,?,?)`,
		f.SegmentID, f.Seq, f.StartMS, f.DurationMS, f.Offset, f.Size, f.TFDT, f.Keyframe); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE segments SET end_ms=? WHERE id=? AND end_ms<?`,
		f.StartMS+f.DurationMS, f.SegmentID, f.StartMS+f.DurationMS); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteSegment marks a segment as finished (no more fragments coming).
func (s *Store) CompleteSegment(id int64) error {
	_, err := s.db.Exec(`UPDATE segments SET complete=1 WHERE id=?`, id)
	return err
}

// CompleteAllSegments marks every open segment complete (used at startup to
// tidy up after a crash; the files are still valid up to their last fragment).
func (s *Store) CompleteAllSegments() error {
	_, err := s.db.Exec(`UPDATE segments SET complete=1 WHERE complete=0`)
	return err
}

// Segments returns segments of a camera/track overlapping [from,to).
func (s *Store) Segments(ctx context.Context, camera, track string, fromMS, toMS int64) ([]Segment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,camera,track,path,start_ms,end_ms,init_size,timescale,codec,width,height,complete
		FROM segments WHERE camera=? AND track=? AND end_ms>? AND start_ms<? ORDER BY start_ms`, camera, track, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Segment
	for rows.Next() {
		var g Segment
		if err := rows.Scan(&g.ID, &g.Camera, &g.Track, &g.Path, &g.StartMS, &g.EndMS, &g.InitSize, &g.Timescale, &g.Codec, &g.Width, &g.Height, &g.Complete); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Segment returns one segment by id.
func (s *Store) Segment(ctx context.Context, id int64) (*Segment, error) {
	var g Segment
	err := s.db.QueryRowContext(ctx, `SELECT id,camera,track,path,start_ms,end_ms,init_size,timescale,codec,width,height,complete FROM segments WHERE id=?`, id).
		Scan(&g.ID, &g.Camera, &g.Track, &g.Path, &g.StartMS, &g.EndMS, &g.InitSize, &g.Timescale, &g.Codec, &g.Width, &g.Height, &g.Complete)
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// Fragments returns fragments of a segment overlapping [from,to); a zero range means all.
func (s *Store) Fragments(ctx context.Context, segmentID int64, fromMS, toMS int64) ([]Fragment, error) {
	q := `SELECT segment_id,seq,start_ms,duration_ms,offset,size,tfdt,keyframe FROM fragments WHERE segment_id=?`
	args := []any{segmentID}
	if toMS > 0 {
		q += ` AND start_ms+duration_ms>? AND start_ms<?`
		args = append(args, fromMS, toMS)
	}
	q += ` ORDER BY seq`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fragment
	for rows.Next() {
		var f Fragment
		if err := rows.Scan(&f.SegmentID, &f.Seq, &f.StartMS, &f.DurationMS, &f.Offset, &f.Size, &f.TFDT, &f.Keyframe); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// InsertEvent stores a new event and returns its id.
func (s *Store) InsertEvent(e *Event) error {
	res, err := s.db.Exec(`INSERT INTO events(camera,start_ms,end_ms,type,target,detail,snapshot,raw) VALUES(?,?,?,?,?,?,?,?)`,
		e.Camera, e.StartMS, e.EndMS, e.Type, e.Target, e.Detail, e.Snapshot, e.Raw)
	if err != nil {
		return err
	}
	e.ID, err = res.LastInsertId()
	return err
}

// UpdateEvent rewrites the mutable fields of an event.
func (s *Store) UpdateEvent(e *Event) error {
	_, err := s.db.Exec(`UPDATE events SET end_ms=?,target=?,detail=?,snapshot=? WHERE id=?`,
		e.EndMS, e.Target, e.Detail, e.Snapshot, e.ID)
	return err
}

// Events returns events of a camera overlapping [from,to).
func (s *Store) Events(ctx context.Context, camera string, fromMS, toMS int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,camera,start_ms,end_ms,type,target,detail,snapshot FROM events
		WHERE camera=? AND (end_ms>? OR end_ms=0) AND start_ms<? ORDER BY start_ms`, camera, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Camera, &e.StartMS, &e.EndMS, &e.Type, &e.Target, &e.Detail, &e.Snapshot); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// OldestSegment returns the oldest segment across all cameras, or nil.
func (s *Store) OldestSegment(ctx context.Context) (*Segment, error) {
	var g Segment
	err := s.db.QueryRowContext(ctx, `SELECT id,camera,track,path,start_ms,end_ms,init_size,timescale,codec,width,height,complete FROM segments WHERE complete=1 ORDER BY start_ms LIMIT 1`).
		Scan(&g.ID, &g.Camera, &g.Track, &g.Path, &g.StartMS, &g.EndMS, &g.InitSize, &g.Timescale, &g.Codec, &g.Width, &g.Height, &g.Complete)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// DeleteSegment removes a segment and its fragments from the index.
func (s *Store) DeleteSegment(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM fragments WHERE segment_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MS converts a time to Unix milliseconds.
func MS(t time.Time) int64 { return t.UnixMilli() }

// String implements fmt.Stringer for logging.
func (g Segment) String() string {
	return fmt.Sprintf("%s/%s %s", g.Camera, g.Track, g.Path)
}

// FragmentSpan returns the byte range covering fragments [fromSeq, toSeq] of
// a segment. Fragments are appended in order so the range is contiguous.
func (s *Store) FragmentSpan(ctx context.Context, segmentID int64, fromSeq, toSeq int) (offset, size int64, err error) {
	var first, lastOff, lastSize int64
	err = s.db.QueryRowContext(ctx, `SELECT offset FROM fragments WHERE segment_id=? AND seq=?`, segmentID, fromSeq).Scan(&first)
	if err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT offset,size FROM fragments WHERE segment_id=? AND seq=?`, segmentID, toSeq).Scan(&lastOff, &lastSize)
	if err != nil {
		return 0, 0, err
	}
	return first, lastOff + lastSize - first, nil
}

// SetSnapshot records the snapshot path of an event.
func (s *Store) SetSnapshot(id int64, path string) error {
	_, err := s.db.Exec(`UPDATE events SET snapshot=? WHERE id=?`, path, id)
	return err
}

// Cameras lists the camera names present in the index.
func (s *Store) Cameras(ctx context.Context) []string {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT camera FROM segments ORDER BY camera`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			out = append(out, c)
		}
	}
	return out
}

// SetZoom records the zoomed-thumbnail path inside an event's detail JSON.
func (s *Store) SetZoom(id int64, path string) error {
	_, err := s.db.Exec(`UPDATE events SET detail=json_set(CASE WHEN json_valid(detail) THEN detail ELSE '{}' END,'$.zoom',?) WHERE id=?`, path, id)
	return err
}

// EventsWithoutZoom returns completed events of the given types that have no
// zoomed thumbnail yet, oldest first.
func (s *Store) EventsWithoutZoom(ctx context.Context, camera string, types []string) ([]Event, error) {
	q := `SELECT id,camera,start_ms,end_ms,type,target,detail,snapshot FROM events
	      WHERE camera=? AND end_ms>0 AND json_extract(detail,'$.zoom') IS NULL`
	args := []any{camera}
	if len(types) > 0 {
		q += ` AND type IN (` + strings.Repeat("?,", len(types)-1) + `?)`
		for _, t := range types {
			args = append(args, t)
		}
	}
	q += ` ORDER BY start_ms`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Camera, &e.StartMS, &e.EndMS, &e.Type, &e.Target, &e.Detail, &e.Snapshot); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
