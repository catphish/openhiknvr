// Package hik talks to Hikvision cameras over ISAPI (HTTP + XML).
package hik

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// Client is an ISAPI client for one camera.
type Client struct {
	Base string // e.g. http://192.168.1.10:80
	User string
	Pass string
	HTTP *http.Client
}

// NewClient creates a client. Streaming requests (alert stream) get no
// overall timeout; other requests are bounded by ctx.
func NewClient(base, user, pass string) *Client {
	return &Client{Base: base, User: user, Pass: pass, HTTP: &http.Client{Transport: &http.Transport{
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}}}
}

// Do performs a request with HTTP Digest authentication (the camera answers
// 401 with a challenge; we retry once with the Authorization header).
func (c *Client) Do(ctx context.Context, method, path string, body []byte, contentType string) (*http.Response, error) {
	mk := func() (*http.Request, error) {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return req, nil
	}
	req, err := mk()
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	resp.Body.Close()
	auth, err := digestAuth(challenge, method, path, c.User, c.Pass)
	if err != nil {
		return nil, err
	}
	req, err = mk()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", auth)
	resp, err = c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, fmt.Errorf("authentication failed for %s", path)
	}
	return resp, nil
}

// Get fetches a path and returns the body, failing on non-2xx.
func (c *Client) Get(ctx context.Context, path string) ([]byte, error) {
	resp, err := c.Do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: HTTP %d: %.200s", path, resp.StatusCode, b)
	}
	return b, nil
}

func digestAuth(challenge, method, uri, user, pass string) (string, error) {
	if !strings.HasPrefix(challenge, "Digest ") {
		return "", fmt.Errorf("unsupported auth challenge %q", challenge)
	}
	params := map[string]string{}
	for _, kv := range splitParams(strings.TrimPrefix(challenge, "Digest ")) {
		k, v, _ := strings.Cut(kv, "=")
		params[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	realm, nonce, qop, opaque := params["realm"], params["nonce"], params["qop"], params["opaque"]
	h := func(s string) string { sum := md5.Sum([]byte(s)); return hex.EncodeToString(sum[:]) }
	ha1 := h(user + ":" + realm + ":" + pass)
	ha2 := h(method + ":" + uri)
	var resp string
	var b strings.Builder
	fmt.Fprintf(&b, `Digest username="%s", realm="%s", nonce="%s", uri="%s"`, user, realm, nonce, uri)
	if strings.Contains(qop, "auth") {
		var cn [8]byte
		rand.Read(cn[:])
		cnonce := hex.EncodeToString(cn[:])
		nc := "00000001"
		resp = h(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":auth:" + ha2)
		fmt.Fprintf(&b, `, qop=auth, nc=%s, cnonce="%s"`, nc, cnonce)
	} else {
		resp = h(ha1 + ":" + nonce + ":" + ha2)
	}
	fmt.Fprintf(&b, `, response="%s"`, resp)
	if opaque != "" {
		fmt.Fprintf(&b, `, opaque="%s"`, opaque)
	}
	if a := params["algorithm"]; a != "" {
		fmt.Fprintf(&b, `, algorithm=%s`, a)
	}
	return b.String(), nil
}

// splitParams splits a comma-separated header parameter list, respecting quotes.
func splitParams(s string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	for _, r := range s {
		switch {
		case r == '"':
			inQ = !inQ
			cur.WriteRune(r)
		case r == ',' && !inQ:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// Snapshot fetches a JPEG from the camera. width/height of 0 means native.
func (c *Client) Snapshot(ctx context.Context, channel int, width, height int) ([]byte, error) {
	path := fmt.Sprintf("/ISAPI/Streaming/channels/%d/picture", channel)
	if width > 0 && height > 0 {
		path += fmt.Sprintf("?videoResolutionWidth=%d&videoResolutionHeight=%d", width, height)
	}
	return c.Get(ctx, path)
}

// Time returns the camera's clock reading and the local time at which the
// response arrived, for computing the clock offset.
func (c *Client) Time(ctx context.Context) (cam time.Time, local time.Time, err error) {
	b, err := c.Get(ctx, "/ISAPI/System/time")
	local = time.Now()
	if err != nil {
		return time.Time{}, local, err
	}
	var t struct {
		LocalTime string `xml:"localTime"`
	}
	if err := xml.Unmarshal(b, &t); err != nil {
		return time.Time{}, local, err
	}
	cam, err = ParseTime(t.LocalTime)
	return cam, local, err
}

// ParseTime parses Hikvision's ISO-8601 timestamps ("2026-09-12T22:39:37+01:00").
func ParseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// Part is one part of the multipart alert stream.
type Part struct {
	ContentType string
	Body        []byte
	Header      textproto.MIMEHeader
}

// AlertStream opens /ISAPI/Event/notification/alertStream and calls fn for
// every part until the connection drops or ctx is cancelled.
func (c *Client) AlertStream(ctx context.Context, fn func(Part) error) error {
	resp, err := c.Do(ctx, http.MethodGet, "/ISAPI/Event/notification/alertStream", nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("alertStream: HTTP %d", resp.StatusCode)
	}
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return fmt.Errorf("alertStream: unexpected content type %q", resp.Header.Get("Content-Type"))
	}
	// The camera does not always terminate parts strictly per RFC 2046 (some
	// firmware omits the CRLF before the boundary), so use a tolerant reader.
	return readMultipart(bufio.NewReaderSize(resp.Body, 1<<20), params["boundary"], fn)
}

// readMultipart is a lenient multipart/mixed reader. Parts carrying a
// Content-Length are read exactly; otherwise the body runs until the next
// boundary line.
func readMultipart(r *bufio.Reader, boundary string, fn func(Part) error) error {
	delim := []byte("--" + boundary)
	atBoundary := false
	for {
		if !atBoundary {
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					return err
				}
				if bytes.HasPrefix(bytes.TrimSpace(line), delim) {
					break
				}
			}
		}
		atBoundary = false
		hdr, err := textproto.NewReader(r).ReadMIMEHeader()
		if err != nil {
			return err
		}
		var body []byte
		if cl := hdr.Get("Content-Length"); cl != "" {
			var n int
			if _, err := fmt.Sscanf(cl, "%d", &n); err != nil || n < 0 || n > 64<<20 {
				return fmt.Errorf("bad part Content-Length %q", cl)
			}
			body = make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return err
			}
		} else {
			var buf bytes.Buffer
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					return err
				}
				if bytes.HasPrefix(bytes.TrimSpace(line), delim) {
					atBoundary = true
					break
				}
				buf.Write(line)
			}
			body = bytes.TrimRight(buf.Bytes(), "\r\n")
		}
		if err := fn(Part{ContentType: hdr.Get("Content-Type"), Body: body, Header: hdr}); err != nil {
			return err
		}
	}
}
