package main

import (
	"context"
	"errors"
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
// Light state (pushed to WLED on every write, or kept in memory when no
// client is configured e.g. --dry-run)
// ---------------------------------------------------------------------------

// RGB is a 24-bit light color.
type RGB struct {
	R, G, B uint8
}

// namedColors are the simple color names accepted by light files.
var namedColors = map[string]RGB{
	"red":   {255, 0, 0},
	"green": {0, 255, 0},
	"blue":  {0, 0, 255},
	"white": {255, 255, 255},
}

// Hex returns the canonical "#RRGGBB" rendering.
func (c RGB) Hex() string {
	return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
}

// parseColorValue accepts a color name ("red") or hex ("#FF0000", "FF0000").
func parseColorValue(v string) (RGB, error) {
	if c, ok := namedColors[strings.ToLower(v)]; ok {
		return c, nil
	}
	hex := strings.TrimPrefix(v, "#")
	if len(hex) != 6 {
		return RGB{}, fmt.Errorf("invalid color value %q (want red/green/blue/white or #RRGGBB)", v)
	}
	n, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return RGB{}, fmt.Errorf("invalid color value %q (want red/green/blue/white or #RRGGBB)", v)
	}
	return RGB{R: uint8(n >> 16), G: uint8(n >> 8), B: uint8(n)}, nil
}

// DesiredState is the full state pushed to WLED on every write.
type DesiredState struct {
	Power      bool
	Brightness int // 0-255
	Color      RGB
}

// defaultRefreshInterval bounds how often a light polls its controller.
// Reads served within one interval of the last poll use cached state, so
// browsing the filesystem doesn't hammer the ESP.
const defaultRefreshInterval = 5 * time.Second

// LightState is the mutable state behind one light file.
// It is shared between the light file node and its room's "all" node.
type LightState struct {
	mu         sync.Mutex
	Room       string
	Name       string
	Address    string
	Power      bool // true = on
	Brightness int  // 0-255
	Color      RGB
	mtime      time.Time
	client     WLEDClient // nil = in-memory only, no HTTP
	// refreshInterval gates controller polls; lastAttempt covers both
	// successful and failed polls so an offline device can't stall
	// every stat — only one slow call per interval.
	refreshInterval time.Duration
	lastAttempt     time.Time
}

func newLightState(room, name, address string) *LightState {
	return &LightState{
		Room:            room,
		Name:            name,
		Address:         address,
		Power:           false,
		Brightness:      128,
		Color:           namedColors["white"],
		mtime:           time.Now(),
		refreshInterval: defaultRefreshInterval,
	}
}

// maybeRefresh pulls the controller's live state into the cache, at most
// once per refreshInterval. It never fails: unreachable devices keep their
// last-known state (and a log line). No-op with no client configured.
func (s *LightState) maybeRefresh(ctx context.Context) {
	s.mu.Lock()
	client, address, room, name := s.client, s.Address, s.Room, s.Name
	if client == nil || time.Since(s.lastAttempt) < s.refreshInterval {
		s.mu.Unlock()
		return
	}
	// Claim the slot before the network call so concurrent readers
	// don't stampede the controller.
	s.lastAttempt = time.Now()
	s.mu.Unlock()

	ds, err := client.GetState(ctx, address)
	if err != nil {
		log.Printf("light %s/%s: WLED refresh failed (%s): %v", room, name, address, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ds.Power != nil {
		s.Power = *ds.Power
	}
	if ds.Brightness != nil {
		s.Brightness = *ds.Brightness
	}
	if ds.Color != nil {
		s.Color = *ds.Color
	}
	s.mtime = time.Now()
}

// Render returns the canonical file content:
//
//	address=192.168.1.10
//	power=on
//	brightness=128
//	color=#FF0000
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
	return fmt.Appendf([]byte{}, "address=%s\npower=%s\nbrightness=%d\ncolor=%s\n",
		s.Address, power, s.Brightness, s.Color.Hex())
}

// commandError is a user-input error (bad write payload). WLED transport
// failures are plain errors, so nodes can map them to EINVAL vs EIO.
type commandError struct{ msg string }

func (e *commandError) Error() string { return e.msg }

func isCommandError(err error) bool {
	var ce *commandError
	return errors.As(err, &ce)
}

// stateOp is one parsed instruction; ops apply in token order so e.g.
// "off red" ends on (red implies on) and "red off" ends off.
type stateOp struct {
	kind       string // "power", "toggle", "brightness", "color"
	power      bool
	brightness int
	color      RGB
}

// ApplyCommand parses a write payload and updates the in-memory state.
// (FUSE nodes use applyAndPush instead, which also talks to WLED.)
// Accepted (case-insensitive, whitespace/comma/semicolon separated):
//
//	on | off | toggle | red | green | blue | white
//	power=on|off|true|false|1|0
//	brightness=<0-255>  (aliases: bri, bright, dim)
//	color=<red|green|blue|white|#RRGGBB>  (aliases: colour, col, rgb)
//
// Setting a color implies power on. A bare "address=..." is ignored
// (read-only field, kept for display). Empty input is a no-op returning
// nil so plain truncations don't error.
func (s *LightState) ApplyCommand(input string) error {
	next, err := s.computeNext(input)
	if err != nil {
		return err
	}
	s.commit(next)
	return nil
}

func parseOps(input string) ([]stateOp, error) {
	// Normalize separators to spaces.
	replacer := strings.NewReplacer(",", " ", ";", " ", "\n", " ", "\r", " ", "\t", " ")
	normalized := replacer.Replace(input)
	tokens := strings.Fields(normalized)
	var ops []stateOp
	for _, tok := range tokens {
		lower := strings.ToLower(strings.TrimSpace(tok))
		if lower == "" {
			continue
		}
		// Bare keywords.
		switch lower {
		case "on":
			ops = append(ops, stateOp{kind: "power", power: true})
			continue
		case "off":
			ops = append(ops, stateOp{kind: "power"})
			continue
		case "toggle":
			ops = append(ops, stateOp{kind: "toggle"})
			continue
		case "red", "green", "blue", "white":
			ops = append(ops, stateOp{kind: "color", power: true, color: namedColors[lower]})
			continue
		}
		// key=value pairs.
		key, val, found := strings.Cut(lower, "=")
		if !found {
			return nil, &commandError{fmt.Sprintf("unrecognized command %q (expected on/off/red/green/blue/white, power=on/off, brightness=0-255, color=...)", tok)}
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "power", "on":
			switch val {
			case "on", "true", "1", "yes":
				ops = append(ops, stateOp{kind: "power", power: true})
			case "off", "false", "0", "no":
				ops = append(ops, stateOp{kind: "power"})
			default:
				return nil, &commandError{fmt.Sprintf("invalid power value %q (want on/off)", val)}
			}
		case "brightness", "bri", "bright", "dim":
			n, convErr := strconv.Atoi(val)
			if convErr != nil || n < 0 || n > 255 {
				return nil, &commandError{fmt.Sprintf("invalid brightness value %q (want 0-255)", val)}
			}
			ops = append(ops, stateOp{kind: "brightness", brightness: n})
		case "color", "colour", "col", "rgb":
			c, err := parseColorValue(val)
			if err != nil {
				return nil, &commandError{err.Error()}
			}
			ops = append(ops, stateOp{kind: "color", power: true, color: c})
		case "address", "ip", "host":
			// Read-only display field: ignore on write.
			continue
		default:
			return nil, &commandError{fmt.Sprintf("unknown key %q (want power/brightness/color)", key)}
		}
	}
	return ops, nil
}

// computeNext resolves a write payload against the current state without
// mutating anything, so callers can push to WLED before committing.
func (s *LightState) computeNext(input string) (DesiredState, error) {
	ops, err := parseOps(input)
	if err != nil {
		return DesiredState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := DesiredState{Power: s.Power, Brightness: s.Brightness, Color: s.Color}
	for _, op := range ops {
		switch op.kind {
		case "power":
			next.Power = op.power
		case "toggle":
			next.Power = !next.Power
		case "brightness":
			next.Brightness = op.brightness
		case "color":
			next.Power = true
			next.Color = op.color
		}
	}
	return next, nil
}

func (s *LightState) commit(next DesiredState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Power = next.Power
	s.Brightness = next.Brightness
	s.Color = next.Color
	s.mtime = time.Now()
}

// applyAndPush resolves the command against freshly-read device state,
// pushes the resulting full state to the WLED controller, and only updates
// in-memory state on success. With no client configured it behaves exactly
// like ApplyCommand.
func (s *LightState) applyAndPush(ctx context.Context, input string) error {
	// Refresh first so e.g. a brightness set in the WLED app isn't
	// clobbered by a write computed from stale cache. Refresh failures
	// are non-fatal (logged, cached state used); push failures abort.
	s.maybeRefresh(ctx)
	next, err := s.computeNext(input)
	if err != nil {
		return err
	}
	if s.client != nil {
		if err := s.client.SetLight(ctx, s.Address, next); err != nil {
			return fmt.Errorf("wled %s/%s (%s): %w", s.Room, s.Name, s.Address, err)
		}
	}
	s.commit(next)
	return nil
}

// applyCommandWithToggle is ApplyCommand under its historic test name.
func (s *LightState) applyCommandWithToggle(input string) error {
	return s.ApplyCommand(input)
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
		// Per-room control file: writing "on"/"off"/"red"/"brightness=N"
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
	n.state.maybeRefresh(ctx)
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
	n.state.maybeRefresh(ctx)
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
	if err := n.state.applyAndPush(ctx, string(buf)); err != nil {
		if isCommandError(err) {
			log.Printf("light %s/%s: bad write %q: %v", n.state.Room, n.state.Name, string(buf), err)
			return 0, syscall.EINVAL
		}
		log.Printf("light %s/%s: WLED push failed for %q: %v", n.state.Room, n.state.Name, strings.TrimSpace(string(buf)), err)
		return 0, syscall.EIO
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

// refreshAll pulls live state for every light in the room concurrently,
// so one offline controller can't stall the rest behind its timeout.
func (n *RoomAllNode) refreshAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, st := range n.lights {
		wg.Add(1)
		go func(st *LightState) {
			defer wg.Done()
			st.maybeRefresh(ctx)
		}(st)
	}
	wg.Wait()
}

func (n *RoomAllNode) renderAll() []byte {
	var sb strings.Builder
	for _, st := range n.lights {
		st.mu.Lock()
		power := "off"
		if st.Power {
			power = "on"
		}
		fmt.Fprintf(&sb, "%s: power=%s brightness=%d color=%s address=%s\n",
			st.Name, power, st.Brightness, st.Color.Hex(), st.Address)
		st.mu.Unlock()
	}
	return []byte(sb.String())
}

func (n *RoomAllNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	n.refreshAll(ctx)
	out.Mode = 0644
	out.Size = uint64(len(n.renderAll()))
	return 0
}

func (n *RoomAllNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return nil, 0, 0
}

func (n *RoomAllNode) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n.refreshAll(ctx)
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
		if err := st.applyAndPush(ctx, string(buf)); err != nil {
			if isCommandError(err) {
				log.Printf("room %s: bad write %q: %v", n.room, string(buf), err)
				return 0, syscall.EINVAL
			}
			log.Printf("room %s: WLED push failed for %q: %v", n.room, strings.TrimSpace(string(buf)), err)
			return 0, syscall.EIO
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

func buildStates(cfg *Config, client WLEDClient, refreshInterval time.Duration) map[string]map[string]*LightState {
	states := make(map[string]map[string]*LightState, len(cfg.Rooms))
	for room, lights := range cfg.Rooms {
		states[room] = make(map[string]*LightState, len(lights))
		for name, lc := range lights {
			st := newLightState(room, name, lc.Address)
			st.client = client
			if refreshInterval > 0 {
				st.refreshInterval = refreshInterval
			}
			states[room][name] = st
		}
	}
	return states
}

func main() {
	var (
		configPath  = flag.String("config", "lights.toml", "path to TOML light config")
		debug       = flag.Bool("debug", false, "print FUSE debug data")
		dryRun      = flag.Bool("dry-run", false, "skip WLED HTTP calls, keep state in memory only")
		wledTimeout = flag.Duration("wled-timeout", 5*time.Second, "timeout per WLED request")
		wledRefresh = flag.Duration("wled-refresh", defaultRefreshInterval, "how often file reads poll the controller (0 = every read)")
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

	var client WLEDClient
	if *dryRun {
		log.Print("fusebox: dry-run mode, WLED calls disabled")
	} else {
		client = newHTTPWLEDClient(*wledTimeout)
	}

	root := &FuseboxRoot{cfg: cfg, states: buildStates(cfg, client, *wledRefresh)}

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
