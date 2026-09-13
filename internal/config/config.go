// Package config loads the TOML configuration file.
package config

import (
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/BurntSushi/toml"
)

// Camera describes one camera to record.
//
// Name is the camera's permanent identifier: it keys the database, names the
// directories on disk and appears in links, so it must never change once a
// camera has recorded anything. DisplayName is what people see and can be
// edited freely.
type Camera struct {
	Name            string `toml:"name"`
	DisplayName     string `toml:"display_name"`
	Host            string `toml:"host"`
	User            string `toml:"user"`
	Pass            string `toml:"pass"`
	RTSPPath        string `toml:"rtsp_path"`
	RTSPPort        int    `toml:"rtsp_port"`
	HTTPPort        int    `toml:"http_port"`
	RTSPTunnel      bool   `toml:"rtsp_tunnel"`
	SegmentMinutes  int    `toml:"segment_minutes"`
	FragmentSeconds int    `toml:"fragment_seconds"`
	RecordAudio     *bool  `toml:"record_audio"`
	SnapshotWidth   int    `toml:"snapshot_width"`
	SnapshotHeight  int    `toml:"snapshot_height"`
	OSDMask         string `toml:"osd_mask"`
}

// OSDRect returns the region ignored when locating motion, as fractions of
// the frame. The camera's burned-in timestamp changes every second, so it
// registers as motion; everything inside this rectangle is skipped. An empty
// string disables masking.
func (c *Camera) OSDRect() (x, y, w, h float64, ok bool) {
	if c.OSDMask == "" {
		return 0, 0, 0, 0, false
	}
	if _, err := fmt.Sscanf(c.OSDMask, "%f,%f,%f,%f", &x, &y, &w, &h); err != nil {
		return 0, 0, 0, 0, false
	}
	return x, y, w, h, w > 0 && h > 0
}

// Config is the top-level configuration.
type Config struct {
	StorageDir    string   `toml:"storage_dir"`
	Listen        string   `toml:"listen"`
	WebDir        string   `toml:"web_dir"` // serve UI from this directory instead of the embedded copy
	MinFreeGiB    float64  `toml:"min_free_gib"`
	RetentionDays int      `toml:"retention_days"`
	Cameras       []Camera `toml:"camera"`
}

var nameRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// Load reads and validates a config file, filling in defaults.
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown config keys: %v", undecoded)
	}
	if c.StorageDir == "" {
		c.StorageDir = "./recordings"
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.MinFreeGiB == 0 {
		c.MinFreeGiB = 10
	}
	if len(c.Cameras) == 0 {
		return nil, fmt.Errorf("no [[camera]] entries")
	}
	seen := map[string]bool{}
	for i := range c.Cameras {
		cam := &c.Cameras[i]
		if !nameRe.MatchString(cam.Name) {
			return nil, fmt.Errorf("camera %d: invalid name %q (identifier: lowercase letters, digits, - and _)", i, cam.Name)
		}
		if cam.DisplayName == "" {
			cam.DisplayName = cam.Name
		}
		if seen[cam.Name] {
			return nil, fmt.Errorf("duplicate camera name %q", cam.Name)
		}
		seen[cam.Name] = true
		if cam.Host == "" {
			return nil, fmt.Errorf("camera %q: host required", cam.Name)
		}
		if cam.RTSPPath == "" {
			cam.RTSPPath = "/Streaming/Channels/101"
		}
		if cam.RTSPPort == 0 {
			cam.RTSPPort = 554
		}
		if cam.HTTPPort == 0 {
			cam.HTTPPort = 80
		}
		if cam.SegmentMinutes <= 0 {
			cam.SegmentMinutes = 10
		}
		if cam.FragmentSeconds <= 0 {
			cam.FragmentSeconds = 1
		}
		if cam.RecordAudio == nil {
			t := true
			cam.RecordAudio = &t
		}
		if cam.SnapshotWidth == 0 && cam.SnapshotHeight == 0 {
			cam.SnapshotWidth, cam.SnapshotHeight = 1920, 1080
		}
		if cam.OSDMask == "" {
			// default covers the top-left timestamp overlay, measured at
			// x 0.065..0.410, y 0.004..0.125 on a DS-2CD2387G3
			cam.OSDMask = "0,0,0.45,0.15"
		}
		if _, _, _, _, ok := cam.OSDRect(); !ok && cam.OSDMask != "none" {
			return nil, fmt.Errorf("camera %q: bad osd_mask %q, want \"x,y,w,h\" or \"none\"", cam.Name, cam.OSDMask)
		}
		// allow ${ENV} in password so secrets can stay out of the file
		cam.Pass = os.ExpandEnv(cam.Pass)
		cam.User = os.ExpandEnv(cam.User)
	}
	return &c, nil
}

// SegmentDuration returns the target length of a recording file.
func (c *Camera) SegmentDuration() time.Duration {
	return time.Duration(c.SegmentMinutes) * time.Minute
}

// FragmentDuration returns the target fMP4 fragment length.
func (c *Camera) FragmentDuration() time.Duration {
	return time.Duration(c.FragmentSeconds) * time.Second
}

// RTSPURL builds the RTSP URL including credentials.
func (c *Camera) RTSPURL() string {
	port := c.RTSPPort
	if c.RTSPTunnel {
		port = c.HTTPPort
	}
	return fmt.Sprintf("rtsp://%s:%s@%s:%d%s", c.User, c.Pass, c.Host, port, c.RTSPPath)
}

// HTTPBase returns the base URL of the camera's web/ISAPI server.
func (c *Camera) HTTPBase() string {
	return fmt.Sprintf("http://%s:%d", c.Host, c.HTTPPort)
}
