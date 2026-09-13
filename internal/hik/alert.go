package hik

import (
	"encoding/xml"
	"strings"
)

// Alert is a parsed EventNotificationAlert.
type Alert struct {
	XMLName          xml.Name `xml:"EventNotificationAlert"`
	ChannelID        int      `xml:"channelID"`
	DateTime         string   `xml:"dateTime"`
	ActivePostCount  int      `xml:"activePostCount"`
	EventType        string   `xml:"eventType"`
	EventState       string   `xml:"eventState"`
	EventDescription string   `xml:"eventDescription"`
	// the classified target of a motion detection (human|vehicle|animal)
	TargetType string `xml:"targetType"`
	// number of JPEGs the camera attaches to this alert in the stream
	DetectionPictureNumber int `xml:"detectionPicturesNumber"`
	// smart rules (intrusion, line crossing) report the triggered regions,
	// each with the target's bounding box; motion detection reports none
	DetectionRegions []Region `xml:"DetectionRegionList>DetectionRegionEntry"`
	// tracking id of the detected object, stable across the posts of an event
	TargetID int `xml:"targetID"`
}

// Region is a triggered rule region and the target found inside it.
type Region struct {
	RegionID        int    `xml:"regionID"`
	DetectionTarget string `xml:"detectionTarget"`
	TargetRect      *Rect  `xml:"TargetRect"`
}

// Rect is a target bounding box, as a fraction of the frame with the origin
// at the top left. (Note: rule polygons returned by the ISAPI *config*
// endpoints use a bottom-left origin instead; these do not.)
type Rect struct {
	X      float64 `xml:"X"`
	Y      float64 `xml:"Y"`
	Width  float64 `xml:"width"`
	Height float64 `xml:"height"`
}

// Class returns the classified target, from whichever element the firmware
// used: motion detection puts it in targetType, smart rules in the region.
func (a *Alert) Class() string {
	if a.TargetType != "" {
		return a.TargetType
	}
	for _, r := range a.DetectionRegions {
		if r.DetectionTarget != "" {
			return r.DetectionTarget
		}
	}
	return ""
}

// ExpectsPicture reports whether the alert announces an attached JPEG in the
// stream.
func (a *Alert) ExpectsPicture() bool { return a.DetectionPictureNumber > 0 }

// ParseAlert decodes an EventNotificationAlert XML document.
func ParseAlert(b []byte) (*Alert, error) {
	var a Alert
	if err := xml.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	a.EventType = strings.ToLower(a.EventType)
	return &a, nil
}

// IsHeartbeat reports whether the alert is the idle keep-alive the camera
// sends every few seconds.
func (a *Alert) IsHeartbeat() bool {
	return a.EventType == "videoloss" && a.EventState == "inactive"
}
