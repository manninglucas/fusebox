package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"
)

func TestWLEDStateURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"192.168.1.10", "http://192.168.1.10/json/state"},
		{"wled-diningroom.local", "http://wled-diningroom.local/json/state"},
		{"wled-diningroom.local/", "http://wled-diningroom.local/json/state"},
		{"192.168.1.10:80", "http://192.168.1.10:80/json/state"},
		{"http://192.168.1.10", "http://192.168.1.10/json/state"},
		{"https://example.local", "https://example.local/json/state"},
		{"http://example.local/json", "http://example.local/json/state"},
		{"http://example.local/json/state", "http://example.local/json/state"},
		{"  wled-diningroom.local  ", "http://wled-diningroom.local/json/state"},
	}
	for _, tc := range tests {
		if got := wledStateURL(tc.in); got != tc.want {
			t.Fatalf("wledStateURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestWLEDSetLightPayload verifies the exact JSON we send matches the WLED
// API: POST /json/state with {on, bri, seg:[{col:[[r,g,b]]}]}.
func TestWLEDSetLightPayload(t *testing.T) {
	var (
		gotMethod string
		gotCType  string
		gotBody   []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotCType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	err := c.SetLight(context.Background(), srv.URL,
		DesiredState{Power: true, Brightness: 200, Color: RGB{255, 0, 0}})
	if err != nil {
		t.Fatalf("SetLight: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %s, want POST", gotMethod)
	}
	if gotCType != "application/json" {
		t.Fatalf("content-type = %q", gotCType)
	}
	var payload struct {
		On  bool `json:"on"`
		Bri int  `json:"bri"`
		Seg []struct {
			Col [][]int `json:"col"`
		} `json:"seg"`
	}
	if err := json.Unmarshal(gotBody, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v (%q)", err, gotBody)
	}
	if !payload.On || payload.Bri != 200 {
		t.Fatalf("payload on/bri wrong: %+v", payload)
	}
	if len(payload.Seg) != 1 || len(payload.Seg[0].Col) != 1 {
		t.Fatalf("payload seg wrong: %+v", payload.Seg)
	}
	col := payload.Seg[0].Col[0]
	if len(col) != 3 || col[0] != 255 || col[1] != 0 || col[2] != 0 {
		t.Fatalf("payload color wrong: %v", col)
	}
}

func TestWLEDSetLightOff(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	if err := c.SetLight(context.Background(), srv.URL,
		DesiredState{Power: false, Brightness: 128, Color: RGB{255, 255, 255}}); err != nil {
		t.Fatalf("SetLight: %v", err)
	}
	var payload struct {
		On bool `json:"on"`
	}
	if err := json.Unmarshal(gotBody, &payload); err != nil || payload.On {
		t.Fatalf("off payload wrong: %q / %+v", gotBody, payload)
	}
}

func TestWLEDSetLightServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	if err := c.SetLight(context.Background(), srv.URL,
		DesiredState{Power: true, Brightness: 1, Color: whiteRGB}); err == nil {
		t.Fatal("want error on 500, got nil")
	}
}

func TestWLEDSetLightUnreachable(t *testing.T) {
	// Unroutable address with a short timeout so the test stays fast.
	c := newHTTPWLEDClient(200 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.SetLight(ctx, "192.0.2.1",
		DesiredState{Power: true, Brightness: 1, Color: whiteRGB}); err == nil {
		t.Fatal("want error for unreachable host, got nil")
	}
}

// fakeWLEDClient records pushes without touching the network.
type fakeWLEDClient struct {
	calls []fakeCall
	err   error

	getState DeviceState
	getErr   error
	getCalls int
}

type fakeCall struct {
	address string
	state   DesiredState
}

func (f *fakeWLEDClient) SetLight(ctx context.Context, address string, s DesiredState) error {
	f.calls = append(f.calls, fakeCall{address, s})
	return f.err
}

func (f *fakeWLEDClient) GetState(ctx context.Context, address string) (DeviceState, error) {
	f.getCalls++
	if f.getErr != nil {
		return DeviceState{}, f.getErr
	}
	return f.getState, nil
}

func boolPtr(b bool) *bool { return &b }
func intPtr(n int) *int    { return &n }
func rgbPtr(c RGB) *RGB    { return &c }

func TestApplyAndPushSuccess(t *testing.T) {
	fake := &fakeWLEDClient{}
	st := newLightState("dining", "ceiling", "wled-diningroom.local")
	st.client = fake
	if err := st.applyAndPush(context.Background(), "red"); err != nil {
		t.Fatalf("applyAndPush: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("want 1 WLED call, got %d", len(fake.calls))
	}
	call := fake.calls[0]
	if call.address != "wled-diningroom.local" {
		t.Fatalf("wrong address pushed: %q", call.address)
	}
	if !call.state.Power || call.state.Color != (RGB{255, 0, 0}) {
		t.Fatalf("wrong state pushed: %+v", call.state)
	}
	// In-memory state commits only after a successful push.
	if !st.Power || st.Color != (RGB{255, 0, 0}) {
		t.Fatalf("state not committed: %+v", st)
	}
}

func TestApplyAndPushFailureKeepsState(t *testing.T) {
	fake := &fakeWLEDClient{err: errors.New("boom")}
	st := newLightState("dining", "ceiling", "wled-diningroom.local")
	st.client = fake
	if err := st.applyAndPush(context.Background(), "red"); err == nil {
		t.Fatal("want error, got nil")
	} else if isCommandError(err) {
		t.Fatalf("transport failure must not be a command error: %v", err)
	}
	if st.Power || st.Color != whiteRGB {
		t.Fatalf("failed push must not mutate state: %+v", st)
	}
}

func TestApplyAndPushBadCommandSkipsWLED(t *testing.T) {
	fake := &fakeWLEDClient{}
	st := newLightState("dining", "ceiling", "wled-diningroom.local")
	st.client = fake
	if err := st.applyAndPush(context.Background(), "blabla"); err == nil {
		t.Fatal("want error, got nil")
	} else if !isCommandError(err) {
		t.Fatalf("bad input must be a command error: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatal("bad commands must not reach WLED")
	}
}

func TestLightNodeWLEDFailureIsEIO(t *testing.T) {
	st := newLightState("dining", "ceiling", "wled-diningroom.local")
	st.client = &fakeWLEDClient{err: errors.New("boom")}
	n := &LightNode{state: st}
	if _, errno := n.Write(testCtx, nil, []byte("red"), 0); errno != syscall.EIO {
		t.Fatalf("WLED failure errno = %v, want EIO", errno)
	}
	if st.Power {
		t.Fatal("failed push must not mutate state")
	}
}

func TestRoomAllPushesEveryLight(t *testing.T) {
	fake := &fakeWLEDClient{}
	a := newLightState("dining", "c1", "host-a")
	b := newLightState("dining", "c2", "host-b")
	a.client, b.client = fake, fake
	n := &RoomAllNode{room: "dining", lights: []*LightState{a, b}}
	if _, errno := n.Write(testCtx, nil, []byte("blue"), 0); errno != 0 {
		t.Fatalf("Write errno = %v", errno)
	}
	if len(fake.calls) != 2 {
		t.Fatalf("want 2 WLED calls, got %d", len(fake.calls))
	}
	for _, st := range []*LightState{a, b} {
		if !st.Power || st.Color != (RGB{0, 0, 255}) {
			t.Fatalf("fan-out missed %s: %+v", st.Name, st)
		}
	}
}

func TestWLEDGetStateParsesResponse(t *testing.T) {
	// Canned response shaped like a real WLED /json/state reply,
	// including an RGBW color and extra segments.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Write([]byte(`{"on":true,"bri":200,"seg":[` +
			`{"id":0,"col":[[255,0,0,128],[0,0,0,0],[0,0,0,0]]},` +
			`{"id":1,"col":[[0,0,255],[0,0,0],[0,0,0]]}]}`))
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	ds, err := c.GetState(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if ds.Power == nil || !*ds.Power {
		t.Fatalf("power wrong: %+v", ds)
	}
	if ds.Brightness == nil || *ds.Brightness != 200 {
		t.Fatalf("brightness wrong: %+v", ds)
	}
	// First segment wins; only RGB channels kept.
	if ds.Color == nil || *ds.Color != (RGB{255, 0, 0}) {
		t.Fatalf("color wrong: %+v", ds)
	}
}

func TestWLEDGetStatePartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"on":false}`))
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	ds, err := c.GetState(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if ds.Power == nil || *ds.Power {
		t.Fatalf("power wrong: %+v", ds)
	}
	if ds.Brightness != nil || ds.Color != nil {
		t.Fatalf("absent fields must stay nil: %+v", ds)
	}
}

func TestWLEDGetStateServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := &httpWLEDClient{http: srv.Client()}
	if _, err := c.GetState(context.Background(), srv.URL); err == nil {
		t.Fatal("want error on 500, got nil")
	}
}

func TestMaybeRefreshPopulatesState(t *testing.T) {
	fake := &fakeWLEDClient{getState: DeviceState{
		Power:      boolPtr(true),
		Brightness: intPtr(200),
		Color:      rgbPtr(RGB{255, 0, 0}),
	}}
	st := newLightState("dining", "ceiling", "wled.local")
	st.client = fake
	st.refreshInterval = 0 // fetch on every access in this test
	st.maybeRefresh(context.Background())
	if fake.getCalls != 1 {
		t.Fatalf("want 1 poll, got %d", fake.getCalls)
	}
	if !st.Power || st.Brightness != 200 || st.Color != (RGB{255, 0, 0}) {
		t.Fatalf("state not refreshed: power=%v bri=%d color=%v", st.Power, st.Brightness, st.Color)
	}
}

func TestMaybeRefreshTTLAndFailureBackoff(t *testing.T) {
	fake := &fakeWLEDClient{getState: DeviceState{Power: boolPtr(true)}}
	st := newLightState("dining", "ceiling", "wled.local")
	st.client = fake
	st.refreshInterval = time.Hour

	st.maybeRefresh(context.Background())
	st.maybeRefresh(context.Background())
	if fake.getCalls != 1 {
		t.Fatalf("second read within interval must use cache, polls = %d", fake.getCalls)
	}

	// A failed poll must not clobber state, and must back off too.
	fake.getErr = errors.New("down")
	st.lastAttempt = time.Time{} // force expiry
	st.maybeRefresh(context.Background())
	if fake.getCalls != 2 {
		t.Fatalf("expired interval must re-poll, polls = %d", fake.getCalls)
	}
	if !st.Power {
		t.Fatal("failed refresh must keep last-known state")
	}
	st.maybeRefresh(context.Background())
	if fake.getCalls != 2 {
		t.Fatalf("failed poll must back off, polls = %d", fake.getCalls)
	}
}

func TestMaybeRefreshNoClientIsNoop(t *testing.T) {
	st := newLightState("dining", "ceiling", "wled.local")
	st.refreshInterval = 0
	st.maybeRefresh(context.Background()) // must not block, panic, or change state
	if st.Power || st.Brightness != 128 || st.Color != whiteRGB {
		t.Fatalf("noop refresh changed state: %+v", st)
	}
}

func TestLightNodeReadShowsDeviceState(t *testing.T) {
	fake := &fakeWLEDClient{getState: DeviceState{
		Power:      boolPtr(true),
		Brightness: intPtr(77),
		Color:      rgbPtr(RGB{0, 0, 255}),
	}}
	st := newLightState("dining", "ceiling", "wled.local")
	st.client = fake
	st.refreshInterval = 0
	n := &LightNode{state: st}
	res, errno := n.Read(testCtx, nil, make([]byte, 4096), 0)
	if got := readAll(t, res, errno); got != "address=wled.local\npower=on\nbrightness=77\ncolor=#0000FF\n" {
		t.Fatalf("Read = %q, want live device state", got)
	}
}

func TestApplyAndPushMergesWithDeviceState(t *testing.T) {
	// Device brightness was set externally; our color write must
	// carry it over instead of clobbering with stale cache.
	fake := &fakeWLEDClient{getState: DeviceState{
		Power:      boolPtr(true),
		Brightness: intPtr(200),
		Color:      rgbPtr(RGB{0, 255, 0}),
	}}
	st := newLightState("dining", "ceiling", "wled.local")
	st.client = fake
	st.refreshInterval = 0
	if err := st.applyAndPush(context.Background(), "red"); err != nil {
		t.Fatalf("applyAndPush: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("want 1 push, got %d", len(fake.calls))
	}
	pushed := fake.calls[0].state
	if !pushed.Power || pushed.Brightness != 200 || pushed.Color != (RGB{255, 0, 0}) {
		t.Fatalf("pushed state wrong: %+v (want on/200/red)", pushed)
	}
}
