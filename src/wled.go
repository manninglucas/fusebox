package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// WLEDClient pushes light state to a WLED controller and reads it back.
// Implementations must be safe for concurrent use.
type WLEDClient interface {
	SetLight(ctx context.Context, address string, s DesiredState) error
	GetState(ctx context.Context, address string) (DeviceState, error)
}

// DeviceState is a partial state read from the controller; nil fields were
// absent from the response and must leave cached state untouched.
type DeviceState struct {
	Power      *bool
	Brightness *int
	Color      *RGB
}

// wledSegment is the minimal segment object we control: primary color only.
// Per the WLED JSON API, col holds up to 3 colors; each is an RGB(W) array.
type wledSegment struct {
	Col [][3]uint8 `json:"col"`
}

// wledStatePayload is the state object POSTed to /json/state.
// Every write pushes the full desired state (power + brightness + color)
// so the controller converges even if a previous call was lost.
type wledStatePayload struct {
	On  bool          `json:"on"`
	Bri int           `json:"bri"`
	Seg []wledSegment `json:"seg"`
}

type httpWLEDClient struct {
	http *http.Client
}

func newHTTPWLEDClient(timeout time.Duration) *httpWLEDClient {
	return &httpWLEDClient{http: &http.Client{Timeout: timeout}}
}

// wledStateURL turns a config address into a POST target. Accepts a bare
// host ("wled-diningroom.local", "192.168.1.10", "host:port") or a full URL.
func wledStateURL(address string) string {
	a := strings.TrimSpace(address)
	a = strings.TrimSuffix(a, "/")
	if strings.HasSuffix(a, "/json/state") {
		return a
	}
	a = strings.TrimSuffix(a, "/json")
	if !strings.HasPrefix(a, "http://") && !strings.HasPrefix(a, "https://") {
		a = "http://" + a
	}
	return a + "/json/state"
}

func (c *httpWLEDClient) SetLight(ctx context.Context, address string, s DesiredState) error {
	payload := wledStatePayload{
		On:  s.Power,
		Bri: s.Brightness,
		Seg: []wledSegment{{Col: [][3]uint8{{s.Color.R, s.Color.G, s.Color.B}}}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode wled payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wledStateURL(address), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build wled request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("post %s: %w", wledStateURL(address), err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("post %s: status %s", wledStateURL(address), resp.Status)
	}
	return nil
}

// wledGetState mirrors the state object returned by GET /json/state.
// Pointers distinguish "absent" from zero values.
type wledGetState struct {
	On  *bool        `json:"on"`
	Bri *int         `json:"bri"`
	Seg []wledGetSeg `json:"seg"`
}

type wledGetSeg struct {
	Col [][]int `json:"col"`
}

func clampBri(n int) int {
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return n
}

func clampChannel(n int) uint8 {
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return uint8(n)
}

// GetState reads the controller's current state via GET /json/state.
func (c *httpWLEDClient) GetState(ctx context.Context, address string) (DeviceState, error) {
	url := wledStateURL(address)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return DeviceState{}, fmt.Errorf("build wled request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return DeviceState{}, fmt.Errorf("get %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return DeviceState{}, fmt.Errorf("get %s: status %s", url, resp.Status)
	}
	var got wledGetState
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&got); err != nil {
		return DeviceState{}, fmt.Errorf("decode %s: %w", url, err)
	}
	var out DeviceState
	out.Power = got.On
	if got.Bri != nil {
		bri := clampBri(*got.Bri)
		out.Brightness = &bri
	}
	// Primary color of the first segment that reports one. WLED may
	// return RGB or RGBW arrays; only the first three channels matter.
	for _, seg := range got.Seg {
		if len(seg.Col) == 0 || len(seg.Col[0]) < 3 {
			continue
		}
		c := RGB{
			R: clampChannel(seg.Col[0][0]),
			G: clampChannel(seg.Col[0][1]),
			B: clampChannel(seg.Col[0][2]),
		}
		out.Color = &c
		break
	}
	return out, nil
}
