// Package web serves the HTTP API and the browser UI.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/catphish/openhiknvr/internal/config"
	"github.com/catphish/openhiknvr/internal/events"
	"github.com/catphish/openhiknvr/internal/recorder"
	"github.com/catphish/openhiknvr/internal/store"
)

// Server is the HTTP server.
type Server struct {
	cfg        *config.Config
	st         *store.Store
	recorders  map[string]*recorder.Recorder
	collectors map[string]*events.Collector
	mux        *http.ServeMux
}

// New creates a server.
func New(cfg *config.Config, st *store.Store, recorders map[string]*recorder.Recorder, collectors map[string]*events.Collector) *Server {
	s := &Server{cfg: cfg, st: st, recorders: recorders, collectors: collectors, mux: http.NewServeMux()}
	s.routes()
	return s
}

// Run serves until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{Addr: s.cfg.Listen, Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	log.Printf("web ui on http://%s", s.cfg.Listen)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
