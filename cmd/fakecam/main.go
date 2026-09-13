// Command fakecam emulates the parts of a Hikvision camera that openhiknvr
// talks to: an RTSP server looping an H.265 file (with a tone as audio) and
// the ISAPI endpoints for time, snapshots and the alert stream, which emits
// scripted detections. Useful for development when no real events happen.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"
)

func main() {
	h265Path := flag.String("h265", "sample.h265", "Annex-B H.265 file to loop")
	rtspAddr := flag.String("rtsp", ":8554", "RTSP listen address")
	httpAddr := flag.String("http", ":8088", "HTTP (ISAPI) listen address")
	fps := flag.Int("fps", 25, "frames per second")
	user := flag.String("user", "admin", "ISAPI username")
	pass := flag.String("pass", "fake", "ISAPI password")
	clockOffset := flag.Duration("clock-offset", 60*time.Second, "camera clock error relative to this machine")
	period := flag.Duration("event-period", 40*time.Second, "time between scripted events")
	flag.Parse()

	stop := make(chan struct{})
	if err := startRTSP(*rtspAddr, *h265Path, *fps, stop); err != nil {
		log.Fatalf("rtsp: %v", err)
	}
	api := newISAPI(*user, *pass, *clockOffset, *period)
	mux := http.NewServeMux()
	api.routes(mux)
	go api.runScript(stop)
	go func() {
		log.Printf("isapi: serving on %s (user %s)", *httpAddr, *user)
		if err := http.ListenAndServe(*httpAddr, mux); err != nil {
			log.Fatalf("http: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	close(stop)
}
