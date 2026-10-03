package main

import (
	"strings"
	"testing"
)

var (
	whiteRGB = RGB{255, 255, 255}
	redRGB   = RGB{255, 0, 0}
	greenRGB = RGB{0, 255, 0}
	blueRGB  = RGB{0, 0, 255}
)

func TestLightStateDefaults(t *testing.T) {
	s := newLightState("living", "couch", "192.168.1.10")
	if s.Power {
		t.Fatal("new light should default to off")
	}
	if s.Brightness != 128 {
		t.Fatalf("default brightness = %d, want 128", s.Brightness)
	}
	if s.Color != whiteRGB {
		t.Fatalf("default color = %v, want white", s.Color)
	}
	// Exact render format is a filesystem contract — scripts depend on it.
	want := "address=192.168.1.10\npower=off\nbrightness=128\ncolor=#FFFFFF\n"
	if got := string(s.Render()); got != want {
		t.Fatalf("Render() = %q, want %q", got, want)
	}
}

func TestLightStateApplyCommand(t *testing.T) {
	tests := []struct {
		name       string
		inputs     []string // applied in order
		wantPower  bool
		wantBright int
		wantColor  RGB
	}{
		{"bare on", []string{"on"}, true, 128, whiteRGB},
		{"bare off", []string{"on", "off"}, false, 128, whiteRGB},
		{"power kv", []string{"power=on"}, true, 128, whiteRGB},
		{"power off kv", []string{"power=off"}, false, 128, whiteRGB},
		{"brightness", []string{"brightness=200"}, false, 200, whiteRGB},
		{"combined", []string{"on brightness=200"}, true, 200, whiteRGB},
		{"multiline", []string{"power=on\nbrightness=255\n"}, true, 255, whiteRGB},
		{"commas", []string{"on, brightness=10"}, true, 10, whiteRGB},
		{"semicolons", []string{"on;brightness=11"}, true, 11, whiteRGB},
		{"case insensitive", []string{"ON Brightness=99"}, true, 99, whiteRGB},
		{"on alias true", []string{"power=true"}, true, 128, whiteRGB},
		{"on alias 1", []string{"power=1"}, true, 128, whiteRGB},
		{"off alias 0", []string{"on", "power=0"}, false, 128, whiteRGB},
		{"bri alias", []string{"bri=77"}, false, 77, whiteRGB},
		{"dim alias", []string{"dim=12"}, false, 12, whiteRGB},
		{"address ignored", []string{"address=9.9.9.9"}, false, 128, whiteRGB},
		{"empty noop", []string{""}, false, 128, whiteRGB},
		{"whitespace noop", []string{"  \n\t "}, false, 128, whiteRGB},
		{"newline from echo", []string{"on\n"}, true, 128, whiteRGB},
		{"bounds low", []string{"brightness=0"}, false, 0, whiteRGB},
		{"bounds high", []string{"brightness=255"}, false, 255, whiteRGB},
		{"bare red", []string{"red"}, true, 128, redRGB},
		{"bare green", []string{"green"}, true, 128, greenRGB},
		{"bare blue", []string{"blue"}, true, 128, blueRGB},
		{"bare white", []string{"red", "white"}, true, 128, whiteRGB},
		{"color kv name", []string{"color=blue"}, true, 128, blueRGB},
		{"color kv hex", []string{"color=#00FF00"}, true, 128, greenRGB},
		{"color kv hex no hash", []string{"color=0000ff"}, true, 128, blueRGB},
		{"color kv lowercase hash", []string{"color=#ff0000"}, true, 128, redRGB},
		{"color implies on", []string{"off", "color=red"}, true, 128, redRGB},
		{"off keeps color", []string{"red", "off"}, false, 128, redRGB},
		{"color plus brightness", []string{"red brightness=10"}, true, 10, redRGB},
		{"case insensitive color", []string{"RED"}, true, 128, redRGB},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newLightState("living", "couch", "1.2.3.4")
			for _, in := range tc.inputs {
				if err := s.applyCommandWithToggle(in); err != nil {
					t.Fatalf("Apply(%q): %v", in, err)
				}
			}
			if s.Power != tc.wantPower {
				t.Fatalf("Power = %v, want %v", s.Power, tc.wantPower)
			}
			if s.Brightness != tc.wantBright {
				t.Fatalf("Brightness = %d, want %d", s.Brightness, tc.wantBright)
			}
			if s.Color != tc.wantColor {
				t.Fatalf("Color = %v, want %v", s.Color, tc.wantColor)
			}
		})
	}
}

func TestLightStateApplyErrors(t *testing.T) {
	for _, input := range []string{
		"blabla",
		"brightness",
		"brightness=300",
		"brightness=-1",
		"brightness=abc",
		"power=maybe",
		"color=purple",
		"color=#GGGGGG",
		"color=12345",
		"on=maybe",
	} {
		s := newLightState("living", "couch", "1.2.3.4")
		if err := s.applyCommandWithToggle(input); err == nil {
			t.Fatalf("Apply(%q): want error, got nil", input)
		}
		// Failed writes must not mutate state.
		if s.Power || s.Brightness != 128 || s.Color != whiteRGB {
			t.Fatalf("Apply(%q) mutated state on error: %+v", input, s)
		}
	}
}

func TestLightStateToggle(t *testing.T) {
	s := newLightState("living", "couch", "1.2.3.4") // off
	if err := s.applyCommandWithToggle("toggle"); err != nil {
		t.Fatal(err)
	}
	if !s.Power {
		t.Fatal("toggle from off should turn on")
	}
	if err := s.applyCommandWithToggle("toggle"); err != nil {
		t.Fatal(err)
	}
	if s.Power {
		t.Fatal("toggle from on should turn off")
	}
	// Toggle combined with brightness in one write.
	if err := s.applyCommandWithToggle("toggle brightness=200"); err != nil {
		t.Fatal(err)
	}
	if !s.Power || s.Brightness != 200 {
		t.Fatalf("toggle+brightness gave power=%v bri=%d", s.Power, s.Brightness)
	}
}

func TestLightStateRenderRoundTrip(t *testing.T) {
	s := newLightState("living", "couch", "1.2.3.4")
	if err := s.applyCommandWithToggle("on brightness=200 color=red"); err != nil {
		t.Fatal(err)
	}
	rendered := string(s.Render())
	if !strings.Contains(rendered, "power=on") ||
		!strings.Contains(rendered, "brightness=200") ||
		!strings.Contains(rendered, "color=#FF0000") {
		t.Fatalf("unexpected render: %q", rendered)
	}
	// Writing the rendered content back must be accepted (address ignored).
	s2 := newLightState("living", "couch", "1.2.3.4")
	if err := s2.applyCommandWithToggle(rendered); err != nil {
		t.Fatalf("rendered content should be writable: %v", err)
	}
	if !s2.Power || s2.Brightness != 200 || s2.Color != redRGB {
		t.Fatalf("round trip failed: %+v", s2)
	}
}

func TestBuildStates(t *testing.T) {
	cfg := &Config{Rooms: map[string]map[string]LightConfig{
		"living":  {"couch": {Address: "1.1.1.1"}, "lamp": {Address: "2.2.2.2"}},
		"kitchen": {"ceiling": {Address: "3.3.3.3"}},
	}}
	states := buildStates(cfg, nil, 0)
	if len(states) != 2 || len(states["living"]) != 2 {
		t.Fatalf("unexpected states: %+v", states)
	}
	if states["living"]["couch"].Address != "1.1.1.1" {
		t.Fatal("address not carried into state")
	}
	// States must be independent objects.
	if states["living"]["couch"] == states["living"]["lamp"] {
		t.Fatal("states must not be shared")
	}
}
