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
