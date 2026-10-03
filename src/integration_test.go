package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
)

func requireFuse(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse — skipping mount integration test")
	}
}

func mountTestFS(t *testing.T, tomlContent string) (mnt string, cleanup func()) {
	return mountTestFSWithClient(t, tomlContent, nil, 0)
}

func mountTestFSWithClient(t *testing.T, tomlContent string, client WLEDClient, refresh time.Duration) (mnt string, cleanup func()) {
	t.Helper()
	requireFuse(t)

	cfgPath := filepath.Join(t.TempDir(), "lights.toml")
	if err := os.WriteFile(cfgPath, []byte(tomlContent), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	mnt = t.TempDir() // fresh empty dir for the mountpoint
	root := &FuseboxRoot{cfg: cfg, states: buildStates(cfg, client, refresh)}
	server, err := fs.Mount(mnt, root, &fs.Options{})
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	// Mount() serves in the background; WaitMount is not needed in v2.9
	// for basic readiness, but give the kernel a moment via direct stat.
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(mnt); err == nil {
			break
		}
	}
	return mnt, func() {
		if err := server.Unmount(); err != nil {
			t.Logf("Unmount: %v", err)
		}
	}
}

// TestMountLayout mounts the real filesystem and checks the tree that
// users actually see: /<room>/<light> + /<room>/all.
func TestMountLayout(t *testing.T) {
	mnt, cleanup := mountTestFS(t, `
[rooms.living.couch]
address = "1.1.1.1"
[rooms.living.lamp]
address = "2.2.2.2"
[rooms.kitchen.ceiling]
address = "3.3.3.3"
`)
	defer cleanup()

	// Rooms are directories.
	for _, room := range []string{"living", "kitchen"} {
		fi, err := os.Stat(filepath.Join(mnt, room))
		if err != nil {
			t.Fatalf("stat room %s: %v", room, err)
		}
		if !fi.IsDir() {
			t.Fatalf("%s is not a directory", room)
		}
	}

	// Lights + room control files exist.
	for _, p := range []string{
		"living/couch", "living/lamp", "living/all",
		"kitchen/ceiling", "kitchen/all",
	} {
		if _, err := os.Stat(filepath.Join(mnt, p)); err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
	}

	// Light content matches the canonical render.
	content, err := os.ReadFile(filepath.Join(mnt, "living/couch"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "address=1.1.1.1\npower=off\nbrightness=128\ncolor=#FFFFFF\n" {
		t.Fatalf("light content = %q", content)
	}
}

// TestMountReadWrite exercises the user-visible shell workflow:
// echo ... > file, cat file, room-wide writes.
func TestMountReadWrite(t *testing.T) {
	mnt, cleanup := mountTestFS(t, `
[rooms.living.couch]
address = "1.1.1.1"
[rooms.living.lamp]
address = "2.2.2.2"
`)
	defer cleanup()

	light := filepath.Join(mnt, "living/couch")
	if err := os.WriteFile(light, []byte("on brightness=200"), 0644); err != nil {
		t.Fatalf("write light: %v", err)
	}
	content, err := os.ReadFile(light)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "power=on") ||
		!strings.Contains(string(content), "brightness=200") {
		t.Fatalf("after write, content = %q", content)
	}

	// Room-wide write fans out.
	if err := os.WriteFile(filepath.Join(mnt, "living/all"), []byte("off"), 0644); err != nil {
		t.Fatalf("write room all: %v", err)
	}
	for _, p := range []string{"living/couch", "living/lamp"} {
		c, err := os.ReadFile(filepath.Join(mnt, p))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(c), "power=off") {
			t.Fatalf("%s should be off after room write: %q", p, c)
		}
	}

	// Invalid writes fail instead of silently corrupting state.
	if err := os.WriteFile(light, []byte("blabla"), 0644); err == nil {
		t.Fatal("invalid write should fail, got nil error")
	}
}

// TestMountRoomAllRead checks the aggregated room file format.
func TestMountRoomAllRead(t *testing.T) {
	mnt, cleanup := mountTestFS(t, `
[rooms.living.couch]
address = "1.1.1.1"
[rooms.living.lamp]
address = "2.2.2.2"
`)
	defer cleanup()

	content, err := os.ReadFile(filepath.Join(mnt, "living/all"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(lines) != 2 {
		t.Fatalf("room all should have 2 lines, got %q", content)
	}
}

// TestMountShowsDeviceState mounts against a fake WLED controller and
// verifies the light file shows the controller's state before we write
// anything — the core read path for real hardware.
func TestMountShowsDeviceState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"on":true,"bri":200,"seg":[{"col":[[255,0,0]]}]}`)
		default:
			fmt.Fprint(w, `{"success":true}`)
		}
	}))
	defer srv.Close()

	mnt, cleanup := mountTestFSWithClient(t, `
[rooms.dining.ceiling]
address = "`+srv.URL+`"
`, &httpWLEDClient{http: srv.Client()}, 0)
	defer cleanup()

	content, err := os.ReadFile(filepath.Join(mnt, "dining/ceiling"))
	if err != nil {
		t.Fatal(err)
	}
	// Address line echoes config; the rest must be the device's state.
	if !strings.Contains(string(content), "power=on") ||
		!strings.Contains(string(content), "brightness=200") ||
		!strings.Contains(string(content), "color=#FF0000") {
		t.Fatalf("file should show device state, got %q", content)
	}
}
