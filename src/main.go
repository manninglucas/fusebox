package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

// Config is the on-disk TOML format:
//
//	[rooms.living.couch]
//	address = "192.168.1.10"
//	[rooms.living.lamp]
//	address = "192.168.1.11"
//	[rooms.kitchen.ceiling]
//	address = "kitchen.local"
//
// One controller address per light (no segments yet by design choice).
type Config struct {
	Rooms map[string]map[string]LightConfig `toml:"rooms"`
}

// LightConfig is a single light entry.
type LightConfig struct {
	Address string `toml:"address"`
}

// LoadConfig reads, parses and validates the TOML file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config %q: %w", path, err)
	}
	return &cfg, nil
}

// Validate ensures rooms/lights/addresses are sane and that no light
// is named "all" (reserved for the per-room control file).
func (c *Config) Validate() error {
	if len(c.Rooms) == 0 {
		return fmt.Errorf("no [rooms.*] entries found")
	}
	for room, lights := range c.Rooms {
		if err := checkName("room", room); err != nil {
			return err
		}
		if len(lights) == 0 {
			return fmt.Errorf("room %q has no lights", room)
		}
		for name, lc := range lights {
			if err := checkName("light", name); err != nil {
				return fmt.Errorf("room %q: %w", room, err)
			}
			if name == "all" {
				return fmt.Errorf("room %q: light name %q is reserved for the room control file", room, name)
			}
			if strings.TrimSpace(lc.Address) == "" {
				return fmt.Errorf("room %q light %q: empty address", room, name)
			}
		}
	}
	return nil
}

func checkName(kind, name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%s name %q is invalid", kind, name)
	}
	if strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%s name %q must not contain '/'", kind, name)
	}
	return nil
}

// ---------------------------------------------------------------------------
// In-memory light state (stub until WLED wiring lands)
// ---------------------------------------------------------------------------

// LightState is the mutable state behind one light file.
// It is shared between the light file node and its room's "all" node.
type LightState struct {
	mu         sync.Mutex
	Room       string
	Name       string
	Address    string
	Power      bool // true = on
	Brightness int  // 0-255
	mtime      time.Time
}

func newLightState(room, name, address string) *LightState {
	return &LightState{
		Room:       room,
		Name:       name,
		Address:    address,
		Power:      false,
		Brightness: 128,
		mtime:      time.Now(),
	}
}

// Render returns the canonical file content:
//
//	address=192.168.1.10
//	power=on
//	brightness=128
func (s *LightState) Render() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renderLocked()
}

func (s *LightState) renderLocked() []byte {
	power := "off"
	if s.Power {
		power = "on"
	}
	return fmt.Appendf([]byte{}, "address=%s\npower=%s\nbrightness=%d\n",
		s.Address, power, s.Brightness)
}

// ApplyCommand parses a write payload and updates the state.
// Accepted (case-insensitive, whitespace/comma/semicolon separated):
//
//	on | off | toggle
//	power=on|off|true|false|1|0
//	brightness=<0-255>  (aliases: bri, bright, dim)
//
// A bare "address=..." is ignored (read-only field, kept for display).
// Empty input is a no-op returning nil so plain truncations don't error.
func (s *LightState) ApplyCommand(input string) error {
	power, brightness, hasPower, hasBrightness, err := parseCommand(input)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if hasPower {
		s.Power = power
	}
	if hasBrightness {
		s.Brightness = brightness
	}
	s.mtime = time.Now()
	return nil
}

func parseCommand(input string) (power bool, brightness int, hasPower, hasBrightness bool, err error) {
	// Normalize separators to spaces.
	replacer := strings.NewReplacer(",", " ", ";", " ", "\n", " ", "\r", " ", "\t", " ")
	normalized := replacer.Replace(input)
	tokens := strings.Fields(normalized)
	if len(tokens) == 0 {
		return false, 0, false, false, nil
	}
	for _, tok := range tokens {
		lower := strings.ToLower(strings.TrimSpace(tok))
		if lower == "" {
			continue
		}
		// Bare keywords.
		switch lower {
		case "on":
			power, hasPower = true, true
			continue
		case "off":
			power, hasPower = false, true
			continue
		case "toggle":
			// Defer toggle until we know current state; mark via special-case
			// handled by caller? Simpler: toggle is resolved by caller passing
			// current state. We handle it here by returning an error asking
			// caller to resolve — instead, resolve inline below via flag.
			// To keep this function pure, encode toggle as "flip" sentinel:
			// use hasPower with power flipped later. We return a marker error?
			// Cleanest: handle toggle in ApplyCommand. See below.
			return false, 0, false, false, fmt.Errorf("internal: toggle must be resolved by caller")
		}
		// key=value pairs.
		key, val, found := strings.Cut(lower, "=")
		if !found {
			// Also allow "brightness 200" style? Only if token is numeric
			// and previous token was a brightness key — too clever; reject.
			return false, 0, false, false, fmt.Errorf("unrecognized command %q (expected on/off, power=on/off, brightness=0-255)", tok)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "power", "on":
			switch val {
			case "on", "true", "1", "yes":
				power, hasPower = true, true
			case "off", "false", "0", "no":
				power, hasPower = false, true
			default:
				return false, 0, false, false, fmt.Errorf("invalid power value %q (want on/off)", val)
			}
		case "brightness", "bri", "bright", "dim":
			n, convErr := strconv.Atoi(val)
			if convErr != nil || n < 0 || n > 255 {
				return false, 0, false, false, fmt.Errorf("invalid brightness value %q (want 0-255)", val)
			}
			brightness, hasBrightness = n, true
		case "address", "ip", "host":
			// Read-only display field: ignore on write.
			continue
		default:
			return false, 0, false, false, fmt.Errorf("unknown key %q (want power/brightness)", key)
		}
	}
	return power, brightness, hasPower, hasBrightness, nil
}

// applyCommandWithToggle is ApplyCommand plus support for the "toggle" keyword.
func (s *LightState) applyCommandWithToggle(input string) error {
	replacer := strings.NewReplacer(",", " ", ";", " ", "\n", " ", "\r", " ", "\t", " ")
	tokens := strings.Fields(replacer.Replace(input))
	// Fast path: no toggle token.
	hasToggle := false
	for _, t := range tokens {
		if strings.ToLower(strings.TrimSpace(t)) == "toggle" {
			hasToggle = true
			break
		}
	}
	if !hasToggle {
		return s.ApplyCommand(input)
	}
	// Resolve toggle against current state, then apply remainder.
	s.mu.Lock()
	toggled := !s.Power
	s.mu.Unlock()
	// Remove toggle tokens, inject resolved power value.
	rest := make([]string, 0, len(tokens)+1)
	for _, t := range tokens {
		if strings.ToLower(strings.TrimSpace(t)) == "toggle" {
			continue
		}
		rest = append(rest, t)
	}
	if toggled {
		rest = append([]string{"on"}, rest...)
	} else {
		rest = append([]string{"off"}, rest...)
	}
	return s.ApplyCommand(strings.Join(rest, " "))
}

// ---------------------------------------------------------------------------
// FUSE nodes
// ---------------------------------------------------------------------------

// FuseboxRoot is "/" — its children are room directories.
type FuseboxRoot struct {
	fs.Inode
	cfg    *Config
	states map[string]map[string]*LightState // room -> light -> state
}

var _ = (fs.NodeGetattrer)((*FuseboxRoot)(nil))
var _ = (fs.NodeOnAdder)((*FuseboxRoot)(nil))

func (r *FuseboxRoot) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = 0755
	return 0
}

// OnAdd builds the static tree: /<room>/<light> + /<room>/all.
func (r *FuseboxRoot) OnAdd(ctx context.Context) {
	for _, room := range sortedKeys(r.cfg.Rooms) {
		roomNode := r.NewPersistentInode(ctx,
			&RoomNode{name: room},
			fs.StableAttr{Mode: syscall.S_IFDIR})
		r.AddChild(room, roomNode, true)

		lights := r.states[room]
		for _, name := range sortedKeys(r.cfg.Rooms[room]) {
			st := lights[name]
			lightNode := roomNode.NewPersistentInode(ctx,
				&LightNode{state: st},
				fs.StableAttr{Mode: syscall.S_IFREG})
			roomNode.AddChild(name, lightNode, true)
		}
		// Per-room control file: writing "on"/"off"/"brightness=N"
		// applies to every light in the room.
		allNode := roomNode.NewPersistentInode(ctx,
			&RoomAllNode{room: room, lights: orderedStates(lights)},
			fs.StableAttr{Mode: syscall.S_IFREG})
		roomNode.AddChild("all", allNode, true)
	}
}

// RoomNode is "/<room>" — a plain directory.
type RoomNode struct {
	fs.Inode
	name string
}

var _ = (fs.NodeGetattrer)((*RoomNode)(nil))

func (n *RoomNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = 0755
	return 0
}

// LightNode is "/<room>/<light>" — a small mutable text file.
type LightNode struct {
	fs.Inode
	state *LightState
}

var _ = (fs.NodeGetattrer)((*LightNode)(nil))
var _ = (fs.NodeOpener)((*LightNode)(nil))
var _ = (fs.NodeReader)((*LightNode)(nil))
var _ = (fs.NodeWriter)((*LightNode)(nil))
var _ = (fs.NodeSetattrer)((*LightNode)(nil))

func (n *LightNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	n.state.mu.Lock()
	defer n.state.mu.Unlock()
	out.Mode = 0644
	out.Size = uint64(len(n.state.renderLocked()))
	out.SetTimes(nil, &n.state.mtime, nil)
	return 0
}

func (n *LightNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return nil, 0, 0 // handleless I/O
}

func (n *LightNode) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	content := n.state.Render()
	if off >= int64(len(content)) {
		return fuse.ReadResultData(nil), 0
	}
	end := off + int64(len(dest))
	if end > int64(len(content)) {
		end = int64(len(content))
	}
	return fuse.ReadResultData(content[off:end]), 0
}

func (n *LightNode) Write(ctx context.Context, fh fs.FileHandle, buf []byte, off int64) (uint32, syscall.Errno) {
	// Control-file semantics: each Write is one command, offset is ignored.
	// (Editors and `echo ... > file` always write from 0 after truncating.)
	if err := n.state.applyCommandWithToggle(string(buf)); err != nil {
		log.Printf("light %s/%s: bad write %q: %v", n.state.Room, n.state.Name, string(buf), err)
		return 0, syscall.EINVAL
	}
	log.Printf("light %s/%s <= %q", n.state.Room, n.state.Name, strings.TrimSpace(string(buf)))
	return uint32(len(buf)), 0
}

func (n *LightNode) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	// Accept (and ignore) truncations so `echo ... > file` works;
	// the state is only changed by Write.
	return n.Getattr(ctx, fh, out)
}

// RoomAllNode is "/<room>/all" — write a command once, apply to every
// light in the room. Read shows one line per light.
type RoomAllNode struct {
	fs.Inode
	room   string
	lights []*LightState
}

var _ = (fs.NodeGetattrer)((*RoomAllNode)(nil))
var _ = (fs.NodeOpener)((*RoomAllNode)(nil))
var _ = (fs.NodeReader)((*RoomAllNode)(nil))
var _ = (fs.NodeWriter)((*RoomAllNode)(nil))
var _ = (fs.NodeSetattrer)((*RoomAllNode)(nil))

func (n *RoomAllNode) renderAll() []byte {
	var sb strings.Builder
	for _, st := range n.lights {
		st.mu.Lock()
		power := "off"
		if st.Power {
			power = "on"
		}
		fmt.Fprintf(&sb, "%s: power=%s brightness=%d address=%s\n",
			st.Name, power, st.Brightness, st.Address)
		st.mu.Unlock()
	}
	return []byte(sb.String())
}

func (n *RoomAllNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = 0644
	out.Size = uint64(len(n.renderAll()))
	return 0
}

func (n *RoomAllNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return nil, 0, 0
}

func (n *RoomAllNode) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	content := n.renderAll()
	if off >= int64(len(content)) {
		return fuse.ReadResultData(nil), 0
	}
	end := off + int64(len(dest))
	if end > int64(len(content)) {
		end = int64(len(content))
	}
	return fuse.ReadResultData(content[off:end]), 0
}

func (n *RoomAllNode) Write(ctx context.Context, fh fs.FileHandle, buf []byte, off int64) (uint32, syscall.Errno) {
	for _, st := range n.lights {
		if err := st.applyCommandWithToggle(string(buf)); err != nil {
			log.Printf("room %s: bad write %q: %v", n.room, string(buf), err)
			return 0, syscall.EINVAL
		}
	}
	log.Printf("room %s <= %q (%d lights)", n.room, strings.TrimSpace(string(buf)), len(n.lights))
	return uint32(len(buf)), 0
}

func (n *RoomAllNode) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	return n.Getattr(ctx, fh, out)
}

// ---------------------------------------------------------------------------
// Helpers + main
// ---------------------------------------------------------------------------

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func orderedStates(m map[string]*LightState) []*LightState {
	out := make([]*LightState, 0, len(m))
	for _, name := range sortedKeys(m) {
		out = append(out, m[name])
	}
	return out
}

func buildStates(cfg *Config) map[string]map[string]*LightState {
	states := make(map[string]map[string]*LightState, len(cfg.Rooms))
	for room, lights := range cfg.Rooms {
		states[room] = make(map[string]*LightState, len(lights))
		for name, lc := range lights {
			states[room][name] = newLightState(room, name, lc.Address)
		}
	}
	return states
}

func main() {
	var (
		configPath = flag.String("config", "lights.toml", "path to TOML light config")
		debug      = flag.Bool("debug", false, "print FUSE debug data")
	)
	flag.Parse()
	if len(flag.Args()) < 1 {
		log.Fatal("Usage:\n  fusebox --config lights.toml MOUNTPOINT")
	}
	mountpoint := flag.Arg(0)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("Config error: %v", err)
	}

	root := &FuseboxRoot{cfg: cfg, states: buildStates(cfg)}

	nRooms := len(cfg.Rooms)
	nLights := 0
	for _, lights := range cfg.Rooms {
		nLights += len(lights)
	}
	log.Printf("fusebox: %d rooms, %d lights from %s -> %s", nRooms, nLights, *configPath, mountpoint)
	for _, room := range sortedKeys(cfg.Rooms) {
		log.Printf("  /%s: %s + all", room, strings.Join(sortedKeys(cfg.Rooms[room]), ", "))
	}

	opts := &fs.Options{}
	opts.Debug = *debug
	server, err := fs.Mount(mountpoint, root, opts)
	if err != nil {
		log.Fatalf("Mount failed: %v", err)
	}
	server.Wait()
}
