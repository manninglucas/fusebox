package main

import (
	"context"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

var testCtx = context.Background()

func readAll(t *testing.T, res fuse.ReadResult, errno syscall.Errno) string {
	t.Helper()
	if errno != 0 {
		t.Fatalf("Read errno = %v", errno)
	}
	defer res.Done()
	buf, _ := res.Bytes(nil)
	return string(buf)
}

func TestLightNodeReadWrite(t *testing.T) {
	st := newLightState("living", "couch", "1.2.3.4")
	n := &LightNode{state: st}

	// Open must succeed (handleless).
	if _, _, errno := n.Open(testCtx, 0); errno != 0 {
		t.Fatalf("Open errno = %v", errno)
	}

	// Initial read shows defaults.
	res, errno := n.Read(testCtx, nil, make([]byte, 4096), 0)
	if got := readAll(t, res, errno); got != "address=1.2.3.4\npower=off\nbrightness=128\ncolor=#FFFFFF\n" {
		t.Fatalf("initial Read = %q", got)
	}

	// Write a command; offset is ignored (control-file semantics).
	if _, errno := n.Write(testCtx, nil, []byte("on brightness=200"), 0); errno != 0 {
		t.Fatalf("Write errno = %v", errno)
	}
	res, errno = n.Read(testCtx, nil, make([]byte, 4096), 0)
	if got := readAll(t, res, errno); got != "address=1.2.3.4\npower=on\nbrightness=200\ncolor=#FFFFFF\n" {
		t.Fatalf("after Write Read = %q", got)
	}

	// Offset reads return slices (needed for large reads / page cache).
	res, errno = n.Read(testCtx, nil, make([]byte, 4096), 8)
	full := "address=1.2.3.4\npower=on\nbrightness=200\ncolor=#FFFFFF\n"
	if got := readAll(t, res, errno); got != full[8:] {
		t.Fatalf("offset Read = %q, want %q", got, full[8:])
	}

	// Read past EOF returns empty.
	res, errno = n.Read(testCtx, nil, make([]byte, 4096), 9999)
	if got := readAll(t, res, errno); got != "" {
		t.Fatalf("past-EOF Read = %q, want empty", got)
	}

	// Small destination buffer truncates.
	res, errno = n.Read(testCtx, nil, make([]byte, 4), 0)
	if got := readAll(t, res, errno); got != full[:4] {
		t.Fatalf("small Read = %q, want %q", got, full[:4])
	}
}

func TestLightNodeBadWrite(t *testing.T) {
	st := newLightState("living", "couch", "1.2.3.4")
	n := &LightNode{state: st}
	if _, errno := n.Write(testCtx, nil, []byte("blabla"), 0); errno != syscall.EINVAL {
		t.Fatalf("bad Write errno = %v, want EINVAL", errno)
	}
	if st.Power || st.Brightness != 128 || st.Color != (RGB{255, 255, 255}) {
		t.Fatal("bad write must not mutate state")
	}
}

func TestLightNodeColorWrite(t *testing.T) {
	st := newLightState("living", "couch", "1.2.3.4")
	n := &LightNode{state: st}
	if _, errno := n.Write(testCtx, nil, []byte("red"), 0); errno != 0 {
		t.Fatalf("Write errno = %v", errno)
	}
	res, errno := n.Read(testCtx, nil, make([]byte, 4096), 0)
	if got := readAll(t, res, errno); got != "address=1.2.3.4\npower=on\nbrightness=128\ncolor=#FF0000\n" {
		t.Fatalf("after color Write Read = %q", got)
	}
}

func TestLightNodeGetattrSize(t *testing.T) {
	st := newLightState("living", "couch", "1.2.3.4")
	n := &LightNode{state: st}
	var out fuse.AttrOut
	if errno := n.Getattr(testCtx, nil, &out); errno != 0 {
		t.Fatalf("Getattr errno = %v", errno)
	}
	if out.Mode != 0644 {
		t.Fatalf("Mode = %o, want 644", out.Mode)
	}
	if out.Size != uint64(len(st.Render())) {
		t.Fatalf("Size = %d, want %d", out.Size, len(st.Render()))
	}
	// Setattr must accept truncation (so `echo x > file` works) without
	// changing state.
	var out2 fuse.AttrOut
	in := &fuse.SetAttrIn{}
	if errno := n.Setattr(testCtx, nil, in, &out2); errno != 0 {
		t.Fatalf("Setattr errno = %v", errno)
	}
	if out2.Size != out.Size {
		t.Fatalf("Setattr changed size %d -> %d", out.Size, out2.Size)
	}
}

func TestRoomAllNodeFanOut(t *testing.T) {
	a := newLightState("living", "couch", "1.1.1.1")
	b := newLightState("living", "lamp", "2.2.2.2")
	n := &RoomAllNode{room: "living", lights: []*LightState{a, b}}

	// Read lists one line per light, sorted by construction order.
	res, errno := n.Read(testCtx, nil, make([]byte, 4096), 0)
	got := readAll(t, res, errno)
	want := "couch: power=off brightness=128 color=#FFFFFF address=1.1.1.1\n" +
		"lamp: power=off brightness=128 color=#FFFFFF address=2.2.2.2\n"
	if got != want {
		t.Fatalf("RoomAll Read = %q, want %q", got, want)
	}

	// One write applies to every light.
	if _, errno := n.Write(testCtx, nil, []byte("on brightness=50"), 0); errno != 0 {
		t.Fatalf("RoomAll Write errno = %v", errno)
	}
	for _, st := range []*LightState{a, b} {
		if !st.Power || st.Brightness != 50 {
			t.Fatalf("fan-out missed %s: %+v", st.Name, st)
		}
	}

	// Bad writes are rejected and change nothing.
	if _, errno := n.Write(testCtx, nil, []byte("brightness=999"), 0); errno != syscall.EINVAL {
		t.Fatalf("bad RoomAll Write errno = %v, want EINVAL", errno)
	}
	if a.Brightness != 50 || b.Brightness != 50 {
		t.Fatal("bad room write mutated state")
	}

	// Getattr size tracks rendered content.
	var out fuse.AttrOut
	if errno := n.Getattr(testCtx, nil, &out); errno != 0 {
		t.Fatalf("Getattr errno = %v", errno)
	}
	res, errno = n.Read(testCtx, nil, make([]byte, 1<<20), 0)
	full := readAll(t, res, errno)
	if out.Size != uint64(len(full)) {
		t.Fatalf("Getattr size %d != content len %d", out.Size, len(full))
	}
}

func TestRoomAllToggleAppliesPerLight(t *testing.T) {
	on := newLightState("r", "a", "1.1.1.1")
	on.Power = true
	off := newLightState("r", "b", "2.2.2.2")
	n := &RoomAllNode{room: "r", lights: []*LightState{on, off}}
	if _, errno := n.Write(testCtx, nil, []byte("toggle"), 0); errno != 0 {
		t.Fatalf("toggle errno = %v", errno)
	}
	if on.Power {
		t.Fatal("toggle should turn the on-light off")
	}
	if !off.Power {
		t.Fatal("toggle should turn the off-light on")
	}
}

func TestRootAndRoomGetattr(t *testing.T) {
	var out fuse.AttrOut
	if errno := (&FuseboxRoot{}).Getattr(testCtx, nil, &out); errno != 0 {
		t.Fatalf("root Getattr errno = %v", errno)
	}
	if out.Mode != 0755 {
		t.Fatalf("root mode = %o", out.Mode)
	}
	if errno := (&RoomNode{}).Getattr(testCtx, nil, &out); errno != 0 {
		t.Fatalf("room Getattr errno = %v", errno)
	}
}

// Compile-time: nodes stay handleless (Open returns nil handle).
var (
	_ fs.NodeOpener = (*LightNode)(nil)
	_ fs.NodeOpener = (*RoomAllNode)(nil)
)
