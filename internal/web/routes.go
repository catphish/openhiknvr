package web

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/catphish/openhiknvr/internal/recorder"
	"github.com/catphish/openhiknvr/internal/store"
)

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/cameras", s.handleCameras)
	s.mux.HandleFunc("GET /api/recordings", s.handleRecordings)
	s.mux.HandleFunc("GET /api/segments/{id}/fragments", s.handleFragments)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("GET /media/{id}/init", s.handleMediaInit)
	s.mux.HandleFunc("GET /media/{id}/frags", s.handleMediaFrags)
	s.mux.HandleFunc("GET /media/{id}/file", s.handleMediaFile)
	s.mux.HandleFunc("GET /api/debug/delay", func(w http.ResponseWriter, r *http.Request) {
		ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
		if ms > 30000 {
			ms = 30000
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}
		w.Header().Set("Content-Type", "image/gif")
		w.Write([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"))
	})
	s.mux.Handle("GET /snapshots/", http.StripPrefix("/snapshots/", http.FileServer(http.Dir(filepath.Join(s.cfg.StorageDir, "snapshots")))))
	s.mux.Handle("GET /", noCache(http.FileServerFS(s.webFS())))
}

// noCache makes the browser revalidate the UI on every load. The interface is
// a set of ES modules that import one another, so a stale copy of any single
// file breaks the whole page; recordings and snapshots never change once
// written and stay cacheable.
func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// webFS serves the UI from disk when web_dir is configured (development),
// otherwise from the embedded copy.
func (s *Server) webFS() fs.FS {
	if s.cfg.WebDir != "" {
		return os.DirFS(s.cfg.WebDir)
	}
	sub, _ := fs.Sub(embeddedWeb, "static")
	return sub
}

type cameraInfo struct {
	// Name identifies the camera in queries and links; Display is the label.
	Name     string `json:"name"`
	Display  string `json:"display"`
	Recorder any    `json:"recorder"`
	Events   any    `json:"events"`
}

func (s *Server) handleCameras(w http.ResponseWriter, r *http.Request) {
	out := []cameraInfo{}
	for _, cam := range s.cfg.Cameras {
		out = append(out, cameraInfo{
			Name:     cam.Name,
			Display:  cam.DisplayName,
			Recorder: s.recorders[cam.Name].Status,
			Events:   s.collectors[cam.Name].Status,
		})
	}
	writeJSON(w, out)
}

// queryRange parses from/to (unix ms) query parameters; to defaults to now,
// from to one hour before to.
func queryRange(r *http.Request) (from, to int64, err error) {
	to = time.Now().UnixMilli()
	if v := r.URL.Query().Get("to"); v != "" {
		if to, err = parseMS(v); err != nil {
			return 0, 0, err
		}
	}
	from = to - 3600_000
	if v := r.URL.Query().Get("from"); v != "" {
		if from, err = parseMS(v); err != nil {
			return 0, 0, err
		}
	}
	return from, to, nil
}

// parseMS accepts integer or fractional millisecond timestamps.
func parseMS(v string) (int64, error) {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("bad timestamp %q", v)
	}
	return int64(math.Round(f)), nil
}

func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request) {
	from, to, err := queryRange(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	track := r.URL.Query().Get("track")
	if track == "" {
		track = "video"
	}
	segs, err := s.st.Segments(r.Context(), r.URL.Query().Get("camera"), track, from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if segs == nil {
		segs = []store.Segment{}
	}
	writeJSON(w, segs)
}

func (s *Server) handleFragments(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	var from, to int64
	if r.URL.Query().Get("from") != "" || r.URL.Query().Get("to") != "" {
		if from, to, err = queryRange(r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	frags, err := s.st.Fragments(r.Context(), id, from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if frags == nil {
		frags = []store.Fragment{}
	}
	writeJSON(w, frags)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	from, to, err := queryRange(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	evs, err := s.st.Events(r.Context(), r.URL.Query().Get("camera"), from, to)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if evs == nil {
		evs = []store.Event{}
	}
	writeJSON(w, evs)
}

// openSegment looks up a segment and opens its file.
func (s *Server) openSegment(w http.ResponseWriter, r *http.Request) (*store.Segment, *os.File, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return nil, nil, false
	}
	seg, err := s.st.Segment(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return nil, nil, false
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, nil, false
	}
	f, err := os.Open(filepath.Join(s.cfg.StorageDir, seg.Path))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, nil, false
	}
	return seg, f, true
}

func serveSection(w http.ResponseWriter, r *http.Request, f *os.File, off, size int64) {
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(f, off, size))
}

// handleMediaInit serves the init section. ?colr=primaries,transfer,matrix,fullrange
// patches a colr box into the sample entry (used to test colour signalling).
func (s *Server) handleMediaInit(w http.ResponseWriter, r *http.Request) {
	seg, f, ok := s.openSegment(w, r)
	if !ok {
		return
	}
	defer f.Close()
	if v := r.URL.Query().Get("colr"); v != "" {
		c, err := recorder.ParseColr(v)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		init := make([]byte, seg.InitSize)
		if _, err := f.ReadAt(init, 0); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		patched, err := recorder.AddColr(init, c)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Write(patched)
		return
	}
	serveSection(w, r, f, 0, seg.InitSize)
}

// handleMediaFrags serves fragments from..to (inclusive sequence numbers) as
// one contiguous byte range of the file.
func (s *Server) handleMediaFrags(w http.ResponseWriter, r *http.Request) {
	seg, f, ok := s.openSegment(w, r)
	if !ok {
		return
	}
	defer f.Close()
	from, err1 := strconv.Atoi(r.URL.Query().Get("from"))
	to, err2 := strconv.Atoi(r.URL.Query().Get("to"))
	if err1 != nil || err2 != nil || to < from {
		http.Error(w, "from/to required", http.StatusBadRequest)
		return
	}
	off, size, err := s.st.FragmentSpan(r.Context(), seg.ID, from, to)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	serveSection(w, r, f, off, size)
}

func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	seg, f, ok := s.openSegment(w, r)
	if !ok {
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filepath.Base(seg.Path)+"\"")
	http.ServeContent(w, r, seg.Path, time.Time{}, f)
}
